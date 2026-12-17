// SPDX-License-Identifier: Apache-2.0

package mcpsignin_test

import (
	"time"

	"github.com/modelcontextprotocol/go-sdk/oauthex"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/mcpsignin"
)

// The order of the MCP specification ("Client Registration"): a stored pre-registered client, then CIMD, then
// DCR. Client authentication is none or the client secret only (ADR 0096, amendment of 2026-12-09, A6.5).
var _ = Describe("the client identity of a sign-in", func() {
	const (
		issuer = "https://as.example.com"
		cimdID = "https://koinon.example.com/oauth/client-metadata.json"
	)
	admin := func(method string) *mcpsignin.Client {
		return &mcpsignin.Client{Issuer: issuer, Source: mcpsignin.SourceAdmin, ClientID: "entered", AuthMethod: method}
	}
	rsaClient := &mcpsignin.Client{
		Issuer: issuer, Source: mcpsignin.SourceAdmin, ClientID: "entered", AuthMethod: mcpsignin.AuthPrivateKeyJWT, AssertionKey: mcpsignin.AssertionKeyRSA,
	}
	// lost is an admin-entered client whose secret was cleared with a lost gateway key (ADR 0097, amendment of
	// 2026-12-17, item 6).
	lostAt := time.Date(2026, 12, 17, 0, 0, 0, 0, time.UTC)
	lost := func(issuerOf, method string) *mcpsignin.Client {
		c := admin(method)
		c.Issuer, c.SecretLostAt = issuerOf, &lostAt
		return c
	}
	dcr := &mcpsignin.Client{Issuer: issuer, Source: mcpsignin.SourceDCR, ClientID: "registered", AuthMethod: mcpsignin.AuthNone}

	DescribeTable("picks the identity",
		func(as oauthex.AuthServerMeta, stored *mcpsignin.Client, want mcpsignin.ClientChoice) {
			as.Issuer = issuer
			got, err := mcpsignin.ChooseClient(&as, stored, cimdID)
			Expect(err).NotTo(HaveOccurred())
			Expect(got).To(Equal(want))
		},
		Entry("an admin-entered client before CIMD",
			oauthex.AuthServerMeta{ClientIDMetadataDocumentSupported: true}, admin(mcpsignin.AuthClientSecretBasic),
			mcpsignin.ClientChoice{Kind: mcpsignin.ClientStored, ClientID: "entered", AuthMethod: mcpsignin.AuthClientSecretBasic}),
		Entry("client_secret_post when the server lists only that",
			oauthex.AuthServerMeta{TokenEndpointAuthMethodsSupported: []string{"private_key_jwt", "client_secret_post"}}, admin(mcpsignin.AuthClientSecretBasic),
			mcpsignin.ClientChoice{Kind: mcpsignin.ClientStored, ClientID: "entered", AuthMethod: mcpsignin.AuthClientSecretPost}),
		Entry("a private_key_jwt client with an RSA key at a server of RSA algorithms only (#1931)",
			oauthex.AuthServerMeta{TokenEndpointAuthMethodsSupported: []string{"private_key_jwt"}, TokenEndpointAuthSigningAlgValuesSupported: []string{"RS256", "PS256"}},
			rsaClient, mcpsignin.ClientChoice{Kind: mcpsignin.ClientStored, ClientID: "entered", AuthMethod: mcpsignin.AuthPrivateKeyJWT}),
		Entry("the client_secret_post that the admin chose, when the server accepts it (#1827)",
			oauthex.AuthServerMeta{TokenEndpointAuthMethodsSupported: []string{"client_secret_basic", "client_secret_post"}}, admin(mcpsignin.AuthClientSecretPost),
			mcpsignin.ClientChoice{Kind: mcpsignin.ClientStored, ClientID: "entered", AuthMethod: mcpsignin.AuthClientSecretPost}),
		Entry("client_secret_basic for a client_secret_post client when the server lists only basic (#1827)",
			oauthex.AuthServerMeta{TokenEndpointAuthMethodsSupported: []string{"client_secret_basic"}}, admin(mcpsignin.AuthClientSecretPost),
			mcpsignin.ClientChoice{Kind: mcpsignin.ClientStored, ClientID: "entered", AuthMethod: mcpsignin.AuthClientSecretBasic}),
		Entry("CIMD before a client registered by DCR",
			oauthex.AuthServerMeta{ClientIDMetadataDocumentSupported: true, RegistrationEndpoint: issuer + "/register"}, dcr,
			mcpsignin.ClientChoice{Kind: mcpsignin.ClientCIMD, ClientID: cimdID, AuthMethod: mcpsignin.AuthNone}),
		Entry("a client registered by DCR when the server has no CIMD",
			oauthex.AuthServerMeta{RegistrationEndpoint: issuer + "/register"}, dcr,
			mcpsignin.ClientChoice{Kind: mcpsignin.ClientStored, ClientID: "registered", AuthMethod: mcpsignin.AuthNone}),
		Entry("a new DCR registration when there is nothing else",
			oauthex.AuthServerMeta{RegistrationEndpoint: issuer + "/register"}, nil,
			mcpsignin.ClientChoice{Kind: mcpsignin.ClientRegister}),
		Entry("a lost mark on a client whose method has no secret: the mark does not refuse it (#1829)",
			oauthex.AuthServerMeta{TokenEndpointAuthMethodsSupported: []string{"private_key_jwt"}}, lost(issuer, mcpsignin.AuthPrivateKeyJWT),
			mcpsignin.ClientChoice{Kind: mcpsignin.ClientStored, ClientID: "entered", AuthMethod: mcpsignin.AuthPrivateKeyJWT}),
		Entry("private_key_jwt for a client that the admin entered with it (#1806)",
			oauthex.AuthServerMeta{TokenEndpointAuthMethodsSupported: []string{"client_secret_basic", "private_key_jwt"}}, admin(mcpsignin.AuthPrivateKeyJWT),
			mcpsignin.ClientChoice{Kind: mcpsignin.ClientStored, ClientID: "entered", AuthMethod: mcpsignin.AuthPrivateKeyJWT}),
		Entry("private_key_jwt when the server lists ES256 among its signing algorithms (#1806)",
			oauthex.AuthServerMeta{
				TokenEndpointAuthMethodsSupported:          []string{"private_key_jwt"},
				TokenEndpointAuthSigningAlgValuesSupported: []string{"RS256", "ES256"},
			}, admin(mcpsignin.AuthPrivateKeyJWT),
			mcpsignin.ClientChoice{Kind: mcpsignin.ClientStored, ClientID: "entered", AuthMethod: mcpsignin.AuthPrivateKeyJWT}),
	)

	DescribeTable("refuses",
		func(as oauthex.AuthServerMeta, stored *mcpsignin.Client, want error) {
			as.Issuer = issuer
			_, err := mcpsignin.ChooseClient(&as, stored, cimdID)
			Expect(err).To(MatchError(want))
		},
		Entry("a server that accepts only private_key_jwt for a confidential client",
			oauthex.AuthServerMeta{TokenEndpointAuthMethodsSupported: []string{"private_key_jwt"}}, admin(mcpsignin.AuthClientSecretBasic), mcpsignin.ErrNoClientAuth),
		Entry("a server that does not accept private_key_jwt for a private_key_jwt client (#1806)",
			oauthex.AuthServerMeta{TokenEndpointAuthMethodsSupported: []string{"client_secret_basic"}}, admin(mcpsignin.AuthPrivateKeyJWT), mcpsignin.ErrNoClientAuth),
		Entry("a server whose signing algorithms do not include ES256 (#1806)",
			oauthex.AuthServerMeta{
				TokenEndpointAuthMethodsSupported:          []string{"private_key_jwt"},
				TokenEndpointAuthSigningAlgValuesSupported: []string{"RS256"},
			}, admin(mcpsignin.AuthPrivateKeyJWT), mcpsignin.ErrAssertionAlg),
		Entry("a server whose signing algorithms include no RSA algorithm, for a client with an RSA key (#1931)",
			oauthex.AuthServerMeta{
				TokenEndpointAuthMethodsSupported:          []string{"private_key_jwt"},
				TokenEndpointAuthSigningAlgValuesSupported: []string{"ES256", "RS384"},
			}, rsaClient, mcpsignin.ErrAssertionAlg),
		Entry("a server that does not accept a public client",
			oauthex.AuthServerMeta{TokenEndpointAuthMethodsSupported: []string{"client_secret_basic"}}, admin(mcpsignin.AuthNone), mcpsignin.ErrNoClientAuth),
		Entry("an admin-entered client whose secret is lost with a lost gateway key (#1829)",
			oauthex.AuthServerMeta{}, lost(issuer, mcpsignin.AuthClientSecretBasic), mcpsignin.ErrClientSecretLost),
		Entry("a stored client of another issuer, before its lost secret (#1829)",
			oauthex.AuthServerMeta{}, lost("https://other.example.com", mcpsignin.AuthClientSecretBasic), mcpsignin.ErrClientIssuer),
		Entry("a stored client of another issuer",
			oauthex.AuthServerMeta{}, &mcpsignin.Client{Issuer: "https://other.example.com", ClientID: "x", AuthMethod: mcpsignin.AuthNone}, mcpsignin.ErrClientIssuer),
		Entry("a server with no CIMD and no DCR, and no stored client",
			oauthex.AuthServerMeta{}, nil, mcpsignin.ErrNoClientIdentity),
	)
})
