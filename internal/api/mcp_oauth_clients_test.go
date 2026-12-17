// SPDX-License-Identifier: Apache-2.0

package api_test

import (
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"time"

	connect "connectrpc.com/connect/v2"
	"github.com/jackc/pgx/v5"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/stateracloud/koinon/internal/apiassembly"
	"github.com/stateracloud/koinon/internal/db/store"
	"github.com/stateracloud/koinon/internal/gatewaykeys"
	mcpserverv1alpha1 "github.com/stateracloud/koinon/internal/gen/koinon/mcpserver/v1alpha1"
	"github.com/stateracloud/koinon/internal/jws"
	"github.com/stateracloud/koinon/internal/mcpsignin"
	"github.com/stateracloud/koinon/internal/passportkeys"
	"github.com/stateracloud/koinon/internal/secretstore"
)

// The OAuth clients that an org admin enters for MCP sign-in (#1827; ADR 0096, amendment of 2026-12-09, A6.3 and
// A6.5). koinon-api seals the secret to the active gateway key in the request that saves it, and no call returns
// it.
var _ = Describe("McpOAuthClientService", func() {
	const (
		issuer  = "https://as.example.com"
		secret  = "koinon_test_not-a-real-client-secret"
		rotated = "koinon_test_not-a-real-rotated-secret"
	)
	var (
		e       *env
		keys    *gatewaykeys.PublicKeys
		gk      *secretstore.RecipientKey
		org     string
		admin   *client
		member  *client
		noValue = func(m proto.Message) {
			GinkgoHelper()
			b, err := protojson.Marshal(m)
			Expect(err).NotTo(HaveOccurred())
			Expect(string(b)).NotTo(ContainSubstring(secret))
			Expect(string(b)).NotTo(ContainSubstring(rotated))
		}
	)
	BeforeEach(func(ctx SpecContext) {
		keys = &gatewaykeys.PublicKeys{}
		e = newEnv(ctx, envOptions{settings: func(s *apiassembly.Settings) {
			s.MCPRecipient, s.PublicURL = keys, "https://koinon.example.test"
		}})
		var err error
		gk, err = secretstore.GenerateRecipientKey(secretstore.DefaultRecipientSuite())
		Expect(err).NotTo(HaveOccurred())
		Expect(gatewaykeys.Insert(ctx, e.pool, gk.Public())).To(Succeed())
		_, err = gatewaykeys.Move(ctx, e.pool, gk.ID(), gatewaykeys.Pending, gatewaykeys.Active)
		Expect(err).NotTo(HaveOccurred())
		Expect(keys.Refresh(ctx, e.pool)).To(Succeed())
		org, _ = e.newTeamOrg(ctx)
		admin = e.userIn(ctx, org, store.OrgRoleAdmin)
		member = e.userIn(ctx, org, store.OrgRoleMember)
	})

	// stored reads the sealed secret of a client as the database owner.
	stored := func(ctx SpecContext, id string) (keyID string, plain string) {
		GinkgoHelper()
		var raw []byte
		Expect(e.pool.QueryRow(ctx, `SELECT client_secret FROM mcp_oauth_clients WHERE org_id = $1 AND id = $2`, org, id).Scan(&raw)).To(Succeed())
		Expect(string(raw)).NotTo(ContainSubstring(secret))
		var env secretstore.EnvelopeV2
		Expect(json.Unmarshal(raw, &env)).To(Succeed())
		got, err := gk.Open(mcpsignin.ClientSecretBinding(org, id), env)
		Expect(err).NotTo(HaveOccurred())
		return env.RecipientKeyID, string(got)
	}
	count := func(ctx SpecContext) int {
		GinkgoHelper()
		var n int
		Expect(e.pool.QueryRow(ctx, `SELECT count(*) FROM mcp_oauth_clients WHERE org_id = $1`, org).Scan(&n)).To(Succeed())
		return n
	}

	It("lets an admin create, list, replace and delete a client: sealed to the active gateway key, never returned, audited", func(ctx SpecContext) {
		created, err := admin.oauthClients.CreateOAuthClient(ctx, &mcpserverv1alpha1.CreateOAuthClientRequest{
			OrgId: org, Issuer: issuer, ClientId: "koinon", Auth: mcpserverv1alpha1.ClientAuthMethod_CLIENT_AUTH_METHOD_CLIENT_SECRET_BASIC, ClientSecret: secret,
		})
		Expect(err).NotTo(HaveOccurred())
		noValue(created)
		c := created.GetClient()
		Expect(c.GetIssuer()).To(Equal(issuer))
		Expect(c.GetSource()).To(Equal("admin"))
		Expect(c.GetSecretSet()).To(BeTrue())
		Expect(c.GetAuth()).To(Equal(mcpserverv1alpha1.ClientAuthMethod_CLIENT_AUTH_METHOD_CLIENT_SECRET_BASIC))
		keyID, plain := stored(ctx, c.GetId())
		Expect(keyID).To(Equal(gk.ID()), "sealed to the active gateway key")
		Expect(plain).To(Equal(secret))

		listed, err := admin.oauthClients.ListOAuthClients(ctx, &mcpserverv1alpha1.ListOAuthClientsRequest{OrgId: org})
		Expect(err).NotTo(HaveOccurred())
		noValue(listed)
		Expect(listed.GetClients()).To(HaveLen(1))
		Expect(listed.GetClients()[0].GetSecretSet()).To(BeTrue())

		kept, err := admin.oauthClients.ReplaceOAuthClient(ctx, &mcpserverv1alpha1.ReplaceOAuthClientRequest{
			OrgId: org, Id: c.GetId(), ClientId: "koinon-2", Auth: mcpserverv1alpha1.ClientAuthMethod_CLIENT_AUTH_METHOD_CLIENT_SECRET_POST,
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(kept.GetClient().GetClientId()).To(Equal("koinon-2"))
		Expect(kept.GetClient().GetAuth()).To(Equal(mcpserverv1alpha1.ClientAuthMethod_CLIENT_AUTH_METHOD_CLIENT_SECRET_POST))
		_, plain = stored(ctx, c.GetId())
		Expect(plain).To(Equal(secret), "an empty secret keeps the stored one")

		replaced, err := admin.oauthClients.ReplaceOAuthClient(ctx, &mcpserverv1alpha1.ReplaceOAuthClientRequest{
			OrgId: org, Id: c.GetId(), ClientId: "koinon-2", Auth: mcpserverv1alpha1.ClientAuthMethod_CLIENT_AUTH_METHOD_CLIENT_SECRET_BASIC, ClientSecret: rotated,
		})
		Expect(err).NotTo(HaveOccurred())
		noValue(replaced)
		keyID, plain = stored(ctx, c.GetId())
		Expect(keyID).To(Equal(gk.ID()))
		Expect(plain).To(Equal(rotated))

		_, err = admin.oauthClients.DeleteOAuthClient(ctx, &mcpserverv1alpha1.DeleteOAuthClientRequest{OrgId: org, Id: c.GetId()})
		Expect(err).NotTo(HaveOccurred())
		Expect(count(ctx)).To(BeZero())

		rows, err := e.pool.Query(ctx, `SELECT action, actor_id, target_id, summary::text FROM audit_events
			WHERE org_id = $1 AND target_kind = 'mcp_oauth_client' ORDER BY chain_seq`, org)
		Expect(err).NotTo(HaveOccurred())
		type event struct{ Action, Actor, Target, Summary string }
		events, err := pgx.CollectRows(rows, pgx.RowToStructByPos[event])
		Expect(err).NotTo(HaveOccurred())
		actions := make([]string, 0, len(events))
		for _, ev := range events {
			actions = append(actions, ev.Action)
			Expect(ev.Actor).To(Equal(admin.userID))
			Expect(ev.Target).To(Equal(c.GetId()))
			Expect(ev.Summary).NotTo(ContainSubstring(secret))
			Expect(ev.Summary).NotTo(ContainSubstring(rotated))
		}
		Expect(actions).To(Equal([]string{
			"mcp_oauth_client.create", "mcp_oauth_client.replace", "mcp_oauth_client.replace", "mcp_oauth_client.delete",
		}))
	})

	It("refuses a member every call, and stores nothing", func(ctx SpecContext) {
		created, err := admin.oauthClients.CreateOAuthClient(ctx, &mcpserverv1alpha1.CreateOAuthClientRequest{OrgId: org, Issuer: issuer, ClientId: "koinon"})
		Expect(err).NotTo(HaveOccurred())
		id := created.GetClient().GetId()

		_, err = member.oauthClients.ListOAuthClients(ctx, &mcpserverv1alpha1.ListOAuthClientsRequest{OrgId: org})
		Expect(connect.CodeOf(err)).To(Equal(connect.CodePermissionDenied))
		_, err = member.oauthClients.CreateOAuthClient(ctx, &mcpserverv1alpha1.CreateOAuthClientRequest{
			OrgId: org, Issuer: "https://other.example.com", ClientId: "x", ClientSecret: secret,
		})
		Expect(connect.CodeOf(err)).To(Equal(connect.CodePermissionDenied))
		_, err = member.oauthClients.ReplaceOAuthClient(ctx, &mcpserverv1alpha1.ReplaceOAuthClientRequest{
			OrgId: org, Id: id, ClientId: "x", Auth: mcpserverv1alpha1.ClientAuthMethod_CLIENT_AUTH_METHOD_NONE,
		})
		Expect(connect.CodeOf(err)).To(Equal(connect.CodePermissionDenied))
		_, err = member.oauthClients.DeleteOAuthClient(ctx, &mcpserverv1alpha1.DeleteOAuthClientRequest{OrgId: org, Id: id})
		Expect(connect.CodeOf(err)).To(Equal(connect.CodePermissionDenied))
		_, err = member.oauthClients.DiscoverOAuthClient(ctx, &mcpserverv1alpha1.DiscoverOAuthClientRequest{OrgId: org, ServerUrl: "https://mcp.example.com/mcp"})
		Expect(connect.CodeOf(err)).To(Equal(connect.CodePermissionDenied))

		listed, err := admin.oauthClients.ListOAuthClients(ctx, &mcpserverv1alpha1.ListOAuthClientsRequest{OrgId: org})
		Expect(err).NotTo(HaveOccurred())
		Expect(listed.GetClients()).To(HaveLen(1))
		Expect(listed.GetClients()[0].GetClientId()).To(Equal("koinon"), "the member changed nothing")
	})

	It("deletes a DCR client only for an admin of its org, and says when the gateway could not delete it at its server (#1856)", func(ctx SpecContext) {
		var id string
		Expect(e.pool.QueryRow(ctx, `INSERT INTO mcp_oauth_clients (org_id, issuer, source, client_id, token_endpoint_auth_method)
			VALUES ($1, 'https://dcr.example.com', 'dcr', 'koinon-dcr-client', 'none') RETURNING id::text`, org).Scan(&id)).To(Succeed())
		_, err := member.oauthClients.DeleteOAuthClient(ctx, &mcpserverv1alpha1.DeleteOAuthClientRequest{OrgId: org, Id: id})
		Expect(connect.CodeOf(err)).To(Equal(connect.CodePermissionDenied))
		otherOrg, _ := e.newTeamOrg(ctx)
		otherAdmin := e.userIn(ctx, otherOrg, store.OrgRoleAdmin)
		_, err = otherAdmin.oauthClients.DeleteOAuthClient(ctx, &mcpserverv1alpha1.DeleteOAuthClientRequest{OrgId: otherOrg, Id: id})
		Expect(connect.CodeOf(err)).To(Equal(connect.CodeNotFound), "the client of another org is not found")
		_, err = otherAdmin.oauthClients.DeleteOAuthClient(ctx, &mcpserverv1alpha1.DeleteOAuthClientRequest{OrgId: org, Id: id})
		Expect(connect.CodeOf(err)).To(Equal(connect.CodeNotFound), "an org that the caller is not in is not found")
		Expect(count(ctx)).To(Equal(1), "no refused call deleted the client")

		res, err := admin.oauthClients.DeleteOAuthClient(ctx, &mcpserverv1alpha1.DeleteOAuthClientRequest{OrgId: org, Id: id})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.GetDeregistration()).To(Equal(mcpserverv1alpha1.ClientDeregistration_CLIENT_DEREGISTRATION_FAILED),
			"this install has no sign-in listener of koinon-gateway")
		Expect(count(ctx)).To(BeZero(), "Koinon deletes its copy in every case")
		var n int
		Expect(e.pool.QueryRow(ctx, `SELECT count(*) FROM audit_events WHERE org_id = $1 AND action = 'mcp_oauth_client.delete'
			AND target_id = $2 AND summary->'after'->>'deregistration' = 'gateway_unavailable' AND summary->'before'->>'issuer' = 'https://dcr.example.com'`,
			org, id).Scan(&n)).To(Succeed())
		Expect(n).To(Equal(1))
	})

	It("stores no secret while no gateway key is active", func(ctx SpecContext) {
		_, err := gatewaykeys.Move(ctx, e.pool, gk.ID(), gatewaykeys.Active, gatewaykeys.Retiring)
		Expect(err).NotTo(HaveOccurred())
		Expect(keys.Refresh(ctx, e.pool)).To(Succeed())
		_, err = admin.oauthClients.CreateOAuthClient(ctx, &mcpserverv1alpha1.CreateOAuthClientRequest{
			OrgId: org, Issuer: issuer, ClientId: "koinon", ClientSecret: secret,
		})
		Expect(connect.CodeOf(err)).To(Equal(connect.CodeUnavailable))
		Expect(count(ctx)).To(BeZero())
	})

	It("keeps a private_key_jwt client with no secret, its audience setting, and names the URL of its public keys (#1806)", func(ctx SpecContext) {
		pkjwt := mcpserverv1alpha1.ClientAuthMethod_CLIENT_AUTH_METHOD_PRIVATE_KEY_JWT
		_, err := admin.oauthClients.CreateOAuthClient(ctx, &mcpserverv1alpha1.CreateOAuthClientRequest{
			OrgId: org, Issuer: issuer, ClientId: "koinon", Auth: pkjwt, ClientSecret: secret,
		})
		Expect(connect.CodeOf(err)).To(Equal(connect.CodeInvalidArgument), "a private_key_jwt client has no secret")
		_, err = admin.oauthClients.CreateOAuthClient(ctx, &mcpserverv1alpha1.CreateOAuthClientRequest{
			OrgId: org, Issuer: issuer, ClientId: "koinon", ClientSecret: secret,
			AssertionAudience: mcpserverv1alpha1.AssertionAudience_ASSERTION_AUDIENCE_TOKEN_ENDPOINT,
		})
		Expect(connect.CodeOf(err)).To(Equal(connect.CodeInvalidArgument), "the audience setting is for private_key_jwt only")
		Expect(count(ctx)).To(BeZero())

		created, err := admin.oauthClients.CreateOAuthClient(ctx, &mcpserverv1alpha1.CreateOAuthClientRequest{
			OrgId: org, Issuer: issuer, ClientId: "koinon", Auth: pkjwt,
			AssertionAudience: mcpserverv1alpha1.AssertionAudience_ASSERTION_AUDIENCE_TOKEN_ENDPOINT,
		})
		Expect(err).NotTo(HaveOccurred())
		c := created.GetClient()
		Expect(c.GetAuth()).To(Equal(pkjwt))
		Expect(c.GetSecretSet()).To(BeFalse())
		Expect(c.GetAssertionAudience()).To(Equal(mcpserverv1alpha1.AssertionAudience_ASSERTION_AUDIENCE_TOKEN_ENDPOINT))

		listed, err := admin.oauthClients.ListOAuthClients(ctx, &mcpserverv1alpha1.ListOAuthClientsRequest{OrgId: org})
		Expect(err).NotTo(HaveOccurred())
		Expect(listed.GetClientJwksUrl()).To(Equal("https://koinon.example.test" + mcpsignin.ClientJWKSPath))

		replaced, err := admin.oauthClients.ReplaceOAuthClient(ctx, &mcpserverv1alpha1.ReplaceOAuthClientRequest{
			OrgId: org, Id: c.GetId(), ClientId: "koinon", Auth: pkjwt,
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(replaced.GetClient().GetAssertionAudience()).To(Equal(mcpserverv1alpha1.AssertionAudience_ASSERTION_AUDIENCE_ISSUER),
			"an unspecified audience is the issuer")
		_, err = admin.oauthClients.ReplaceOAuthClient(ctx, &mcpserverv1alpha1.ReplaceOAuthClientRequest{
			OrgId: org, Id: c.GetId(), ClientId: "koinon", Auth: mcpserverv1alpha1.ClientAuthMethod_CLIENT_AUTH_METHOD_CLIENT_SECRET_BASIC,
		})
		Expect(connect.CodeOf(err)).To(Equal(connect.CodeInvalidArgument), "a client of a secret method needs its secret")
	})

	It("keeps the RSA key setting of a private_key_jwt client and lists the RSA keys to download (#1931)", func(ctx SpecContext) {
		pkjwt := mcpserverv1alpha1.ClientAuthMethod_CLIENT_AUTH_METHOD_PRIVATE_KEY_JWT
		rsaKey := mcpserverv1alpha1.AssertionKey_ASSERTION_KEY_RSA
		_, err := admin.oauthClients.CreateOAuthClient(ctx, &mcpserverv1alpha1.CreateOAuthClientRequest{
			OrgId: org, Issuer: issuer, ClientId: "koinon", ClientSecret: secret, AssertionKey: rsaKey,
		})
		Expect(connect.CodeOf(err)).To(Equal(connect.CodeInvalidArgument), "the RSA key is for private_key_jwt only")
		created, err := admin.oauthClients.CreateOAuthClient(ctx, &mcpserverv1alpha1.CreateOAuthClientRequest{
			OrgId: org, Issuer: issuer, ClientId: "koinon", Auth: pkjwt, AssertionKey: rsaKey,
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(created.GetClient().GetAssertionKey()).To(Equal(rsaKey))

		By("the gateway makes a PS256 key; koinon-api lists its public key and certificate")
		k := passportkeys.NewAssertionKeeper(passportkeys.Gateway{
			DB: e.pool, Keyring: secretstore.NewRecipientKeyring(gk), Version: "v0.0.0-test",
			Purpose: passportkeys.PurposeClientAssertion, Alg: jws.AlgPS256,
		}, nil)
		Expect(k.Refresh(ctx)).To(Succeed())
		listed, err := admin.oauthClients.ListOAuthClients(ctx, &mcpserverv1alpha1.ListOAuthClientsRequest{OrgId: org})
		Expect(err).NotTo(HaveOccurred())
		Expect(listed.GetClients()).To(HaveLen(1))
		Expect(listed.GetClients()[0].GetAssertionKey()).To(Equal(rsaKey))
		Expect(listed.GetRsaKeys()).NotTo(BeEmpty())
		for _, key := range listed.GetRsaKeys() {
			Expect(key.GetAlg()).To(Equal(jws.AlgPS256))
			blk, _ := pem.Decode([]byte(key.GetCertificatePem()))
			Expect(blk).NotTo(BeNil())
			Expect(blk.Type).To(Equal("CERTIFICATE"))
			cert, err := x509.ParseCertificate(blk.Bytes)
			Expect(err).NotTo(HaveOccurred())
			sum := sha256.Sum256(cert.Raw)
			Expect(key.GetX5TS256()).To(Equal(base64.RawURLEncoding.EncodeToString(sum[:])))
			pub, _ := pem.Decode([]byte(key.GetPublicKeyPem()))
			Expect(pub).NotTo(BeNil())
			Expect(pub.Type).To(Equal("PUBLIC KEY"))
			Expect(pub.Bytes).To(Equal(cert.RawSubjectPublicKeyInfo), "the PEM key is the key of the certificate")
			Expect(key.GetPublicKeyPem() + key.GetCertificatePem()).NotTo(ContainSubstring("PRIVATE"))

			By("the time the key was made and, for the next key, the earliest time it becomes current: database times (#1964)")
			var made time.Time
			var due *time.Time
			Expect(e.pool.QueryRow(ctx, `SELECT created_at, CASE WHEN state = 'next' THEN passport_signing_key_next_due(purpose, alg) END
				FROM passport_signing_keys WHERE kid = $1`, key.GetKid()).Scan(&made, &due)).To(Succeed())
			Expect(key.GetCreatedAt().AsTime()).To(BeTemporally("==", made))
			if key.GetState() == "next" {
				Expect(due).NotTo(BeNil())
				Expect(key.GetEarliestCurrentAt().AsTime()).To(BeTemporally("==", *due))
			} else {
				Expect(key.GetEarliestCurrentAt()).To(BeNil())
			}
		}
		Expect(listed.GetRsaKeys()).To(ContainElement(HaveField("State", "next")), "the gateway made a next key")

		By("a replace is a full replacement: RSA stays only when it is sent again")
		id := created.GetClient().GetId()
		kept, err := admin.oauthClients.ReplaceOAuthClient(ctx, &mcpserverv1alpha1.ReplaceOAuthClientRequest{
			OrgId: org, Id: id, ClientId: "koinon", Auth: pkjwt, AssertionKey: rsaKey,
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(kept.GetClient().GetAssertionKey()).To(Equal(rsaKey))
		reset, err := admin.oauthClients.ReplaceOAuthClient(ctx, &mcpserverv1alpha1.ReplaceOAuthClientRequest{
			OrgId: org, Id: id, ClientId: "koinon", Auth: pkjwt,
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(reset.GetClient().GetAssertionKey()).To(Equal(mcpserverv1alpha1.AssertionKey_ASSERTION_KEY_EC),
			"an unspecified key is EC, as an unspecified audience is the issuer")
	})

	It("refuses a second client for the same issuer", func(ctx SpecContext) {
		_, err := admin.oauthClients.CreateOAuthClient(ctx, &mcpserverv1alpha1.CreateOAuthClientRequest{OrgId: org, Issuer: issuer, ClientId: "a"})
		Expect(err).NotTo(HaveOccurred())
		_, err = admin.oauthClients.CreateOAuthClient(ctx, &mcpserverv1alpha1.CreateOAuthClientRequest{OrgId: org, Issuer: issuer, ClientId: "b"})
		Expect(connect.CodeOf(err)).To(Equal(connect.CodeAlreadyExists))
	})

	// A client registration is one org's: the authorization server gave its client ID to that org, and a sign-in
	// with it acts for that org (ADR 0096, amendment of 2026-12-14 for #1806).
	It("keeps the issuer and client ID of an OAuth client to one org", func(ctx SpecContext) {
		mine, err := admin.oauthClients.CreateOAuthClient(ctx, &mcpserverv1alpha1.CreateOAuthClientRequest{
			OrgId: org, Issuer: issuer, ClientId: "koinon-a", Auth: mcpserverv1alpha1.ClientAuthMethod_CLIENT_AUTH_METHOD_PRIVATE_KEY_JWT,
		})
		Expect(err).NotTo(HaveOccurred())

		orgB, _ := e.newTeamOrg(ctx)
		adminB := e.userIn(ctx, orgB, store.OrgRoleAdmin)
		_, err = adminB.oauthClients.CreateOAuthClient(ctx, &mcpserverv1alpha1.CreateOAuthClientRequest{
			OrgId: orgB, Issuer: issuer, ClientId: "koinon-a", Auth: mcpserverv1alpha1.ClientAuthMethod_CLIENT_AUTH_METHOD_PRIVATE_KEY_JWT,
		})
		Expect(connect.CodeOf(err)).To(Equal(connect.CodeAlreadyExists))
		Expect(err.Error()).To(ContainSubstring("an OAuth client's issuer and client ID belong to one org"))

		By("an update of another client of org B to the same client ID")
		theirs, err := adminB.oauthClients.CreateOAuthClient(ctx, &mcpserverv1alpha1.CreateOAuthClientRequest{
			OrgId: orgB, Issuer: issuer, ClientId: "koinon-b", Auth: mcpserverv1alpha1.ClientAuthMethod_CLIENT_AUTH_METHOD_PRIVATE_KEY_JWT,
		})
		Expect(err).NotTo(HaveOccurred(), "another client ID at the same issuer is org B's own")
		_, err = adminB.oauthClients.ReplaceOAuthClient(ctx, &mcpserverv1alpha1.ReplaceOAuthClientRequest{
			OrgId: orgB, Id: theirs.GetClient().GetId(), ClientId: "koinon-a", Auth: mcpserverv1alpha1.ClientAuthMethod_CLIENT_AUTH_METHOD_PRIVATE_KEY_JWT,
		})
		Expect(connect.CodeOf(err)).To(Equal(connect.CodeAlreadyExists))
		Expect(err.Error()).To(ContainSubstring("an OAuth client's issuer and client ID belong to one org"))

		By("the same org updates its own client")
		_, err = admin.oauthClients.ReplaceOAuthClient(ctx, &mcpserverv1alpha1.ReplaceOAuthClientRequest{
			OrgId: org, Id: mine.GetClient().GetId(), ClientId: "koinon-a", Auth: mcpserverv1alpha1.ClientAuthMethod_CLIENT_AUTH_METHOD_PRIVATE_KEY_JWT,
			AssertionAudience: mcpserverv1alpha1.AssertionAudience_ASSERTION_AUDIENCE_TOKEN_ENDPOINT,
		})
		Expect(err).NotTo(HaveOccurred())
	})
})
