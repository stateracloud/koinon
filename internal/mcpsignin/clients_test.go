// SPDX-License-Identifier: Apache-2.0

package mcpsignin_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/audit"
	"github.com/stateracloud/koinon/internal/db/migrations"
	"github.com/stateracloud/koinon/internal/gatewaykeys"
	"github.com/stateracloud/koinon/internal/mcpsignin"
	"github.com/stateracloud/koinon/internal/secretstore"
	"github.com/stateracloud/koinon/internal/testing/pgtest"
)

type fixedKey struct {
	pub secretstore.RecipientPublicKey
	err error
}

func (f fixedKey) Current() (secretstore.RecipientPublicKey, error) { return f.pub, f.err }

// The clients that an org admin enters (ADR 0096, amendment of 2026-12-09, A6.3). koinon-api runs them as a
// login in the chart's group role koinon_app, whose grants leave out the client secret, so the store works
// without ever reading a secret back. The database is migrated in the chart's order, as in the migration specs
// of the sign-in tables: koinon_app and its default privileges exist before the first migration.
var _ = Describe("admin-entered OAuth clients", Ordered, func() {
	const secret = "koinon_test_not-a-real-client-secret"
	var (
		owner, app *pgxpool.Pool
		gk         *secretstore.RecipientKey
		org, user  pgtype.UUID
		// issuer is the authorization server of the spec, one for each spec: the specs share one database, and an
		// OAuth client's issuer and client ID belong to one org.
		issuer string
		actor  audit.Actor
	)
	BeforeAll(func(ctx SpecContext) {
		dsn := pgtest.Run(ctx, pgtest.Durable())
		var err error
		owner, err = pgxpool.New(ctx, dsn)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(owner.Close)
		for _, stmt := range []string{
			`DO $$ BEGIN CREATE ROLE koinon_app NOLOGIN; EXCEPTION WHEN duplicate_object THEN NULL; END $$`,
			`ALTER DEFAULT PRIVILEGES IN SCHEMA public GRANT SELECT, INSERT, UPDATE, DELETE ON TABLES TO koinon_app`,
			`ALTER DEFAULT PRIVILEGES IN SCHEMA public GRANT USAGE, SELECT ON SEQUENCES TO koinon_app`,
			`ALTER DEFAULT PRIVILEGES IN SCHEMA public GRANT EXECUTE ON FUNCTIONS TO koinon_app`,
			`GRANT USAGE ON SCHEMA public TO koinon_app`,
		} {
			_, err := owner.Exec(ctx, stmt)
			Expect(err).NotTo(HaveOccurred(), stmt)
		}
		pgtest.Migrate(ctx, dsn)
		db := stdlib.OpenDBFromPool(owner)
		DeferCleanup(db.Close)
		_, err = migrations.GrantGatewayKeyRoles(ctx, db)
		Expect(err).NotTo(HaveOccurred())

		api := fmt.Sprintf("mcpsignin_api_%d", time.Now().UnixNano())
		_, err = owner.Exec(ctx, `CREATE ROLE `+api+` NOLOGIN IN ROLE koinon_app`)
		Expect(err).NotTo(HaveOccurred())
		cfg, err := pgxpool.ParseConfig(dsn)
		Expect(err).NotTo(HaveOccurred())
		cfg.AfterConnect = func(ctx context.Context, c *pgx.Conn) error {
			_, err := c.Exec(ctx, `SET ROLE `+api)
			return err
		}
		app, err = pgxpool.NewWithConfig(ctx, cfg)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(app.Close)

		gk, err = secretstore.GenerateRecipientKey(secretstore.DefaultRecipientSuite())
		Expect(err).NotTo(HaveOccurred())
		Expect(gatewaykeys.Insert(ctx, owner, gk.Public())).To(Succeed())
		_, err = gatewaykeys.Move(ctx, owner, gk.ID(), gatewaykeys.Pending, gatewaykeys.Active)
		Expect(err).NotTo(HaveOccurred())
	}, NodeTimeout(5*time.Minute))

	BeforeEach(func(ctx SpecContext) {
		org, user, _ = pgtest.NewOrg(ctx, owner)
		actor = audit.User(user)
		issuer = "https://as-" + org.String() + ".example.com"
	})
	clients := func() *mcpsignin.Clients { return mcpsignin.NewClients(app, fixedKey{pub: gk.Public()}) }
	count := func(ctx SpecContext) int {
		GinkgoHelper()
		var n int
		Expect(owner.QueryRow(ctx, `SELECT count(*) FROM mcp_oauth_clients WHERE org_id = $1`, org).Scan(&n)).To(Succeed())
		return n
	}

	It("seals the client secret to the gateway key at entry, and koinon-api cannot read it back", func(ctx SpecContext) {
		in := mcpsignin.ClientInput{Issuer: issuer, ClientID: "koinon-org", ClientSecret: secret}
		c, err := clients().Enter(ctx, org, actor, user, in)
		Expect(err).NotTo(HaveOccurred())
		Expect(c.Source).To(Equal(mcpsignin.SourceAdmin))
		Expect(c.AuthMethod).To(Equal(mcpsignin.AuthClientSecretBasic))

		var raw []byte
		var id pgtype.UUID
		Expect(owner.QueryRow(ctx, `SELECT id, client_secret FROM mcp_oauth_clients WHERE org_id = $1`, org).Scan(&id, &raw)).To(Succeed())
		Expect(string(raw)).NotTo(ContainSubstring(secret))
		Expect(secretstore.EnvelopeFormat(raw)).To(Equal(secretstore.FormatV2))
		var env secretstore.EnvelopeV2
		Expect(json.Unmarshal(raw, &env)).To(Succeed())
		got, err := gk.Open(mcpsignin.ClientSecretBinding(org.String(), id.String()), env)
		Expect(err).NotTo(HaveOccurred(), "only the gateway key opens it, with the binding of this row")
		Expect(string(got)).To(Equal(secret))

		By("koinon-api's role cannot select the secret, and the store reads the client without it")
		_, err = app.Exec(ctx, `SELECT client_secret FROM mcp_oauth_clients`)
		Expect(err).To(MatchError(ContainSubstring("permission denied")))
		listed, err := clients().List(ctx, org)
		Expect(err).NotTo(HaveOccurred())
		Expect(listed).To(HaveLen(1))
		found, err := clients().ForIssuer(ctx, org, issuer)
		Expect(err).NotTo(HaveOccurred())
		Expect(found.ClientID).To(Equal("koinon-org"))
		Expect(found.ID).To(Equal(id.String()))
	})

	It("refuses a secret when no gateway key is active, and stores nothing; a public client needs no key", func(ctx SpecContext) {
		none := mcpsignin.NewClients(app, fixedKey{err: gatewaykeys.ErrNoActiveKey})
		_, err := none.Enter(ctx, org, actor, user, mcpsignin.ClientInput{Issuer: issuer, ClientID: "c", ClientSecret: secret})
		Expect(err).To(MatchError(mcpsignin.ErrNoGatewayKey))
		Expect(count(ctx)).To(BeZero())

		c, err := none.Enter(ctx, org, actor, user, mcpsignin.ClientInput{Issuer: issuer, ClientID: "public"})
		Expect(err).NotTo(HaveOccurred())
		Expect(c.AuthMethod).To(Equal(mcpsignin.AuthNone))
	})

	It("keeps one client per org and issuer", func(ctx SpecContext) {
		in := mcpsignin.ClientInput{Issuer: issuer, ClientID: "first"}
		first, err := clients().Enter(ctx, org, actor, user, in)
		Expect(err).NotTo(HaveOccurred())
		in.ClientID = "second"
		_, err = clients().Enter(ctx, org, actor, user, in)
		Expect(err).To(MatchError(mcpsignin.ErrConflict))

		result, err := clients().Delete(ctx, org, actor, first.ID)
		Expect(err).NotTo(HaveOccurred())
		Expect(result).To(BeEmpty(), "an admin-entered client is deleted only in Koinon")
		_, err = clients().Enter(ctx, org, actor, user, in)
		Expect(err).NotTo(HaveOccurred(), "a deleted client frees its issuer")
	})

	It("keeps the client authentication that the admin chose (#1827)", func(ctx SpecContext) {
		c, err := clients().Enter(ctx, org, actor, user, mcpsignin.ClientInput{
			Issuer: issuer, ClientID: "post", AuthMethod: mcpsignin.AuthClientSecretPost, ClientSecret: secret,
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(c.AuthMethod).To(Equal(mcpsignin.AuthClientSecretPost))
		Expect(c.SecretSet).To(BeTrue())
	})

	It("keeps the RSA key that the admin chose for private_key_jwt, and the EC key by default (#1931)", func(ctx SpecContext) {
		c, err := clients().Enter(ctx, org, actor, user, mcpsignin.ClientInput{
			Issuer: issuer, ClientID: "rsa", AuthMethod: mcpsignin.AuthPrivateKeyJWT, AssertionKey: mcpsignin.AssertionKeyRSA,
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(c.AssertionKey).To(Equal(mcpsignin.AssertionKeyRSA))
		got, err := clients().ForIssuer(ctx, org, issuer)
		Expect(err).NotTo(HaveOccurred())
		Expect(got.AssertionKey).To(Equal(mcpsignin.AssertionKeyRSA))

		ec, err := clients().Enter(ctx, org, actor, user, mcpsignin.ClientInput{
			Issuer: "https://other-" + org.String() + ".example.com", ClientID: "ec", AuthMethod: mcpsignin.AuthPrivateKeyJWT,
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(ec.AssertionKey).To(Equal(mcpsignin.AssertionKeyEC))
	})

	Describe("a replaced client (#1827)", func() {
		// sealed reads the stored envelope as the owner: koinon-api's role cannot.
		sealed := func(ctx SpecContext, id string) []byte {
			GinkgoHelper()
			var raw []byte
			Expect(owner.QueryRow(ctx, `SELECT client_secret FROM mcp_oauth_clients WHERE org_id = $1 AND id = $2`, org, id).Scan(&raw)).To(Succeed())
			return raw
		}
		open := func(id string, raw []byte) string {
			GinkgoHelper()
			var env secretstore.EnvelopeV2
			Expect(json.Unmarshal(raw, &env)).To(Succeed())
			got, err := gk.Open(mcpsignin.ClientSecretBinding(org.String(), id), env)
			Expect(err).NotTo(HaveOccurred())
			return string(got)
		}
		auditOf := func(ctx SpecContext) []string {
			GinkgoHelper()
			rows, err := owner.Query(ctx, `SELECT action || ' ' || summary::text FROM audit_events
				WHERE org_id = $1 AND action LIKE 'mcp_oauth_client.%' ORDER BY chain_seq`, org)
			Expect(err).NotTo(HaveOccurred())
			out, err := pgx.CollectRows(rows, pgx.RowTo[string])
			Expect(err).NotTo(HaveOccurred())
			return out
		}

		It("changes the client ID and the authentication, keeps the secret when none is typed, and seals a new one", func(ctx SpecContext) {
			c, err := clients().Enter(ctx, org, actor, user, mcpsignin.ClientInput{Issuer: issuer, ClientID: "first", ClientSecret: secret})
			Expect(err).NotTo(HaveOccurred())
			before := sealed(ctx, c.ID)

			got, err := clients().Replace(ctx, org, actor, c.ID, mcpsignin.Replacement{ClientID: "second", AuthMethod: mcpsignin.AuthClientSecretPost})
			Expect(err).NotTo(HaveOccurred())
			Expect(got.ClientID).To(Equal("second"))
			Expect(got.AuthMethod).To(Equal(mcpsignin.AuthClientSecretPost))
			Expect(got.Issuer).To(Equal(issuer), "the issuer of a client does not change")
			Expect(sealed(ctx, c.ID)).To(Equal(before), "no secret typed: the stored one stays")

			const rotated = "koinon_test_not-a-real-rotated-secret"
			_, err = clients().Replace(ctx, org, actor, c.ID, mcpsignin.Replacement{ClientID: "second", AuthMethod: mcpsignin.AuthClientSecretBasic, ClientSecret: rotated})
			Expect(err).NotTo(HaveOccurred())
			Expect(open(c.ID, sealed(ctx, c.ID))).To(Equal(rotated))

			public, err := clients().Replace(ctx, org, actor, c.ID, mcpsignin.Replacement{ClientID: "second", AuthMethod: mcpsignin.AuthNone})
			Expect(err).NotTo(HaveOccurred())
			Expect(public.SecretSet).To(BeFalse())
			Expect(sealed(ctx, c.ID)).To(BeNil(), "a public client keeps no secret")

			events := auditOf(ctx)
			Expect(events).To(HaveLen(4))
			Expect(events[1]).To(HavePrefix("mcp_oauth_client.replace "))
			Expect(events[1]).To(ContainSubstring(`"clientId": "second"`))
			Expect(events[2]).To(ContainSubstring(`"credentialChanged": true`))
			for _, e := range events {
				Expect(e).NotTo(ContainSubstring(secret))
				Expect(e).NotTo(ContainSubstring(rotated))
			}
		})

		// ADR 0097, amendment of 2026-12-17, item 6: the forget of a lost gateway key clears the secret.
		It("shows a secret lost with a lost gateway key, asks for it again, and a new secret clears the mark (#1829)", func(ctx SpecContext) {
			c, err := clients().Enter(ctx, org, actor, user, mcpsignin.ClientInput{Issuer: issuer, ClientID: "lost", ClientSecret: secret})
			Expect(err).NotTo(HaveOccurred())
			_, err = owner.Exec(ctx, `UPDATE mcp_oauth_clients SET client_secret = NULL, secret_lost_at = now() WHERE org_id = $1 AND id = $2`, org, c.ID)
			Expect(err).NotTo(HaveOccurred())
			got, err := clients().ForIssuer(ctx, org, issuer)
			Expect(err).NotTo(HaveOccurred())
			Expect(got.SecretLostAt).NotTo(BeNil())
			Expect(got.SecretSet).To(BeFalse())

			_, err = clients().Replace(ctx, org, actor, c.ID, mcpsignin.Replacement{ClientID: "lost", AuthMethod: mcpsignin.AuthClientSecretBasic})
			var invalid *mcpsignin.InvalidError
			Expect(errors.As(err, &invalid)).To(BeTrue(), "%v", err)
			Expect(invalid.Msg).To(ContainSubstring("enter it again"))

			again, err := clients().Replace(ctx, org, actor, c.ID, mcpsignin.Replacement{ClientID: "lost", AuthMethod: mcpsignin.AuthClientSecretBasic, ClientSecret: secret})
			Expect(err).NotTo(HaveOccurred())
			Expect(again.SecretLostAt).To(BeNil())
			Expect(again.SecretSet).To(BeTrue())

			By("a change to a client authentication with no secret also clears the mark")
			_, err = owner.Exec(ctx, `UPDATE mcp_oauth_clients SET client_secret = NULL, secret_lost_at = now() WHERE org_id = $1 AND id = $2`, org, c.ID)
			Expect(err).NotTo(HaveOccurred())
			public, err := clients().Replace(ctx, org, actor, c.ID, mcpsignin.Replacement{ClientID: "lost", AuthMethod: mcpsignin.AuthNone})
			Expect(err).NotTo(HaveOccurred())
			Expect(public.SecretLostAt).To(BeNil())
		})

		It("asks for a secret when a public client becomes confidential", func(ctx SpecContext) {
			c, err := clients().Enter(ctx, org, actor, user, mcpsignin.ClientInput{Issuer: issuer, ClientID: "public"})
			Expect(err).NotTo(HaveOccurred())
			_, err = clients().Replace(ctx, org, actor, c.ID, mcpsignin.Replacement{ClientID: "public", AuthMethod: mcpsignin.AuthClientSecretBasic})
			var invalid *mcpsignin.InvalidError
			Expect(errors.As(err, &invalid)).To(BeTrue(), "%v", err)
		})

		It("does not replace a client that the gateway registered by DCR, or one of another org", func(ctx SpecContext) {
			var id string
			Expect(owner.QueryRow(ctx, `INSERT INTO mcp_oauth_clients (org_id, issuer, source, client_id, token_endpoint_auth_method)
				VALUES ($1, $2, 'dcr', 'registered', 'none') RETURNING id`, org, issuer).Scan(&id)).To(Succeed())
			_, err := clients().Replace(ctx, org, actor, id, mcpsignin.Replacement{ClientID: "x", AuthMethod: mcpsignin.AuthNone})
			Expect(err).To(MatchError(mcpsignin.ErrRegisteredClient))

			other, _, _ := pgtest.NewOrg(ctx, owner)
			_, err = clients().Replace(ctx, other, actor, id, mcpsignin.Replacement{ClientID: "x", AuthMethod: mcpsignin.AuthNone})
			Expect(err).To(MatchError(mcpsignin.ErrNotFound))
		})
	})

	DescribeTable("refuses an entry that no sign-in could use",
		func(ctx SpecContext, in mcpsignin.ClientInput) {
			_, err := clients().Enter(ctx, org, actor, user, in)
			var invalid *mcpsignin.InvalidError
			Expect(err).To(BeAssignableToTypeOf(invalid))
			Expect(count(ctx)).To(BeZero())
		},
		Entry("an issuer that is not an https URL", mcpsignin.ClientInput{Issuer: "http://as.example.com", ClientID: "c"}),
		Entry("an issuer with a query", mcpsignin.ClientInput{Issuer: "https://as.example.com/?tenant=a", ClientID: "c"}),
		Entry("no client ID", mcpsignin.ClientInput{Issuer: issuer}),
		Entry("a secret for a public client", mcpsignin.ClientInput{Issuer: issuer, ClientID: "c", AuthMethod: mcpsignin.AuthNone, ClientSecret: secret}),
		Entry("a client secret method without a secret", mcpsignin.ClientInput{Issuer: issuer, ClientID: "c", AuthMethod: mcpsignin.AuthClientSecretPost}),
		Entry("a method that Koinon does not use", mcpsignin.ClientInput{Issuer: issuer, ClientID: "c", AuthMethod: "tls_client_auth"}),
		Entry("a secret for a private_key_jwt client (#1806)",
			mcpsignin.ClientInput{Issuer: issuer, ClientID: "c", AuthMethod: mcpsignin.AuthPrivateKeyJWT, ClientSecret: secret}),
		Entry("the token endpoint audience for a client that is not private_key_jwt (#1806)",
			mcpsignin.ClientInput{Issuer: issuer, ClientID: "c", ClientSecret: secret, AssertionAudience: mcpsignin.AudienceTokenEndpoint}),
		Entry("an unknown audience (#1806)",
			mcpsignin.ClientInput{Issuer: issuer, ClientID: "c", AuthMethod: mcpsignin.AuthPrivateKeyJWT, AssertionAudience: "both"}),
		Entry("an RSA key for a client that is not private_key_jwt (#1931)",
			mcpsignin.ClientInput{Issuer: issuer, ClientID: "c", ClientSecret: secret, AssertionKey: mcpsignin.AssertionKeyRSA}),
		Entry("an unknown key type (#1931)",
			mcpsignin.ClientInput{Issuer: issuer, ClientID: "c", AuthMethod: mcpsignin.AuthPrivateKeyJWT, AssertionKey: "dsa"}),
	)
})
