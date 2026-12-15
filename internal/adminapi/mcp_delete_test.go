// SPDX-License-Identifier: Apache-2.0

package adminapi_test

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"

	"github.com/jackc/pgx/v5/pgtype"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/adminapi"
	"github.com/stateracloud/koinon/internal/mcpsignin"
	"github.com/stateracloud/koinon/internal/services"
	"github.com/stateracloud/koinon/pricing"
)

// The delete of a server through the REST API revokes its sign-in first, as the delete in McpServerService does
// (ADR 0096 A4.1; issue #1805): one shared step in services.
var _ = Describe("DELETE /mcp-servers/{id} of a server with a sign-in", func() {
	It("revokes the sign-in before the delete, and keeps the warning of a revocation that the provider did not confirm", func(ctx SpecContext) {
		e := newEnv(ctx)
		flows := mcpsignin.NewFlows(mcpsignin.FlowConfig{DB: pool, Enabled: true, Log: slog.New(slog.NewTextHandler(GinkgoWriter, nil))})
		svc := services.New(pool, services.Options{Prices: pricing.Embedded(), MCP: e.mcp, SignIns: flows})
		api := adminapi.New(pool, e.catalog, e.tokens, slog.New(slog.NewTextHandler(GinkgoWriter, nil)), pricing.Embedded()).
			WithMCP(e.mcp).WithTriggers(svc).WithServerDeleter(svc)
		mux := http.NewServeMux()
		api.Mount(mux)
		srv := httptest.NewServer(mux)
		DeferCleanup(srv.Close)
		e.srv = srv

		code, raw := e.call(ctx, e.token, http.MethodPost, "/mcp-servers", map[string]any{"name": "files", "url": "https://mcp.example.com/mcp"})
		Expect(code).To(Equal(http.StatusCreated), string(raw))
		var server pgtype.UUID
		Expect(pool.QueryRow(ctx, `SELECT id FROM mcp_servers WHERE org_id = $1 AND name = 'files'`, e.org).Scan(&server)).To(Succeed())
		_, err := pool.Exec(ctx, `INSERT INTO mcp_sign_ins (org_id, owner_kind, owner_id, mcp_server_id, issuer, resource, status, client_id)
			VALUES ($1, 'org', $1, $2, 'https://as.example.com', 'https://mcp.example.com/mcp', 'needs_sign_in', 'koinon')`, e.org, server)
		Expect(err).NotTo(HaveOccurred())

		By("the server says that it asks each user to sign in (signInRequired)")
		_, err = pool.Exec(ctx, `UPDATE mcp_servers SET sign_in_required = true WHERE org_id = $1 AND id = $2`, e.org, server)
		Expect(err).NotTo(HaveOccurred())
		code, raw = e.call(ctx, e.token, http.MethodGet, "/mcp-servers/"+server.String(), nil)
		Expect(code).To(Equal(http.StatusOK), string(raw))
		var got struct {
			SignInRequired *bool `json:"signInRequired"`
		}
		Expect(json.Unmarshal(raw, &got)).To(Succeed())
		Expect(got.SignInRequired).To(HaveValue(BeTrue()))

		By("the delete answers the warning of the revocation that the provider did not confirm")
		code, raw = e.call(ctx, e.token, http.MethodDelete, "/mcp-servers/"+server.String(), nil)
		Expect(code).To(Equal(http.StatusOK), string(raw))
		var del struct {
			RevocationWarning struct {
				ServerName, Issuer, IssuerHost, Reason, Text string
			} `json:"revocationWarning"`
		}
		Expect(json.Unmarshal(raw, &del)).To(Succeed())
		Expect(del.RevocationWarning.ServerName).To(Equal("files"))
		Expect(del.RevocationWarning.IssuerHost).To(Equal("as.example.com"))
		Expect(del.RevocationWarning.Text).To(Equal(mcpsignin.WarningText("https://as.example.com")))
		var warnings, revoked int
		Expect(pool.QueryRow(ctx, `SELECT count(*) FROM mcp_sign_in_revocation_warnings WHERE org_id = $1 AND server_name = 'files'`, e.org).
			Scan(&warnings)).To(Succeed())
		Expect(warnings).To(Equal(1), "the revocation ran, and its warning names the server (no gateway in this spec)")
		Expect(pool.QueryRow(ctx, `SELECT count(*) FROM audit_events WHERE org_id = $1 AND action = 'mcp_sign_in.revocation_failed'`, e.org).
			Scan(&revoked)).To(Succeed())
		Expect(revoked).To(Equal(1))
	})
})
