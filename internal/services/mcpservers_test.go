// SPDX-License-Identifier: Apache-2.0

package services

import (
	"context"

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

// noGateway is a sign-in listener that must not be called.
type noGateway struct{}

func (noGateway) Redeem(context.Context, signinroute.RedeemRequest) (signinroute.RedeemResponse, error) {
	panic("the gateway is called while MCP sign-in is off")
}

func (noGateway) Register(context.Context, signinroute.RegisterRequest) (signinroute.RegisterResponse, error) {
	panic("the gateway is called while MCP sign-in is off")
}
