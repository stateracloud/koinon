// SPDX-License-Identifier: Apache-2.0

package agentd_test

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"strings"
	"time"

	sdk "github.com/coder/acp-go-sdk"
	"github.com/jackc/pgx/v5/pgtype"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/audit"
	"github.com/stateracloud/koinon/internal/db/store"
	"github.com/stateracloud/koinon/internal/harness"
	"github.com/stateracloud/koinon/internal/runoutcome"
	"github.com/stateracloud/koinon/internal/runpark"
	"github.com/stateracloud/koinon/internal/testing/racescale"
	"github.com/stateracloud/koinon/internal/triggers"
)

// markSignIn makes the fake harness call a tool of the MCP server that the gateway refuses for its sign-in.
const markSignIn = "SIGNIN"

// A run parks on an MCP sign-in that cannot be used, and a sign-in resumes it (ADR 0096, amendment of 2026-12-09,
// A3.1 and A3.3; issue #1801).
var _ = Describe("Parking on an MCP sign-in", func() {
	// signedIn adds an MCP server that the agent may use, with an org sign-in in status. It returns the server ID.
	signedIn := func(ctx context.Context, e *env, status string) pgtype.UUID {
		GinkgoHelper()
		key := activeGatewayKey(ctx)
		var server pgtype.UUID
		Expect(db.QueryRow(ctx, `INSERT INTO mcp_servers (org_id, name, url, health) VALUES ($1, 'files', 'https://mcp.example.com/mcp', 'healthy')
			RETURNING id`, e.org).Scan(&server)).To(Succeed())
		_, err := db.Exec(ctx, `INSERT INTO agent_mcp_servers (org_id, agent_id, server_id) VALUES ($1, $2, $3)`, e.org, e.agent.ID, server)
		Expect(err).NotTo(HaveOccurred())
		_, err = db.Exec(ctx, `INSERT INTO mcp_tools (org_id, server_id, name, content_hash, tier) VALUES ($1, $2, 'read_item', repeat('a', 64), 'auto')`, e.org, server)
		Expect(err).NotTo(HaveOccurred())
		env := `{"fmt":2,"recipient_key_id":"` + key + `","note":"koinon_test_not-a-real-envelope"}`
		_, err = db.Exec(ctx, `INSERT INTO mcp_sign_ins (org_id, owner_kind, owner_id, mcp_server_id, issuer, resource, access_token, status, client_id)
			VALUES ($1, 'org', $1, $2, 'https://as.example.com', 'https://mcp.example.com/mcp', $3::jsonb, 'active', 'koinon')`, e.org, server, env)
		Expect(err).NotTo(HaveOccurred())
		setStatus(ctx, e, server, status)
		return server
	}
	// signIn resumes the runs parked on the server, as a stored sign-in does in koinon-api (mcpsignin, Flows).
	signIn := func(ctx context.Context, e *env, server pgtype.UUID) {
		GinkgoHelper()
		setStatus(ctx, e, server, "active")
		_, err := audit.InTx(ctx, db, func(q *store.Queries, b audit.Batch) error {
			_, err := runpark.ResolveServer(ctx, q, b, e.org, server, "sign_in")
			return err
		})
		Expect(err).NotTo(HaveOccurred())
	}
	// refuseInTurn makes the harness call a tool of the server and get the clean error of the gateway for a prompt
	// with markSignIn. With dead, the gateway also set the sign-in needs_sign_in, as it does on a 401 after a refresh.
	refuseInTurn := func(e *env, server pgtype.UUID, dead bool) {
		e.harness.set(func(h *fakeHarness) {
			h.script = func(ctx context.Context, text string, say func(sdk.SessionUpdate) error) bool {
				defer GinkgoRecover()
				if !strings.Contains(text, markSignIn) {
					return false
				}
				if dead {
					setStatus(ctx, e, server, "needs_sign_in")
				}
				Expect(say(sdk.StartToolCall("s1", "files_read_item", sdk.WithStartKind(sdk.ToolKindRead)))).To(Succeed())
				Expect(say(sdk.UpdateToolCall("s1", sdk.WithUpdateStatus(sdk.ToolCallStatusFailed), sdk.WithUpdateContent([]sdk.ToolCallContent{
					sdk.ToolContent(sdk.TextBlock("authorization_required: the MCP server refused the token after a refresh. An org admin must sign in to this MCP server again.")),
				})))).To(Succeed())
				Expect(say(sdk.UpdateAgentMessageText("The files server needs a sign-in."))).To(Succeed())
				return true
			}
		})
	}
	expectParkedOn := func(ctx context.Context, e *env, r store.Run, t store.Task, server pgtype.UUID) {
		GinkgoHelper()
		Eventually(runState(ctx, r)).WithTimeout(racescale.D(15 * time.Second)).Should(Equal(store.RunStateParked))
		parked := getRun(ctx, r)
		Expect(parked.ParkReason.RunParkReason).To(Equal(store.RunParkReasonAuthorizationRequired))
		Expect(parked.ParkMcpServerID).To(Equal(server), "the run records the server it waits for")
		Expect(parked.LeaseExpiresAt.Valid).To(BeFalse(), "the run is released")
		Expect(parked.ParkExpiresAt.Time).To(BeTemporally("~", time.Now().Add(7*24*time.Hour), time.Minute))
		task, err := q.GetTask(ctx, store.GetTaskParams{OrgID: e.org, ID: t.ID})
		Expect(err).NotTo(HaveOccurred())
		Expect(task.State).To(Equal(store.TaskStateInputRequired), "the task waits for a person")
		var n int
		Expect(db.QueryRow(ctx, `SELECT count(*) FROM notifications WHERE org_id = $1 AND user_id = $2 AND kind = $3
			AND payload->>'mcp_server_id' = $4`, e.org, e.user, runoutcome.NotificationSignInRequired, server.String()).Scan(&n)).To(Succeed())
		Expect(n).To(Equal(1), "the org's owners and admins are asked to sign in again")
	}

	It("parks the run before the sandbox when a sign-in of the agent's servers cannot be used, and a sign-in resumes it", func(ctx SpecContext) {
		e := newEnv(ctx, harness.OpenCode)
		server := signedIn(ctx, e, "needs_sign_in")
		t := e.task(ctx, "read the file")
		r := e.enqueue(ctx, t)
		e.pool("agentd-a")
		expectParkedOn(ctx, e, r, t, server)
		prompts, _, _, _ := e.harness.snapshot()
		Expect(prompts).To(BeEmpty(), "no harness started")

		signIn(ctx, e, server)
		Eventually(runState(ctx, r)).WithTimeout(racescale.D(15 * time.Second)).Should(Equal(store.RunStateSucceeded))
		prompts, _, _, _ = e.harness.snapshot()
		Expect(prompts).To(HaveLen(1))
		Expect(prompts[0]).To(ContainSubstring("read the file"), "a run that never started gets the task, not a resume note")
	})

	// A server that asks for a sign-in carries the mark of its add-time check; nobody has signed in yet (issue #1805).
	It("parks the run before the sandbox on a server that asks for a sign-in and has none, and a sign-in resumes it", func(ctx SpecContext) {
		e := newEnv(ctx, harness.OpenCode)
		server := signedIn(ctx, e, "active")
		_, err := db.Exec(ctx, `DELETE FROM mcp_sign_ins WHERE org_id = $1 AND mcp_server_id = $2`, e.org, server)
		Expect(err).NotTo(HaveOccurred())
		_, err = db.Exec(ctx, `UPDATE mcp_servers SET sign_in_required = true WHERE org_id = $1 AND id = $2`, e.org, server)
		Expect(err).NotTo(HaveOccurred())
		t := e.task(ctx, "read the file")
		r := e.enqueue(ctx, t)
		e.pool("agentd-a")
		expectParkedOn(ctx, e, r, t, server)
		var status string
		Expect(db.QueryRow(ctx, `SELECT payload->>'signInStatus' FROM run_events WHERE org_id = $1 AND run_id = $2 AND kind = 'run.parked'`, e.org, r.ID).
			Scan(&status)).To(Succeed())
		Expect(status).To(Equal(runoutcome.SignInMissing))

		// A sign-in stores the row; its audit transaction resumes the runs parked on the server.
		key := activeGatewayKey(ctx)
		env := `{"fmt":2,"recipient_key_id":"` + key + `","note":"koinon_test_not-a-real-envelope"}`
		_, err = db.Exec(ctx, `INSERT INTO mcp_sign_ins (org_id, owner_kind, owner_id, mcp_server_id, issuer, resource, access_token, status, client_id)
			VALUES ($1, 'org', $1, $2, 'https://as.example.com', 'https://mcp.example.com/mcp', $3::jsonb, 'active', 'koinon')`, e.org, server, env)
		Expect(err).NotTo(HaveOccurred())
		signIn(ctx, e, server)
		Eventually(runState(ctx, r)).WithTimeout(racescale.D(15 * time.Second)).Should(Equal(store.RunStateSucceeded))
	})

	It("parks the run at the end of a turn whose call got the clean sign-in error, and resumes it with a note after a sign-in", func(ctx SpecContext) {
		e := newEnv(ctx, harness.OpenCode)
		server := signedIn(ctx, e, "active")
		refuseInTurn(e, server, true)
		t := e.task(ctx, markSignIn+": read the file")
		r := e.enqueue(ctx, t)
		e.pool("agentd-a")
		expectParkedOn(ctx, e, r, t, server)
		var reason string
		Expect(db.QueryRow(ctx, `SELECT payload->>'reason' FROM run_events WHERE org_id = $1 AND run_id = $2 AND kind = 'run.parked'`, e.org, r.ID).
			Scan(&reason)).To(Succeed())
		Expect(reason).To(Equal("authorization_required"))

		signIn(ctx, e, server)
		Eventually(runState(ctx, r)).WithTimeout(racescale.D(15 * time.Second)).Should(Equal(store.RunStateSucceeded))
		prompts, _, _, _ := e.harness.snapshot()
		Expect(prompts).To(HaveLen(2))
		Expect(prompts[1]).To(ContainSubstring(`the sign-in to the MCP server "files" could not be used`))
		Expect(prompts[1]).NotTo(ContainSubstring("approval requests"))
	})

	// A run that a trigger started holds the trigger while it waits; a sign-in releases the hold (A3.2, A3.5; #1802).
	It("holds the trigger of a scheduled run that parks on a sign-in, and a sign-in releases the hold", func(ctx SpecContext) {
		e := newEnv(ctx, harness.OpenCode)
		server := signedIn(ctx, e, "needs_sign_in")
		t := e.task(ctx, "read the file")
		trigger := triggers.UUID(e.agent.ID, "nightly")
		_, err := db.Exec(ctx, `UPDATE tasks SET created_by_kind = 'trigger', created_by_user_id = NULL,
			created_by_trigger_id = $3 WHERE org_id = $1 AND id = $2`, e.org, t.ID, trigger)
		Expect(err).NotTo(HaveOccurred())
		r, err := q.CreateRun(ctx, store.CreateRunParams{
			OrgID: e.org, AgentID: e.agent.ID, TaskID: t.ID, MaxWallClockSeconds: 1800,
			Origin: store.NullRunOrigin{RunOrigin: store.RunOriginScheduled, Valid: true},
		})
		Expect(err).NotTo(HaveOccurred())
		e.pool("agentd-a")
		expectParkedOn(ctx, e, r, t, server)

		var held pgtype.UUID
		Expect(db.QueryRow(ctx, `SELECT mcp_server_id FROM trigger_sign_in_holds WHERE org_id = $1 AND trigger_id = $2`, e.org, trigger).
			Scan(&held)).To(Succeed(), "the trigger is held")
		Expect(held).To(Equal(server))
		Expect(auditCount(ctx, e, runpark.ActionTriggerHold, trigger)).To(Equal(1))

		signIn(ctx, e, server)
		var n int
		Expect(db.QueryRow(ctx, `SELECT count(*) FROM trigger_sign_in_holds WHERE org_id = $1 AND trigger_id = $2`, e.org, trigger).
			Scan(&n)).To(Succeed())
		Expect(n).To(BeZero(), "the sign-in releases the hold")
		Expect(auditCount(ctx, e, runpark.ActionTriggerHoldRelease, trigger)).To(Equal(1))
	})

	It("holds the trigger at the park during a turn, and a later park keeps that hold", func(ctx SpecContext) {
		e := newEnv(ctx, harness.OpenCode)
		server := signedIn(ctx, e, "active")
		refuseInTurn(e, server, true)
		trigger := triggers.UUID(e.agent.ID, "nightly")
		scheduled := func(text string) (store.Task, store.Run) {
			t := e.task(ctx, text)
			_, err := db.Exec(ctx, `UPDATE tasks SET created_by_kind = 'trigger', created_by_user_id = NULL,
				created_by_trigger_id = $3 WHERE org_id = $1 AND id = $2`, e.org, t.ID, trigger)
			Expect(err).NotTo(HaveOccurred())
			r, err := q.CreateRun(ctx, store.CreateRunParams{
				OrgID: e.org, AgentID: e.agent.ID, TaskID: t.ID, MaxWallClockSeconds: 1800,
				Origin: store.NullRunOrigin{RunOrigin: store.RunOriginScheduled, Valid: true},
			})
			Expect(err).NotTo(HaveOccurred())
			return t, r
		}
		t1, r1 := scheduled(markSignIn + ": read the file")
		e.pool("agentd-a")
		expectParkedOn(ctx, e, r1, t1, server)
		Expect(auditCount(ctx, e, runpark.ActionTriggerHold, trigger)).To(Equal(1), "the park during the turn holds the trigger")

		// A run that the trigger started before the hold parks too (before its sandbox); the hold stays as it was.
		_, r2 := scheduled("read the file again")
		Eventually(runState(ctx, r2)).WithTimeout(racescale.D(15 * time.Second)).Should(Equal(store.RunStateParked))
		var n int
		Expect(db.QueryRow(ctx, `SELECT count(*) FROM trigger_sign_in_holds WHERE org_id = $1 AND trigger_id = $2`, e.org, trigger).
			Scan(&n)).To(Succeed())
		Expect(n).To(Equal(1))
		Expect(auditCount(ctx, e, runpark.ActionTriggerHold, trigger)).To(Equal(1), "a later park writes no second hold event")
	})

	It("does not hold a trigger for a run that a person started", func(ctx SpecContext) {
		e := newEnv(ctx, harness.OpenCode)
		server := signedIn(ctx, e, "needs_sign_in")
		t := e.task(ctx, "read the file")
		r := e.enqueue(ctx, t)
		e.pool("agentd-a")
		expectParkedOn(ctx, e, r, t, server)
		var n int
		Expect(db.QueryRow(ctx, `SELECT count(*) FROM trigger_sign_in_holds WHERE org_id = $1`, e.org).Scan(&n)).To(Succeed())
		Expect(n).To(BeZero())
	})

	It("does not park on the text of a tool result while the stored sign-in is active", func(ctx SpecContext) {
		e := newEnv(ctx, harness.OpenCode)
		server := signedIn(ctx, e, "active")
		refuseInTurn(e, server, false) // a server that sends the text of the clean error itself
		t := e.task(ctx, markSignIn+": read the file")
		r := e.enqueue(ctx, t)
		e.pool("agentd-a")
		Eventually(runState(ctx, r)).WithTimeout(racescale.D(15 * time.Second)).Should(Equal(store.RunStateSucceeded))
		Expect(getRun(ctx, r).ParkReason.Valid).To(BeFalse())
	})
})

// activeGatewayKey is the active gateway key of the database, added when there is none: the database has one active
// gateway key at most.
func activeGatewayKey(ctx context.Context) string {
	GinkgoHelper()
	var key string
	if db.QueryRow(ctx, `SELECT key_id FROM gateway_recipient_keys WHERE state = 'active'`).Scan(&key) != nil {
		b := make([]byte, 8)
		_, _ = rand.Read(b)
		key = "gk-" + hex.EncodeToString(b)
		_, err := db.Exec(ctx, `INSERT INTO gateway_recipient_keys (key_id, recipient, public_key, state, activated_at)
			VALUES ($1, 'hpke-aaaa-bbbb-cccc', 'koinon_test_not-a-real-public-key-0001-padding'::bytea, 'active', now())`, key)
		Expect(err).NotTo(HaveOccurred())
	}
	return key
}

// auditCount counts the audit events of action in the org for the trigger.
func auditCount(ctx context.Context, e *env, action string, trigger pgtype.UUID) int {
	GinkgoHelper()
	var n int
	Expect(db.QueryRow(ctx, `SELECT count(*) FROM audit_events WHERE org_id = $1 AND action = $2
		AND coalesce(summary->'after'->>'trigger', summary->'before'->>'trigger') = $3`, e.org, action, trigger.String()).Scan(&n)).To(Succeed())
	return n
}

// setStatus sets the status of the org sign-in of the server, as the gateway or a sign-in does.
func setStatus(ctx context.Context, e *env, server pgtype.UUID, status string) {
	GinkgoHelper()
	_, err := db.Exec(ctx, `UPDATE mcp_sign_ins SET status = $3 WHERE org_id = $1 AND mcp_server_id = $2`, e.org, server, status)
	Expect(err).NotTo(HaveOccurred())
}
