// SPDX-License-Identifier: Apache-2.0

package keycache_test

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/keycache"
)

// clock is a settable clock.
type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) Add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// source is a key set that the specs change. Each read counts, and gate, when set, holds the read until it closes.
type source struct {
	mu    sync.Mutex
	keys  map[string]string
	err   error
	panic bool
	gate  chan struct{}
	reads atomic.Int32
}

func (s *source) fetch(ctx context.Context) (map[string]string, error) {
	s.reads.Add(1)
	s.mu.Lock()
	gate, keys, err, p := s.gate, s.keys, s.err, s.panic
	s.mu.Unlock()
	if gate != nil {
		<-gate
	}
	if p {
		panic("koinon test: the key source panics")
	}
	return keys, err
}

// The key-set cache that the passport verifier and the Substrate actor token verifier share (issue #1855).
var _ = Describe("Cache", func() {
	const (
		refetch = time.Minute
		maxAge  = 5 * time.Minute
	)
	var (
		clk *clock
		src *source
		c   *keycache.Cache[string]
	)
	BeforeEach(func() {
		clk = &clock{t: time.Unix(1765360800, 0)}
		src = &source{keys: map[string]string{"k1": "key one"}}
		c = keycache.New(keycache.Config[string]{Fetch: src.fetch, RefetchInterval: refetch, MaxAge: maxAge, Now: clk.Now})
	})

	It("reads the keys at the first request and gives the key of a kid", func(ctx SpecContext) {
		k, err := c.Key(ctx, "k1")
		Expect(err).NotTo(HaveOccurred())
		Expect(k).To(Equal("key one"))
		_, err = c.Key(ctx, "k1")
		Expect(err).NotTo(HaveOccurred())
		Expect(src.reads.Load()).To(BeEquivalentTo(1), "a known kid needs no read")
	})

	It("reads the keys again for an unknown kid at most once per refetch interval", func(ctx SpecContext) {
		_, err := c.Key(ctx, "k1")
		Expect(err).NotTo(HaveOccurred())
		for range 5 {
			_, err = c.Key(ctx, "unknown")
			Expect(err).To(MatchError(keycache.ErrUnknownKey))
		}
		Expect(src.reads.Load()).To(BeEquivalentTo(1))
		clk.Add(refetch - time.Second)
		_, _ = c.Key(ctx, "unknown")
		Expect(src.reads.Load()).To(BeEquivalentTo(1))
		clk.Add(time.Second)
		src.mu.Lock()
		src.keys = map[string]string{"k1": "key one", "k2": "key two"}
		src.mu.Unlock()
		k, err := c.Key(ctx, "k2")
		Expect(err).NotTo(HaveOccurred())
		Expect(k).To(Equal("key two"))
		Expect(src.reads.Load()).To(BeEquivalentTo(2))
	})

	It("reads once for many requests at the same time, and each request uses that read", func(ctx SpecContext) {
		gate := make(chan struct{})
		src.gate = gate
		const n = 8
		errs := make(chan error, n)
		for range n {
			go func() {
				_, err := c.Key(ctx, "k1")
				errs <- err
			}()
		}
		Eventually(keycache.Waiters(c)).Should(Equal(n - 1))
		close(gate)
		for range n {
			Eventually(errs).Should(Receive(BeNil()))
		}
		Expect(src.reads.Load()).To(BeEquivalentTo(1))
	})

	It("frees the requests that wait when the read panics, and keeps an error for them", func(ctx SpecContext) {
		gate := make(chan struct{})
		src.gate, src.panic = gate, true
		reader := make(chan any, 1)
		go func() {
			defer func() { reader <- recover() }()
			_, _ = c.Key(ctx, "k1")
		}()
		Eventually(src.reads.Load).Should(BeEquivalentTo(1))
		waiter := make(chan error, 1)
		go func() {
			_, err := c.Key(ctx, "k1")
			waiter <- err
		}()
		Eventually(keycache.Waiters(c)).Should(Equal(1))
		close(gate)
		Eventually(reader).Should(Receive(Not(BeNil())), "the panic goes on to the request that read")
		var err error
		Eventually(waiter).Should(Receive(&err))
		Expect(err).To(MatchError(keycache.ErrUnavailable))
		Expect(err).To(MatchError(keycache.ErrReadPanic))
	})

	It("stops using keys older than MaxAge, also when the read fails", func(ctx SpecContext) {
		_, err := c.Key(ctx, "k1")
		Expect(err).NotTo(HaveOccurred())
		src.mu.Lock()
		src.err = errors.New("koinon test: the key source is down")
		src.mu.Unlock()
		clk.Add(maxAge - time.Second)
		_, err = c.Key(ctx, "k1")
		Expect(err).NotTo(HaveOccurred(), "fresh keys need no read")
		clk.Add(time.Second)
		_, err = c.Key(ctx, "k1")
		Expect(err).To(MatchError(keycache.ErrUnavailable))
		Expect(err).To(MatchError(ContainSubstring("the key source is down")), "the error of the read is kept")
	})

	It("keeps the error of the failed read within the refetch interval", func(ctx SpecContext) {
		src.err = errors.New("koinon test: the key source is down")
		_, err := c.Key(ctx, "k1")
		Expect(err).To(MatchError(ContainSubstring("the key source is down")))
		src.mu.Lock()
		src.err = nil
		src.mu.Unlock()
		_, err = c.Key(ctx, "k1")
		Expect(err).To(MatchError(keycache.ErrUnavailable), "no read before the interval")
		Expect(keycache.Cause(err)).To(MatchError(ContainSubstring("the key source is down")))
		Expect(src.reads.Load()).To(BeEquivalentTo(1))
		clk.Add(refetch)
		_, err = c.Key(ctx, "k1")
		Expect(err).NotTo(HaveOccurred())
	})

	It("lets a waiting request leave when its context ends", func(ctx SpecContext) {
		gate := make(chan struct{})
		src.gate = gate
		DeferCleanup(func() { close(gate) })
		go func() { _, _ = c.Key(context.WithoutCancel(ctx), "k1") }()
		Eventually(src.reads.Load).Should(BeEquivalentTo(1))
		wctx, cancel := context.WithCancel(ctx)
		done := make(chan error, 1)
		go func() {
			_, err := c.Key(wctx, "k1")
			done <- err
		}()
		Eventually(keycache.Waiters(c)).Should(Equal(1))
		cancel()
		var err error
		Eventually(done).Should(Receive(&err))
		Expect(err).To(MatchError(keycache.ErrUnavailable))
		Expect(err).To(MatchError(context.Canceled))
	})

	It("answers unavailable with no cause when the keys went stale and no read is allowed yet", func(ctx SpecContext) {
		// A refetch interval longer than the max age: the keys go stale before the next read may start.
		c = keycache.New(keycache.Config[string]{Fetch: src.fetch, RefetchInterval: 2 * maxAge, MaxAge: maxAge, Now: clk.Now})
		_, err := c.Key(ctx, "k1")
		Expect(err).NotTo(HaveOccurred())
		clk.Add(maxAge)
		_, err = c.Key(ctx, "k1")
		Expect(err).To(BeIdenticalTo(keycache.ErrUnavailable))
		Expect(src.reads.Load()).To(BeEquivalentTo(1))
	})

	It("takes a read that gives no map as an empty key set", func(ctx SpecContext) {
		src.keys = nil
		_, err := c.Key(ctx, "k1")
		Expect(err).To(BeIdenticalTo(keycache.ErrUnknownKey))
		Expect(src.reads.Load()).To(BeEquivalentTo(1))
	})

	It("counts the max age from the start of the read", func(ctx SpecContext) {
		slow := func(ctx context.Context) (map[string]string, error) {
			clk.Add(30 * time.Second) // the read takes 30 s
			return src.fetch(ctx)
		}
		c = keycache.New(keycache.Config[string]{Fetch: slow, RefetchInterval: refetch, MaxAge: maxAge, Now: clk.Now})
		_, err := c.Key(ctx, "k1")
		Expect(err).NotTo(HaveOccurred())
		clk.Add(maxAge - 30*time.Second)
		src.mu.Lock()
		src.err = errors.New("koinon test: the key source is down")
		src.mu.Unlock()
		_, err = c.Key(ctx, "k1")
		Expect(err).To(MatchError(keycache.ErrUnavailable), "stale at the start of the read plus the max age")
	})

	It("gives the cause of an unavailable answer to the caller", func(ctx SpecContext) {
		src.err = errors.New("koinon test: the key source is down")
		_, err := c.Key(ctx, "k1")
		Expect(keycache.Cause(err)).To(MatchError(ContainSubstring("the key source is down")))
		Expect(keycache.Cause(keycache.ErrUnknownKey)).To(BeNil())
	})
})
