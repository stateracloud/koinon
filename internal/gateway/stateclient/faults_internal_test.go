// SPDX-License-Identifier: Apache-2.0

package stateclient

import (
	"context"
	"strings"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/gateway"
	"github.com/stateracloud/koinon/internal/gateway/staterev"
	gwv1 "github.com/stateracloud/koinon/internal/gen/koinon/gateway/v1alpha1"
)

// faultyHalf is an MCP half that reports the faults that a test sets.
type faultyHalf struct {
	noopHalf
	mu     sync.Mutex
	faults []gateway.CredentialFault
}

func (f *faultyHalf) set(fs ...gateway.CredentialFault) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.faults = fs
}

func (f *faultyHalf) Faults() []gateway.CredentialFault {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]gateway.CredentialFault(nil), f.faults...)
}

var _ = Describe("the credential fault list of a gateway copy (#1610 slice 1c)", func() {
	var (
		api  *fakeAPI
		c    *Client
		half *faultyHalf
	)
	nf := gateway.CredentialFault{ID: "cred-1", Hash: "sha256:aa", Reason: gateway.FaultNotFound}
	hm := gateway.CredentialFault{ID: "cred-2", Hash: "sha256:bb", Reason: gateway.FaultHashMismatch}

	BeforeEach(func() {
		clock := &fakeClock{t: epoch}
		api = &fakeAPI{}
		api.onRerpt = func(context.Context, *gwv1.ReportRequest) (*gwv1.ReportResponse, error) {
			return &gwv1.ReportResponse{LatestRevision: 4, AcksStored: true}, nil
		}
		half = &faultyHalf{}
		var err error
		c, err = New(Config{
			URL: "http://koinon-api.invalid", CopyID: "copy-faults-1", Now: clock.now,
			Token: func() (string, error) { return "koinon_test_not-a-real-token", nil },
			MCP:   half,
		})
		Expect(err).NotTo(HaveOccurred())
		c.api = api
		c.mu.Lock()
		c.applied[gwv1.Half_HALF_MCP] = 4
		c.received = 4
		c.mu.Unlock()
	})
	last := func() *gwv1.ReportRequest { rs := api.requests(); return rs[len(rs)-1] }

	It("sends no fault list while no credential ever failed, and says it serves no model half", func() {
		c.Report(context.Background())
		Expect(last().GetFaults()).To(BeEmpty())
		Expect(last().GetNoModel()).To(BeTrue(), "the copy has no model half")
	})

	It("raises the generation for each change of the list and sends the full list with each Report", func() {
		half.set(hm, nf) // the order of the source does not matter
		c.Report(context.Background())
		f := last().GetFaults()
		Expect(f).To(HaveLen(1))
		Expect(f[0].GetHalf()).To(Equal(gwv1.Half_HALF_MCP))
		Expect(f[0].GetGeneration()).To(Equal(int64(1)))
		Expect(f[0].GetRevision()).To(Equal(int64(4)))
		Expect(f[0].GetFaults()).To(HaveLen(2))
		Expect(f[0].GetFaults()[0].GetCredentialId()).To(Equal("cred-1"))
		Expect(f[0].GetFaults()[0].GetReason()).To(Equal(gwv1.FaultReason_FAULT_REASON_NOT_FOUND))

		half.set(nf, hm)
		c.Report(context.Background())
		Expect(last().GetFaults()[0].GetGeneration()).To(Equal(int64(1)), "the same faults in another order are the same list")

		half.set(hm) // one fault cleared
		c.Report(context.Background())
		Expect(last().GetFaults()[0].GetGeneration()).To(Equal(int64(2)))
		Expect(last().GetFaults()[0].GetFaults()).To(HaveLen(1))

		half.set() // all cleared: an empty list with a new generation clears the stored list
		c.Report(context.Background())
		Expect(last().GetFaults()[0].GetGeneration()).To(Equal(int64(3)))
		Expect(last().GetFaults()[0].GetFaults()).To(BeEmpty())

		c.Report(context.Background())
		Expect(last().GetFaults()[0].GetGeneration()).To(Equal(int64(3)), "no change, no new generation")
	})

	It("drops an entry that the server would refuse and still sends the valid faults", func() {
		long := strings.Repeat("x", 257)
		half.set(
			nf,
			gateway.CredentialFault{ID: "", Hash: "sha256:cc", Reason: gateway.FaultNotFound},
			gateway.CredentialFault{ID: long, Hash: "sha256:dd", Reason: gateway.FaultNotFound},
			gateway.CredentialFault{ID: "cred-3", Hash: long, Reason: gateway.FaultNotFound},
			gateway.CredentialFault{ID: "cred-4", Hash: "sha256:ee", Reason: gateway.FaultReason("no_such_reason")},
			hm,
		)
		c.Report(context.Background())
		f := last().GetFaults()
		Expect(f).To(HaveLen(1))
		Expect(f[0].GetFaults()).To(HaveLen(2), "only the two valid faults are sent")
		Expect(f[0].GetFaults()[0].GetCredentialId()).To(Equal("cred-1"))
		Expect(f[0].GetFaults()[1].GetCredentialId()).To(Equal("cred-2"))
		got, err := staterev.FaultsFromProto(f[0].GetFaults())
		Expect(err).NotTo(HaveOccurred())
		Expect(staterev.ValidateFaults(got)).To(Succeed(), "the server takes the list")
	})

	It("does not make the lease depend on the faults: the copy stays current while it lists a fault", func() {
		half.set(nf)
		c.Report(context.Background())
		Expect(c.Current()).To(Succeed(), "a fault of one credential keeps the other credentials served")
	})

	It("sends a new acknowledgement at once when told that the list changed", func(ctx SpecContext) {
		c.cfg.ReportInterval = time.Hour
		rctx, cancel := context.WithCancel(ctx)
		DeferCleanup(cancel)
		done := make(chan struct{})
		go func() { defer close(done); c.reportLoop(rctx, make(chan struct{})) }()
		Eventually(func() int { return len(api.requests()) }).Should(BeNumerically(">=", 1))
		before := len(api.requests())
		half.set(nf)
		c.FaultsChanged()
		Eventually(func() int { return len(api.requests()) }).Should(BeNumerically(">", before))
		var got *gwv1.ReportRequest
		for _, r := range api.requests() {
			if len(r.GetFaults()) > 0 {
				got = r
			}
		}
		Expect(got).NotTo(BeNil())
		Expect(got.GetFaults()[0].GetFaults()).To(HaveLen(1))
		cancel()
		<-done
	})
})
