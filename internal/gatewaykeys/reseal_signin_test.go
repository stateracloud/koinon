// SPDX-License-Identifier: Apache-2.0

package gatewaykeys_test

import (
	"context"
	"encoding/json"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/db/migrations"
	"github.com/stateracloud/koinon/internal/gatewaykeys"
	"github.com/stateracloud/koinon/internal/mcpsignin"
	"github.com/stateracloud/koinon/internal/sealed"
	"github.com/stateracloud/koinon/internal/sealed/registry"
	"github.com/stateracloud/koinon/internal/secretstore"
	"github.com/stateracloud/koinon/internal/testing/pgtest"
)

// signInColumn is the declared sealed column of the sign-in tables: its binding is the one the re-seal must keep.
func signInColumn(table, column string) sealed.Column {
	GinkgoHelper()
	for _, c := range mcpsignin.SealedColumns() {
		if c.Table == table && c.Column == column {
			return c
		}
	}
	Fail("no sealed column " + table + "." + column)
	return sealed.Column{}
}

// rolePool returns a pool whose connections act as role, as the chart's login of that group role does.
func rolePool(ctx SpecContext, owner *pgxpool.Pool, role string) *pgxpool.Pool {
	GinkgoHelper()
	cfg, err := pgxpool.ParseConfig(owner.Config().ConnString())
	Expect(err).NotTo(HaveOccurred())
	cfg.AfterConnect = func(ctx context.Context, c *pgx.Conn) error {
		_, err := c.Exec(ctx, `SET ROLE `+role)
		return err
	}
	p, err := pgxpool.NewWithConfig(ctx, cfg)
	Expect(err).NotTo(HaveOccurred())
	DeferCleanup(p.Close)
	return p
}

// grantKeyRoles makes the gateway's group roles and gives them the grants of koinon-api migrate.
func grantKeyRoles(ctx SpecContext, pool *pgxpool.Pool) {
	GinkgoHelper()
	db := stdlib.OpenDBFromPool(pool)
	DeferCleanup(func() { _ = db.Close() })
	for _, r := range []string{migrations.GatewayRole, migrations.GatewayKeyAdminRole, migrations.GatewayResealRole} {
		Expect(pgtest.EnsureRole(ctx, db, r)).To(Succeed())
	}
	ok, err := migrations.GrantGateway(ctx, db)
	Expect(err).NotTo(HaveOccurred())
	Expect(ok).To(BeTrue())
	_, err = migrations.GrantGatewayKeyRoles(ctx, db)
	Expect(err).NotTo(HaveOccurred())
}

// The re-seal of the MCP sign-in rows (ADR 0096 A1.7, issue #1804): the two token columns of mcp_sign_ins and the
// client secret and registration access token of mcp_oauth_clients. The Job runs as the re-seal role.
var _ = Describe("re-sealing MCP sign-ins and OAuth clients after a rotation", func() {
	const (
		accessPlain  = "koinon_test_not-a-real-token-access"
		refreshPlain = "koinon_test_not-a-real-token-refresh"
		secretPlain  = "koinon_test_not-a-real-token-client-secret"
		ratPlain     = "koinon_test_not-a-real-token-registration"
	)
	var (
		pool, reseal *pgxpool.Pool
		org          pgtype.UUID
		oldK, newK   *secretstore.RecipientKey
		keyring      *secretstore.RecipientKeyring
	)
	BeforeEach(func(ctx SpecContext) {
		pool = pgtest.Start(ctx)
		grantKeyRoles(ctx, pool)
		reseal = rolePool(ctx, pool, migrations.GatewayResealRole)
		var err error
		oldK, err = secretstore.GenerateRecipientKey(secretstore.DefaultRecipientSuite())
		Expect(err).NotTo(HaveOccurred())
		newK, err = secretstore.GenerateRecipientKey(secretstore.DefaultRecipientSuite())
		Expect(err).NotTo(HaveOccurred())
		keyring = secretstore.NewRecipientKeyring(oldK, newK)
		org, _, _ = pgtest.NewOrg(ctx, pool)
		Expect(gatewaykeys.Insert(ctx, pool, oldK.Public())).To(Succeed())
		_, err = gatewaykeys.Move(ctx, pool, oldK.ID(), gatewaykeys.Pending, gatewaykeys.Active)
		Expect(err).NotTo(HaveOccurred())
	})
	seal := func(c sealed.Column, id pgtype.UUID, plain string) []byte {
		GinkgoHelper()
		e, err := secretstore.SealV2(oldK.Public(), c.Binding(org.String(), id.String()), []byte(plain))
		Expect(err).NotTo(HaveOccurred())
		return mustJSON(e)
	}
	newID := func(ctx SpecContext) pgtype.UUID {
		GinkgoHelper()
		var id pgtype.UUID
		Expect(pool.QueryRow(ctx, `SELECT uuidv7()`).Scan(&id)).To(Succeed())
		return id
	}
	// signIn stores an active sign-in of a new server with both tokens sealed to the old key, as the table owner (the
	// store function of slice 3b is the gateway's way in).
	signIn := func(ctx SpecContext) pgtype.UUID {
		GinkgoHelper()
		var server pgtype.UUID
		Expect(pool.QueryRow(ctx, `INSERT INTO mcp_servers (org_id, name, url) VALUES ($1, $2, 'https://mcp.example.com/mcp') RETURNING id`,
			org, pgtest.Uniq("m")).Scan(&server)).To(Succeed())
		id := newID(ctx)
		_, err := pool.Exec(ctx, `INSERT INTO mcp_sign_ins (org_id, id, owner_kind, owner_id, mcp_server_id, issuer, resource,
			access_token, refresh_token, status) VALUES ($1, $2, 'org', $1, $3, 'https://as.example.com', 'https://mcp.example.com/mcp', $4, $5, 'active')`,
			org, id, server,
			seal(signInColumn(mcpsignin.SignInsTable, mcpsignin.AccessTokenColumn), id, accessPlain),
			seal(signInColumn(mcpsignin.SignInsTable, mcpsignin.RefreshTokenColumn), id, refreshPlain))
		Expect(err).NotTo(HaveOccurred())
		return id
	}
	// client stores a DCR client with a secret and a registration access token sealed to the old key.
	client := func(ctx SpecContext) pgtype.UUID {
		GinkgoHelper()
		id := newID(ctx)
		_, err := pool.Exec(ctx, `INSERT INTO mcp_oauth_clients (org_id, id, issuer, source, client_id, token_endpoint_auth_method,
			client_secret, registration_access_token, registration_client_uri)
			VALUES ($1, $2, 'https://as.example.com', 'dcr', 'koinon-test-client', 'client_secret_basic', $3, $4, 'https://as.example.com/register/1')`,
			org, id,
			seal(signInColumn(mcpsignin.ClientsTable, mcpsignin.ClientSecretColumn), id, secretPlain),
			seal(signInColumn(mcpsignin.ClientsTable, mcpsignin.RegistrationAccessTokenColumn), id, ratPlain))
		Expect(err).NotTo(HaveOccurred())
		return id
	}
	rotate := func(ctx SpecContext) {
		GinkgoHelper()
		Expect(gatewaykeys.Insert(ctx, pool, newK.Public())).To(Succeed())
		_, err := gatewaykeys.Admin{DB: pool}.Activate(ctx)
		Expect(err).NotTo(HaveOccurred())
	}
	// opened reads the envelope of the column of row id and opens it with the new key alone.
	opened := func(ctx SpecContext, c sealed.Column, id pgtype.UUID) string {
		GinkgoHelper()
		var raw []byte
		Expect(pool.QueryRow(ctx, `SELECT `+c.Column+` FROM `+c.Table+` WHERE org_id = $1 AND id = $2`, org, id).Scan(&raw)).To(Succeed())
		var env secretstore.EnvelopeV2
		Expect(json.Unmarshal(raw, &env)).To(Succeed())
		Expect(env.RecipientKeyID).To(Equal(newK.ID()))
		got, err := newK.Open(c.Binding(org.String(), id.String()), env)
		Expect(err).NotTo(HaveOccurred())
		return string(got)
	}

	It("moves both tokens of a sign-in to the new key, bound to their row and column, and counts them", func(ctx SpecContext) {
		id := signIn(ctx)
		rotate(ctx)
		rep, err := gatewaykeys.Resealer{DB: reseal, Keyring: keyring, Declared: registry.Columns()}.Run(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(rep.Moved).To(Equal(2))
		Expect(rep.Columns).To(Equal(map[string]int{"mcp_sign_ins.access_token": 1, "mcp_sign_ins.refresh_token": 1}))
		Expect(rep.From).To(Equal(map[string]int{oldK.ID(): 2}))
		Expect(opened(ctx, signInColumn(mcpsignin.SignInsTable, mcpsignin.AccessTokenColumn), id)).To(Equal(accessPlain))
		Expect(opened(ctx, signInColumn(mcpsignin.SignInsTable, mcpsignin.RefreshTokenColumn), id)).To(Equal(refreshPlain))

		By("the refresh version stays: the plaintext did not change, so a gateway copy keeps the token it opened")
		var version int64
		Expect(pool.QueryRow(ctx, `SELECT refresh_version FROM mcp_sign_ins WHERE org_id = $1 AND id = $2`, org, id).Scan(&version)).To(Succeed())
		Expect(version).To(BeEquivalentTo(1))

		By("no envelope names the old key, so it can retire")
		n, err := gatewaykeys.InUse(ctx, pool, oldK.ID())
		Expect(err).NotTo(HaveOccurred())
		Expect(n).To(BeZero())
	})

	It("moves the client secret and the registration access token of an OAuth client", func(ctx SpecContext) {
		id := client(ctx)
		rotate(ctx)
		By("a dry run counts them and writes nothing")
		rep, err := gatewaykeys.Resealer{DB: reseal, Keyring: keyring, Declared: registry.Columns(), DryRun: true}.Run(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(rep.WouldMove).To(Equal(2))
		Expect(rep.Columns).To(Equal(map[string]int{"mcp_oauth_clients.client_secret": 1, "mcp_oauth_clients.registration_access_token": 1}))
		n, err := gatewaykeys.InUse(ctx, pool, oldK.ID())
		Expect(err).NotTo(HaveOccurred())
		Expect(n).To(BeEquivalentTo(2))

		rep, err = gatewaykeys.Resealer{DB: reseal, Keyring: keyring, Declared: registry.Columns()}.Run(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(rep.Moved).To(Equal(2))
		Expect(opened(ctx, signInColumn(mcpsignin.ClientsTable, mcpsignin.ClientSecretColumn), id)).To(Equal(secretPlain))
		Expect(opened(ctx, signInColumn(mcpsignin.ClientsTable, mcpsignin.RegistrationAccessTokenColumn), id)).To(Equal(ratPlain))
	})

	It("does not overwrite tokens that a refresh wrote after the read (the compare-and-swap)", func(ctx SpecContext) {
		id := signIn(ctx)
		rotate(ctx)
		access := signInColumn(mcpsignin.SignInsTable, mcpsignin.AccessTokenColumn)
		refreshed, err := secretstore.SealV2(newK.Public(), access.Binding(org.String(), id.String()), []byte("koinon_test_not-a-real-token-refreshed"))
		Expect(err).NotTo(HaveOccurred())
		db := &raceDB{DBTX: reseal, prefix: "UPDATE mcp_sign_ins"}
		db.before = func() {
			_, err := pool.Exec(ctx, `UPDATE mcp_sign_ins SET access_token = $3, refresh_version = refresh_version + 1 WHERE org_id = $1 AND id = $2`,
				org, id, mustJSON(refreshed))
			Expect(err).NotTo(HaveOccurred())
		}
		rep, err := gatewaykeys.Resealer{DB: db, Keyring: keyring, Declared: registry.Columns()}.Run(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(rep.Skipped).To(Equal(1), "the access token changed under the run")
		Expect(rep.Moved).To(Equal(1), "the refresh token did not")
		Expect(opened(ctx, access, id)).To(Equal("koinon_test_not-a-real-token-refreshed"))
	})

	It("counts, for keys status, the sign-ins and clients that name a key, as the key-admin role", func(ctx SpecContext) {
		signIn(ctx)
		revoked := signIn(ctx)
		_, err := pool.Exec(ctx, `UPDATE mcp_sign_ins SET status = 'revoked' WHERE org_id = $1 AND id = $2`, org, revoked)
		Expect(err).NotTo(HaveOccurred())
		client(ctx)
		admin := rolePool(ctx, pool, migrations.GatewayKeyAdminRole)

		u, err := gatewaykeys.UsageOf(ctx, admin, oldK.ID())
		Expect(err).NotTo(HaveOccurred())
		Expect(u).To(Equal(gatewaykeys.KeyUsage{SignIns: 2, RevokedSignIns: 1, OAuthClients: 1}))
		u, err = gatewaykeys.UsageOf(ctx, admin, newK.ID())
		Expect(err).NotTo(HaveOccurred())
		Expect(u).To(BeZero())

		By("only the roles it is granted to may call it")
		var public bool
		Expect(pool.QueryRow(ctx, `SELECT has_function_privilege('public', 'gateway_recipient_key_usage(text)', 'EXECUTE')`).Scan(&public)).To(Succeed())
		Expect(public).To(BeFalse())
	})

	It("skips a revoked sign-in, which no role but the owner changes, counts it and moves the rest", func(ctx SpecContext) {
		revoked := signIn(ctx)
		_, err := pool.Exec(ctx, `UPDATE mcp_sign_ins SET status = 'revoked' WHERE org_id = $1 AND id = $2`, org, revoked)
		Expect(err).NotTo(HaveOccurred())
		live := signIn(ctx)
		rotate(ctx)

		rep, err := gatewaykeys.Resealer{DB: reseal, Keyring: keyring, Declared: registry.Columns()}.Run(ctx)
		Expect(err).NotTo(HaveOccurred(), "a revoked sign-in is not a failure")
		Expect(rep.Revoked).To(Equal(2), "both tokens of the revoked sign-in")
		Expect(rep.Moved).To(Equal(2), "both tokens of the live sign-in")
		Expect(rep.Failed + rep.Skipped).To(BeZero())
		Expect(opened(ctx, signInColumn(mcpsignin.SignInsTable, mcpsignin.AccessTokenColumn), live)).To(Equal(accessPlain))

		By("the revoked row keeps its envelopes, so the old key waits for koinon-api to delete it")
		var key string
		Expect(pool.QueryRow(ctx, `SELECT access_token->>'recipient_key_id' FROM mcp_sign_ins WHERE org_id = $1 AND id = $2`, org, revoked).Scan(&key)).To(Succeed())
		Expect(key).To(Equal(oldK.ID()))
		_, err = pool.Exec(ctx, `DELETE FROM mcp_sign_ins WHERE org_id = $1 AND id = $2`, org, revoked)
		Expect(err).NotTo(HaveOccurred())
		n, err := gatewaykeys.InUse(ctx, pool, oldK.ID())
		Expect(err).NotTo(HaveOccurred())
		Expect(n).To(BeZero())
	})
})
