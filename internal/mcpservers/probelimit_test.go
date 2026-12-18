// SPDX-License-Identifier: Apache-2.0

package mcpservers_test

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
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

	// The check of an update runs outside the transaction of its write, so the limiter never waits for a connection
	// that an update holds: more updates at the same time than the pool has connections all end.
	It("ends updates at the same time beyond the size of the pool", func(ctx SpecContext) {
		cfg := pool.Config()
		cfg.MaxConns = 2
		small, err := pgxpool.NewWithConfig(ctx, cfg)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(small.Close)
		limiter, err := probelimit.New(small, probelimit.MaxLimit)
		Expect(err).NotTo(HaveOccurred())
		svc = mcpservers.New(small, nil).WithURLPolicy(catalog.URLPolicy{Namespace: "koinon", Resolver: pgtest.PublicResolver}).
			WithPreflight(func(context.Context, mcpservers.PreflightRequest) error { sent.Add(1); return nil }).
			WithProbeLimit(limiter)
		const n = 4
		ids := make([]string, n)
		for i := range n {
			s, err := svc.Create(ctx, org, actor, user, mcpservers.Input{Name: fmt.Sprintf("s%d", i), URL: fmt.Sprintf("https://s%d.example.test/mcp", i)})
			Expect(err).NotTo(HaveOccurred())
			ids[i] = s.ID
		}
		uctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		var wg sync.WaitGroup
		errs := make([]error, n)
		for i := range n {
			wg.Go(func() {
				u := fmt.Sprintf("https://t%d.example.test/mcp", i)
				_, errs[i] = svc.Update(uctx, org, actor, ids[i], mcpservers.Patch{URL: &u})
			})
		}
		wg.Wait()
		for _, err := range errs {
			Expect(err).NotTo(HaveOccurred())
		}
	})

	It("checks the connection that it writes when another update changes it during the check", func(ctx SpecContext) {
		s, err := svc.Create(ctx, org, actor, user, mcpservers.Input{Name: "one", URL: "https://one.example.test/mcp"})
		Expect(err).NotTo(HaveOccurred())
		limiter, err := probelimit.New(pool, probelimit.MaxLimit)
		Expect(err).NotTo(HaveOccurred())
		var checked []string
		raced := false
		svc.WithProbeLimit(limiter).WithPreflight(func(ctx context.Context, p mcpservers.PreflightRequest) error {
			checked = append(checked, p.URL)
			if !raced {
				raced = true
				// Another admin moves the server to a third URL while this check runs.
				other := "https://three.example.test/mcp"
				_, err := svc.Update(ctx, org, actor, s.ID, mcpservers.Patch{URL: &other})
				Expect(err).NotTo(HaveOccurred())
			}
			return nil
		})
		// The patch changes only the transport, so the URL it writes is the one in the row at the write.
		sse := mcpservers.TransportSSE
		got, err := svc.Update(ctx, org, actor, s.ID, mcpservers.Patch{Transport: &sse})
		Expect(err).NotTo(HaveOccurred())
		Expect(got.URL).To(Equal("https://three.example.test/mcp"))
		Expect(got.Transport).To(Equal(sse))
		// one with SSE (raced), three (the other update), three with SSE: the write follows a check of its own connection.
		Expect(checked).To(Equal([]string{"https://one.example.test/mcp", "https://three.example.test/mcp", "https://three.example.test/mcp"}))
	})
})
