// SPDX-License-Identifier: Apache-2.0

package passportroute

import (
	"context"
	"sync"
	"time"
)

// PassportMinter gets one signed passport. *Client is one.
type PassportMinter interface {
	Mint(ctx context.Context, r Request) (Passport, error)
}

// Cache keeps the passports of koinon-gateway in memory (ADR 0073 decision 5, P2.5, amendment 2026-12-14 D4.4). Its key
// is the whole Request, so it holds every claim that can differ between two passports: the org and the subject (the
// agent, or the prober's discovery subject) first, then the run, the audience, the scope, the tool and the approval. A
// cached passport serves only a request that is equal in all of them. It asks again at 75 % of a passport's lifetime. A
// final refusal (Transient) removes the entry at once. A change of the signing key removes every entry, and a Mint call
// that started before it serves only the callers that already wait for it. When koinon-api does not answer, or the
// refusal is transient, it gives the cached passport until its exp, and no longer, and only while the signing key did
// not change. It keeps and serves from its entries only a passport of the current signing key; a Mint call gives the
// callers that wait for it the passport that it signed, with the key that was current when koinon-api answered. Callers of one request share one
// Mint call. It is safe for concurrent use.
type Cache struct {
	mint PassportMinter
	keys Signer
	now  func() time.Time

	mu        sync.Mutex
	entries   map[Request]*cacheEntry
	keyChange <-chan struct{}
	// gen counts the key changes seen. A Mint that started in an older gen is not kept and is not joined.
	gen   uint64
	swept time.Time
}

// cacheEntry is one passport, and the Mint call in flight for its request, if any.
type cacheEntry struct {
	p    Passport
	held bool
	// retryAt is when the cache may ask again after koinon-api did not answer; until then the held passport serves.
	retryAt time.Time
	// wait closes when the Mint call in flight ends; nil when none is in flight. res and err are its result.
	wait chan struct{}
	res  Passport
	err  error
}

// sweepEvery is how often Get removes the expired passports.
const sweepEvery = 30 * time.Second

// retryWait is how long the cache serves a held passport before it asks a koinon-api that did not answer again.
const retryWait = 10 * time.Second

// NewCache returns a cache over mint. keys tells it when the signing key changes. now nil is time.Now.
func NewCache(mint PassportMinter, keys Signer, now func() time.Time) *Cache {
	if now == nil {
		now = time.Now
	}
	return &Cache{mint: mint, keys: keys, now: now, entries: map[Request]*cacheEntry{}}
}

// Get returns a passport for r: the cached one while it is fresh, else a new one from the minter. An approval
// passport is never kept: the token service checks each call of an approval, so a call that already ran gets no
// passport (ADR 0073 amendment 2026-12-14, D3.3).
func (c *Cache) Get(ctx context.Context, r Request) (Passport, error) {
	if r.Approval != "" {
		return c.mint.Mint(ctx, r)
	}
	c.mu.Lock()
	now := c.now()
	c.dropOnKeyChange()
	c.sweep(now)
	e := c.entries[r]
	if e != nil && e.held && (fresh(e.p, now) || (now.Before(e.retryAt) && now.Before(e.p.Expiry))) {
		p := e.p
		c.mu.Unlock()
		return p, nil
	}
	if e == nil {
		e = &cacheEntry{}
		c.entries[r] = e
	}
	if e.wait == nil {
		e.wait = make(chan struct{})
		// The Mint call does not end with the first caller: the others wait for it too. Client.Mint has its own
		// time limit.
		go c.fill(context.WithoutCancel(ctx), r, e, c.gen)
	}
	wait := e.wait
	c.mu.Unlock()

	select {
	case <-wait:
	case <-ctx.Done():
		return Passport{}, ctx.Err()
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return e.res, e.err
}

// fill runs one Mint call for r and records its result in e.
func (c *Cache) fill(ctx context.Context, r Request, e *cacheEntry, gen uint64) {
	p, err := c.mint.Mint(ctx, r)
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	// The cache serves only a passport of the current signing key (P1.9): look for a key change that no Get saw yet.
	c.dropOnKeyChange()
	current := gen == c.gen
	switch {
	case err == nil:
		// A passport of a Mint that started before a key change goes to its callers, but is not kept (P1.9).
		e.p, e.held, e.retryAt = p, current, time.Time{}
		e.res, e.err = p, nil
	case final(err):
		// A final refusal: the cached passport is not used again.
		e.held = false
		e.res, e.err = Passport{}, err
	case current && e.held && now.Before(e.p.Expiry):
		// koinon-api did not answer, or the refusal is transient: the cached passport serves until its exp, and the cache
		// waits before it asks again. After a key change the cached passport does not serve: the caller gets the error.
		e.retryAt = now.Add(retryWait)
		e.res, e.err = e.p, nil
	default:
		e.held = false
		e.res, e.err = Passport{}, err
	}
	if !e.held && c.entries[r] == e {
		delete(c.entries, r)
	}
	close(e.wait)
	e.wait = nil
}

// fresh says whether p is younger than 75 % of its lifetime.
func fresh(p Passport, now time.Time) bool {
	life := p.Expiry.Sub(p.IssuedAt)
	return now.Before(p.IssuedAt.Add(life * 3 / 4))
}

// dropOnKeyChange removes every entry once the signing key changed since the last look. c.mu is held.
func (c *Cache) dropOnKeyChange() {
	if c.keyChange == nil {
		_, _, c.keyChange = c.keys.Watch()
		return
	}
	select {
	case <-c.keyChange:
	default:
		return
	}
	_, _, c.keyChange = c.keys.Watch()
	c.gen++
	// Every entry goes, also one with a Mint call in flight: that call ends for the callers that already wait for it,
	// and a caller from now on starts its own Mint call. Its passport is signed with the key that is current when it signs.
	clear(c.entries)
}

// sweep removes the expired entries, at most once every sweepEvery. c.mu is held.
func (c *Cache) sweep(now time.Time) {
	if now.Sub(c.swept) < sweepEvery {
		return
	}
	c.swept = now
	for r, e := range c.entries {
		if e.wait == nil && (!e.held || !now.Before(e.p.Expiry)) {
			delete(c.entries, r)
		}
	}
}

// final says whether err is a refusal that a later try cannot pass (Transient). An error with no fixed reason is an
// outage, not a refusal.
func final(err error) bool {
	reason := Reason(err)
	if reason == "" {
		return false
	}
	transient, _ := Transient(reason)
	return !transient
}
