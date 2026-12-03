// SPDX-License-Identifier: Apache-2.0

// Package credfetch keeps the sealed credentials that a gateway copy holds (ADR 0132 decision 6, slice 1d of
// #1610). The State names each credential by (org ID, ID, hash). For each name the Store fetches the sealed
// envelope from koinon-api, checks its hash, opens it with the gateway key to prove that it can, and keeps the
// ciphertext in memory. A credential that fails any step is a fault with a fixed reason; the copy serves every
// other credential and reports the fault list in its acknowledgement (gateway.FaultSource). A transient fault
// is fetched again until it clears. Nothing here logs or returns an envelope or a value.
//
// This is the model of Envoy SDS and Istio: the proxy asks for a secret by name and version, and a secret that
// cannot be loaded is reported for that secret alone.
package credfetch

import (
	"context"
	"log/slog"
	stdmaps "maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/stateracloud/koinon/internal/gateway"
	"github.com/stateracloud/koinon/internal/gateway/credentialroute"
)

// DefaultRetry is the time between two fetches of the credentials that have a transient fault.
const DefaultRetry = 2 * time.Second

// DefaultRetryTimeout bounds one retry pass (the apply timeout of the State client, DefaultApplyTimeout).
const DefaultRetryTimeout = 2 * time.Minute

// Fetcher asks koinon-api for envelopes (credentialroute.Client).
type Fetcher interface {
	Fetch(ctx context.Context, refs []gateway.SealedRef) (map[gateway.SealedRef]credentialroute.FetchResult, error)
}

// Verifier checks one fetched envelope: its hash, its format and that the gateway key opens it. It returns
// the fixed reason of the fault, or "" when the envelope is good. It must not log or return a byte of the
// envelope or the value.
type Verifier func(ref gateway.SealedRef, envelope []byte) gateway.FaultReason

// Config configures a Store.
type Config struct {
	Fetcher Fetcher
	Verify  Verifier
	// OnChange is called, without a lock held, when the fault list changed. The State client uses it to send
	// a new acknowledgement at once. It may be nil.
	OnChange func()
	// Retry is the time between two fetches of a credential with a transient fault (DefaultRetry).
	Retry time.Duration
	// RetryTimeout bounds one retry pass, all its fetches together (DefaultRetryTimeout). Pass the apply
	// timeout of the State client, so a retry never holds a revision apply longer than an apply may take.
	RetryTimeout time.Duration
	Log          *slog.Logger
}

// Store holds the fetched envelopes and the faults of the credentials that the newest State names.
type Store struct {
	cfg Config
	log *slog.Logger

	syncMu sync.Mutex // one Sync at a time: the apply of a revision and the retry never overlap
	// waiting counts the Syncs that wait for syncMu. A retry gives way to them: it does not start, and it
	// stops after the fetch in flight, so koinon-api being away never holds a revision apply behind a retry.
	waiting atomic.Int32

	mu     sync.RWMutex
	want   []gateway.SealedRef
	envs   map[gateway.SealedRef][]byte
	faults map[gateway.SealedRef]gateway.FaultReason
}

// New returns a Store.
func New(cfg Config) *Store {
	if cfg.Retry <= 0 {
		cfg.Retry = DefaultRetry
	}
	if cfg.RetryTimeout <= 0 {
		cfg.RetryTimeout = DefaultRetryTimeout
	}
	log := cfg.Log
	if log == nil {
		log = slog.Default()
	}
	return &Store{cfg: cfg, log: log, envs: map[gateway.SealedRef][]byte{}, faults: map[gateway.SealedRef]gateway.FaultReason{}}
}

// Envelope returns the fetched and checked envelope of ref (egress.EnvelopeSource). A credential with a
// fault, or one that the State no longer names, has none.
func (s *Store) Envelope(ref gateway.SealedRef) ([]byte, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	b, ok := s.envs[ref]
	return b, ok
}

// Faults lists the credentials that the State names and the copy cannot use (gateway.FaultSource). The list is
// complete and sorted; a credential that is not in it works, or is not named.
func (s *Store) Faults() []gateway.CredentialFault {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]gateway.CredentialFault, 0, len(s.faults))
	for ref, reason := range s.faults {
		out = append(out, gateway.CredentialFault{ID: ref.ID, Hash: ref.Hash, Reason: reason})
	}
	slices.SortFunc(out, func(a, b gateway.CredentialFault) int {
		return strings.Compare(a.ID+"\x00"+a.Hash, b.ID+"\x00"+b.Hash)
	})
	return out
}

// Sync makes the store match refs, the credentials that the newest State names: an envelope that is not named
// any more goes, and each named one that is not held is fetched, checked and opened. It blocks until the
// fetch is done and never fails: a credential that cannot be had becomes a fault, and the rest is served. It
// returns when ctx ends, with the credentials not fetched yet as transient faults.
func (s *Store) Sync(ctx context.Context, refs []gateway.SealedRef) {
	s.waiting.Add(1)
	s.syncMu.Lock()
	s.waiting.Add(-1)
	changed := s.sync(ctx, refs, nil)
	s.syncMu.Unlock()
	if changed && s.cfg.OnChange != nil {
		s.cfg.OnChange()
	}
}

// sync does the work of Sync. When yield says so between two fetches, it stops: each ref that it did not
// fetch keeps its state, and one with neither an envelope nor a fault becomes fetch_unavailable.
func (s *Store) sync(ctx context.Context, refs []gateway.SealedRef, yield func() bool) (changed bool) {
	refs = slices.Clone(refs)
	slices.SortFunc(refs, func(a, b gateway.SealedRef) int {
		return strings.Compare(a.OrgID+" "+a.ID+" "+a.Hash, b.OrgID+" "+b.ID+" "+b.Hash)
	})
	refs = slices.Compact(refs)
	named := make(map[gateway.SealedRef]bool, len(refs))
	for _, r := range refs {
		named[r] = true
	}

	s.mu.Lock()
	s.want = refs
	before := stdmaps.Clone(s.faults)
	for r := range s.envs {
		if !named[r] {
			delete(s.envs, r)
		}
	}
	for r := range s.faults {
		if !named[r] {
			delete(s.faults, r)
		}
	}
	// What to fetch: a named credential with no envelope, except one with a permanent fault: the same
	// bytes would fail again. A new seal has a new hash, so it is a new ref.
	var need []gateway.SealedRef
	for _, r := range refs {
		if _, ok := s.envs[r]; ok {
			continue
		}
		if f, bad := s.faults[r]; bad && f.Permanent() {
			continue
		}
		need = append(need, r)
	}
	s.mu.Unlock()

	for i := 0; i < len(need); i += gateway.MaxFetchRefs {
		if yield != nil && yield() {
			s.notFetched(need[i:])
			break
		}
		s.fetch(ctx, need[i:min(i+gateway.MaxFetchRefs, len(need))])
	}

	s.mu.RLock()
	defer s.mu.RUnlock()
	return !stdmaps.Equal(before, s.faults)
}

// notFetched records refs that a retry gave up on: one with neither an envelope nor a fault becomes a transient
// fault, so the list never shows a named credential as working before it was fetched.
func (s *Store) notFetched(refs []gateway.SealedRef) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range refs {
		_, held := s.envs[r]
		_, bad := s.faults[r]
		if !held && !bad {
			s.faults[r] = gateway.FaultFetchUnavailable
		}
	}
}

// fetch asks for one batch and records the outcome of each credential.
func (s *Store) fetch(ctx context.Context, batch []gateway.SealedRef) {
	res, err := s.cfg.Fetcher.Fetch(ctx, batch)
	if err != nil {
		// koinon-api or the database is away, or the copy has not reported yet. The text names no envelope.
		s.log.Warn("fetching sealed credentials failed; they are not served until it works", "credentials", len(batch), "err", err)
		s.record(batch, func(gateway.SealedRef) (gateway.FaultReason, []byte) { return gateway.FaultFetchUnavailable, nil })
		return
	}
	s.record(batch, func(r gateway.SealedRef) (gateway.FaultReason, []byte) {
		fr, ok := res[r]
		switch {
		case !ok:
			return gateway.FaultFetchUnavailable, nil
		case fr.Err != nil:
			return gateway.FaultNotFound, nil
		}
		if reason := s.cfg.Verify(r, fr.Envelope); reason != "" {
			return reason, nil
		}
		return "", fr.Envelope
	})
}

func (s *Store) record(batch []gateway.SealedRef, outcome func(gateway.SealedRef) (gateway.FaultReason, []byte)) {
	type done struct {
		reason gateway.FaultReason
		env    []byte
	}
	outs := make([]done, len(batch))
	for i, r := range batch {
		outs[i].reason, outs[i].env = outcome(r)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, r := range batch {
		if outs[i].reason != "" {
			delete(s.envs, r)
			s.faults[r] = outs[i].reason
			// The ID is not a secret; the hash names no value. The reason is fixed.
			s.log.Warn("a sealed credential cannot be used", "credential", r.ID, "reason", string(outs[i].reason))
			continue
		}
		delete(s.faults, r)
		s.envs[r] = outs[i].env
	}
}

// Run fetches the credentials with a transient fault again every Retry until ctx ends. A permanent fault is
// never fetched again: only a new seal (a new hash) clears it.
func (s *Store) Run(ctx context.Context) {
	t := time.NewTicker(s.cfg.Retry)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		s.retry(ctx)
	}
}

// retry fetches again when a transient fault is held. It reads the wanted refs under syncMu, so a Sync for a
// newer revision that ran first is never undone by a stale list. It gives way to a waiting Sync (it does not
// start, and it stops between two fetches), and RetryTimeout bounds the whole pass.
func (s *Store) retry(ctx context.Context) {
	if s.waiting.Load() > 0 || !s.syncMu.TryLock() {
		return // a Sync runs or waits; it fetches the same refs, and the next tick tries again
	}
	s.mu.RLock()
	again := false
	for _, f := range s.faults {
		again = again || !f.Permanent()
	}
	want := s.want
	s.mu.RUnlock()
	changed := false
	if again {
		rctx, cancel := context.WithTimeout(ctx, s.cfg.RetryTimeout)
		changed = s.sync(rctx, want, func() bool { return s.waiting.Load() > 0 })
		cancel()
	}
	s.syncMu.Unlock()
	if changed && s.cfg.OnChange != nil {
		s.cfg.OnChange()
	}
}
