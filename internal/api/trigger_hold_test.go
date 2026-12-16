// SPDX-License-Identifier: Apache-2.0

package api_test

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"time"

	connect "connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectproto"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"google.golang.org/genproto/googleapis/rpc/errdetails"

	"github.com/stateracloud/koinon/internal/audit"
	"github.com/stateracloud/koinon/internal/db/store"
	"github.com/stateracloud/koinon/internal/durable"
	agentv1alpha1 "github.com/stateracloud/koinon/internal/gen/koinon/agent/v1alpha1"
	mcpserverv1alpha1 "github.com/stateracloud/koinon/internal/gen/koinon/mcpserver/v1alpha1"
	templatev1alpha1 "github.com/stateracloud/koinon/internal/gen/koinon/template/v1alpha1"
	"github.com/stateracloud/koinon/internal/runpark"
	"github.com/stateracloud/koinon/internal/services"
	"github.com/stateracloud/koinon/internal/testing/racescale"
	"github.com/stateracloud/koinon/internal/triggers"
)

// A trigger whose run parked on an MCP sign-in is held until the sign-in can be used again (ADR 0096, amendment of
// 2026-12-09, A3.2, A3.3, A3.6; issue #1802). The hold row is written by the park (runoutcome, the agentd specs);
// these specs start from the row.
var _ = Describe("a trigger held for an MCP sign-in", func() {
	var (
		e       *env
		org     string
		orgID   pgtype.UUID
		owner   *client
		agent   *agentv1alpha1.Agent
		agentID pgtype.UUID
		server  pgtype.UUID
		trigger pgtype.UUID
		daily   = &templatev1alpha1.Trigger{
			Id: "daily-check", Type: templatev1alpha1.TriggerType_TRIGGER_TYPE_SCHEDULE,
			Cron: "0 9 * * 1-5", Timezone: "UTC", Instruction: "Check yesterday's costs.",
		}
		weekly = &templatev1alpha1.Trigger{
			Id: "weekly", Type: templatev1alpha1.TriggerType_TRIGGER_TYPE_SCHEDULE,
			Cron: "0 9 * * 1", Timezone: "UTC", Instruction: "Sum up the week.",
		}
	)
	activate := func(ctx SpecContext, ts ...*templatev1alpha1.Trigger) {
		GinkgoHelper()
		a, err := owner.agents.GetAgent(ctx, &agentv1alpha1.GetAgentRequest{OrgId: org, AgentId: agent.GetId()})
		Expect(err).NotTo(HaveOccurred())
		p, err := owner.agents.SetAgentTriggers(ctx, &agentv1alpha1.SetAgentTriggersRequest{
			OrgId: org, AgentId: agent.GetId(), BaseVersion: a.GetAgent().GetLatestVersion(), Triggers: ts,
		})
		Expect(err).NotTo(HaveOccurred())
		_, err = owner.agents.ActivateAgent(ctx, &agentv1alpha1.ActivateAgentRequest{
			OrgId: org, AgentId: agent.GetId(), Version: p.GetAgent().GetLatestVersion(),
		})
		Expect(err).NotTo(HaveOccurred())
	}
	// setStatus sets the org sign-in of the server, as the gateway or a sign-in does. An active sign-in has a token
	// envelope; it is fake and is never opened here.
	setStatus := func(ctx SpecContext, status string) {
		GinkgoHelper()
		var key string
		if e.pool.QueryRow(ctx, `SELECT key_id FROM gateway_recipient_keys WHERE state = 'active'`).Scan(&key) != nil {
			b := make([]byte, 8)
			_, _ = rand.Read(b)
			key = "gk-" + hex.EncodeToString(b)
			_, err := e.pool.Exec(ctx, `INSERT INTO gateway_recipient_keys (key_id, recipient, public_key, state, activated_at)
				VALUES ($1, 'hpke-aaaa-bbbb-cccc', 'koinon_test_not-a-real-public-key-0001-padding'::bytea, 'active', now())`, key)
			Expect(err).NotTo(HaveOccurred())
		}
		env := `{"fmt":2,"recipient_key_id":"` + key + `","note":"koinon_test_not-a-real-envelope"}`
		_, err := e.pool.Exec(ctx, `UPDATE mcp_sign_ins SET status = $3, access_token = $4::jsonb WHERE org_id = $1 AND mcp_server_id = $2`,
			orgID, server, status, env)
		Expect(err).NotTo(HaveOccurred())
	}
	hold := func(ctx SpecContext) {
		GinkgoHelper()
		_, err := e.pool.Exec(ctx, `INSERT INTO trigger_sign_in_holds (org_id, trigger_id, agent_id, mcp_server_id) VALUES ($1, $2, $3, $4)`,
			orgID, trigger, agentID, server)
		Expect(err).NotTo(HaveOccurred())
	}
	holds := func(ctx SpecContext) int {
		return count(ctx, e, `SELECT count(*) FROM trigger_sign_in_holds WHERE org_id = $1`, org)
	}
	skipped := func(ctx SpecContext) int {
		return count(ctx, e, `SELECT skipped FROM trigger_sign_in_holds WHERE org_id = $1 AND trigger_id = $2`, org, trigger)
	}
	releases := func(ctx SpecContext, reason string) int {
		return count(ctx, e, `SELECT count(*) FROM audit_events WHERE org_id = $1 AND action = $2
			AND summary->'before'->>'trigger' = $3 AND summary->'after'->>'reason' = $4`, org, runpark.ActionTriggerHoldRelease, trigger.String(), reason)
	}
	sweep := func(ctx SpecContext) {
		GinkgoHelper()
		_, err := audit.InTx(ctx, e.pool, func(q *store.Queries, b audit.Batch) error {
			_, err := runpark.ResolveUsableServers(ctx, q, b, orgID)
			return err
		})
		Expect(err).NotTo(HaveOccurred())
	}
	// fire is the schedule's fire of the due time at, as createTask in internal/triggers/schedule calls it.
	fire := func(ctx SpecContext, at time.Time) (store.Task, error) {
		t, _, err := e.rpc.CreateTriggeredTask(ctx, services.TriggeredTask{
			Org: orgID, Agent: agentID, Trigger: trigger,
			Source: durable.SourceTrigger, Key: durable.TriggerFireKey(trigger.String(), at),
			Title: "daily-check", Message: daily.GetInstruction(),
		})
		return t, err
	}
	runNow := func(ctx SpecContext, c *client) error {
		_, err := c.agents.RunAgentTrigger(ctx, &agentv1alpha1.RunAgentTriggerRequest{OrgId: org, AgentId: agent.GetId(), TriggerId: "daily-check"})
		return err
	}
	tasks := func(ctx SpecContext) int { return count(ctx, e, `SELECT count(*) FROM tasks WHERE org_id = $1`, org) }

	BeforeEach(func(ctx SpecContext) {
		e = newEnv(ctx, envOptions{})
		org, owner = e.newTeamOrg(ctx)
		agent = owner.activeAgent(ctx, org)
		Expect(orgID.Scan(org)).To(Succeed())
		Expect(agentID.Scan(agent.GetId())).To(Succeed())
		activate(ctx, daily, weekly)
		trigger = triggers.UUID(agentID, "daily-check")
		Expect(e.pool.QueryRow(ctx, `INSERT INTO mcp_servers (org_id, name, url, health) VALUES ($1, 'files', 'https://mcp.example.com/mcp', 'healthy')
			RETURNING id`, orgID).Scan(&server)).To(Succeed())
		_, err := e.pool.Exec(ctx, `INSERT INTO agent_mcp_servers (org_id, agent_id, server_id) VALUES ($1, $2, $3)`, orgID, agentID, server)
		Expect(err).NotTo(HaveOccurred())
		_, err = e.pool.Exec(ctx, `INSERT INTO mcp_sign_ins (org_id, owner_kind, owner_id, mcp_server_id, issuer, resource, status, client_id)
			VALUES ($1, 'org', $1, $2, 'https://as.example.com', 'https://mcp.example.com/mcp', 'needs_sign_in', 'koinon')`, orgID, server)
		Expect(err).NotTo(HaveOccurred())
		hold(ctx)
	})

	It("skips each due time once while held, and a release fires none that it skipped", func(ctx SpecContext) {
		ten := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
		_, err := fire(ctx, ten)
		Expect(err).To(MatchError(services.ErrTriggerHeld))
		Expect(skipped(ctx)).To(Equal(1))
		_, err = fire(ctx, ten)
		Expect(err).To(MatchError(services.ErrTriggerHeld), "a replay of the due time, as after a restart")
		Expect(skipped(ctx)).To(Equal(1), "a due time counts once")
		Expect(tasks(ctx)).To(BeZero())

		_, err = owner.agents.ReleaseAgentTriggerHold(ctx, &agentv1alpha1.ReleaseAgentTriggerHoldRequest{OrgId: org, AgentId: agent.GetId(), TriggerId: "daily-check"})
		Expect(err).NotTo(HaveOccurred())
		_, err = fire(ctx, ten)
		Expect(err).To(MatchError(services.ErrTriggerHeld), "the catch-up of a skipped due time fires nothing")
		Expect(tasks(ctx)).To(BeZero())

		t, err := fire(ctx, ten.Add(24*time.Hour))
		Expect(err).NotTo(HaveOccurred(), "the next due time fires")
		Expect(t.CreatedByTriggerID).To(Equal(trigger))
		Expect(tasks(ctx)).To(Equal(1))
	})

	It("refuses Run now while the sign-in cannot be used, and releases the hold and fires once it can", func(ctx SpecContext) {
		err := runNow(ctx, owner)
		Expect(codeOf(err)).To(Equal(connect.CodeFailedPrecondition))
		Expect(err.Error()).To(ContainSubstring("authorization_required"))
		reason, _ := reasonOf(err)
		Expect(reason).To(Equal("AUTHORIZATION_REQUIRED"))
		res := resourceOf(err)
		Expect(res).NotTo(BeNil(), "the client links to the server's page")
		Expect(res.GetResourceName()).To(Equal(server.String()))
		Expect(res.GetDescription()).To(Equal("files"))
		Expect(holds(ctx)).To(Equal(1), "the hold stays")
		Expect(tasks(ctx)).To(BeZero())

		setStatus(ctx, "active")
		Expect(runNow(ctx, owner)).To(Succeed())
		Expect(holds(ctx)).To(BeZero())
		Expect(tasks(ctx)).To(Equal(1))
		Expect(count(ctx, e, `SELECT count(*) FROM audit_events WHERE org_id = $1 AND action = $2 AND actor_kind = 'user'
			AND summary->'after'->>'reason' = 'run_now'`, org, runpark.ActionTriggerHoldRelease)).To(Equal(1), "audited with the person who ran it")
	})

	It("lists the held triggers for admins, and an admin releases a hold by hand", func(ctx SpecContext) {
		_, err := fire(ctx, time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC))
		Expect(err).To(MatchError(services.ErrTriggerHeld))
		list, err := owner.agents.ListAgentTriggerHolds(ctx, &agentv1alpha1.ListAgentTriggerHoldsRequest{OrgId: org, AgentId: agent.GetId()})
		Expect(err).NotTo(HaveOccurred())
		Expect(list.GetHolds()).To(HaveLen(1))
		h := list.GetHolds()[0]
		Expect([]any{h.GetTriggerId(), h.GetMcpServerId(), h.GetMcpServerName(), h.GetSkipped()}).
			To(Equal([]any{"daily-check", server.String(), "files", int32(1)}))

		By("the \"Sign in again\" item names the held trigger and what it skipped")
		si, err := owner.mcps.ListSignIns(ctx, &mcpserverv1alpha1.ListSignInsRequest{OrgId: org})
		Expect(err).NotTo(HaveOccurred())
		Expect(si.GetWaits()).To(HaveLen(1))
		w := si.GetWaits()[0]
		Expect(w.GetServerId()).To(Equal(server.String()))
		Expect(w.GetRuns()).To(BeZero(), "a hold waits without a parked run")
		Expect(w.GetHeldTriggers()).To(HaveLen(1))
		var heldAt time.Time
		Expect(e.pool.QueryRow(ctx, `SELECT held_at FROM trigger_sign_in_holds WHERE org_id = $1`, org).Scan(&heldAt)).To(Succeed())
		Expect(w.GetSince().AsTime()).To(BeTemporally("==", heldAt), "since is the first wait of a run or a hold")
		Expect([]any{w.GetHeldTriggers()[0].GetAgentId(), w.GetHeldTriggers()[0].GetTriggerId(), w.GetHeldTriggers()[0].GetSkipped()}).
			To(Equal([]any{agent.GetId(), "daily-check", int32(1)}))

		member := e.userIn(ctx, org, store.OrgRoleMember)
		_, err = member.agents.ListAgentTriggerHolds(ctx, &agentv1alpha1.ListAgentTriggerHoldsRequest{OrgId: org, AgentId: agent.GetId()})
		Expect(codeOf(err)).To(Equal(connect.CodePermissionDenied))
		release := func(c *client) error {
			_, err := c.agents.ReleaseAgentTriggerHold(ctx, &agentv1alpha1.ReleaseAgentTriggerHoldRequest{OrgId: org, AgentId: agent.GetId(), TriggerId: "daily-check"})
			return err
		}
		Expect(codeOf(release(member))).To(Equal(connect.CodePermissionDenied))
		Expect(holds(ctx)).To(Equal(1))

		Expect(release(e.userIn(ctx, org, store.OrgRoleAdmin))).To(Succeed())
		Expect(holds(ctx)).To(BeZero())
		Expect(releases(ctx, "by_hand")).To(Equal(1))
		Expect(codeOf(release(owner))).To(Equal(connect.CodeNotFound), "nothing is held")
	})

	It("releases the hold when the trigger leaves the active version", func(ctx SpecContext) {
		activate(ctx, daily) // another version that keeps the trigger
		Expect(holds(ctx)).To(Equal(1))
		activate(ctx, weekly)
		Expect(holds(ctx)).To(BeZero())
		Expect(releases(ctx, "left_version")).To(Equal(1))
	})

	It("is released by the sweep when the agent loses its grant to the server", func(ctx SpecContext) {
		sweep(ctx)
		Expect(holds(ctx)).To(Equal(1), "the sign-in still cannot be used")
		_, err := e.pool.Exec(ctx, `DELETE FROM agent_mcp_servers WHERE org_id = $1 AND agent_id = $2`, orgID, agentID)
		Expect(err).NotTo(HaveOccurred())
		sweep(ctx)
		Expect(holds(ctx)).To(BeZero())
		Expect(releases(ctx, "sweep")).To(Equal(1))
	})

	It("is released when the agent is archived", func(ctx SpecContext) {
		_, err := owner.agents.ArchiveAgent(ctx, &agentv1alpha1.ArchiveAgentRequest{OrgId: org, AgentId: agent.GetId()})
		Expect(err).NotTo(HaveOccurred())
		Expect(holds(ctx)).To(BeZero())
		Expect(releases(ctx, "left_version")).To(Equal(1))
	})

	It("is released by the sweep when the server is disabled, or by a sign-in", func(ctx SpecContext) {
		sweep(ctx)
		Expect(holds(ctx)).To(Equal(1), "the sign-in still cannot be used")
		_, err := e.pool.Exec(ctx, `UPDATE mcp_servers SET admin_disabled_at = now() WHERE id = $1`, server)
		Expect(err).NotTo(HaveOccurred())
		sweep(ctx)
		Expect(holds(ctx)).To(BeZero())

		_, err = e.pool.Exec(ctx, `UPDATE mcp_servers SET admin_disabled_at = NULL WHERE id = $1`, server)
		Expect(err).NotTo(HaveOccurred())
		hold(ctx)
		setStatus(ctx, "active")
		_, err = audit.InTx(ctx, e.pool, func(q *store.Queries, b audit.Batch) error {
			_, err := runpark.ResolveServer(ctx, q, b, orgID, server, "sign_in")
			return err
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(holds(ctx)).To(BeZero())
		Expect(releases(ctx, "sign_in")).To(Equal(1))
	})

	It("releases at Run now when the server is disabled", func(ctx SpecContext) {
		_, err := e.pool.Exec(ctx, `UPDATE mcp_servers SET admin_disabled_at = now() WHERE id = $1`, server)
		Expect(err).NotTo(HaveOccurred())
		Expect(runNow(ctx, owner)).To(Succeed())
		Expect(holds(ctx)).To(BeZero())
		Expect(releases(ctx, "run_now")).To(Equal(1))
	})

	It("is released by the sweep when the sign-in is active again", func(ctx SpecContext) {
		setStatus(ctx, "active")
		sweep(ctx)
		Expect(holds(ctx)).To(BeZero())
		Expect(releases(ctx, "sweep")).To(Equal(1))
	})

	It("is released by the sweep when the trigger is no longer in the active version", func(ctx SpecContext) {
		// A version that left out the trigger, written without the release of the activation (the backstop).
		_, err := e.pool.Exec(ctx, `UPDATE agent_versions SET config = jsonb_set(config, '{triggers}', '[]'::jsonb)
			WHERE id = (SELECT active_version_id FROM agents WHERE id = $1)`, agent.GetId())
		Expect(err).NotTo(HaveOccurred())
		sweep(ctx)
		Expect(holds(ctx)).To(BeZero())
		Expect(releases(ctx, "left_version")).To(Equal(1))
	})

	// A hold row always has its server: its foreign key cascades the delete of the server to the hold, and the locked
	// read of the hold waits for a delete in progress. After that delete, no hold is left to read.
	It("reads no hold after a delete of its server that was in progress, and the hold is gone", func(ctx SpecContext) {
		h, err := store.New(e.pool).GetTriggerHoldForUpdate(ctx, store.GetTriggerHoldForUpdateParams{OrgID: orgID, TriggerID: trigger})
		Expect(err).NotTo(HaveOccurred())
		Expect(h.ServerName).To(Equal("files"))

		del, err := e.pool.Begin(ctx)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { _ = del.Rollback(context.Background()) })
		_, err = del.Exec(ctx, `DELETE FROM mcp_servers WHERE org_id = $1 AND id = $2`, orgID, server)
		Expect(err).NotTo(HaveOccurred())

		read := make(chan error, 1)
		go func() {
			defer GinkgoRecover()
			read <- pgx.BeginFunc(context.Background(), e.pool, func(tx pgx.Tx) error {
				_, err := store.New(tx).GetTriggerHoldForUpdate(context.Background(), store.GetTriggerHoldForUpdateParams{OrgID: orgID, TriggerID: trigger})
				return err
			})
		}()
		Consistently(read).WithTimeout(racescale.D(500*time.Millisecond)).ShouldNot(Receive(), "the read waits for the delete")
		Expect(del.Commit(ctx)).To(Succeed())
		Eventually(read).WithTimeout(racescale.D(10 * time.Second)).Should(Receive(MatchError(pgx.ErrNoRows)))
		Expect(holds(ctx)).To(BeZero(), "the delete took the hold with the server")
	})

	It("is released when the server is deleted", func(ctx SpecContext) {
		_, err := owner.mcps.DeleteServer(ctx, &mcpserverv1alpha1.DeleteServerRequest{OrgId: org, ServerId: server.String()})
		Expect(err).NotTo(HaveOccurred())
		Expect(holds(ctx)).To(BeZero())
		Expect(releases(ctx, "server_deleted")).To(Equal(1))
	})

	It("keeps the reason and the server of a refused Run now through the org queue", func(ctx SpecContext) {
		dsn := e.pool.Config().ConnString()
		Expect(durable.Migrate(ctx, dsn, nil)).To(Succeed())
		rt := durable.New(durable.Config{DatabaseURL: dsn, ApplicationVersion: "v1", ExecutorID: "koinon-api-trigger-hold-test"})
		work, err := durable.NewOrgWork(rt, durable.OrgQueueConfig{PollingInterval: 50 * time.Millisecond})
		Expect(err).NotTo(HaveOccurred())
		queue, err := services.RegisterRunNow(rt, work)
		Expect(err).NotTo(HaveOccurred())
		Expect(rt.Launch(ctx)).To(Succeed())
		DeferCleanup(func() { _ = rt.Shutdown(5 * time.Second) })
		c := owner.on(newEnvOn(ctx, e, envOptions{runNow: queue}))

		err = runNow(ctx, c)
		Expect(codeOf(err)).To(Equal(connect.CodeFailedPrecondition))
		reason, _ := reasonOf(err)
		Expect(reason).To(Equal("AUTHORIZATION_REQUIRED"))
		res := resourceOf(err)
		Expect(res).NotTo(BeNil())
		Expect([]string{res.GetResourceName(), res.GetDescription()}).To(Equal([]string{server.String(), "files"}))
		Expect(holds(ctx)).To(Equal(1))
	}, SpecTimeout(2*time.Minute))
})

// resourceOf reads the google.rpc.ResourceInfo of a connect error, or nil.
func resourceOf(err error) *errdetails.ResourceInfo {
	var ce *connect.Error
	if !errors.As(err, &ce) {
		return nil
	}
	for _, d := range ce.Details() {
		if m, derr := connectproto.UnmarshalErrorDetail(d); derr == nil {
			if r, ok := m.(*errdetails.ResourceInfo); ok {
				return r
			}
		}
	}
	return nil
}
