// SPDX-License-Identifier: Apache-2.0

package mcpsignin_test

import (
	"context"
	"encoding/json"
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
		actor      audit.Actor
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
	})
	clients := func() *mcpsignin.Clients { return mcpsignin.NewClients(app, fixedKey{pub: gk.Public()}) }
	count := func(ctx SpecContext) int {
		GinkgoHelper()
		var n int
		Expect(owner.QueryRow(ctx, `SELECT count(*) FROM mcp_oauth_clients WHERE org_id = $1`, org).Scan(&n)).To(Succeed())
		return n
	}

	It("seals the client secret to the gateway key at entry, and koinon-api cannot read it back", func(ctx SpecContext) {
		in := mcpsignin.ClientInput{Issuer: "https://as.example.com", ClientID: "koinon-org", ClientSecret: secret}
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
		found, err := clients().ForIssuer(ctx, org, "https://as.example.com")
		Expect(err).NotTo(HaveOccurred())
		Expect(found.ClientID).To(Equal("koinon-org"))
		Expect(found.ID).To(Equal(id.String()))
	})

	It("refuses a secret when no gateway key is active, and stores nothing; a public client needs no key", func(ctx SpecContext) {
		none := mcpsignin.NewClients(app, fixedKey{err: gatewaykeys.ErrNoActiveKey})
		_, err := none.Enter(ctx, org, actor, user, mcpsignin.ClientInput{Issuer: "https://as.example.com", ClientID: "c", ClientSecret: secret})
		Expect(err).To(MatchError(mcpsignin.ErrNoGatewayKey))
		Expect(count(ctx)).To(BeZero())

		c, err := none.Enter(ctx, org, actor, user, mcpsignin.ClientInput{Issuer: "https://as.example.com", ClientID: "public"})
		Expect(err).NotTo(HaveOccurred())
		Expect(c.AuthMethod).To(Equal(mcpsignin.AuthNone))
	})

	It("keeps one client per org and issuer", func(ctx SpecContext) {
		in := mcpsignin.ClientInput{Issuer: "https://as.example.com", ClientID: "first"}
		first, err := clients().Enter(ctx, org, actor, user, in)
		Expect(err).NotTo(HaveOccurred())
		in.ClientID = "second"
		_, err = clients().Enter(ctx, org, actor, user, in)
		Expect(err).To(MatchError(mcpsignin.ErrConflict))

		Expect(clients().Delete(ctx, org, actor, first.ID)).To(Succeed())
		_, err = clients().Enter(ctx, org, actor, user, in)
		Expect(err).NotTo(HaveOccurred(), "a deleted client frees its issuer")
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
		Entry("no client ID", mcpsignin.ClientInput{Issuer: "https://as.example.com"}),
	)
})
