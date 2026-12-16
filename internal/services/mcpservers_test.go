// SPDX-License-Identifier: Apache-2.0

package services

import (
	"context"

	"github.com/jackc/pgx/v5/pgtype"

	connect "connectrpc.com/connect/v2"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/auth"
	"github.com/stateracloud/koinon/internal/catalog"
	"github.com/stateracloud/koinon/internal/db/store"
	"github.com/stateracloud/koinon/internal/gateway/signinroute"
	mcpserverv1alpha1 "github.com/stateracloud/koinon/internal/gen/koinon/mcpserver/v1alpha1"
	"github.com/stateracloud/koinon/internal/mcpservers"
	"github.com/stateracloud/koinon/internal/mcpservers/mcpserverstest"
	"github.com/stateracloud/koinon/internal/mcpsignin"
	"github.com/stateracloud/koinon/internal/secretstore/secretstoretest"
	"github.com/stateracloud/koinon/internal/testing/pgtest"
	"github.com/stateracloud/koinon/internal/testing/testenv"
)

// The Connect handlers of McpServerService carry "show new tools before review" (#1333, ADR 0125
// decision 4) in CreateServer, UpdateServer and the Server message.
var _ = Describe("McpServerService show_unreviewed_tools", func() {
	It("sets it at create, keeps it on a patch that leaves it unset, turns it off, and lists it", func(ctx SpecContext) {
		testenv.Require(testenv.Docker)
		pool := pgtest.StartTemplate(ctx).NewDB(ctx)
		org, user, _ := pgtest.NewOrg(ctx, pool)
		s := &Server{pool: pool, q: store.New(pool), mcp: mcpservers.New(pool, nil).WithURLPolicy(catalog.URLPolicy{Namespace: "koinon", Resolver: pgtest.PublicResolver}).WithRecipient(mcpserverstest.NewRecipient(ctx, pool))}
		rctx := auth.WithPrincipal(context.Context(ctx), &auth.Principal{UserID: user, Memberships: []auth.Membership{{OrgID: org, Role: store.OrgRoleOwner}}})
		orgID := org.String()

		plain, err := s.CreateServer(rctx, &mcpserverv1alpha1.CreateServerRequest{OrgId: orgID, Name: "plain", Url: "https://plain.example.com/mcp"})
		Expect(err).NotTo(HaveOccurred())
		Expect(plain.GetServer().GetShowUnreviewedTools()).To(BeFalse(), "off by default")
		created, err := s.CreateServer(rctx, &mcpserverv1alpha1.CreateServerRequest{OrgId: orgID, Name: "trusted", Url: "https://trusted.example.com/mcp", ShowUnreviewedTools: true})
		Expect(err).NotTo(HaveOccurred())
		Expect(created.GetServer().GetShowUnreviewedTools()).To(BeTrue())
		id := created.GetServer().GetId()

		url := "https://trusted2.example.com/mcp"
		kept, err := s.UpdateServer(rctx, &mcpserverv1alpha1.UpdateServerRequest{OrgId: orgID, ServerId: id, Url: &url})
		Expect(err).NotTo(HaveOccurred())
		Expect(kept.GetServer().GetShowUnreviewedTools()).To(BeTrue(), "unset keeps it")
		off := false
		updated, err := s.UpdateServer(rctx, &mcpserverv1alpha1.UpdateServerRequest{OrgId: orgID, ServerId: id, ShowUnreviewedTools: &off})
		Expect(err).NotTo(HaveOccurred())
		Expect(updated.GetServer().GetShowUnreviewedTools()).To(BeFalse())
		on := true
		_, err = s.UpdateServer(rctx, &mcpserverv1alpha1.UpdateServerRequest{OrgId: orgID, ServerId: plain.GetServer().GetId(), ShowUnreviewedTools: &on})
		Expect(err).NotTo(HaveOccurred())

		list, err := s.ListServers(rctx, &mcpserverv1alpha1.ListServersRequest{OrgId: orgID})
		Expect(err).NotTo(HaveOccurred())
		shown := map[string]bool{}
		for _, srv := range list.GetServers() {
			shown[srv.GetName()] = srv.GetShowUnreviewedTools()
		}
		Expect(shown).To(Equal(map[string]bool{"plain": true, "trusted": false}))
	})
})

// StartSignIn stays off until slice 9 of #237 (issue #1799): it is refused as an OAuth MCP server is refused at
// add, and it stores no flow.
var _ = Describe("McpServerService StartSignIn", func() {
	It("is refused while MCP sign-in is off, as an OAuth server is refused at add", func(ctx SpecContext) {
		testenv.Require(testenv.Docker)
		pool := pgtest.StartTemplate(ctx).NewDB(ctx)
		org, user, _ := pgtest.NewOrg(ctx, pool)
		s := &Server{pool: pool, q: store.New(pool), mcp: mcpservers.New(pool, nil).WithURLPolicy(catalog.URLPolicy{Namespace: "koinon", Resolver: pgtest.PublicResolver}).WithRecipient(mcpserverstest.NewRecipient(ctx, pool))}
		s.signIns = mcpsignin.NewFlows(mcpsignin.FlowConfig{DB: pool, Gateway: noGateway{}, KEK: secretstoretest.Keyring(), Recipient: mcpserverstest.NewRecipient(ctx, pool)})
		rctx := auth.WithPrincipal(context.Context(ctx), &auth.Principal{UserID: user, Memberships: []auth.Membership{{OrgID: org, Role: store.OrgRoleOwner}}})
		created, err := s.CreateServer(rctx, &mcpserverv1alpha1.CreateServerRequest{OrgId: org.String(), Name: "files", Url: "https://files.example.com/mcp"})
		Expect(err).NotTo(HaveOccurred())

		_, err = s.StartSignIn(rctx, &mcpserverv1alpha1.StartSignInRequest{OrgId: org.String(), ServerId: created.GetServer().GetId()})
		Expect(connect.CodeOf(err)).To(Equal(connect.CodeInvalidArgument))
		Expect(err).To(MatchError(ContainSubstring(mcpservers.OAuthMessage)))
		var flows int
		Expect(pool.QueryRow(ctx, `SELECT count(*) FROM mcp_sign_in_flows`).Scan(&flows)).To(Succeed())
		Expect(flows).To(BeZero())
	})
})

// A server that a Secret declares cannot be deleted; the refused delete must not cost it its sign-in (ADR 0096 A4.1,
// issue #1803).
var _ = Describe("McpServerService DeleteServer with a sign-in", func() {
	It("keeps the sign-in of a server whose delete is refused, and asks no gateway to revoke", func(ctx SpecContext) {
		testenv.Require(testenv.Docker)
		pool := pgtest.StartTemplate(ctx).NewDB(ctx)
		org, user, _ := pgtest.NewOrg(ctx, pool)
		s := &Server{pool: pool, q: store.New(pool), mcp: mcpservers.New(pool, nil)}
		s.signIns = mcpsignin.NewFlows(mcpsignin.FlowConfig{DB: pool, Gateway: noGateway{}})
		var server pgtype.UUID
		Expect(pool.QueryRow(ctx, `INSERT INTO mcp_servers (org_id, name, url, source, managed_by_secret)
			VALUES ($1, 'declared', 'https://files.example.com/mcp', 'secret', 'files-secret') RETURNING id`, org).Scan(&server)).To(Succeed())
		_, err := pool.Exec(ctx, `INSERT INTO mcp_sign_ins (org_id, owner_kind, owner_id, mcp_server_id, issuer, resource, status, client_id)
			VALUES ($1, 'org', $1, $2, 'https://as.example.com', 'https://files.example.com/mcp', 'needs_sign_in', 'koinon-test-client')`, org, server)
		Expect(err).NotTo(HaveOccurred())
		rctx := auth.WithPrincipal(context.Context(ctx), &auth.Principal{UserID: user, Memberships: []auth.Membership{{OrgID: org, Role: store.OrgRoleOwner}}})

		_, err = s.DeleteServer(rctx, &mcpserverv1alpha1.DeleteServerRequest{OrgId: org.String(), ServerId: server.String()})
		Expect(connect.CodeOf(err)).To(Equal(connect.CodeFailedPrecondition))
		var status string
		Expect(pool.QueryRow(ctx, `SELECT status FROM mcp_sign_ins WHERE org_id = $1`, org).Scan(&status)).To(Succeed())
		Expect(status).To(Equal("needs_sign_in"), "the sign-in is not revoked")
	})
})

// The answers of RevokeSignIn and DeleteServer carry the warning of a revocation that the authorization server did not
// confirm (ADR 0096 A4.3, issue #1803).
var _ = Describe("McpServerService revocation warnings", func() {
	It("returns the warning with the provider in the answer of RevokeSignIn and of DeleteServer", func(ctx SpecContext) {
		testenv.Require(testenv.Docker)
		pool := pgtest.StartTemplate(ctx).NewDB(ctx)
		org, user, _ := pgtest.NewOrg(ctx, pool)
		s := &Server{pool: pool, q: store.New(pool), mcp: mcpservers.New(pool, nil)}
		s.signIns = mcpsignin.NewFlows(mcpsignin.FlowConfig{DB: pool, Gateway: noEndpointGateway{}})
		rctx := auth.WithPrincipal(context.Context(ctx), &auth.Principal{UserID: user, Memberships: []auth.Membership{{OrgID: org, Role: store.OrgRoleOwner}}})
		signIn := func(name string) (server, id pgtype.UUID) {
			GinkgoHelper()
			Expect(pool.QueryRow(ctx, `INSERT INTO mcp_servers (org_id, name, url) VALUES ($1, $2, 'https://files.example.com/'||$2) RETURNING id`, org, name).Scan(&server)).To(Succeed())
			Expect(pool.QueryRow(ctx, `INSERT INTO mcp_sign_ins (org_id, owner_kind, owner_id, mcp_server_id, issuer, resource, status, client_id)
				VALUES ($1, 'org', $1, $2, 'https://as.example.com', 'https://files.example.com/'||$3, 'needs_sign_in', 'koinon-test-client') RETURNING id`, org, server, name).Scan(&id)).To(Succeed())
			return server, id
		}
		want := "Koinon deleted its copy of this sign-in, but https://as.example.com did not confirm the revocation. Revoke Koinon's access at https://as.example.com by hand."

		_, id := signIn("files")
		res, err := s.RevokeSignIn(rctx, &mcpserverv1alpha1.RevokeSignInRequest{OrgId: org.String(), SignInId: id.String()})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.GetRevocationWarning().GetText()).To(Equal(want))
		Expect(res.GetRevocationWarning().GetReason()).To(Equal("no_endpoint"))
		Expect(res.GetRevocationWarning().GetServerName()).To(Equal("files"))

		server, _ := signIn("docs")
		del, err := s.DeleteServer(rctx, &mcpserverv1alpha1.DeleteServerRequest{OrgId: org.String(), ServerId: server.String()})
		Expect(err).NotTo(HaveOccurred())
		Expect(del.GetRevocationWarning().GetText()).To(Equal(want))
		Expect(del.GetRevocationWarning().GetIssuerHost()).To(Equal("as.example.com"))

		list, err := s.ListSignIns(rctx, &mcpserverv1alpha1.ListSignInsRequest{OrgId: org.String()})
		Expect(err).NotTo(HaveOccurred())
		Expect(list.GetSignIns()).To(BeEmpty())
		Expect(list.GetRevocationWarnings()).To(HaveLen(2))
	})
})

// noEndpointGateway answers each revocation as an authorization server with no revocation endpoint.
type noEndpointGateway struct{ noGateway }

func (noEndpointGateway) Revoke(context.Context, signinroute.RevokeRequest) (signinroute.RevokeResponse, error) {
	return signinroute.RevokeResponse{Result: signinroute.RevokeNoEndpoint}, nil
}

// noGateway is a sign-in listener that must not be called.
type noGateway struct{}

func (noGateway) Redeem(context.Context, signinroute.RedeemRequest) (signinroute.RedeemResponse, error) {
	panic("the gateway is called while MCP sign-in is off")
}

func (noGateway) Register(context.Context, signinroute.RegisterRequest) (signinroute.RegisterResponse, error) {
	panic("the gateway is called while MCP sign-in is off")
}

func (noGateway) Revoke(context.Context, signinroute.RevokeRequest) (signinroute.RevokeResponse, error) {
	panic("the gateway is called while MCP sign-in is off")
}

func (noGateway) Deregister(context.Context, signinroute.DeregisterRequest) (signinroute.DeregisterResponse, error) {
	panic("the gateway is called while MCP sign-in is off")
}
