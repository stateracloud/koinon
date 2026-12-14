// SPDX-License-Identifier: Apache-2.0

// Package keycache is the key-set cache of Koinon's token verifiers: the passport verifier (internal/passport) and
// the Substrate actor token verifier (internal/gateway/actortoken) share it.
//
// A Cache keeps the keys of one key source by kid. It reads them when it has none, when they are older than
// MaxAge, or when a request names an unknown kid, but at most once per RefetchInterval, so a stream of made-up
// kids cannot flood the key source. The read runs without the lock: requests with a known kid do not wait for it,
// and a request that needs the read in flight waits for that read instead of starting its own. Keys older than
// MaxAge are never used, also when a read fails.
package keycache

import (
	"context"
	"errors"
	"sync"
	"time"
)

// ErrUnknownKey means the fresh keys have no key with the kid. Key returns it bare, never wrapped, so a caller
// compares with ==: an error of the key source that wraps it is a cause of ErrUnavailable.
var ErrUnknownKey = errors.New("keycache: no key with this kid")

// ErrUnavailable means the cache has no fresh keys: the last read failed, a read is not allowed yet, or the request
// ended while it waited for a read. Cause gives the error of the last read or of the request, when there is one.
var ErrUnavailable = errors.New("keycache: the keys are unavailable")

// ErrReadPanic is the read error that the cache keeps when the key source panics.
var ErrReadPanic = errors.New("keycache: the key source panicked")

// unavailable is ErrUnavailable with its cause.
type unavailable struct{ cause error }

func (e *unavailable) Error() string { return ErrUnavailable.Error() + ": " + e.cause.Error() }

func (e *unavailable) Is(target error) bool { return target == ErrUnavailable }

func (e *unavailable) Unwrap() error { return e.cause }

// Cause returns the cause of an ErrUnavailable from Key: the error of the last read, or the error of the request's
// context. It returns nil for any other error and for an ErrUnavailable with no cause.
func Cause(err error) error {
	var u *unavailable
	if errors.As(err, &u) {
		return u.cause
	}
	return nil
}

// Config configures a Cache.
type Config[K any] struct {
	// Fetch reads the key set and returns the usable keys by kid. An error keeps no keys from that read. The
	// context is the context of the request that starts the read; Fetch bounds its own time.
	Fetch func(ctx context.Context) (map[string]K, error)
	// RefetchInterval is the shortest time between the starts of two reads.
	RefetchInterval time.Duration
	// MaxAge is how long the keys of a read are used, from the start of that read.
	MaxAge time.Duration
	// Now is the clock. Nil means time.Now.
	Now func() time.Time
}

// Cache is a key-set cache. It is safe for concurrent use.
type Cache[K any] struct {
	fetch           func(ctx context.Context) (map[string]K, error)
	refetch, maxAge time.Duration
	now             func() time.Time

	mu          sync.Mutex
	keys        map[string]K  // nil before the first good read
	readAt      time.Time     // when the read that gave keys started
	lastAttempt time.Time     // when the last read started; zero if never
	lastErr     error         // the error of the last read, nil after a success
	inflight    chan struct{} // closed when the read in flight ends; nil if none
	waiters     int           // requests that wait for inflight now
}

// New returns a Cache for cfg. It reads nothing: the first Key does.
func New[K any](cfg Config[K]) *Cache[K] {
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	return &Cache[K]{fetch: cfg.Fetch, refetch: cfg.RefetchInterval, maxAge: cfg.MaxAge, now: now}
}

// Key returns the key of kid. It reads the keys when there are none, when they are older than MaxAge, or when kid
// is unknown, but at most once per RefetchInterval. A request that needs the read in flight waits for it, or
// until ctx ends. The error is ErrUnknownKey, or ErrUnavailable with its Cause.
func (c *Cache[K]) Key(ctx context.Context, kid string) (K, error) {
	var zero K
	c.mu.Lock()
	now := c.now()
	if k, ok := c.keys[kid]; ok && c.freshLocked(now) {
		c.mu.Unlock()
		return k, nil
	}
	switch wait := c.inflight; {
	case wait != nil:
		c.waiters++
		c.mu.Unlock()
		select {
		case <-wait:
		case <-ctx.Done():
		}
		c.mu.Lock()
		c.waiters--
		c.mu.Unlock()
		if err := ctx.Err(); err != nil {
			return zero, &unavailable{err}
		}
	case c.lastAttempt.IsZero() || now.Sub(c.lastAttempt) >= c.refetch:
		c.lastAttempt = now
		done := make(chan struct{})
		c.inflight = done
		c.mu.Unlock()
		c.refresh(ctx, now, done)
	default:
		c.mu.Unlock()
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.freshLocked(c.now()) {
		if c.lastErr != nil {
			return zero, &unavailable{c.lastErr}
		}
		return zero, ErrUnavailable
	}
	if k, ok := c.keys[kid]; ok {
		return k, nil
	}
	return zero, ErrUnknownKey
}

// Waiters returns how many requests wait for the read in flight now. Specs use it to see that requests share a
// read.
func (c *Cache[K]) Waiters() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.waiters
}

// refresh reads the keys, keeps them, and ends the read in flight: it clears inflight and closes done in a
// deferred call, so a panic in the key source cannot leave the requests that wait for it stuck. The panic goes on
// to the request that read.
func (c *Cache[K]) refresh(ctx context.Context, now time.Time, done chan struct{}) {
	var keys map[string]K
	err := ErrReadPanic
	defer func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		if err == nil {
			c.keys, c.readAt = keys, now
		}
		c.lastErr = err
		c.inflight = nil
		close(done)
	}()
	keys, err = c.fetch(ctx)
	if err == nil && keys == nil {
		keys = map[string]K{}
	}
}

// freshLocked reports whether the keys are younger than MaxAge. c.mu must be held.
func (c *Cache[K]) freshLocked(now time.Time) bool {
	return c.keys != nil && now.Sub(c.readAt) < c.maxAge
}
