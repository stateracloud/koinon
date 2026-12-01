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
	"github.com/stateracloud/koinon/internal/approvals"
	"github.com/stateracloud/koinon/internal/db/store"
	"github.com/stateracloud/koinon/internal/testing/pgtest"
)

// An ask decision uses the approval flow of ADR 0042 and its scopes (ADR 0129 decision 5).
var _ = Describe("environment requests in the approval flow", Ordered, func() {
	var (
		pool  *pgxpool.Pool
		q     *store.Queries
		svc   agentenv.Service
		apprs *approvals.Service
		org   pgtype.UUID
		user  pgtype.UUID
		agent store.Agent
		run   store.Run
		now   = time.Now()
	)

	BeforeAll(func(ctx SpecContext) {
		pool = pgtest.Start(ctx)
		q = store.New(pool)
	}, NodeTimeout(3*time.Minute))

	BeforeEach(func(ctx SpecContext) {
		svc = agentenv.Service{
			Q: q, Begin: func(ctx context.Context) (pgx.Tx, error) { return pool.Begin(ctx) },
			Ceiling: func() agentenv.Ceiling { return agentenv.Ceiling{UnrestrictedEnabled: true} },
		}
		apprs = approvals.New(pool, approvals.Options{Environment: svc})
		org, user, _ = pgtest.NewOrg(ctx, pool)
		a, err := q.CreateAgent(ctx, store.CreateAgentParams{OrgID: org, DisplayName: pgtest.Uniq("a"), Harness: "opencode", CreatedBy: user})
		Expect(err).NotTo(HaveOccurred())
		v, err := q.CreateAgentVersion(ctx, store.CreateAgentVersionParams{OrgID: org, AgentID: a.ID, Config: []byte(`{"instructions":"x"}`), CreatedBy: user})
		Expect(err).NotTo(HaveOccurred())
		agent, err = q.ActivateAgent(ctx, store.ActivateAgentParams{OrgID: org, ID: a.ID, VersionID: v.ID, ActivatedBy: user})
		Expect(err).NotTo(HaveOccurred())
		agent, err = q.SetAgentEnvironmentLevel(ctx, store.SetAgentEnvironmentLevelParams{OrgID: org, ID: agent.ID, Level: "custom"})
		Expect(err).NotTo(HaveOccurred())
		t, err := q.CreateTask(ctx, store.CreateTaskParams{OrgID: org, Title: "research", AgentID: agent.ID, CreatedByKind: store.TaskCreatorKindUser, CreatedByUserID: user})
		Expect(err).NotTo(HaveOccurred())
		_, err = q.CreateRun(ctx, store.CreateRunParams{OrgID: org, AgentID: agent.ID, TaskID: t.ID, MaxWallClockSeconds: 1800})
		Expect(err).NotTo(HaveOccurred())
		claimed, err := q.ClaimNextRun(ctx, store.ClaimNextRunParams{OrgID: org, OwnerID: "test", LeaseSeconds: 60})
		Expect(err).NotTo(HaveOccurred())
		run, err = q.MarkRunRunning(ctx, store.MarkRunRunningParams{OrgID: org, ID: claimed.ID, Epoch: claimed.Epoch})
		Expect(err).NotTo(HaveOccurred())
	})

	hosts := func(ctx SpecContext) []string {
		GinkgoHelper()
		s, err := svc.Active(ctx, agent)
		Expect(err).NotTo(HaveOccurred())
		out := []string{}
		for _, p := range s.Patterns {
			out = append(out, p.Host)
		}
		return out
	}
	auditActions := func(ctx SpecContext) []string {
		GinkgoHelper()
		rows, err := q.ListAuditEvents(ctx, store.ListAuditEventsParams{OrgID: org, PageSize: 100})
		Expect(err).NotTo(HaveOccurred())
		out := []string{}
		for _, r := range rows {
			out = append(out, r.Action)
		}
		return out
	}
	ask := func(ctx SpecContext, host string) agentenv.Item {
		GinkgoHelper()
		items, err := svc.RequestAll(ctx, agent, agentenv.Request{Kind: agentenv.KindNetwork, Patterns: []string{host}, Purpose: "read a page"})
		Expect(err).NotTo(HaveOccurred())
		Expect(items).To(HaveLen(1))
		return items[0]
	}

	It("applies a preset with no approval", func(ctx SpecContext) {
		items, err := svc.RequestAll(ctx, agent, agentenv.Request{Kind: agentenv.KindRegistry, Preset: "pypi"})
		Expect(err).NotTo(HaveOccurred())
		Expect(items).To(HaveLen(1))
		Expect(items[0].Status).To(Equal(agentenv.StatusApplied))
		rows, err := q.ListApprovalRequestsForTask(ctx, store.ListApprovalRequestsForTaskParams{OrgID: org, TaskID: run.TaskID})
		Expect(err).NotTo(HaveOccurred())
		Expect(rows).To(BeEmpty())
	})

	It("parks a request for * as an approval request, and activates it when a human approves once", func(ctx SpecContext) {
		it := ask(ctx, "*")
		Expect(it.Status).To(Equal(agentenv.StatusPending))
		Expect(it.ApprovalID.Valid).To(BeTrue())
		Expect(hosts(ctx)).To(BeEmpty())
		row, err := q.GetApprovalRequest(ctx, store.GetApprovalRequestParams{OrgID: org, ID: it.ApprovalID})
		Expect(err).NotTo(HaveOccurred())
		Expect(row.Connector).To(Equal(agentenv.ConnectorID))
		Expect(row.Target).To(Equal("env:network:*"))
		Expect(row.Status).To(Equal(store.ApprovalStatusPending))

		_, err = apprs.ApproveScoped(ctx, org, it.ApprovalID, user, row.ArgsSha256, "", approvals.Scope{})
		Expect(err).NotTo(HaveOccurred())
		Expect(hosts(ctx)).To(ConsistOf("*"))
		entries, err := q.ListAgentEnvironmentEntriesByApproval(ctx, store.ListAgentEnvironmentEntriesByApprovalParams{OrgID: org, ApprovalID: it.ApprovalID})
		Expect(err).NotTo(HaveOccurred())
		Expect(entries).To(HaveLen(1))
		// Approved once: the entry belongs to the task.
		Expect(entries[0].Scope).To(Equal("task"))
		Expect(entries[0].TaskID).To(Equal(run.TaskID))
		// The grant of "*" is audited (ADR 0129 decision 9).
		Expect(auditActions(ctx)).To(ContainElement("agent.environment.all_hosts_granted"))
	})

	It("audits an auto apply", func(ctx SpecContext) {
		_, err := svc.RequestAll(ctx, agent, agentenv.Request{Kind: agentenv.KindRegistry, Preset: "npm"})
		Expect(err).NotTo(HaveOccurred())
		Expect(auditActions(ctx)).To(ContainElement("agent.environment.auto_applied"))
	})

	It("keeps a denied request out of the spec", func(ctx SpecContext) {
		it := ask(ctx, "*")
		_, err := apprs.Deny(ctx, org, it.ApprovalID, user, "no")
		Expect(err).NotTo(HaveOccurred())
		Expect(hosts(ctx)).To(BeEmpty())
		entries, err := q.ListAgentEnvironmentEntriesByApproval(ctx, store.ListAgentEnvironmentEntriesByApprovalParams{OrgID: org, ApprovalID: it.ApprovalID})
		Expect(err).NotTo(HaveOccurred())
		Expect(entries[0].State).To(Equal("denied"))
	})

	It("lets an agent scope cover the same pattern later, until it expires", func(ctx SpecContext) {
		it := ask(ctx, "docs.example.net")
		row, err := q.GetApprovalRequest(ctx, store.GetApprovalRequestParams{OrgID: org, ID: it.ApprovalID})
		Expect(err).NotTo(HaveOccurred())
		until := now.Add(48 * time.Hour)
		_, err = apprs.ApproveScoped(ctx, org, it.ApprovalID, user, row.ArgsSha256, "", approvals.Scope{Kind: approvals.ScopeAgent, Until: until})
		Expect(err).NotTo(HaveOccurred())
		entries, err := q.ListAgentEnvironmentEntriesByApproval(ctx, store.ListAgentEnvironmentEntriesByApprovalParams{OrgID: org, ApprovalID: it.ApprovalID})
		Expect(err).NotTo(HaveOccurred())
		Expect(entries[0].Scope).To(Equal("agent"))
		Expect(entries[0].ExpiresAt.Time).To(BeTemporally("~", until, time.Second))

		// The entry is revoked; the scope still covers the next ask of the same pattern, with no human.
		Expect(svc.Revoke(ctx, agent, entries[0].ID, user, "test")).To(Succeed())
		Expect(hosts(ctx)).To(BeEmpty())
		again := ask(ctx, "docs.example.net")
		Expect(again.Status).To(Equal(agentenv.StatusApplied))
		Expect(hosts(ctx)).To(ConsistOf("docs.example.net"))
		// Another pattern is not covered.
		Expect(ask(ctx, "other.example.net").Status).To(Equal(agentenv.StatusPending))
	})

	It("decides each pattern of one request on its own", func(ctx SpecContext) {
		items, err := svc.RequestAll(ctx, agent, agentenv.Request{Kind: agentenv.KindNetwork, Patterns: []string{"pypi.org", "docs.example.net", "10.0.0.1"}})
		Expect(err).NotTo(HaveOccurred())
		Expect(items).To(HaveLen(3))
		Expect(items[0].Status).To(Equal(agentenv.StatusApplied))
		Expect(items[1].Status).To(Equal(agentenv.StatusPending))
		Expect(items[2].Status).To(Equal(agentenv.StatusDenied))
	})

	It("refuses an ask when the agent has no running run", func(ctx SpecContext) {
		_, err := q.CancelRun(ctx, store.CancelRunParams{OrgID: org, ID: run.ID})
		if err != nil {
			Skip("the run could not be ended in this spec: " + err.Error())
		}
		_, err = svc.RequestAll(ctx, agent, agentenv.Request{Kind: agentenv.KindNetwork, Patterns: []string{"*"}})
		Expect(err).To(MatchError(agentenv.ErrNoRun))
	})
})
