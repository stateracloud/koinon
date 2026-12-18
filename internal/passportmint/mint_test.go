// SPDX-License-Identifier: Apache-2.0

package passportmint_test

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/passportmint"
	"github.com/stateracloud/koinon/internal/project"
	"github.com/stateracloud/koinon/internal/secretstore"
	"github.com/stateracloud/koinon/internal/testing/pgtest"
)

// The checks of the token service and its mint rows (ADR 0073 decisions 6, 9 and 10; amendment of 2026-12-10, P2.2
// and P2.6; issue #1847). Each refusal has a fixed reason, gives no payload and writes no row.
var _ = Describe("the token service mint", func() {
	const (
		issuer    = "https://koinon.example.com"
		serverURL = "https://mcp.example.com/mcp"
		ghTools   = "http://github-tools.koinon.svc:8080/mcp"
	)
	var (
		pool               *pgxpool.Pool
		svc                *passportmint.Service
		org, user, agent   string
		version, task, run string
		now                time.Time
	)
	exec := func(ctx context.Context, sql string, args ...any) {
		GinkgoHelper()
		_, err := pool.Exec(ctx, sql, args...)
		Expect(err).NotTo(HaveOccurred())
	}
	scan := func(ctx context.Context, sql string, args ...any) string {
		GinkgoHelper()
		var id uuid.UUID
		Expect(pool.QueryRow(ctx, sql, args...).Scan(&id)).To(Succeed())
		return id.String()
	}
	// newAgent makes an active agent with a version 7 and returns the agent and the version.
	newAgent := func(ctx context.Context, name string) (string, string) {
		GinkgoHelper()
		a := scan(ctx, `INSERT INTO agents (org_id, display_name, harness) VALUES ($1, $2, 'opencode') RETURNING id`, org, name)
		v := scan(ctx, `INSERT INTO agent_versions (org_id, agent_id, version, config) VALUES ($1, $2, 7, '{}') RETURNING id`, org, a)
		exec(ctx, `UPDATE agents SET status = 'active', active_version_id = $3, activated_at = now() WHERE org_id = $1 AND id = $2`, org, a, v)
		return a, v
	}
	// running moves the run to running, through starting, as koinon-agentd does.
	running := func(ctx context.Context) {
		GinkgoHelper()
		exec(ctx, `UPDATE runs SET state = 'starting', ready_at = NULL, owner_id = 'test-owner', lease_expires_at = now() + interval '1 minute' WHERE org_id = $1 AND id = $2`, org, run)
		exec(ctx, `UPDATE runs SET state = 'running' WHERE org_id = $1 AND id = $2`, org, run)
	}
	// ended moves the running run to the final state state.
	ended := func(ctx context.Context, state string) {
		GinkgoHelper()
		running(ctx)
		exec(ctx, `UPDATE runs SET state = $3, owner_id = NULL, lease_expires_at = NULL, finished_at = now() WHERE org_id = $1 AND id = $2`, org, run, state)
	}
	// approvalScope makes an approval scope of the agent forAgent, from an approval of the run, that expires at
	// expires and is revoked when revoked is set.
	approvalScope := func(ctx context.Context, forAgent string, expires string, revoked bool) string {
		GinkgoHelper()
		source := scan(ctx, `INSERT INTO approval_requests (org_id, task_id, run_id, agent_id, connector, tool, target, args_json, args_sha256, decision, status, expires_at)
			VALUES ($1, $2, $3, $4, 'github', 'merge', 'github:o/r', '{}', encode(sha256(convert_to('{}', 'UTF8')), 'hex'), 'ask', 'pending', now() + interval '1 day')
			RETURNING id`, org, task, run, agent)
		return scan(ctx, `INSERT INTO approval_scopes (org_id, agent_id, connector, tool, target, kind, expires_at, created_by, source_approval_id, revoked_at, revoked_by)
			VALUES ($1, $2, 'github', 'merge', 'github:o/r', 'agent', now() + $3::interval, $4, $5, CASE WHEN $6 THEN now() END, CASE WHEN $6 THEN $4::uuid END) RETURNING id`,
			org, forAgent, expires, user, source, revoked)
	}
	request := func(aud string) passportmint.MintRequest {
		return passportmint.MintRequest{Org: org, Agent: agent, Run: run, Audience: aud, Scope: "tools/call wiki.search"}
	}
	mints := func(ctx context.Context) int {
		GinkgoHelper()
		var n int
		Expect(pool.QueryRow(ctx, `SELECT count(*) FROM passport_mints`).Scan(&n)).To(Succeed())
		return n
	}

	BeforeEach(func(ctx SpecContext) {
		pool = pgtest.Start(ctx)
		kek := make([]byte, 32)
		_, _ = rand.Read(kek)
		keys, err := secretstore.NewKeyring(map[string][]byte{"kek-test": kek}, "kek-test")
		Expect(err).NotTo(HaveOccurred())
		o, u, _ := pgtest.NewOrg(ctx, pool)
		org, user = uuid.UUID(o.Bytes).String(), uuid.UUID(u.Bytes).String()
		agent, _ = newAgent(ctx, "reviewer")
		// The run has its own version 6, older than the active version 7, with a daily spend limit of $0.50.
		version = scan(ctx, `INSERT INTO agent_versions (org_id, agent_id, version, config) VALUES ($1, $2, 6, '{"limits":{"spendUSD":"0.50"}}') RETURNING id`, org, agent)
		task = scan(ctx, `INSERT INTO tasks (org_id, title, agent_id, created_by_kind, created_by_user_id) VALUES ($1, 't', $2, 'user', $3) RETURNING id`, org, agent, user)
		run = scan(ctx, `INSERT INTO runs (org_id, agent_id, agent_version_id, task_id, ready_at, max_tokens)
			VALUES ($1, $2, $3, $4, now(), 1000) RETURNING id`, org, agent, version, task)
		exec(ctx, `INSERT INTO mcp_servers (org_id, name, url) VALUES ($1, 'wiki', $2)`, org, serverURL)
		now = time.Now().Truncate(time.Second)
		svc, err = passportmint.New(passportmint.Config{
			DB: pool, Keys: keys, Issuer: issuer,
			Audiences: passportmint.Audiences{GitHubTools: ghTools},
			Now:       func() time.Time { return now },
		})
		Expect(err).NotTo(HaveOccurred())
	})

	It("returns the payload with the run, task and requester from koinon-api's records, and writes one mint row", func(ctx SpecContext) {
		m, err := svc.Mint(ctx, request(ghTools))
		Expect(err).NotTo(HaveOccurred())
		var top map[string]any
		Expect(json.Unmarshal(m.Payload, &top)).To(Succeed())
		Expect(top[project.Domain]).To(And(
			HaveKeyWithValue("run", run),
			HaveKeyWithValue("task", task),
			HaveKeyWithValue("agent_version", BeNumerically("==", 6)),
			HaveKeyWithValue("requested_by", map[string]any{"kind": "user", "id": user}),
		))

		var (
			jti, rowOrg, rowAgent, rowRun, aud string
			iat, exp                           time.Time
		)
		Expect(pool.QueryRow(ctx, `SELECT jti, org_id::text, agent_id::text, run_id::text, audience, issued_at, expires_at FROM passport_mints`).
			Scan(&jti, &rowOrg, &rowAgent, &rowRun, &aud, &iat, &exp)).To(Succeed())
		Expect(jti).To(Equal(top["jti"]))
		Expect([]string{rowOrg, rowAgent, rowRun, aud}).To(Equal([]string{org, agent, run, ghTools}))
		Expect(iat).To(BeTemporally("==", now))
		Expect(exp).To(BeTemporally("==", now.Add(300*time.Second)))
	})

	It("writes the internal IDs in the row also for an org's server, whose claims are pairwise", func(ctx SpecContext) {
		m, err := svc.Mint(ctx, request(serverURL))
		Expect(err).NotTo(HaveOccurred())
		Expect(string(m.Payload)).NotTo(ContainSubstring(run))
		var rowRun string
		Expect(pool.QueryRow(ctx, `SELECT run_id::text FROM passport_mints`).Scan(&rowRun)).To(Succeed())
		Expect(rowRun).To(Equal(run))
	})

	It("puts the called tool in the tool claim, for a tools/call passport only", func(ctx SpecContext) {
		r := request(ghTools)
		r.Scope, r.Tool = "tools/call", "create_issue"
		m, err := svc.Mint(ctx, r)
		Expect(err).NotTo(HaveOccurred())
		var top map[string]any
		Expect(json.Unmarshal(m.Payload, &top)).To(Succeed())
		Expect(top[project.Domain]).To(And(HaveKeyWithValue("scope", "tools/call"), HaveKeyWithValue("tool", "create_issue")))

		r.Scope, r.Tool = "tools/list", ""
		m, err = svc.Mint(ctx, r)
		Expect(err).NotTo(HaveOccurred())
		Expect(json.Unmarshal(m.Payload, &top)).To(Succeed())
		Expect(top[project.Domain]).NotTo(HaveKey("tool"))
	})

	// The mint row names the scope and the tool of the passport, so the passports of one tool can be listed (P2.6).
	It("writes the scope and the tool in the mint row, and no tool when the passport has none", func(ctx SpecContext) {
		r := request(ghTools)
		r.Scope, r.Tool = "tools/call", "create_issue"
		called, err := svc.Mint(ctx, r)
		Expect(err).NotTo(HaveOccurred())
		r.Scope, r.Tool = "tools/list", ""
		listed, err := svc.Mint(ctx, r)
		Expect(err).NotTo(HaveOccurred())

		var scope, tool pgtype.Text
		Expect(pool.QueryRow(ctx, `SELECT scope, tool FROM passport_mints WHERE jti = $1`, called.ID).Scan(&scope, &tool)).To(Succeed())
		Expect(scope).To(Equal(pgtype.Text{String: "tools/call", Valid: true}))
		Expect(tool).To(Equal(pgtype.Text{String: "create_issue", Valid: true}))
		Expect(pool.QueryRow(ctx, `SELECT scope, tool FROM passport_mints WHERE jti = $1`, listed.ID).Scan(&scope, &tool)).To(Succeed())
		Expect(scope).To(Equal(pgtype.Text{String: "tools/list", Valid: true}))
		Expect(tool.Valid).To(BeFalse(), "a passport with no tool has no tool in its row")
	})

	It("mints with no run for an actor that has none, with the agent's active version", func(ctx SpecContext) {
		r := request(ghTools)
		r.Run = ""
		m, err := svc.Mint(ctx, r)
		Expect(err).NotTo(HaveOccurred())
		var top map[string]any
		Expect(json.Unmarshal(m.Payload, &top)).To(Succeed())
		Expect(top[project.Domain]).NotTo(HaveKey("run"))
		Expect(top[project.Domain]).NotTo(HaveKey("task"))
		Expect(top[project.Domain]).To(HaveKeyWithValue("agent_version", BeNumerically("==", 7)))
		var runNull bool
		Expect(pool.QueryRow(ctx, `SELECT run_id IS NULL FROM passport_mints`).Scan(&runNull)).To(Succeed())
		Expect(runNull).To(BeTrue())
	})

	DescribeTable("refuses with a fixed reason, no payload and no mint row",
		func(ctx SpecContext, reason string, setup func(context.Context) passportmint.MintRequest) {
			r := setup(ctx)
			m, err := svc.Mint(ctx, r)
			Expect(err).To(MatchError(passportmint.ErrRefused))
			Expect(passportmint.Reason(err)).To(Equal(reason))
			Expect(m.Payload).To(BeNil())
			Expect(mints(ctx)).To(BeZero())
		},
		Entry("an archived agent", passportmint.AgentArchived, func(ctx context.Context) passportmint.MintRequest {
			exec(ctx, `UPDATE agents SET status = 'archived', archived_at = now() WHERE org_id = $1 AND id = $2`, org, agent)
			return request(ghTools)
		}),
		Entry("an agent that is not active yet", passportmint.AgentPaused, func(ctx context.Context) passportmint.MintRequest {
			exec(ctx, `UPDATE agents SET status = 'draft' WHERE org_id = $1 AND id = $2`, org, agent)
			return request(ghTools)
		}),
		Entry("a parked run", passportmint.AgentPaused, func(ctx context.Context) passportmint.MintRequest {
			running(ctx)
			exec(ctx, `UPDATE runs SET state = 'parked', park_reason = 'approval', parked_at = now(), owner_id = NULL, lease_expires_at = NULL WHERE org_id = $1 AND id = $2`, org, run)
			return request(ghTools)
		}),
		Entry("an org over its monthly cap", passportmint.OverBudget, func(ctx context.Context) passportmint.MintRequest {
			exec(ctx, `INSERT INTO org_budgets (org_id, monthly_cap, updated_by) VALUES ($1, 0.05, 'test')`, org)
			exec(ctx, `INSERT INTO spend_entries (org_id, agent_id, run_id, task_id, request_id, key_id, model,
				input_tokens, output_tokens, cost_usd, priced, occurred_at)
				VALUES ($1, $2, $3, $4, 'req-1', 'k-1', 'm', 10, 0, 0.10, true, now())`, org, agent, run, task)
			return request(ghTools)
		}),
		Entry("a run over its own spend limit", passportmint.OverBudget, func(ctx context.Context) passportmint.MintRequest {
			exec(ctx, `UPDATE runs SET max_spend_usd = 0.05 WHERE org_id = $1 AND id = $2`, org, run)
			exec(ctx, `INSERT INTO spend_entries (org_id, agent_id, run_id, task_id, request_id, key_id, model,
				input_tokens, output_tokens, cost_usd, priced, occurred_at)
				VALUES ($1, $2, $3, $4, 'req-1', 'k-1', 'm', 10, 0, 0.10, true, now())`, org, agent, run, task)
			return request(ghTools)
		}),
		Entry("an agent over the daily limit of its run's version", passportmint.OverBudget, func(ctx context.Context) passportmint.MintRequest {
			exec(ctx, `INSERT INTO spend_entries (org_id, agent_id, run_id, task_id, request_id, key_id, model,
				input_tokens, output_tokens, cost_usd, priced, occurred_at)
				VALUES ($1, $2, $3, $4, 'req-1', 'k-1', 'm', 10, 0, 0.60, true, now())`, org, agent, run, task)
			return request(ghTools)
		}),
		Entry("a run that failed", passportmint.RunEnded, func(ctx context.Context) passportmint.MintRequest {
			ended(ctx, "failed")
			return request(ghTools)
		}),
		Entry("a run that succeeded", passportmint.RunEnded, func(ctx context.Context) passportmint.MintRequest {
			ended(ctx, "succeeded")
			return request(ghTools)
		}),
		Entry("a run that was canceled", passportmint.RunEnded, func(ctx context.Context) passportmint.MintRequest {
			ended(ctx, "canceled")
			return request(ghTools)
		}),
		Entry("a revoked approval scope", passportmint.ScopeRevoked, func(ctx context.Context) passportmint.MintRequest {
			r := request(ghTools)
			r.ApprovalScope = approvalScope(ctx, agent, "1 hour", true)
			return r
		}),
		Entry("an expired approval scope", passportmint.ScopeRevoked, func(ctx context.Context) passportmint.MintRequest {
			r := request(ghTools)
			r.ApprovalScope = approvalScope(ctx, agent, "-1 second", false)
			return r
		}),
		Entry("an approval scope of another agent", passportmint.ScopeRevoked, func(ctx context.Context) passportmint.MintRequest {
			other, _ := newAgent(ctx, "other")
			r := request(ghTools)
			r.ApprovalScope = approvalScope(ctx, other, "1 hour", false)
			return r
		}),
		Entry("an unknown approval scope", passportmint.ScopeRevoked, func(context.Context) passportmint.MintRequest {
			r := request(ghTools)
			r.ApprovalScope = uuid.NewString()
			return r
		}),
		Entry("an unknown audience", passportmint.AudienceRefused, func(context.Context) passportmint.MintRequest {
			return request("https://evil.example.com/mcp")
		}),
	)

	It("mints under an approval scope that is live", func(ctx SpecContext) {
		r := request(ghTools)
		r.ApprovalScope = approvalScope(ctx, agent, "1 hour", false)
		_, err := svc.Mint(ctx, r)
		Expect(err).NotTo(HaveOccurred())
		Expect(mints(ctx)).To(Equal(1))
	})

	DescribeTable("refuses a request that names no actor of koinon-api's records, with no reason and no row",
		func(ctx SpecContext, mut func(*passportmint.MintRequest)) {
			r := request(ghTools)
			mut(&r)
			_, err := svc.Mint(ctx, r)
			Expect(err).To(MatchError(passportmint.ErrInvalidRequest))
			Expect(mints(ctx)).To(BeZero())
		},
		Entry("an unknown agent", func(r *passportmint.MintRequest) { r.Agent = uuid.NewString() }),
		Entry("an unknown run", func(r *passportmint.MintRequest) { r.Run = uuid.NewString() }),
		Entry("a run that is not a UUID", func(r *passportmint.MintRequest) { r.Run = "run-1" }),
		Entry("an approval scope that is not a UUID", func(r *passportmint.MintRequest) { r.ApprovalScope = "scope-1" }),
	)

	It("refuses a run of another agent of the org", func(ctx SpecContext) {
		other, _ := newAgent(ctx, "other")
		r := request(ghTools)
		r.Agent = other
		_, err := svc.Mint(ctx, r)
		Expect(err).To(MatchError(passportmint.ErrInvalidRequest))
		Expect(mints(ctx)).To(BeZero())
	})

	// The approval passport of the executor (ADR 0073 amendment 2026-12-14, D3): the request names the approval and
	// the hash of the arguments, and the token service reads the agent, the run and the decision from the row.
	Describe("an approval passport", func() {
		const args = `{"q":"x"}`
		var argsHash string
		BeforeEach(func(ctx SpecContext) {
			var h string
			Expect(pool.QueryRow(ctx, `SELECT encode(sha256(convert_to($1, 'UTF8')), 'hex')`, args).Scan(&h)).To(Succeed())
			argsHash = h
		})
		// approval makes an approved ask row of the run for tool search of the server wiki, and parks the run for it.
		approval := func(ctx context.Context) string {
			GinkgoHelper()
			id := scan(ctx, `INSERT INTO approval_requests (org_id, task_id, run_id, agent_id, connector, tool, target, args_json, args_sha256, decision, status, decided_by, decided_at, expires_at)
				VALUES ($1, $2, $3, $4, 'mcp', 'search', 'mcp:wiki', $5, $6, 'ask', 'approved', $7, now(), now() + interval '1 day') RETURNING id`,
				org, task, run, agent, args, argsHash, user)
			running(ctx)
			exec(ctx, `UPDATE runs SET state = 'parked', park_reason = 'approval', parked_at = now(), owner_id = NULL, lease_expires_at = NULL WHERE org_id = $1 AND id = $2`, org, run)
			return id
		}
		exe := func(id string) passportmint.MintRequest {
			return passportmint.MintRequest{Org: org, Audience: serverURL, Scope: "tools/call", Tool: "search", Approval: id, ArgsSHA256: argsHash}
		}
		koinon := func(m passportmint.Minted) map[string]any {
			GinkgoHelper()
			var top map[string]any
			Expect(json.Unmarshal(m.Payload, &top)).To(Succeed())
			return top
		}

		It("names the asking agent, the run of the row, the executor in act, and the decision", func(ctx SpecContext) {
			id := approval(ctx)
			m, err := svc.Mint(ctx, exe(id))
			Expect(err).NotTo(HaveOccurred())
			top := koinon(m)
			Expect(top).To(HaveKeyWithValue("act", map[string]any{"sub": "mcp-exec"}))
			k := top[project.Domain].(map[string]any)
			Expect(k).To(HaveKeyWithValue("tool", "search"))
			Expect(k).To(HaveKey("run"))
			Expect(k["run"]).NotTo(Equal(run), "pairwise on an org's server")
			Expect(k).To(HaveKey("approval"))
			a := k["approval"].(map[string]any)
			Expect(a).To(HaveKeyWithValue("decision", "ask"))
			Expect(a).To(HaveKeyWithValue("args_sha256", argsHash))
			Expect(a).NotTo(HaveKey("scope"))
			Expect(a["approvers"]).To(HaveLen(1))
			Expect(a["approvers"].([]any)[0]).NotTo(Equal(user), "pairwise on an org's server")
			Expect(top["sub"]).NotTo(ContainSubstring(agent))
			var rowAgent, rowRun string
			Expect(pool.QueryRow(ctx, `SELECT agent_id::text, run_id::text FROM passport_mints`).Scan(&rowAgent, &rowRun)).To(Succeed())
			Expect([]string{rowAgent, rowRun}).To(Equal([]string{agent, run}))
		})

		It("gives an allow decision under an approval scope no approvers, and the scope", func(ctx SpecContext) {
			id := approval(ctx)
			sc := approvalScope(ctx, agent, "1 day", false)
			exec(ctx, `UPDATE approval_requests SET decision = 'allow', decided_by = NULL, scope_id = $3 WHERE org_id = $1 AND id = $2`, org, id, sc)
			m, err := svc.Mint(ctx, exe(id))
			Expect(err).NotTo(HaveOccurred())
			a := koinon(m)[project.Domain].(map[string]any)["approval"].(map[string]any)
			Expect(a).To(HaveKeyWithValue("decision", "allow"))
			Expect(a).NotTo(HaveKey("approvers"))
			Expect(a["scope"]).To(And(HaveKeyWithValue("kind", "agent"), HaveKey("id"), HaveKey("exp")))
			Expect(a["scope"].(map[string]any)["id"]).NotTo(Equal(sc))

			exec(ctx, `UPDATE approval_scopes SET revoked_at = now(), revoked_by = $3 WHERE org_id = $1 AND id = $2`, org, sc, user)
			_, err = svc.Mint(ctx, exe(id))
			Expect(passportmint.Reason(err)).To(Equal(passportmint.ScopeRevoked))
		})

		DescribeTable("refuses with approval_refused, and writes no row",
			func(ctx SpecContext, mut func(ctx context.Context, id string, r *passportmint.MintRequest)) {
				id := approval(ctx)
				r := exe(id)
				mut(ctx, id, &r)
				_, err := svc.Mint(ctx, r)
				Expect(passportmint.Reason(err)).To(Equal(passportmint.ApprovalRefused))
				Expect(mints(ctx)).To(BeZero())
			},
			Entry("a call that already ran", func(ctx context.Context, id string, _ *passportmint.MintRequest) {
				exec(ctx, `UPDATE approval_requests SET status = 'executed', executed_at = now() WHERE org_id = $1 AND id = $2`, org, id)
			}),
			Entry("a request no one approved yet", func(ctx context.Context, id string, _ *passportmint.MintRequest) {
				exec(ctx, `UPDATE approval_requests SET status = 'pending', decided_by = NULL, decided_at = NULL WHERE org_id = $1 AND id = $2`, org, id)
			}),
			Entry("other arguments", func(_ context.Context, _ string, r *passportmint.MintRequest) {
				r.ArgsSHA256 = strings.Repeat("0", 64)
			}),
			Entry("another tool", func(_ context.Context, _ string, r *passportmint.MintRequest) { r.Tool = "delete" }),
			Entry("another server", func(ctx context.Context, _ string, r *passportmint.MintRequest) {
				exec(ctx, `INSERT INTO mcp_servers (org_id, name, url) VALUES ($1, 'tracker', 'https://tracker.example.com/mcp')`, org)
				r.Audience = "https://tracker.example.com/mcp"
			}),
			Entry("an approval that does not exist", func(_ context.Context, _ string, r *passportmint.MintRequest) {
				r.Approval = "11111111-2222-4333-8444-555555555555"
			}),
		)

		It("accepts the run parked for the approval, and refuses a run parked for its budget or ended", func(ctx SpecContext) {
			id := approval(ctx)
			_, err := svc.Mint(ctx, exe(id))
			Expect(err).NotTo(HaveOccurred())
			exec(ctx, `UPDATE runs SET park_reason = 'budget' WHERE org_id = $1 AND id = $2`, org, run)
			_, err = svc.Mint(ctx, exe(id))
			Expect(passportmint.Reason(err)).To(Equal(passportmint.AgentPaused))
			exec(ctx, `UPDATE runs SET state = 'canceled', park_reason = NULL, parked_at = NULL, finished_at = now() WHERE org_id = $1 AND id = $2`, org, run)
			_, err = svc.Mint(ctx, exe(id))
			Expect(passportmint.Reason(err)).To(Equal(passportmint.RunEnded))
		})

		It("refuses a request that names an agent, a run or a scope next to the approval", func(ctx SpecContext) {
			id := approval(ctx)
			for _, mut := range []func(*passportmint.MintRequest){
				func(r *passportmint.MintRequest) { r.Agent = agent },
				func(r *passportmint.MintRequest) { r.Run = run },
				func(r *passportmint.MintRequest) { r.ApprovalScope = "11111111-2222-4333-8444-555555555555" },
				func(r *passportmint.MintRequest) { r.Scope, r.Tool = "tools/list", "" },
				func(r *passportmint.MintRequest) { r.ArgsSHA256 = "" },
			} {
				r := exe(id)
				mut(&r)
				_, err := svc.Mint(ctx, r)
				Expect(err).To(MatchError(passportmint.ErrInvalidRequest))
			}
		})
	})

	// The discovery passport of the prober (ADR 0073 amendment 2026-12-14, D5.2): a fixed subject, no agent, run or
	// task, scope tools/list, for a server of the org only.
	Describe("a discovery passport", func() {
		disc := func(aud string) passportmint.MintRequest {
			return passportmint.MintRequest{Org: org, Audience: aud, Scope: "tools/list", Discovery: true}
		}

		It("names the fixed subject, pairwise for an org's server, and no agent, run or task", func(ctx SpecContext) {
			m, err := svc.Mint(ctx, disc(serverURL))
			Expect(err).NotTo(HaveOccurred())
			var top map[string]any
			Expect(json.Unmarshal(m.Payload, &top)).To(Succeed())
			Expect(top["sub"]).NotTo(BeEmpty())
			Expect(top["sub"]).NotTo(ContainSubstring("mcp-probe"), "pairwise on an org's server")
			k := top[project.Domain].(map[string]any)
			Expect(k).To(HaveKeyWithValue("scope", "tools/list"))
			Expect(k).To(HaveKey("org"))
			for _, absent := range []string{"agent", "run", "task", "requested_by", "tool", "approval", "agent_version"} {
				Expect(k).NotTo(HaveKey(absent))
			}
			var agentNull bool
			Expect(pool.QueryRow(ctx, `SELECT agent_id IS NULL AND run_id IS NULL FROM passport_mints WHERE jti = $1`, m.ID).Scan(&agentNull)).To(Succeed())
			Expect(agentNull).To(BeTrue())
			var rowScope string
			Expect(pool.QueryRow(ctx, `SELECT scope FROM passport_mints WHERE jti = $1 AND tool IS NULL`, m.ID).Scan(&rowScope)).To(Succeed())
			Expect(rowScope).To(Equal("tools/list"), "the row of a discovery passport names its scope and no tool")

			// The same subject for the same server, another for another server.
			m2, err := svc.Mint(ctx, disc(serverURL))
			Expect(err).NotTo(HaveOccurred())
			var top2 map[string]any
			Expect(json.Unmarshal(m2.Payload, &top2)).To(Succeed())
			Expect(top2["sub"]).To(Equal(top["sub"]))
		})

		It("is only for an org's server of the org", func(ctx SpecContext) {
			_, err := svc.Mint(ctx, disc(ghTools))
			Expect(passportmint.Reason(err)).To(Equal(passportmint.AudienceRefused))
			_, err = svc.Mint(ctx, disc("https://other.example.com/mcp"))
			Expect(passportmint.Reason(err)).To(Equal(passportmint.AudienceRefused))
			Expect(mints(ctx)).To(BeZero())
		})

		It("refuses a discovery request that names an agent, a run, a tool, an approval or another scope", func(ctx SpecContext) {
			for _, mut := range []func(*passportmint.MintRequest){
				func(r *passportmint.MintRequest) { r.Agent = agent },
				func(r *passportmint.MintRequest) { r.Run = run },
				func(r *passportmint.MintRequest) { r.Scope, r.Tool = "tools/call", "search" },
				func(r *passportmint.MintRequest) { r.Approval = "11111111-2222-4333-8444-555555555555" },
				func(r *passportmint.MintRequest) { r.ApprovalScope = "11111111-2222-4333-8444-555555555555" },
			} {
				r := disc(serverURL)
				mut(&r)
				_, err := svc.Mint(ctx, r)
				Expect(err).To(MatchError(passportmint.ErrInvalidRequest))
			}
		})
	})
})
