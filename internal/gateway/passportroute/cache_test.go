// SPDX-License-Identifier: Apache-2.0

package passportroute_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/gateway/passportroute"
	"github.com/stateracloud/koinon/internal/jws"
	"github.com/stateracloud/koinon/internal/passport"
	"github.com/stateracloud/koinon/internal/testing/racescale"
)

// fakeMint stands in for Client.Mint: each passport lives for life from the clock, and err, when set, is the answer.
type fakeMint struct {
	mu    sync.Mutex
	now   func() time.Time
	life  time.Duration
	err   error
	calls atomic.Int32
	// gate, when set, holds each Mint until it is closed; with gateOnly set, only the Mint call of that number.
	gate     chan struct{}
	gateOnly int32
	// key names the signing key that a Mint call starts with; its passport names it.
	key atomic.Int32
}

func (f *fakeMint) Mint(ctx context.Context, r passportroute.Request) (passportroute.Passport, error) {
	n := f.calls.Add(1)
	key := f.key.Load()
	if f.gate != nil && (f.gateOnly == 0 || f.gateOnly == n) {
		select {
		case <-f.gate:
		case <-ctx.Done():
			return passportroute.Passport{}, ctx.Err()
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return passportroute.Passport{}, f.err
	}
	iat := f.now()
	return passportroute.Passport{
		Token: fmt.Sprintf("token-%d-key%d-%s-%s-%s", n, key, r.Run, r.Scope, r.Tool), ID: fmt.Sprintf("jti-%d", n),
		IssuedAt: iat, Expiry: iat.Add(f.life),
	}, nil
}

func (f *fakeMint) fail(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.err = err
}

// keyEvents stands in for the keeper: change closes the channel of the last Watch.
type keyEvents struct {
	mu sync.Mutex
	ch chan struct{}
}

func (k *keyEvents) Watch() (*jws.PassportSigner, time.Time, <-chan struct{}) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.ch == nil {
		k.ch = make(chan struct{})
	}
	return nil, time.Time{}, k.ch
}

func (k *keyEvents) change() {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.ch != nil {
		close(k.ch)
	}
	k.ch = make(chan struct{})
}

// The passport cache of koinon-gateway (ADR 0073 decision 5, P2.5, amendment 2026-12-14 D4.4).
var _ = Describe("the passport cache", func() {
	var (
		clock time.Time
		mu    sync.Mutex
		mint  *fakeMint
		keys  *keyEvents
		cache *passportroute.Cache
		req   passportroute.Request
	)
	now := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return clock
	}
	advance := func(d time.Duration) {
		mu.Lock()
		defer mu.Unlock()
		clock = clock.Add(d)
	}
	BeforeEach(func() {
		// A goroutine of the spec before can still read the clock.
		mu.Lock()
		clock = time.Unix(1_765_000_000, 0)
		mu.Unlock()
		mint = &fakeMint{now: now, life: 300 * time.Second}
		keys = &keyEvents{}
		cache = passportroute.NewCache(mint, keys, now)
		req = passportroute.Request{
			Org: "o", Agent: "a", Run: "r", Audience: "https://mcp.example.com/mcp", Scope: "tools/call", Tool: "create_issue",
		}
	})

	It("gives the same passport until 75 % of its lifetime, then asks again", func(ctx SpecContext) {
		p1, err := cache.Get(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		advance(224 * time.Second)
		p2, err := cache.Get(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(p2.Token).To(Equal(p1.Token))
		Expect(mint.calls.Load()).To(BeEquivalentTo(1))

		advance(time.Second)
		p3, err := cache.Get(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(p3.Token).NotTo(Equal(p1.Token))
		Expect(mint.calls.Load()).To(BeEquivalentTo(2))
	})

	It("keeps one passport for each run, audience, scope, tool and approval", func(ctx SpecContext) {
		seen := map[string]bool{}
		for _, r := range []passportroute.Request{
			req,
			func() passportroute.Request { x := req; x.Run = "r2"; return x }(),
			func() passportroute.Request { x := req; x.Audience = "https://other.example.com/mcp"; return x }(),
			func() passportroute.Request { x := req; x.Tool = "close_issue"; return x }(),
			func() passportroute.Request { x := req; x.Scope, x.Tool = "tools/list", ""; return x }(),
			func() passportroute.Request { x := req; x.ApprovalScope = "s1"; return x }(),
		} {
			p, err := cache.Get(ctx, r)
			Expect(err).NotTo(HaveOccurred())
			Expect(seen).NotTo(HaveKey(p.Token))
			seen[p.Token] = true
		}
		Expect(mint.calls.Load()).To(BeEquivalentTo(6))
	})

	It("drops a passport at once when koinon-api refuses, and gives the refusal", func(ctx SpecContext) {
		_, err := cache.Get(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		advance(250 * time.Second)
		mint.fail(passportroute.RefusalForTest("run_ended"))
		_, err = cache.Get(ctx, req)
		Expect(passportroute.Reason(err)).To(Equal("run_ended"))
		// The refusal removed the entry: with koinon-api unreachable now, nothing is served.
		mint.fail(errors.New("connection refused"))
		_, err = cache.Get(ctx, req)
		Expect(err).To(MatchError(ContainSubstring("connection refused")))
	})

	It("uses the cached passport until its exp when koinon-api does not answer, and no longer", func(ctx SpecContext) {
		p1, err := cache.Get(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		mint.fail(errors.New("connection refused"))
		advance(299 * time.Second)
		p2, err := cache.Get(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(p2.Token).To(Equal(p1.Token))
		advance(time.Second)
		_, err = cache.Get(ctx, req)
		Expect(err).To(MatchError(ContainSubstring("connection refused")))
	})

	It("waits 10 s before it asks a koinon-api that did not answer again, and serves the cached passport meanwhile", func(ctx SpecContext) {
		p1, err := cache.Get(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		advance(230 * time.Second)
		mint.fail(errors.New("connection refused"))
		_, err = cache.Get(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(mint.calls.Load()).To(BeEquivalentTo(2))
		advance(9 * time.Second)
		p2, err := cache.Get(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(p2.Token).To(Equal(p1.Token))
		Expect(mint.calls.Load()).To(BeEquivalentTo(2), "no new Mint inside the wait")
		advance(time.Second)
		_, err = cache.Get(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(mint.calls.Load()).To(BeEquivalentTo(3))
	})

	// A passport is always signed with the current key: a caller after a key change gets a passport of a new Mint
	// call, and the cache keeps that one (P1.9).
	It("gives a caller after a key change a passport of the new key, and keeps that one", func(ctx SpecContext) {
		mint.gate, mint.gateOnly = make(chan struct{}), 1
		mint.key.Store(1)
		done := make(chan passportroute.Passport, 1)
		go func() {
			defer GinkgoRecover()
			p, err := cache.Get(ctx, req)
			Expect(err).NotTo(HaveOccurred())
			done <- p
		}()
		Eventually(mint.calls.Load).WithTimeout(racescale.D(5 * time.Second)).Should(BeEquivalentTo(1))
		mint.key.Store(2)
		keys.change()

		bounded, stop := context.WithTimeout(ctx, racescale.D(5*time.Second))
		defer stop()
		second, err := cache.Get(bounded, req)
		Expect(err).NotTo(HaveOccurred(), "the caller after the change does not wait for the Mint that started before it")
		Expect(second.Token).To(ContainSubstring("-key2-"), "the caller after the change gets a passport of the new key")
		again, err := cache.Get(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(again.Token).To(Equal(second.Token), "the cache holds the passport of the new key")

		close(mint.gate)
		var first passportroute.Passport
		Eventually(done).WithTimeout(racescale.D(5 * time.Second)).Should(Receive(&first))
		Expect(first.Token).To(ContainSubstring("-key1-"), "the caller before the change gets the passport of its own Mint")
		again, err = cache.Get(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(again.Token).To(Equal(second.Token), "the Mint that started before the change does not replace it")
		Expect(mint.calls.Load()).To(BeEquivalentTo(2))
	})

	// The cache serves only a passport of the current signing key (P1.9), also when koinon-api does not answer.
	It("does not give a passport of the old key to a caller whose Mint started before a key change and then fails", func(ctx SpecContext) {
		mint.key.Store(1)
		old, err := cache.Get(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(old.Token).To(ContainSubstring("-key1-"))
		advance(250 * time.Second) // after 75 % of the lifetime, before exp

		mint.gate, mint.gateOnly = make(chan struct{}), 2
		type result struct {
			p   passportroute.Passport
			err error
		}
		done := make(chan result, 1)
		go func() {
			defer GinkgoRecover()
			p, err := cache.Get(ctx, req)
			done <- result{p, err}
		}()
		Eventually(mint.calls.Load).WithTimeout(racescale.D(5 * time.Second)).Should(BeEquivalentTo(2))
		mint.key.Store(2)
		keys.change()
		mint.fail(errors.New("koinon-api does not answer"))
		close(mint.gate)

		var got result
		Eventually(done).WithTimeout(racescale.D(5 * time.Second)).Should(Receive(&got))
		Expect(got.p.Token).NotTo(Equal(old.Token), "the caller does not get the passport of the old key")
		Expect(got.err).To(HaveOccurred(), "the caller gets the error of its Mint call")

		mint.fail(nil)
		next, err := cache.Get(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(next.Token).To(ContainSubstring("-key2-"), "the next caller gets a passport of the new key")
	})

	It("gives two orgs with one server URL each its own passport, for the probe and for the call (D4.4)", func(ctx SpecContext) {
		const url = "https://mcp.example.com/mcp"
		probe := func(org string) passportroute.Request {
			return passportroute.Request{Org: org, Audience: url, Scope: "tools/list", Discovery: true}
		}
		call := func(org, agent string) passportroute.Request {
			return passportroute.Request{Org: org, Agent: agent, Run: "r", Audience: url, Scope: "tools/call", Tool: "create_issue"}
		}
		seen := map[string]passportroute.Request{}
		for _, r := range []passportroute.Request{probe("org-a"), probe("org-b"), call("org-a", "a"), call("org-b", "a")} {
			p, err := cache.Get(ctx, r)
			Expect(err).NotTo(HaveOccurred())
			Expect(seen).NotTo(HaveKey(p.Token), "%+v got the passport of %+v", r, seen[p.Token])
			seen[p.Token] = r
			again, err := cache.Get(ctx, r)
			Expect(err).NotTo(HaveOccurred())
			Expect(again.Token).To(Equal(p.Token), "a request with an equal key reuses its passport")
		}
		Expect(mint.calls.Load()).To(BeEquivalentTo(4))
	})

	It("never keeps an approval passport, so the token service sees each call of an approval (D3.3)", func(ctx SpecContext) {
		r := req
		r.Approval, r.ArgsSHA256 = "ap-1", "ab12"
		p1, err := cache.Get(ctx, r)
		Expect(err).NotTo(HaveOccurred())
		p2, err := cache.Get(ctx, r)
		Expect(err).NotTo(HaveOccurred())
		Expect(p2.Token).NotTo(Equal(p1.Token))
		Expect(mint.calls.Load()).To(BeEquivalentTo(2))
		Expect(passportroute.CacheLen(cache)).To(BeZero())
	})

	It("serves the held passport while the verifier's keys are unavailable, as when koinon-api does not answer", func(ctx SpecContext) {
		p1, err := cache.Get(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		advance(250 * time.Second)
		mint.fail(fmt.Errorf("verify: %w", passport.ErrUnavailable))
		p2, err := cache.Get(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(p2.Token).To(Equal(p1.Token))
	})

	It("serves the held passport until its exp after each transient refusal, and drops it after each final one", func(ctx SpecContext) {
		for _, reason := range passportroute.Reasons() {
			mint.fail(nil)
			r := req
			r.Run = "run-" + reason
			p1, err := cache.Get(ctx, r)
			Expect(err).NotTo(HaveOccurred())
			advance(250 * time.Second)
			mint.fail(passportroute.RefusalForTest(reason))
			p2, err := cache.Get(ctx, r)
			transient, known := passportroute.Transient(reason)
			Expect(known).To(BeTrue(), reason)
			if !transient {
				Expect(passportroute.Reason(err)).To(Equal(reason))
				continue
			}
			Expect(err).NotTo(HaveOccurred(), reason)
			Expect(p2.Token).To(Equal(p1.Token), reason)
			advance(60 * time.Second)
			_, err = cache.Get(ctx, r)
			Expect(passportroute.Reason(err)).To(Equal(reason), "no passport is served after its exp")
		}
	})

	It("drops every passport when the signing key changes", func(ctx SpecContext) {
		p1, err := cache.Get(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		keys.change()
		p2, err := cache.Get(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(p2.Token).NotTo(Equal(p1.Token))
	})

	It("asks koinon-api one time for many callers of one key", func(ctx SpecContext) {
		mint.gate = make(chan struct{})
		var wg sync.WaitGroup
		tokens := make([]string, 8)
		for i := range tokens {
			wg.Go(func() {
				defer GinkgoRecover()
				p, err := cache.Get(ctx, req)
				Expect(err).NotTo(HaveOccurred())
				tokens[i] = p.Token
			})
		}
		Eventually(mint.calls.Load).WithTimeout(racescale.D(5 * time.Second)).Should(BeEquivalentTo(1))
		Consistently(mint.calls.Load, racescale.D(50*time.Millisecond)).Should(BeEquivalentTo(1))
		close(mint.gate)
		wg.Wait()
		for _, t := range tokens {
			Expect(t).To(Equal(tokens[0]))
		}
	})

	It("lets a caller whose context ends stop waiting for a shared mint", func(ctx SpecContext) {
		mint.gate = make(chan struct{})
		defer close(mint.gate)
		first, cancel := context.WithCancel(ctx)
		done := make(chan error, 1)
		go func() { _, err := cache.Get(first, req); done <- err }()
		Eventually(mint.calls.Load).WithTimeout(racescale.D(5 * time.Second)).Should(BeEquivalentTo(1))
		short, stop := context.WithTimeout(ctx, 20*time.Millisecond)
		defer stop()
		_, err := cache.Get(short, req)
		Expect(err).To(MatchError(context.DeadlineExceeded))
		cancel()
		Eventually(done).WithTimeout(racescale.D(5 * time.Second)).Should(Receive(MatchError(context.Canceled)))
	})

	It("removes expired passports, so the cache does not grow without end", func(ctx SpecContext) {
		for i := range 50 {
			r := req
			r.Run = fmt.Sprintf("run-%d", i)
			_, err := cache.Get(ctx, r)
			Expect(err).NotTo(HaveOccurred())
		}
		Expect(passportroute.CacheLen(cache)).To(Equal(50))
		advance(301 * time.Second)
		_, err := cache.Get(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(passportroute.CacheLen(cache)).To(Equal(1))
	})
})
