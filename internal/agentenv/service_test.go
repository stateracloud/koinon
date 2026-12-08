// SPDX-License-Identifier: Apache-2.0

package agentenv_test

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/agentenv"
	"github.com/stateracloud/koinon/internal/db/store"
	"github.com/stateracloud/koinon/internal/testing/pgtest"
)

var _ = Describe("the environment service", Ordered, func() {
	var (
		pool    *pgxpool.Pool
		q       *store.Queries
		svc     agentenv.Service
		ceiling agentenv.Ceiling
		org     pgtype.UUID
		user    pgtype.UUID
		agent   store.Agent
	)

	BeforeAll(func(ctx SpecContext) {
		pool = pgtest.Start(ctx)
		q = store.New(pool)
	}, NodeTimeout(3*time.Minute))

	BeforeEach(func(ctx SpecContext) {
		ceiling = agentenv.Ceiling{UnrestrictedEnabled: true, Blocked: []string{"paste.example.com"}}
		svc = agentenv.Service{
			Q: q, Begin: func(ctx context.Context) (pgx.Tx, error) { return pool.Begin(ctx) },
			Ceiling: func() agentenv.Ceiling { return ceiling },
		}
		org, user, _ = pgtest.NewOrg(ctx, pool)
		var err error
		agent, err = q.CreateAgent(ctx, store.CreateAgentParams{OrgID: org, DisplayName: pgtest.Uniq("a"), Harness: "opencode", CreatedBy: user})
		Expect(err).NotTo(HaveOccurred())
	})

	active := func(ctx SpecContext) agentenv.Spec {
		GinkgoHelper()
		s, err := svc.Active(ctx, agent)
		Expect(err).NotTo(HaveOccurred())
		return s
	}

	It("applies a preset with no human step: PyPI on the default level", func(ctx SpecContext) {
		res, err := svc.Request(ctx, agent, agentenv.Request{Kind: agentenv.KindRegistry, Preset: "pypi", Purpose: "install deps"})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.Status).To(Equal(agentenv.StatusApplied))
		Expect(res.EntryIDs).To(HaveLen(2))
		hosts := []string{}
		for _, p := range active(ctx).Patterns {
			hosts = append(hosts, p.Host)
		}
		Expect(hosts).To(ConsistOf("pypi.org", "files.pythonhosted.org"))
	})

	It("is idempotent: the same request twice writes one entry", func(ctx SpecContext) {
		req := agentenv.Request{Kind: agentenv.KindNetwork, Patterns: []string{"pypi.org"}}
		_, err := svc.Request(ctx, agent, req)
		Expect(err).NotTo(HaveOccurred())
		res, err := svc.Request(ctx, agent, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(res.Status).To(Equal(agentenv.StatusApplied))
		Expect(active(ctx).Patterns).To(HaveLen(1))
	})

	It("parks a host outside the level until a human approves, and the entry then counts", func(ctx SpecContext) {
		res, err := svc.Request(ctx, agent, agentenv.Request{Kind: agentenv.KindNetwork, Patterns: []string{"docs.example.net"}, Purpose: "read the docs"})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.Status).To(Equal(agentenv.StatusPending))
		Expect(res.Reason).To(Equal(agentenv.ReasonOutsideCeiling))
		Expect(active(ctx).Patterns).To(BeEmpty(), "pending is not active")

		row, err := svc.Decide(ctx, agent, res.EntryIDs[0], true, user, "ok", nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(row.State).To(Equal("active"))
		Expect(active(ctx).Patterns).To(Equal([]agentenv.Pattern{{Host: "docs.example.net"}}))

		_, err = svc.Decide(ctx, agent, res.EntryIDs[0], false, user, "again", nil)
		Expect(err).To(MatchError(agentenv.ErrNotPending))
	})

	It("keeps a denied host denied: a denial writes an audit row and no active entry", func(ctx SpecContext) {
		res, err := svc.Request(ctx, agent, agentenv.Request{Kind: agentenv.KindNetwork, Patterns: []string{"paste.example.com"}})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.Status).To(Equal(agentenv.StatusDenied))
		Expect(res.Reason).To(Equal(agentenv.ReasonBlocked))
		Expect(active(ctx).Patterns).To(BeEmpty())
		rows, err := q.ListAgentEnvironmentEntries(ctx, store.ListAgentEnvironmentEntriesParams{OrgID: org, AgentID: agent.ID})
		Expect(err).NotTo(HaveOccurred())
		Expect(rows).To(HaveLen(1))
		Expect(rows[0].State).To(Equal("denied"))
		Expect(rows[0].DecisionReason).To(Equal(string(agentenv.ReasonBlocked)))
	})

	It("does not apply a registry or network request when the install has no egress listener", func(ctx SpecContext) {
		ceiling.NoEgressListener = true
		for _, req := range []agentenv.Request{
			{Kind: agentenv.KindRegistry, Preset: "pypi"},
			{Kind: agentenv.KindNetwork, Patterns: []string{"github.com"}},
		} {
			res, err := svc.Request(ctx, agent, req)
			Expect(err).NotTo(HaveOccurred())
			Expect(res.Status).To(Equal(agentenv.StatusDenied))
			Expect(res.Reason).To(Equal(agentenv.ReasonNoEgressListener))
		}
		Expect(active(ctx).Patterns).To(BeEmpty())
	})

	It("lets an operator save hosts when the install has no egress listener: they stay stored and open nothing", func(ctx SpecContext) {
		ceiling.NoEgressListener = true
		_, err := svc.SetOperator(ctx, agent, agentenv.Desired{Level: agentenv.LevelCustom, Hosts: []string{"docs.example.net"}}, user)
		Expect(err).NotTo(HaveOccurred())
		Expect(active(ctx).Patterns).To(HaveLen(1))
	})

	It("always parks *, and a human cannot approve it when the platform did not enable it", func(ctx SpecContext) {
		res, err := svc.Request(ctx, agent, agentenv.Request{Kind: agentenv.KindNetwork, Patterns: []string{"*"}})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.Status).To(Equal(agentenv.StatusPending))
		Expect(res.Reason).To(Equal(agentenv.ReasonAllHosts))

		ceiling.UnrestrictedEnabled = false
		_, err = svc.Decide(ctx, agent, res.EntryIDs[0], true, user, "", nil)
		Expect(err).To(MatchError(agentenv.ErrPolicyDenies))
		Expect(active(ctx).Patterns).To(BeEmpty())

		ceiling.UnrestrictedEnabled = true
		_, err = svc.Decide(ctx, agent, res.EntryIDs[0], true, user, "research agent", nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(active(ctx).Patterns).To(Equal([]agentenv.Pattern{{Host: "*"}}))
	})

	It("cannot decide an entry of another agent", func(ctx SpecContext) {
		res, err := svc.Request(ctx, agent, agentenv.Request{Kind: agentenv.KindNetwork, Patterns: []string{"docs.example.net"}})
		Expect(err).NotTo(HaveOccurred())
		other, err := q.CreateAgent(ctx, store.CreateAgentParams{OrgID: org, DisplayName: pgtest.Uniq("b"), Harness: "opencode", CreatedBy: user})
		Expect(err).NotTo(HaveOccurred())
		_, err = svc.Decide(ctx, other, res.EntryIDs[0], true, user, "", nil)
		Expect(err).To(MatchError(agentenv.ErrNotPending))
	})

	It("replaces an environment variable of the same name and a tool of the same name", func(ctx SpecContext) {
		for _, v := range []string{"one", "two"} {
			_, err := svc.Request(ctx, agent, agentenv.Request{Kind: agentenv.KindEnvVar, Name: "UV_LINK_MODE", Value: v})
			Expect(err).NotTo(HaveOccurred())
			_, err = svc.Request(ctx, agent, agentenv.Request{Kind: agentenv.KindTool, Name: "python", Value: v})
			Expect(err).NotTo(HaveOccurred())
		}
		s := active(ctx)
		Expect(s.Env).To(Equal([]agentenv.EnvVarValue{{Name: "UV_LINK_MODE", Value: "two"}}))
		Expect(s.Tools).To(Equal([]agentenv.ToolValue{{Name: "python", Version: "two"}}))
	})

	It("never stores a secret-looking value, also in the denial row", func(ctx SpecContext) {
		res, err := svc.Request(ctx, agent, agentenv.Request{Kind: agentenv.KindEnvVar, Name: "API_TOKEN", Value: "koinon_test_not-a-real-token"})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.Status).To(Equal(agentenv.StatusDenied))
		var n int
		Expect(pool.QueryRow(ctx, `SELECT count(*) FROM agent_environment_entries WHERE org_id = $1 AND value::text LIKE '%not-a-real-token%'`, org).Scan(&n)).To(Succeed())
		Expect(n).To(BeZero())
	})

	It("stops a loop of requests at the caps", func(ctx SpecContext) {
		for i := 0; i < agentenv.MaxPendingEntries; i++ {
			res, err := svc.Request(ctx, agent, agentenv.Request{Kind: agentenv.KindNetwork, Patterns: []string{"h" + string(rune('a'+i)) + ".example.net"}})
			Expect(err).NotTo(HaveOccurred())
			Expect(res.Status).To(Equal(agentenv.StatusPending))
		}
		res, err := svc.Request(ctx, agent, agentenv.Request{Kind: agentenv.KindNetwork, Patterns: []string{"over.example.net"}})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.Status).To(Equal(agentenv.StatusDenied))
		Expect(res.Reason).To(Equal(agentenv.ReasonTooMany))
	})

	It("drops everything at the off level and revokes on request", func(ctx SpecContext) {
		res, err := svc.Request(ctx, agent, agentenv.Request{Kind: agentenv.KindNetwork, Patterns: []string{"pypi.org"}})
		Expect(err).NotTo(HaveOccurred())
		Expect(svc.Revoke(ctx, agent, res.EntryIDs[0], user, "no longer needed")).To(Succeed())
		Expect(active(ctx).Patterns).To(BeEmpty())

		agent, err = q.SetAgentEnvironmentLevel(ctx, store.SetAgentEnvironmentLevelParams{OrgID: org, ID: agent.ID, Level: "off"})
		Expect(err).NotTo(HaveOccurred())
		res, err = svc.Request(ctx, agent, agentenv.Request{Kind: agentenv.KindNetwork, Patterns: []string{"pypi.org"}})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.Reason).To(Equal(agentenv.ReasonLevelOff))
	})
})
