// SPDX-License-Identifier: Apache-2.0

package credfetch_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/gateway"
	"github.com/stateracloud/koinon/internal/gateway/credentialroute"
	"github.com/stateracloud/koinon/internal/gateway/credfetch"
	"github.com/stateracloud/koinon/internal/testing/racescale"
)

// fakeFetcher answers from a map; a ref that is not in it is not found. down makes the call fail.
type fakeFetcher struct {
	mu    sync.Mutex
	envs  map[gateway.SealedRef][]byte
	down  bool
	calls [][]gateway.SealedRef
	// hold, when set, makes a call that names a ref with this ID tell entered and wait for release.
	hold    string
	entered chan struct{}
	release chan struct{}
}

func (f *fakeFetcher) Fetch(_ context.Context, refs []gateway.SealedRef) (map[gateway.SealedRef]credentialroute.FetchResult, error) {
	f.mu.Lock()
	hold, entered, release := f.hold, f.entered, f.release
	f.mu.Unlock()
	if hold != "" {
		for _, r := range refs {
			if r.ID == hold {
				entered <- struct{}{}
				<-release
			}
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, append([]gateway.SealedRef(nil), refs...))
	if f.down {
		return nil, errors.New("koinon-api is away")
	}
	out := map[gateway.SealedRef]credentialroute.FetchResult{}
	for _, r := range refs {
		if b, ok := f.envs[r]; ok {
			out[r] = credentialroute.FetchResult{Envelope: b}
		} else {
			out[r] = credentialroute.FetchResult{Err: credentialroute.ErrNotFound}
		}
	}
	return out, nil
}

func (f *fakeFetcher) set(fn func()) { f.mu.Lock(); defer f.mu.Unlock(); fn() }
func (f *fakeFetcher) n() int        { f.mu.Lock(); defer f.mu.Unlock(); return len(f.calls) }

var _ = Describe("Store", func() {
	var (
		f       *fakeFetcher
		verdict map[string]gateway.FaultReason // by envelope text
		changes atomic.Int32
		s       *credfetch.Store
		a, b    gateway.SealedRef
	)
	BeforeEach(func() {
		a = gateway.SealedRef{OrgID: "o", ID: "forge-a", Hash: "sha256:a"}
		b = gateway.SealedRef{OrgID: "o", ID: "forge-b", Hash: "sha256:b"}
		f = &fakeFetcher{envs: map[gateway.SealedRef][]byte{a: []byte("ea"), b: []byte("eb")}}
		verdict = map[string]gateway.FaultReason{}
		changes.Store(0)
		s = credfetch.New(credfetch.Config{
			Fetcher: f, Retry: 10 * time.Millisecond, OnChange: func() { changes.Add(1) },
			Verify: func(_ gateway.SealedRef, env []byte) gateway.FaultReason { return verdict[string(env)] },
		})
	})

	It("fetches, checks and keeps each named envelope, and reports no fault", func(ctx SpecContext) {
		s.Sync(ctx, []gateway.SealedRef{a, b})
		got, ok := s.Envelope(a)
		Expect(ok).To(BeTrue())
		Expect(got).To(Equal([]byte("ea")))
		Expect(s.Faults()).To(BeEmpty())
		Expect(changes.Load()).To(BeZero(), "no fault changed")
	})

	It("does not fetch again an envelope that it holds, and drops one that is not named any more", func(ctx SpecContext) {
		s.Sync(ctx, []gateway.SealedRef{a, b})
		Expect(f.n()).To(Equal(1))
		s.Sync(ctx, []gateway.SealedRef{a, b})
		Expect(f.n()).To(Equal(1))
		s.Sync(ctx, []gateway.SealedRef{a})
		_, ok := s.Envelope(b)
		Expect(ok).To(BeFalse())
	})

	It("reports a missing envelope as a transient fault, serves the rest, and recovers when it appears", func(ctx SpecContext) {
		f.set(func() { delete(f.envs, b) })
		s.Sync(ctx, []gateway.SealedRef{a, b})
		_, okA := s.Envelope(a)
		_, okB := s.Envelope(b)
		Expect(okA).To(BeTrue())
		Expect(okB).To(BeFalse())
		Expect(s.Faults()).To(Equal([]gateway.CredentialFault{{ID: b.ID, Hash: b.Hash, Reason: gateway.FaultNotFound}}))
		Expect(changes.Load()).To(Equal(int32(1)))

		f.set(func() { f.envs[b] = []byte("eb") })
		Expect(s.Faults()[0].Reason.Permanent()).To(BeFalse())
		runCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		go s.Run(runCtx)
		Eventually(s.Faults, racescale.D(5*time.Second), 10*time.Millisecond).Should(BeEmpty())
		_, ok := s.Envelope(b)
		Expect(ok).To(BeTrue())
		Expect(changes.Load()).To(Equal(int32(2)))
	})

	It("does not undo a newer Sync when a retry runs while that Sync fetches", func(ctx SpecContext) {
		c := gateway.SealedRef{OrgID: "o", ID: "forge-c", Hash: "sha256:c"}
		missing := gateway.SealedRef{OrgID: "o", ID: "forge-m", Hash: "sha256:m"}
		f.set(func() {
			f.envs[c] = []byte("ec")
			f.hold, f.entered, f.release = "forge-c", make(chan struct{}), make(chan struct{})
		})
		s.Sync(ctx, []gateway.SealedRef{a, missing}) // a transient fault: Run retries
		runCtx, stop := context.WithCancel(ctx)
		defer stop()
		go s.Run(runCtx)
		done := make(chan struct{})
		go func() { defer close(done); s.Sync(ctx, []gateway.SealedRef{a, missing, c}) }()
		Eventually(f.entered).Should(Receive()) // the newer Sync holds the fetch
		time.Sleep(100 * time.Millisecond)      // several retry ticks wait behind it
		close(f.release)
		Eventually(done).Should(BeClosed())
		Consistently(func() bool { _, ok := s.Envelope(c); return ok }, 200*time.Millisecond, 10*time.Millisecond).Should(BeTrue())
		Expect(s.Faults()).To(HaveLen(1), "only the missing credential is a fault")
	})

	It("reports a fetch that failed as fetch_unavailable for every credential of the batch", func(ctx SpecContext) {
		f.set(func() { f.down = true })
		s.Sync(ctx, []gateway.SealedRef{a, b})
		Expect(s.Faults()).To(HaveLen(2))
		for _, fl := range s.Faults() {
			Expect(fl.Reason).To(Equal(gateway.FaultFetchUnavailable))
		}
	})

	It("reports a permanent fault once and never fetches that ref again", func(ctx SpecContext) {
		verdict["ea"] = gateway.FaultHashMismatch
		s.Sync(ctx, []gateway.SealedRef{a})
		Expect(s.Faults()).To(Equal([]gateway.CredentialFault{{ID: a.ID, Hash: a.Hash, Reason: gateway.FaultHashMismatch}}))
		_, ok := s.Envelope(a)
		Expect(ok).To(BeFalse(), "a faulty envelope is never served")
		before := f.n()
		s.Sync(ctx, []gateway.SealedRef{a})
		Expect(f.n()).To(Equal(before))

		// A new seal has a new hash: a new ref, fetched on its own; the old fault goes with the old ref.
		a2 := gateway.SealedRef{OrgID: "o", ID: a.ID, Hash: "sha256:a2"}
		f.set(func() { f.envs[a2] = []byte("ea2") })
		s.Sync(ctx, []gateway.SealedRef{a2})
		Expect(s.Faults()).To(BeEmpty())
		_, ok = s.Envelope(a2)
		Expect(ok).To(BeTrue())
	})

	It("fetches at most 64 names in one call", func(ctx SpecContext) {
		var refs []gateway.SealedRef
		for i := range 130 {
			r := gateway.SealedRef{OrgID: "o", ID: "forge-x", Hash: "sha256:" + string(rune('a'+i%26)) + string(rune('a'+i/26))}
			refs = append(refs, r)
			f.set(func() { f.envs[r] = []byte("e") })
		}
		s.Sync(ctx, refs)
		for _, c := range f.calls {
			Expect(len(c)).To(BeNumerically("<=", gateway.MaxFetchRefs))
		}
		Expect(f.calls).To(HaveLen(3))
	})

	It("stops a retry between two fetches when a Sync waits, so koinon-api being away never stalls an apply", func(ctx SpecContext) {
		// 130 credentials (three fetches), all transient faults: koinon-api is away.
		var refs []gateway.SealedRef
		for i := range 130 {
			refs = append(refs, gateway.SealedRef{OrgID: "o", ID: fmt.Sprintf("forge-%03d", i), Hash: "sha256:x"})
		}
		f.set(func() { f.down = true })
		s.Sync(ctx, refs)
		Expect(s.Faults()).To(HaveLen(130))

		// The next retry holds its first fetch; the Run loop then ends, so no later tick adds a fetch.
		f.set(func() { f.hold, f.entered, f.release = "forge-000", make(chan struct{}), make(chan struct{}) })
		runCtx, stop := context.WithCancel(ctx)
		go s.Run(runCtx)
		Eventually(f.entered).Should(Receive())
		stop()
		before := f.n()
		done := make(chan struct{})
		go func() { defer close(done); s.Sync(ctx, refs) }() // a revision apply waits for the retry
		time.Sleep(50 * time.Millisecond)
		f.set(func() { f.hold = "" })
		close(f.release)
		Eventually(done).Should(BeClosed())
		// The held fetch of the retry, then the three of the Sync: the retry did not do its other two.
		Expect(f.n() - before).To(Equal(1 + 3))
		Expect(s.Faults()).To(HaveLen(130))
	})
})
