// SPDX-License-Identifier: Apache-2.0

package mcpservers_test

import (
	"encoding/json"

	"github.com/jackc/pgx/v5/pgtype"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/audit"
	"github.com/stateracloud/koinon/internal/catalog"
	"github.com/stateracloud/koinon/internal/db/store"
	"github.com/stateracloud/koinon/internal/mcpservers"
	"github.com/stateracloud/koinon/internal/testing/pgtest"
)

// The passport setting of an org's server (ADR 0073 decision 8; issue #1747, point 2): off for every server an org
// registers, changed only by an admin, each change audited.
var _ = Describe("the passport setting of a server", func() {
	var (
		svc   *mcpservers.Service
		org   pgtype.UUID
		user  pgtype.UUID
		actor audit.Actor
	)
	BeforeEach(func(ctx SpecContext) {
		svc = mcpservers.New(pool, nil).WithURLPolicy(catalog.URLPolicy{Namespace: "koinon", Resolver: pgtest.PublicResolver})
		org, user, _ = pgtest.NewOrg(ctx, pool)
		actor = audit.User(user)
	})
	events := func(ctx SpecContext, org pgtype.UUID) []store.AuditEvent {
		GinkgoHelper()
		rows, err := store.New(pool).ListAuditEvents(ctx, store.ListAuditEventsParams{OrgID: org, PageSize: 100})
		Expect(err).NotTo(HaveOccurred())
		var out []store.AuditEvent
		for _, r := range rows {
			if r.Action == mcpservers.ActionPassportSet {
				out = append(out, r)
			}
		}
		return out
	}
	create := func(ctx SpecContext) mcpservers.Server {
		GinkgoHelper()
		s, err := svc.Create(ctx, org, actor, user, mcpservers.Input{Name: "wiki", URL: "https://mcp.example.com/mcp"})
		Expect(err).NotTo(HaveOccurred())
		return s
	}

	It("is off for a server that an org registers", func(ctx SpecContext) {
		s := create(ctx)
		Expect(s.Passport).To(BeFalse())
		got, err := svc.Get(ctx, org, s.ID)
		Expect(err).NotTo(HaveOccurred())
		Expect(got.Passport).To(BeFalse())
	})

	It("turns on and off, audits before and after, and leaves the rest of the server alone", func(ctx SpecContext) {
		s := create(ctx)
		on, err := svc.SetPassport(ctx, org, actor, s.ID, true)
		Expect(err).NotTo(HaveOccurred())
		Expect(on.Passport).To(BeTrue())
		Expect(on.URL).To(Equal(s.URL))
		Expect(on.Kind).To(Equal(s.Kind))
		got, err := svc.Get(ctx, org, s.ID)
		Expect(err).NotTo(HaveOccurred())
		Expect(got.Passport).To(BeTrue())

		off, err := svc.SetPassport(ctx, org, actor, s.ID, false)
		Expect(err).NotTo(HaveOccurred())
		Expect(off.Passport).To(BeFalse())

		ev := events(ctx, org)
		Expect(ev).To(HaveLen(2))
		for i, want := range [][2]bool{{false, true}, {true, false}} {
			// The list is newest first.
			e := ev[len(ev)-1-i]
			Expect(e.TargetKind).To(Equal("mcp_server"))
			Expect(e.TargetID).To(Equal(s.ID))
			var sum struct{ Before, After map[string]any }
			Expect(json.Unmarshal(e.Summary, &sum)).To(Succeed())
			Expect(sum.Before).To(HaveKeyWithValue("passport", want[0]))
			Expect(sum.After).To(HaveKeyWithValue("passport", want[1]))
			Expect(sum.After).To(HaveKeyWithValue("name", "wiki"))
		}
	})

	It("writes no event when the setting does not change", func(ctx SpecContext) {
		s := create(ctx)
		_, err := svc.SetPassport(ctx, org, actor, s.ID, false)
		Expect(err).NotTo(HaveOccurred())
		Expect(events(ctx, org)).To(BeEmpty())
	})

	It("is org-scoped: another org's server is not found and stays as it was", func(ctx SpecContext) {
		s := create(ctx)
		other, otherUser, _ := pgtest.NewOrg(ctx, pool)
		_, err := svc.SetPassport(ctx, other, audit.User(otherUser), s.ID, true)
		Expect(err).To(MatchError(mcpservers.ErrNotFound))
		got, err := svc.Get(ctx, org, s.ID)
		Expect(err).NotTo(HaveOccurred())
		Expect(got.Passport).To(BeFalse())
		Expect(events(ctx, other)).To(BeEmpty())
	})
})
