// SPDX-License-Identifier: Apache-2.0

package staterev_test

import (
	"context"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/gateway"
	"github.com/stateracloud/koinon/internal/gateway/staterev"
	gwv1 "github.com/stateracloud/koinon/internal/gen/koinon/gateway/v1alpha1"
	"github.com/stateracloud/koinon/internal/testing/pgtest"
)

var _ = Describe("Credential faults of a copy (ADR 0132 decision 6, #1610 slice 1c)", Ordered, func() {
	var pool *pgxpool.Pool

	BeforeAll(func(ctx SpecContext) {
		pool = pgtest.Start(ctx)
	}, NodeTimeout(3*time.Minute))

	BeforeEach(func(ctx SpecContext) {
		_, err := pool.Exec(ctx, "DELETE FROM gateway_state_faults; DELETE FROM gateway_state_copies; DELETE FROM gateway_state_revisions")
		Expect(err).NotTo(HaveOccurred())
	})

	fault := func(id, hash string, r gateway.FaultReason) gateway.CredentialFault {
		return gateway.CredentialFault{ID: id, Hash: hash, Reason: r}
	}
	report := func(ctx SpecContext, copyID string, gen int64, faults ...gateway.CredentialFault) {
		GinkgoHelper()
		_, _, err := staterev.Report(ctx, pool, staterev.ReportInput{
			CopyID: copyID, ServesMCP: true, ServesModel: true,
			Faults: map[gwv1.Half]staterev.HalfFaults{gwv1.Half_HALF_MCP: {Generation: gen, Revision: 7, Faults: faults}},
		})
		Expect(err).NotTo(HaveOccurred())
	}

	It("keeps the newest list of each copy and half, and an empty list clears it", func(ctx SpecContext) {
		report(ctx, "copy-a", 1, fault("cred-1", "sha256:aa", gateway.FaultNotFound), fault("cred-2", "sha256:bb", gateway.FaultFormat))
		report(ctx, "copy-b", 1, fault("cred-1", "sha256:aa", gateway.FaultFetchUnavailable))
		lists, err := staterev.CopyFaults(ctx, pool, gwv1.Half_HALF_MCP, []string{"copy-a", "copy-b", "copy-c"})
		Expect(err).NotTo(HaveOccurred())
		Expect(lists).To(HaveLen(2), "a copy that never reported a list has no entry")
		Expect(lists["copy-a"].Faults).To(ConsistOf(fault("cred-1", "sha256:aa", gateway.FaultNotFound), fault("cred-2", "sha256:bb", gateway.FaultFormat)))
		Expect(lists["copy-a"].Revision).To(Equal(int64(7)))

		report(ctx, "copy-a", 2) // the fault cleared
		lists, err = staterev.CopyFaults(ctx, pool, gwv1.Half_HALF_MCP, []string{"copy-a"})
		Expect(err).NotTo(HaveOccurred())
		Expect(lists["copy-a"].Faults).To(BeEmpty())
		Expect(lists["copy-a"].Generation).To(Equal(int64(2)))

		lists, err = staterev.CopyFaults(ctx, pool, gwv1.Half_HALF_MODEL, []string{"copy-a"})
		Expect(err).NotTo(HaveOccurred())
		Expect(lists).To(BeEmpty(), "the model half has its own list")
	})

	It("never lets a Report that arrives late overwrite a newer list, and stores nothing for generation 0", func(ctx SpecContext) {
		report(ctx, "copy-a", 3, fault("cred-1", "sha256:aa", gateway.FaultOpenFailed))
		report(ctx, "copy-a", 2) // an older list, delivered by a slower koinon-api replica
		report(ctx, "copy-a", 0)
		lists, err := staterev.CopyFaults(ctx, pool, gwv1.Half_HALF_MCP, []string{"copy-a"})
		Expect(err).NotTo(HaveOccurred())
		Expect(lists["copy-a"].Generation).To(Equal(int64(3)))
		Expect(lists["copy-a"].Faults).To(HaveLen(1))
	})

	It("wakes the reconciler when a list changes and not when the same list comes again", func(ctx SpecContext) {
		conn, err := pool.Acquire(ctx)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(conn.Release)
		_, err = conn.Exec(ctx, "LISTEN "+staterev.ReconcileChannel)
		Expect(err).NotTo(HaveOccurred())
		wait := func() bool {
			wctx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
			defer cancel()
			_, err := conn.Conn().WaitForNotification(wctx)
			return err == nil
		}
		report(ctx, "copy-a", 1, fault("cred-1", "sha256:aa", gateway.FaultNotFound))
		Expect(wait()).To(BeTrue(), "a new list wakes the loop")
		report(ctx, "copy-a", 1, fault("cred-1", "sha256:aa", gateway.FaultNotFound))
		Expect(wait()).To(BeFalse(), "the same generation again is a repeated acknowledgement")
		report(ctx, "copy-a", 2)
		Expect(wait()).To(BeTrue(), "a fault that clears wakes the loop")
	})

	It("reduces the lists to the fault of one credential version", func(ctx SpecContext) {
		report(ctx, "copy-a", 1, fault("cred-1", "sha256:old", gateway.FaultHashMismatch), fault("cred-2", "sha256:bb", gateway.FaultUnknownKey))
		report(ctx, "copy-b", 1)
		got, err := staterev.CredentialFaults(ctx, pool, gwv1.Half_HALF_MCP, []string{"copy-a", "copy-b"}, "cred-2", "sha256:bb")
		Expect(err).NotTo(HaveOccurred())
		Expect(got).To(Equal(map[string]gateway.FaultReason{"copy-a": gateway.FaultUnknownKey}))
		got, err = staterev.CredentialFaults(ctx, pool, gwv1.Half_HALF_MCP, []string{"copy-a", "copy-b"}, "cred-1", "sha256:new")
		Expect(err).NotTo(HaveOccurred())
		Expect(got).To(BeEmpty(), "a fault of an older hash does not block the new version")
		Expect(gateway.FaultHashMismatch.Permanent()).To(BeTrue())
		Expect(gateway.FaultNotFound.Permanent()).To(BeFalse())
	})

	It("forgets the list of a copy that leaves", func(ctx SpecContext) {
		report(ctx, "copy-a", 1, fault("cred-1", "sha256:aa", gateway.FaultNotFound))
		Expect(staterev.LeaveCopy(ctx, pool, "copy-a")).To(Succeed())
		lists, err := staterev.CopyFaults(ctx, pool, gwv1.Half_HALF_MCP, []string{"copy-a"})
		Expect(err).NotTo(HaveOccurred())
		Expect(lists).To(BeEmpty())
	})

	It("refuses a list that is too long, has an unknown reason or an empty ID", func() {
		many := make([]gateway.CredentialFault, staterev.MaxFaults+1)
		for i := range many {
			many[i] = fault("c", "h", gateway.FaultNotFound)
		}
		Expect(staterev.ValidateFaults(many)).NotTo(Succeed())
		Expect(staterev.ValidateFaults([]gateway.CredentialFault{fault("", "h", gateway.FaultNotFound)})).NotTo(Succeed())
		Expect(staterev.ValidateFaults([]gateway.CredentialFault{fault(strings.Repeat("x", 257), "h", gateway.FaultNotFound)})).NotTo(Succeed())
		Expect(staterev.ValidateFaults([]gateway.CredentialFault{fault("c", "h", "weird")})).NotTo(Succeed())
		_, err := staterev.FaultsFromProto([]*gwv1.CredentialFault{{CredentialId: "c"}})
		Expect(err).To(HaveOccurred(), "the unspecified reason is not a fault")
		back, err := staterev.FaultsFromProto(staterev.FaultsToProto([]gateway.CredentialFault{fault("c", "h", gateway.FaultFormat)}))
		Expect(err).NotTo(HaveOccurred())
		Expect(back).To(Equal([]gateway.CredentialFault{fault("c", "h", gateway.FaultFormat)}))
	})
})
