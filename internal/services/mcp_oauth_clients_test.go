// SPDX-License-Identifier: Apache-2.0

package services

import (
	"context"

	"github.com/modelcontextprotocol/go-sdk/oauthex"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/auth"
	"github.com/stateracloud/koinon/internal/db/store"
	mcpserverv1alpha1 "github.com/stateracloud/koinon/internal/gen/koinon/mcpserver/v1alpha1"
	"github.com/stateracloud/koinon/internal/mcpsignin"
	"github.com/stateracloud/koinon/internal/testing/pgtest"
	"github.com/stateracloud/koinon/internal/testing/testenv"
)

// fakeDiscovery answers a discovery with a fixed authorization server, or a fixed error.
type fakeDiscovery struct {
	as   oauthex.AuthServerMeta
	err  error
	seen *[]string
}

func (f fakeDiscovery) DiscoverServer(_ context.Context, serverURL string) (mcpsignin.Discovery, error) {
	*f.seen = append(*f.seen, serverURL)
	if f.err != nil {
		return mcpsignin.Discovery{}, f.err
	}
	as := f.as
	return mcpsignin.Discovery{ServerURL: serverURL, Issuer: as.Issuer, AuthServer: &as}, nil
}

// DiscoverOAuthClient tells the Servers page how a sign-in would identify Koinon to the authorization server of
// a server, and so when an admin must enter a client (#1827). The order is mcpsignin.ChooseClient's.
var _ = Describe("McpOAuthClientService.DiscoverOAuthClient", func() {
	const (
		issuer = "https://as.example.com"
		server = "https://mcp.example.com/mcp"
		cimdID = "https://koinon.example.com/oauth/client-metadata.json"
	)
	var (
		s     *Server
		who   *auth.Principal
		orgID string
		seen  []string
	)
	BeforeEach(func(ctx SpecContext) {
		testenv.Require(testenv.Docker)
		pool := pgtest.StartTemplate(ctx).NewDB(ctx)
		org, user, _ := pgtest.NewOrg(ctx, pool)
		s = &Server{pool: pool, q: store.New(pool), oauthClients: mcpsignin.NewClients(pool, nil), cimdClientID: cimdID}
		who = &auth.Principal{UserID: user, Memberships: []auth.Membership{{OrgID: org, Role: store.OrgRoleAdmin}}}
		orgID = org.String()
		seen = nil
	})
	// rctx is the spec's context with the admin's principal.
	rctx := func(ctx SpecContext) context.Context { return auth.WithPrincipal(context.Context(ctx), who) }
	discover := func(ctx SpecContext, as oauthex.AuthServerMeta, err error) *mcpserverv1alpha1.DiscoverOAuthClientResponse {
		GinkgoHelper()
		as.Issuer = issuer
		s.signInDiscovery = fakeDiscovery{as: as, err: err, seen: &seen}
		res, rerr := s.DiscoverOAuthClient(rctx(ctx), &mcpserverv1alpha1.DiscoverOAuthClientRequest{OrgId: orgID, ServerUrl: server})
		Expect(rerr).NotTo(HaveOccurred())
		Expect(seen).To(Equal([]string{server}))
		seen = nil
		return res
	}

	It("says an admin must enter a client when the server has neither CIMD nor DCR, and names the issuer", func(ctx SpecContext) {
		res := discover(ctx, oauthex.AuthServerMeta{}, nil)
		Expect(res.GetIssuer()).To(Equal(issuer))
		Expect(res.GetIdentity()).To(Equal(mcpserverv1alpha1.SignInClientIdentity_SIGN_IN_CLIENT_IDENTITY_NEEDS_CLIENT))
		Expect(res.GetReason()).To(ContainSubstring("enter a client"))
		Expect(res.GetClient()).To(BeNil())
	})

	It("names the entered client of the issuer, then CIMD, then DCR", func(ctx SpecContext) {
		Expect(discover(ctx, oauthex.AuthServerMeta{ClientIDMetadataDocumentSupported: true}, nil).GetIdentity()).
			To(Equal(mcpserverv1alpha1.SignInClientIdentity_SIGN_IN_CLIENT_IDENTITY_CIMD))
		Expect(discover(ctx, oauthex.AuthServerMeta{RegistrationEndpoint: issuer + "/register"}, nil).GetIdentity()).
			To(Equal(mcpserverv1alpha1.SignInClientIdentity_SIGN_IN_CLIENT_IDENTITY_DCR))

		_, err := s.CreateOAuthClient(rctx(ctx), &mcpserverv1alpha1.CreateOAuthClientRequest{OrgId: orgID, Issuer: issuer, ClientId: "entered"})
		Expect(err).NotTo(HaveOccurred())
		res := discover(ctx, oauthex.AuthServerMeta{ClientIDMetadataDocumentSupported: true}, nil)
		Expect(res.GetIdentity()).To(Equal(mcpserverv1alpha1.SignInClientIdentity_SIGN_IN_CLIENT_IDENTITY_ENTERED))
		Expect(res.GetClient().GetClientId()).To(Equal("entered"))
	})

	It("says why when the server accepts no client authentication that Koinon uses", func(ctx SpecContext) {
		_, err := s.CreateOAuthClient(rctx(ctx), &mcpserverv1alpha1.CreateOAuthClientRequest{OrgId: orgID, Issuer: issuer, ClientId: "entered"})
		Expect(err).NotTo(HaveOccurred())
		res := discover(ctx, oauthex.AuthServerMeta{TokenEndpointAuthMethodsSupported: []string{"private_key_jwt"}}, nil)
		Expect(res.GetIdentity()).To(Equal(mcpserverv1alpha1.SignInClientIdentity_SIGN_IN_CLIENT_IDENTITY_NO_CLIENT_AUTH))
		Expect(res.GetReason()).To(Equal(mcpsignin.ErrNoClientAuth.Error()))
	})

	It("gives the fixed reason of a failed discovery", func(ctx SpecContext) {
		res := discover(ctx, oauthex.AuthServerMeta{}, mcpsignin.ErrNoResourceMetadata)
		Expect(res.GetIdentity()).To(Equal(mcpserverv1alpha1.SignInClientIdentity_SIGN_IN_CLIENT_IDENTITY_UNKNOWN))
		Expect(res.GetReason()).To(Equal(mcpsignin.ErrNoResourceMetadata.Error()))
		Expect(res.GetIssuer()).To(BeEmpty())
	})
})
