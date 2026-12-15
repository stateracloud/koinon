// SPDX-License-Identifier: Apache-2.0

package passportkeys

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/stateracloud/koinon/internal/jws"
)

// Interval is how often koinon-gateway reads the key table (ADR 0073 P1.5). It is also the timeout of each read.
// While the reads succeed, a change of the current key reaches the keeper within three intervals (30 s): the end of
// the read that ran when the change was made, the wait, and the next read (P1.7, P1.9).
const Interval = 10 * time.Second

// Signer is the signer of a key that a keeper holds: a *jws.PassportSigner, or a jws.AssertionSigner.
type Signer interface {
	KeyID() string
}

// Keeper is koinon-gateway's view of the passport signing keys (P1.5).
type Keeper = KeeperOf[*jws.PassportSigner]

// AssertionKeeper is koinon-gateway's view of the client-assertion keys of one algorithm (ADR 0096, amendments for
// #1806 and #1931). It holds the signer of the current key of that purpose and algorithm only.
type AssertionKeeper = KeeperOf[jws.AssertionSigner]

// KeeperOf reads the key table at each Refresh, runs the rotation, and holds the signer of the current key, the
// only key that signs. It keeps no other private key in memory. When the current key changes (a scheduled
// rotation, a gateway key change, an emergency rotation, or no current key any more), it raises the "current key
// changed" signal: the channel of [KeeperOf.Watch] closes. The passport cache drops every cached passport on that
// signal (P1.9, P2.5).
//
// Each read of the key table ends after one read interval. The keeper holds its key for 960 s after the start of
// its last successful read, and no longer: at that time a timer drops the key and raises the signal, also while a
// read still hangs.
type KeeperOf[S Signer] struct {
	// Now is the gateway's clock for the age of its last successful read; nil is time.Now.
	Now func() time.Time

	g Gateway
	// open opens the current key of the purpose and the algorithm of g as a signer of S.
	open func(context.Context) (S, error)
	log  *slog.Logger
	// timeout bounds each read of the key table; staleAfter is how long the keeper holds its key with no
	// successful read.
	timeout, staleAfter time.Duration

	mu       sync.Mutex
	cur      S
	has      bool
	changed  chan struct{}
	lastRead time.Time
	expiry   *time.Timer
	stopped  bool
}

// NewKeeper returns a Keeper of passport keys that reads the key table with the gateway g, and holds no key yet. A
// gateway of another purpose opens no key: a key of another purpose never signs a passport.
func NewKeeper(g Gateway, log *slog.Logger) *Keeper {
	return newKeeper(g, g.currentPassport, log)
}

// NewAssertionKeeper returns an AssertionKeeper of the client-assertion keys of the algorithm of g (ES256 when g
// names none). A gateway of another purpose opens no key.
func NewAssertionKeeper(g Gateway, log *slog.Logger) *AssertionKeeper {
	return newKeeper(g, g.currentAssertion, log)
}

func newKeeper[S Signer](g Gateway, open func(context.Context) (S, error), log *slog.Logger) *KeeperOf[S] {
	return &KeeperOf[S]{g: g, open: open, log: log, changed: make(chan struct{}), timeout: Interval, staleAfter: staleAfter}
}

// Current returns the signer of the current key, or the zero S (nil) when the gateway holds none.
func (k *KeeperOf[S]) Current() S {
	k.mu.Lock()
	defer k.mu.Unlock()
	s, _ := k.heldLocked()
	return s
}

// Watch returns the signer of the current key (nil when the gateway holds none), the time until which it may sign,
// and a channel that closes at the next change of it, all under one lock: the time and the channel belong to the
// returned key. Call it again after each close. The time is the start of the last successful read of the key table
// plus 960 s: the keeper drops the key then, unless a read succeeds before. A passport signed with the key must
// expire by that time, because after it the key may be revoked or retired (P1.5, P1.7).
func (k *KeeperOf[S]) Watch() (S, time.Time, <-chan struct{}) {
	k.mu.Lock()
	defer k.mu.Unlock()
	s, ok := k.heldLocked()
	if !ok {
		return s, time.Time{}, k.changed
	}
	return s, k.lastRead.Add(k.staleAfter), k.changed
}

// heldLocked returns the key that the keeper holds, after it dropped a key that it may no longer hold.
func (k *KeeperOf[S]) heldLocked() (S, bool) {
	if k.has && !k.now().Before(k.lastRead.Add(k.staleAfter)) {
		k.dropLocked()
	}
	return k.cur, k.has
}

// set holds s as the current signer, and raises the signal when the kid changed.
func (k *KeeperOf[S]) set(s S) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.setLocked(s, true)
}

// drop holds no signer, and raises the signal when the keeper held one.
func (k *KeeperOf[S]) drop() {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.dropLocked()
}

func (k *KeeperOf[S]) dropLocked() {
	var none S
	k.setLocked(none, false)
}

func (k *KeeperOf[S]) setLocked(s S, has bool) {
	if k.kidLocked() == kidOf(s, has) {
		return
	}
	if k.log != nil {
		k.log.Info("the current passport signing key changed", "previous_kid", k.kidLocked(), "kid", kidOf(s, has))
	}
	k.cur, k.has = s, has
	close(k.changed)
	k.changed = make(chan struct{})
}

func (k *KeeperOf[S]) kidLocked() string { return kidOf(k.cur, k.has) }

func kidOf[S Signer](s S, has bool) string {
	if !has {
		return ""
	}
	return s.KeyID()
}

// currentKid is the kid of the key that the keeper holds, or "".
func (k *KeeperOf[S]) currentKid() string {
	k.mu.Lock()
	defer k.mu.Unlock()
	s, ok := k.heldLocked()
	return kidOf(s, ok)
}

// staleAfter is how long the gateway keeps its current key with no successful read of the key table: the longest
// passport lifetime plus the clock skew (P1.7). After that the key may be revoked or retired, and a passport
// signed with it would not verify.
const staleAfter = 960 * time.Second

// Refresh reads the key table once (P1.5, P1.7, P1.9), and gives up the read after one read interval. It runs the
// rotation, which makes the first key when no key is current (P1.8) and a next key. It opens the current key only
// when its kid changed, and checks it against its row. When the table has no current key, or the current key does
// not open, the gateway holds none. When the table cannot be read, the gateway keeps the key it holds until 960 s
// after the start of its last successful read; a timer then drops it, also while a read hangs.
func (k *KeeperOf[S]) Refresh(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, k.timeout)
	defer cancel()
	start := k.now()
	cur, err := k.g.Rotate(ctx)
	if err != nil && cur == "" && !errors.Is(err, ErrNoGatewayKey) && !errors.Is(err, errOffer) {
		// The table did not answer: keep the key until 960 s after the last successful read. Current drops it then.
		k.currentKid()
		return err
	}
	// The table answered. With no current key in it, the gateway holds none, also when the offer of a new key failed.
	k.read(start)
	if cur == "" {
		k.drop()
		if err == nil {
			err = ErrNoCurrentKey
		}
		return err
	}
	if k.currentKid() != cur {
		s, oerr := k.open(ctx)
		if oerr != nil {
			k.drop()
			return oerr
		}
		k.set(s)
	}
	return err
}

// read records a successful read that started at start, and sets the timer that drops the key 960 s after it.
func (k *KeeperOf[S]) read(start time.Time) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.lastRead = start
	d := start.Add(k.staleAfter).Sub(k.now())
	if k.expiry == nil {
		k.expiry = time.AfterFunc(d, k.expire)
		return
	}
	k.expiry.Reset(d)
}

// expire runs on the timer: it drops the key when the keeper may no longer hold it, or waits for the rest of the
// time when a read succeeded since the timer was set. After stop it sets no timer.
func (k *KeeperOf[S]) expire() {
	k.mu.Lock()
	defer k.mu.Unlock()
	if _, ok := k.heldLocked(); !ok || k.stopped {
		return
	}
	k.expiry.Reset(k.lastRead.Add(k.staleAfter).Sub(k.now()))
}

// stop stops the timer. The timer is not set again after it.
func (k *KeeperOf[S]) stop() {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.stopped = true
	if k.expiry != nil {
		k.expiry.Stop()
	}
}

func (k *KeeperOf[S]) now() time.Time {
	if k.Now != nil {
		return k.Now()
	}
	return time.Now()
}

// Run calls Refresh at once and then every interval, until ctx ends. A missing gateway key is the normal state of
// a new install, so only other errors are logged.
func (k *KeeperOf[S]) Run(ctx context.Context, interval time.Duration) {
	defer k.stop()
	for {
		if err := k.Refresh(ctx); err != nil && !errors.Is(err, ErrNoGatewayKey) && ctx.Err() == nil && k.log != nil {
			k.log.Warn("passport signing keys", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(interval):
		}
	}
}
