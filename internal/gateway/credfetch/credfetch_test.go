// SPDX-License-Identifier: Apache-2.0

package credfetch_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	connect "connectrpc.com/connect/v2"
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
	// failNext makes the next calls fail with failWith while > 0, counting down.
	failNext int
	failWith error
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
	if f.failNext > 0 {
		f.failNext--
		return nil, f.failWith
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

	// apply is what the State client does for one revision: fetch what it names, then (after the routes and
	// the MCP half applied) make it the revision whose faults the acks carry.
	apply := func(ctx context.Context, refs ...gateway.SealedRef) {
		s.Sync(ctx, refs)
		s.Activate(refs)
	}

	It("reports a missing envelope as a transient fault, serves the rest, and recovers when it appears", func(ctx SpecContext) {
		f.set(func() { delete(f.envs, b) })
		apply(ctx, a, b)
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
		// The retry clears the fault before it calls OnChange: wait for the call on its own.
		Eventually(changes.Load, racescale.D(5*time.Second), 10*time.Millisecond).Should(Equal(int32(2)))
	})

	It("keeps the envelope of the applied revision while a rotated credential is fetched, and reports the faults of the applied revision", func(ctx SpecContext) {
		// Revision R names a and the missing m; revision R+1 rotates a to a2 and drops m.
		m := gateway.SealedRef{OrgID: "o", ID: "forge-m", Hash: "sha256:m"}
		a2 := gateway.SealedRef{OrgID: "o", ID: a.ID, Hash: "sha256:a2"}
		apply(ctx, a, m)
		Expect(s.Faults()).To(Equal([]gateway.CredentialFault{{ID: m.ID, Hash: m.Hash, Reason: gateway.FaultNotFound}}))

		f.set(func() {
			f.envs[a2] = []byte("ea2")
			f.hold, f.entered, f.release = a2.ID, make(chan struct{}), make(chan struct{})
		})
		done := make(chan struct{})
		go func() { defer close(done); s.Sync(ctx, []gateway.SealedRef{a2}) }()
		Eventually(f.entered).Should(Receive()) // the fetch of R+1 is in flight
		_, ok := s.Envelope(a)
		Expect(ok).To(BeTrue(), "the routes of R still name a: its envelope stays while R+1 is fetched")
		Expect(s.Faults()).To(Equal([]gateway.CredentialFault{{ID: m.ID, Hash: m.Hash, Reason: gateway.FaultNotFound}}),
			"the list describes R, the revision that the acks still name")
		f.set(func() { f.hold = "" })
		close(f.release)
		Eventually(done).Should(BeClosed())
		_, ok = s.Envelope(a)
		Expect(ok).To(BeTrue(), "R is still the applied revision")

		s.Activate([]gateway.SealedRef{a2})
		_, ok = s.Envelope(a)
		Expect(ok).To(BeFalse(), "R+1 is applied: the old seal goes")
		got, ok := s.Envelope(a2)
		Expect(ok).To(BeTrue())
		Expect(got).To(Equal([]byte("ea2")))
		Expect(s.Faults()).To(BeEmpty(), "R+1 does not name m")
	})

	It("keeps the envelopes of the served egress routes until a later Serve, also when Activate names older ones (#1404)", func(ctx SpecContext) {
		// Revision R names a and is applied. R+1 names b: its routes are served, but its MCP half failed, so
		// Activate still names a. R+2 names a again.
		apply(ctx, a)
		s.Serve([]gateway.SealedRef{a})
		s.Sync(ctx, []gateway.SealedRef{b})
		s.Serve([]gateway.SealedRef{b})
		s.Sync(ctx, []gateway.SealedRef{a})
		_, ok := s.Envelope(b)
		Expect(ok).To(BeTrue(), "the served routes of R+1 name b")
		Expect(s.Faults()).To(BeEmpty())
		Expect(changes.Load()).To(BeZero(), "Serve changes no fault")

		s.Serve([]gateway.SealedRef{a})
		_, ok = s.Envelope(b)
		Expect(ok).To(BeFalse(), "the routes of R+2 are served: no set names b any more")
	})

	It("does not undo a newer Sync when a retry runs while that Sync fetches", func(ctx SpecContext) {
		c := gateway.SealedRef{OrgID: "o", ID: "forge-c", Hash: "sha256:c"}
		missing := gateway.SealedRef{OrgID: "o", ID: "forge-m", Hash: "sha256:m"}
		f.set(func() {
			f.envs[c] = []byte("ec")
			f.hold, f.entered, f.release = "forge-c", make(chan struct{}), make(chan struct{})
		})
		apply(ctx, a, missing) // a transient fault: Run retries
		runCtx, stop := context.WithCancel(ctx)
		defer stop()
		go s.Run(runCtx)
		done := make(chan struct{})
		go func() { defer close(done); apply(ctx, a, missing, c) }()
		Eventually(f.entered).Should(Receive()) // the newer Sync holds the fetch
		time.Sleep(100 * time.Millisecond)      // several retry ticks wait behind it
		close(f.release)
		Eventually(done).Should(BeClosed())
		Consistently(func() bool { _, ok := s.Envelope(c); return ok }, 200*time.Millisecond, 10*time.Millisecond).Should(BeTrue())
		Expect(s.Faults()).To(HaveLen(1), "only the missing credential is a fault")
	})

	It("reports a fetch that failed as fetch_unavailable for every credential of the batch", func(ctx SpecContext) {
		f.set(func() { f.down = true })
		apply(ctx, a, b)
		Expect(s.Faults()).To(HaveLen(2))
		for _, fl := range s.Faults() {
			Expect(fl.Reason).To(Equal(gateway.FaultFetchUnavailable))
		}
	})

	It("fetches again within Sync when a fetch fails for a moment, so Sync returns with the envelope held (#1775)", func(ctx SpecContext) {
		// koinon-api answers FailedPrecondition, as it does to a new copy before its first Report row exists.
		f.set(func() {
			f.failNext, f.failWith = 1, connect.NewError(connect.CodeFailedPrecondition, "the copy has not reported yet; ask again")
		})
		apply(ctx, a, b)
		for _, r := range []gateway.SealedRef{a, b} {
			_, ok := s.Envelope(r)
			Expect(ok).To(BeTrue(), "%s is held when Sync returns", r.ID)
		}
		Expect(s.Faults()).To(BeEmpty())
		Expect(changes.Load()).To(BeZero(), "the fault list never changed")
		Expect(f.n()).To(Equal(2), "one failed fetch and one fetch that worked")
	})

	It("fetches again within Sync a bounded number of times, and then reports fetch_unavailable (#1775)", func(ctx SpecContext) {
		f.set(func() { f.down = true })
		apply(ctx, a)
		Expect(f.n()).To(Equal(3), "Sync stops after its 3 attempts (DefaultSyncAttempts); the retry of Run takes over")
		Expect(s.Faults()).To(Equal([]gateway.CredentialFault{{ID: a.ID, Hash: a.Hash, Reason: gateway.FaultFetchUnavailable}}))
	})

	It("does not fetch again within Sync a credential that koinon-api does not give", func(ctx SpecContext) {
		f.set(func() { delete(f.envs, a) })
		apply(ctx, a)
		Expect(f.n()).To(Equal(1), "an answer for the credential is not a fault of the call")
		Expect(s.Faults()).To(Equal([]gateway.CredentialFault{{ID: a.ID, Hash: a.Hash, Reason: gateway.FaultNotFound}}))
	})

	It("reports a permanent fault once and never fetches that ref again", func(ctx SpecContext) {
		verdict["ea"] = gateway.FaultHashMismatch
		apply(ctx, a)
		Expect(s.Faults()).To(Equal([]gateway.CredentialFault{{ID: a.ID, Hash: a.Hash, Reason: gateway.FaultHashMismatch}}))
		_, ok := s.Envelope(a)
		Expect(ok).To(BeFalse(), "a faulty envelope is never served")
		before := f.n()
		apply(ctx, a)
		Expect(f.n()).To(Equal(before))

		// A new seal has a new hash: a new ref, fetched on its own; the old fault goes with the old ref.
		a2 := gateway.SealedRef{OrgID: "o", ID: a.ID, Hash: "sha256:a2"}
		f.set(func() { f.envs[a2] = []byte("ea2") })
		apply(ctx, a2)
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
		apply(ctx, refs...)
		Expect(s.Faults()).To(HaveLen(130))

		// One retry pass, driven here (no Run loop, so no tick adds a pass), holds its first fetch.
		f.set(func() { f.hold, f.entered, f.release = "forge-000", make(chan struct{}), make(chan struct{}) })
		retried := make(chan struct{})
		go func() { defer close(retried); s.RetryForTest(ctx) }()
		Eventually(f.entered).Should(Receive())
		before := f.n()
		done := make(chan struct{})
		go func() { defer close(done); s.Sync(ctx, refs) }() // a revision apply waits for the retry
		// Release the held fetch only once the Sync waits for the lock, so the retry sees it and gives way.
		Eventually(s.WaitingForTest).Should(Equal(int32(1)))
		f.set(func() { f.hold = "" })
		close(f.release)
		Eventually(retried).Should(BeClosed())
		Eventually(done).Should(BeClosed())
		// The held fetch of the retry, then the three of the Sync, each made DefaultSyncAttempts times: the retry did
		// not do its other two.
		Expect(f.n() - before).To(Equal(1 + 3*credfetch.DefaultSyncAttempts))
		Expect(s.Faults()).To(HaveLen(130))
	})
})
