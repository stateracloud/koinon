// SPDX-License-Identifier: Apache-2.0

package modelgateway

import (
	"log/slog"
	"sync"
	"time"

	"github.com/stateracloud/koinon/internal/gateway"
)

// The circuit breaker of each provider entry of each org (ADR 0097, amendment of 2026-12-13). It opens after
// breakerFailures provider failures in a row, answers every call 503 provider_unavailable while it is open, and
// then lets one half-open probe through. The gateway never repeats a call (ADR 0056, amendment of 2026-10-31,
// point 3): agentd retries after the Retry-After. The state is in memory: each gateway copy has its own breakers.
const (
	breakerFailures = 5
	breakerOpenMin  = 30 * time.Second
	breakerOpenMax  = 5 * time.Minute
	// breakerHeadLimit is how long a call may wait for its response head. A call with no head by then is a
	// failure, a probe too. The request is not canceled: it goes on, and a head that comes later counts nothing.
	breakerHeadLimit = 30 * time.Second
)

// outcome is what one admitted call says about its provider.
type outcome int

const (
	// outcomeNone counts nothing: a 4xx, a 429, a redirect, a call the client canceled.
	outcomeNone outcome = iota
	// outcomeSuccess: a 2xx response head. A stream that breaks after its head still counts as one, and an
	// error event in the stream counts nothing.
	outcomeSuccess
	// outcomeFailure: a 5xx (529 included), no response head at all (connect, TLS or reset before headers), or no
	// head within breakerHeadLimit.
	outcomeFailure
)

type breakerState int

const (
	breakerClosed breakerState = iota
	breakerOpen
	breakerHalfOpen
)

// breakerKey names the provider entry of an org: its name is unique within the org.
type breakerKey struct{ org, provider string }

type breaker struct {
	baseURL string
	state   breakerState
	fails   int           // provider failures in a row, while closed
	until   time.Time     // while open: when the probe may go; half-open: when the probe's head time ends
	open    time.Duration // the length of the last opening; doubles on a failed probe
	probing bool          // half-open: the probe is in flight
	// gen changes on each change of state, so an outcome of a call admitted in another state counts nothing.
	gen uint64
}

// breakers holds the breakers of one gateway copy. Only keep creates or drops one.
type breakers struct {
	mu    sync.Mutex
	m     map[breakerKey]*breaker
	met   *Metrics
	log   *slog.Logger
	now   func() time.Time
	after func(time.Duration, func()) func() bool
}

func newBreakers(met *Metrics, log *slog.Logger, now func() time.Time, after func(time.Duration, func()) func() bool) *breakers {
	return &breakers{m: map[breakerKey]*breaker{}, met: met, log: log, now: now, after: after}
}

// ticket is one admitted call. Its first outcome counts; done is safe to call again. A nil ticket is a call to an
// entry with no breaker, which counts nothing.
type ticket struct {
	bs  *breakers
	key breakerKey
	// b is the breaker that let the call through. An apply may drop it and put a new one under the same key (a
	// new base URL): the outcome counts only on b, and only while b is still in bs.m.
	b     *breaker
	gen   uint64
	probe bool
	once  sync.Once
	stop  func() bool // stops the head timer; set and called under bs.mu
}

// admit lets a call to the provider p through, or refuses it with the wait until a call may go. A call to an entry
// with no breaker goes through untracked: the request read a config that an apply has replaced since.
func (bs *breakers) admit(p gateway.Provider) (*ticket, time.Duration) {
	key := breakerKey{p.Org, p.Name}
	now := bs.now()
	bs.mu.Lock()
	defer bs.mu.Unlock()
	b := bs.m[key]
	if b == nil {
		return nil, 0
	}
	switch b.state {
	case breakerOpen:
		if now.Before(b.until) {
			return nil, b.until.Sub(now)
		}
		b.state = breakerHalfOpen
		b.gen++
		return bs.probe(b, key, now), 0
	case breakerHalfOpen:
		if b.probing {
			// The probe's head time is what is left until a call may go again, at the latest.
			return nil, max(b.until.Sub(now), time.Nanosecond)
		}
		return bs.probe(b, key, now), 0
	}
	return bs.ticket(b, key, false), 0
}

func (bs *breakers) probe(b *breaker, key breakerKey, now time.Time) *ticket {
	b.probing, b.until = true, now.Add(breakerHeadLimit)
	return bs.ticket(b, key, true)
}

// ticket admits a call on b and arms its head time limit. It runs under bs.mu, and record reads t.stop under
// bs.mu, so the timer's done sees it. AfterFunc only arms the timer: it never runs f before it returns.
func (bs *breakers) ticket(b *breaker, key breakerKey, probe bool) *ticket {
	t := &ticket{bs: bs, key: key, b: b, gen: b.gen, probe: probe}
	t.stop = bs.after(breakerHeadLimit, func() { t.done(outcomeFailure) })
	return t
}

// done records the outcome of the call and stops its head timer. Only the first call of done counts: a head that
// comes after the head time limit changes nothing.
func (t *ticket) done(o outcome) {
	if t == nil {
		return
	}
	t.once.Do(func() { t.bs.record(t, o) })
}

func (bs *breakers) record(t *ticket, o outcome) {
	now := bs.now()
	bs.mu.Lock()
	defer bs.mu.Unlock()
	t.stop()
	b := t.b
	if bs.m[t.key] != b || b.gen != t.gen {
		// An apply dropped the breaker since the call was admitted (its entry left the config, or its base URL
		// changed), or the breaker changed state since.
		return
	}
	switch b.state {
	case breakerClosed:
		switch o {
		case outcomeSuccess:
			b.fails = 0
		case outcomeFailure:
			if b.fails++; b.fails >= breakerFailures {
				bs.trip(t.key, b, breakerOpenMin, now, openFailures)
			}
		}
	case breakerHalfOpen:
		if !t.probe {
			return
		}
		switch o {
		case outcomeSuccess:
			b.state, b.fails, b.open, b.probing = breakerClosed, 0, 0, false
			b.gen++
			bs.met.breakerClosed()
			bs.log.Info("model provider breaker closed: the probe succeeded", "org", t.key.org, "provider", t.key.provider)
		case outcomeFailure:
			bs.trip(t.key, b, min(2*b.open, breakerOpenMax), now, openProbe)
		default:
			b.probing = false // the probe said nothing: the next call probes
		}
	}
}

// trip opens b for the time d from now. The log line names the org and the provider entry, which the metric
// labels may not (ADR 0023), so an operator can find the provider.
func (bs *breakers) trip(key breakerKey, b *breaker, d time.Duration, now time.Time, why string) {
	if b.state == breakerClosed {
		bs.met.breakerOpened()
	}
	b.state, b.fails, b.probing, b.open, b.until = breakerOpen, 0, false, d, now.Add(d)
	b.gen++
	bs.met.breakerOpen(why)
	bs.log.Warn("model provider breaker opened: calls to the provider are answered 503 provider_unavailable",
		"org", key.org, "provider", key.provider, "after", why, "for", d.String())
}

// keep gives each provider entry of an applied config its breaker. It drops the breakers of the entries the
// config no longer has, and of those whose base URL changed: a fixed entry starts closed.
func (bs *breakers) keep(providers []gateway.Provider) {
	urls := make(map[breakerKey]string, len(providers))
	for _, p := range providers {
		urls[breakerKey{p.Org, p.Name}] = p.BaseURL
	}
	bs.mu.Lock()
	defer bs.mu.Unlock()
	for k, b := range bs.m {
		if u, ok := urls[k]; ok && u == b.baseURL {
			continue
		}
		if b.state != breakerClosed {
			bs.met.breakerClosed()
		}
		delete(bs.m, k)
	}
	for k, u := range urls {
		if bs.m[k] == nil {
			bs.m[k] = &breaker{baseURL: u}
		}
	}
}
