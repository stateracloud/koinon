// SPDX-License-Identifier: Apache-2.0

package mcpservers_test

import (
	"context"
	"encoding/json"
	"sync/atomic"

	"github.com/jackc/pgx/v5/pgtype"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/audit"
	"github.com/stateracloud/koinon/internal/catalog"
	"github.com/stateracloud/koinon/internal/db/store"
	"github.com/stateracloud/koinon/internal/mcpservers"
	"github.com/stateracloud/koinon/internal/probelimit"
	"github.com/stateracloud/koinon/internal/testing/pgtest"
)

// The add-time check reaches outward: it shares the per-org limit of outward probes with DiscoverOAuthClient, and
// each check is audited (issue #1857).
var _ = Describe("the per-org limit of outward probes", func() {
	var (
		svc   *mcpservers.Service
		org   pgtype.UUID
		user  pgtype.UUID
		actor audit.Actor
		sent  atomic.Int32
	)
	BeforeEach(func(ctx SpecContext) {
		limiter, err := probelimit.New(pool, 2)
		Expect(err).NotTo(HaveOccurred())
		sent.Store(0)
		svc = mcpservers.New(pool, nil).WithURLPolicy(catalog.URLPolicy{Namespace: "koinon", Resolver: pgtest.PublicResolver}).
			WithPreflight(func(context.Context, mcpservers.PreflightRequest) error { sent.Add(1); return nil }).
			WithProbeLimit(limiter)
		org, user, _ = pgtest.NewOrg(ctx, pool)
		actor = audit.User(user)
	})
	probes := func(ctx SpecContext, o pgtype.UUID) []store.AuditEvent {
		GinkgoHelper()
		got, _, err := audit.List(ctx, store.New(pool), audit.Filter{Org: o, ActionPrefix: probelimit.ActionProbe})
		Expect(err).NotTo(HaveOccurred())
		return got
	}

	It("counts a create and an update that check, refuses the call over the limit before it checks, and audits each check", func(ctx SpecContext) {
		s, err := svc.Create(ctx, org, actor, user, mcpservers.Input{Name: "one", URL: "https://one.example.test/mcp"})
		Expect(err).NotTo(HaveOccurred())
		u := "https://two.example.test/mcp"
		_, err = svc.Update(ctx, org, actor, s.ID, mcpservers.Patch{URL: &u})
		Expect(err).NotTo(HaveOccurred())
		Expect(sent.Load()).To(BeEquivalentTo(2))

		_, err = svc.Create(ctx, org, actor, user, mcpservers.Input{Name: "three", URL: "https://three.example.test/mcp"})
		Expect(err).To(MatchError(probelimit.ErrLimited))
		u = "https://four.example.test/mcp"
		_, err = svc.Update(ctx, org, actor, s.ID, mcpservers.Patch{URL: &u})
		Expect(err).To(MatchError(probelimit.ErrLimited))
		Expect(sent.Load()).To(BeEquivalentTo(2), "a refused call sends no request")

		got := probes(ctx, org)
		Expect(got).To(HaveLen(2))
		calls := map[string]string{}
		for _, e := range got {
			Expect(e.ActorID).To(Equal(user.String()))
			var sum struct {
				After map[string]string `json:"after"`
			}
			Expect(json.Unmarshal(e.Summary, &sum)).To(Succeed())
			calls[sum.After["call"]] = e.TargetID
		}
		Expect(calls).To(Equal(map[string]string{
			probelimit.CallCreateMCPServer: "one.example.test", probelimit.CallUpdateMCPServer: "two.example.test",
		}))

		// Another org has its own limit.
		other, otherUser, _ := pgtest.NewOrg(ctx, pool)
		_, err = svc.Create(ctx, other, audit.User(otherUser), otherUser, mcpservers.Input{Name: "one", URL: "https://one.example.test/mcp"})
		Expect(err).NotTo(HaveOccurred())
		Expect(sent.Load()).To(BeEquivalentTo(3))
	})

	It("counts a check that refuses the server: its request went out", func(ctx SpecContext) {
		svc.WithPreflight(func(context.Context, mcpservers.PreflightRequest) error {
			sent.Add(1)
			return &mcpservers.InvalidError{Msg: mcpservers.OAuthMessage}
		})
		for range 2 {
			_, err := svc.Create(ctx, org, actor, user, mcpservers.Input{Name: "oauth", URL: "https://oauth.example.test/mcp"})
			Expect(err).To(MatchError(mcpservers.OAuthMessage))
		}
		_, err := svc.Create(ctx, org, actor, user, mcpservers.Input{Name: "oauth", URL: "https://oauth.example.test/mcp"})
		Expect(err).To(MatchError(probelimit.ErrLimited))
		Expect(sent.Load()).To(BeEquivalentTo(2))
		Expect(probes(ctx, org)).To(HaveLen(2))
	})

	It("counts nothing for an update that does not check", func(ctx SpecContext) {
		s, err := svc.Create(ctx, org, actor, user, mcpservers.Input{Name: "one", URL: "https://one.example.test/mcp"})
		Expect(err).NotTo(HaveOccurred())
		show := true
		for range 3 {
			_, err = svc.Update(ctx, org, actor, s.ID, mcpservers.Patch{ShowUnreviewedTools: &show})
			Expect(err).NotTo(HaveOccurred())
		}
		Expect(probes(ctx, org)).To(HaveLen(1))
	})
})
