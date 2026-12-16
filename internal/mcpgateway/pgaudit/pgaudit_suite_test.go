// SPDX-License-Identifier: Apache-2.0

package pgaudit_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/onsi/gomega/gstruct"

	"github.com/stateracloud/koinon/internal/db/migrations"
	"github.com/stateracloud/koinon/internal/gateway"
	"github.com/stateracloud/koinon/internal/gateway/failkind"
	"github.com/stateracloud/koinon/internal/mcpgateway"
	"github.com/stateracloud/koinon/internal/mcpgateway/pgaudit"
	"github.com/stateracloud/koinon/internal/testing/pgtest"
)

func TestPGAudit(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "MCP gateway Postgres audit suite")
}

var _ = Describe("the Postgres audit writer", func() {
	var admin, restricted *pgxpool.Pool

	BeforeEach(func(ctx SpecContext) {
		admin = pgtest.Start(ctx)
		db := stdlib.OpenDBFromPool(admin)
		DeferCleanup(func() { _ = db.Close() })
		Expect(pgtest.EnsureRole(ctx, db, migrations.GatewayRole)).To(Succeed())
		ok, err := migrations.GrantGateway(ctx, db)
		Expect(err).NotTo(HaveOccurred())
		Expect(ok).To(BeTrue())
		ok, err = migrations.GrantGateway(ctx, db)
		Expect(err).NotTo(HaveOccurred(), "the grants are idempotent")
		Expect(ok).To(BeTrue())

		cfg, err := pgxpool.ParseConfig(admin.Config().ConnString())
		Expect(err).NotTo(HaveOccurred())
		cfg.AfterConnect = func(ctx context.Context, c *pgx.Conn) error {
			_, err := c.Exec(ctx, `SET ROLE `+migrations.GatewayRole)
			return err
		}
		restricted, err = pgxpool.NewWithConfig(ctx, cfg)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(restricted.Close)
	})

	It("inserts one row per call as the restricted role, with the fields and nothing else", func(ctx SpecContext) {
		w := pgaudit.New(restricted)
		Expect(w.Record(ctx, mcpgateway.AuditRow{
			Agent: gateway.AgentRef{Org: "acme", Name: "reader"}, Target: "alpha", Tool: "read_item",
			Outcome: mcpgateway.OutcomeRefusedGuard, Verdict: "withheld by the leak guard", CredKind: "static",
			RecipientKeyID: "gk-0123456789abcdef", Duration: 42 * time.Millisecond,
		})).To(Succeed())

		var org, agent, target, tool, outcome, verdict, kind, keyID string
		var ms int32
		Expect(admin.QueryRow(ctx, `SELECT org_slug, agent, target, tool, outcome, verdict, credential_kind, duration_ms, recipient_key_id FROM mcp_call_log`).
			Scan(&org, &agent, &target, &tool, &outcome, &verdict, &kind, &ms, &keyID)).To(Succeed())
		Expect([]any{org, agent, target, tool, outcome, verdict, kind, ms, keyID}).To(Equal(
			[]any{"acme", "reader", "alpha", "read_item", "refused_guard", "withheld by the leak guard", "static", int32(42), "gk-0123456789abcdef"}))

		var cols []string
		rows, err := admin.Query(ctx, `SELECT column_name FROM information_schema.columns WHERE table_name = 'mcp_call_log'`)
		Expect(err).NotTo(HaveOccurred())
		defer rows.Close()
		for rows.Next() {
			var c string
			Expect(rows.Scan(&c)).To(Succeed())
			cols = append(cols, c)
		}
		Expect(cols).To(ConsistOf("id", "created_at", "org_slug", "agent", "target", "tool", "outcome", "verdict", "credential_kind", "duration_ms", "recipient_key_id", "matches", "error_kind"),
			"the log has no column for an argument, a result or a token")
	})

	It("cuts a long verdict on a character boundary and refuses a made-up outcome", func(ctx SpecContext) {
		w := pgaudit.New(restricted)
		row := mcpgateway.AuditRow{Agent: gateway.AgentRef{Org: "acme", Name: "reader"}, Target: "alpha", Tool: "t", Outcome: mcpgateway.OutcomeOK}
		row.Verdict = strings.Repeat("é", 2000)
		Expect(w.Record(ctx, row)).To(Succeed())
		var n int
		Expect(admin.QueryRow(ctx, `SELECT length(verdict) FROM mcp_call_log`).Scan(&n)).To(Succeed())
		Expect(n).To(BeNumerically("<=", 1024))
		row.Outcome = "approved"
		Expect(w.Record(ctx, row)).NotTo(Succeed())
	})

	It("records a call that a changed agent card refused", func(ctx SpecContext) {
		w := pgaudit.New(restricted)
		row := mcpgateway.AuditRow{Agent: gateway.AgentRef{Org: "acme", Name: "reader"}, Target: "acme-agents", Tool: "send_task", Outcome: mcpgateway.OutcomeCardChanged, CredKind: "static"}
		Expect(w.Record(ctx, row)).To(Succeed())
		var got string
		Expect(admin.QueryRow(ctx, `SELECT outcome FROM mcp_call_log WHERE tool = 'send_task'`).Scan(&got)).To(Succeed())
		Expect(got).To(Equal("card_changed"))
	})

	// issue #1840: an upstream failure records its kind, from a fixed set; every other row has none.
	It("records the kind of an upstream failure and refuses a kind outside the set", func(ctx SpecContext) {
		w := pgaudit.New(restricted)
		row := mcpgateway.AuditRow{
			Agent: gateway.AgentRef{Org: "acme", Name: "reader"}, Target: "docs", Tool: "failing_search",
			Outcome: mcpgateway.OutcomeUpstreamError, ErrorKind: failkind.HTTP5xx, CredKind: "none",
		}
		Expect(w.Record(ctx, row)).To(Succeed())
		ok := mcpgateway.AuditRow{Agent: row.Agent, Target: "docs", Tool: "good_search", Outcome: mcpgateway.OutcomeOK, CredKind: "none"}
		Expect(w.Record(ctx, ok)).To(Succeed())
		got := map[string]string{}
		rows, err := admin.Query(ctx, `SELECT tool, error_kind FROM mcp_call_log WHERE tool IN ('failing_search', 'good_search')`)
		Expect(err).NotTo(HaveOccurred())
		defer rows.Close()
		for rows.Next() {
			var tool, kind string
			Expect(rows.Scan(&tool, &kind)).To(Succeed())
			got[tool] = kind
		}
		Expect(got).To(Equal(map[string]string{"failing_search": "http_5xx", "good_search": ""}))
		for _, k := range failkind.Kinds() {
			row.ErrorKind = k
			Expect(w.Record(ctx, row)).To(Succeed(), "kind %s", k)
		}
		row.ErrorKind = "connection refused by 10.0.0.1"
		Expect(w.Record(ctx, row)).NotTo(Succeed(), "the column holds a kind, never the text of an error")
	})

	It("records a call that a full cap on calls in flight refused", func(ctx SpecContext) {
		w := pgaudit.New(restricted)
		row := mcpgateway.AuditRow{Agent: gateway.AgentRef{Org: "acme", Name: "reader"}, Target: "docs", Tool: "busy_search", Outcome: mcpgateway.OutcomeRefusedBusy, CredKind: "none"}
		Expect(w.Record(ctx, row)).To(Succeed())
		var got string
		Expect(admin.QueryRow(ctx, `SELECT outcome FROM mcp_call_log WHERE tool = 'busy_search'`).Scan(&got)).To(Succeed())
		Expect(got).To(Equal("refused_busy"))
	})

	It("cuts a tool name the agent chose that is longer than the column allows", func(ctx SpecContext) {
		w := pgaudit.New(restricted)
		row := mcpgateway.AuditRow{
			Agent: gateway.AgentRef{Org: "acme", Name: "reader"}, Target: "alpha",
			Tool: strings.Repeat("t", 1000), Outcome: mcpgateway.OutcomeRefusedGrant,
		}
		Expect(w.Record(ctx, row)).To(Succeed())
		var n int
		Expect(admin.QueryRow(ctx, `SELECT max(length(tool)) FROM mcp_call_log`).Scan(&n)).To(Succeed())
		Expect(n).To(BeNumerically("<=", 256))
	})

	It("records the number of matches of a search, and no number for another call", func(ctx SpecContext) {
		w := pgaudit.New(restricted)
		n := 3
		Expect(w.Record(ctx, mcpgateway.AuditRow{Agent: gateway.AgentRef{Org: "acme", Name: "finder"}, Tool: mcpgateway.SearchToolsName, Outcome: mcpgateway.OutcomeOK, CredKind: "none", Matches: &n})).To(Succeed())
		Expect(w.Record(ctx, mcpgateway.AuditRow{Agent: gateway.AgentRef{Org: "acme", Name: "finder"}, Target: "docs", Tool: "read", Outcome: mcpgateway.OutcomeOK, CredKind: "none"})).To(Succeed())
		var search, other *int32
		var target string
		Expect(admin.QueryRow(ctx, `SELECT matches, target FROM mcp_call_log WHERE tool = 'search_tools'`).Scan(&search, &target)).To(Succeed())
		Expect(admin.QueryRow(ctx, `SELECT matches FROM mcp_call_log WHERE tool = 'read'`).Scan(&other)).To(Succeed())
		Expect(search).To(gstruct.PointTo(BeEquivalentTo(3)))
		Expect(target).To(BeEmpty())
		Expect(other).To(BeNil())
		_, err := admin.Exec(ctx, `INSERT INTO mcp_call_log (org_slug, agent, target, tool, outcome, credential_kind, duration_ms, matches) VALUES ('a', 'b', '', 'search_tools', 'ok', 'none', 0, -1)`)
		Expect(err).To(HaveOccurred(), "a negative number is refused")
	})

	It("cannot read, change or delete the log as the restricted role", func(ctx SpecContext) {
		_, err := restricted.Exec(ctx, `SELECT 1 FROM mcp_call_log`)
		Expect(err).To(HaveOccurred())
		_, err = restricted.Exec(ctx, `DELETE FROM mcp_call_log`)
		Expect(err).To(HaveOccurred())
	})

	It("records a row even when the call's context is already cancelled", func(ctx SpecContext) {
		w := pgaudit.New(restricted)
		cancelled, cancel := context.WithCancel(ctx)
		cancel()
		Expect(w.Record(cancelled, mcpgateway.AuditRow{Agent: gateway.AgentRef{Org: "acme", Name: "a"}, Target: "t", Tool: "x", Outcome: mcpgateway.OutcomeUpstreamError})).To(Succeed())
	})
})
