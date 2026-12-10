// SPDX-License-Identifier: Apache-2.0

package migrations_test

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/db/migrations"
	"github.com/stateracloud/koinon/internal/testing/pgtest"
)

var signInRoleSeq atomic.Int64

// flowRef is a pending flow and what the gateway read from it for the token request.
type flowRef struct {
	id, org, server  pgtype.UUID
	issuer, resource string
}

const storeSQL = `SELECT mcp_sign_in_store($1, $2, $3, $4, $5, $6::jsonb, $7::jsonb, now() + interval '1 hour', '{read}')`

// The storage of MCP sign-ins (ADR 0096, amendment of 2026-12-09, A1.4; issue #1796). Each spec acts as the
// login of a component: a member of the chart's group role, as the chart makes it (koinon_app for koinon-api,
// koinon_gateway for koinon-gateway, koinon_gateway_reseal for the re-seal Job). The database is migrated in
// the chart's order: koinon_app and its default privileges exist before the first migration.
var _ = Describe("MCP sign-ins", Ordered, func() {
	const (
		liveKey    = "gk-00000000000000a1"
		pendingKey = "gk-00000000000000a2"
		retiredKey = "gk-00000000000000a3"
	)
	var (
		pool                  *pgxpool.Pool
		api, gateway, reseal  string
		org, user, server     pgtype.UUID
		otherServer, signerID pgtype.UUID
		otherOrg              pgtype.UUID
	)
	v2 := func(key, note string) string {
		return `{"fmt":2,"recipient_key_id":"` + key + `","note":"koinon_test_not-a-real-envelope-` + note + `"}`
	}
	const v1 = `{"fmt":1,"kek_id":"k1","note":"koinon_test_not-a-real-envelope"}`

	owner := func(ctx context.Context, q string, args ...any) error {
		_, err := pool.Exec(ctx, q, args...)
		return err
	}
	// as runs fn on a connection that has switched to role.
	as := func(ctx context.Context, role string, fn func(c *pgxpool.Conn) error) error {
		GinkgoHelper()
		c, err := pool.Acquire(ctx)
		Expect(err).NotTo(HaveOccurred())
		defer c.Release()
		_, err = c.Exec(ctx, `SET ROLE `+role)
		Expect(err).NotTo(HaveOccurred())
		defer func() { _, _ = c.Exec(context.Background(), `RESET ROLE`) }()
		return fn(c)
	}
	execAs := func(ctx context.Context, role, q string, args ...any) error {
		GinkgoHelper()
		return as(ctx, role, func(c *pgxpool.Conn) error {
			_, err := c.Exec(ctx, q, args...)
			return err
		})
	}
	// store calls the store function as role, with what the gateway read from the flow, and returns the
	// sign-in ID.
	store := func(ctx context.Context, role string, f flowRef, access, refresh string) (pgtype.UUID, error) {
		GinkgoHelper()
		var id pgtype.UUID
		err := as(ctx, role, func(c *pgxpool.Conn) error {
			var r *string
			if refresh != "" {
				r = &refresh
			}
			return c.QueryRow(ctx, storeSQL, f.id, f.org, f.server, f.issuer, f.resource, access, r).Scan(&id)
		})
		return id, err
	}
	code := func(err error) string {
		var pg *pgconn.PgError
		if errors.As(err, &pg) {
			return pg.Code
		}
		return ""
	}
	denied := MatchError(ContainSubstring("permission denied"))
	// newFlow adds a pending flow for srv as the owner (koinon-api writes it in production).
	newFlow := func(ctx context.Context, srv pgtype.UUID, resource string) flowRef {
		GinkgoHelper()
		f := flowRef{org: org, server: srv, issuer: "https://as.example.com", resource: resource}
		Expect(pool.QueryRow(ctx, `INSERT INTO mcp_sign_in_flows (org_id, state, started_by, owner_kind, owner_id,
			mcp_server_id, issuer, resource, redirect_uri, scopes, code_verifier)
			VALUES ($1, md5(random()::text), $2, 'org', $1, $3, $4, $5,
				'https://koinon.example.com/oauth/callback', '{read}', $6::jsonb) RETURNING id`,
			org, signerID, srv, f.issuer, resource, v1).Scan(&f.id)).To(Succeed())
		return f
	}
	// newSignIn stores an active sign-in of srv through the store function, as the owner.
	newSignIn := func(ctx context.Context, srv pgtype.UUID) pgtype.UUID {
		GinkgoHelper()
		var id pgtype.UUID
		f := newFlow(ctx, srv, "https://mcp.example.com/mcp")
		Expect(pool.QueryRow(ctx, storeSQL, f.id, f.org, f.server, f.issuer, f.resource, v2(liveKey, "a"), v2(liveKey, "r")).Scan(&id)).To(Succeed())
		return id
	}

	BeforeAll(func(ctx SpecContext) {
		// A database on the process's own container: koinon_app is created there, and the shared-server rule of
		// pgtest does not apply to Durable.
		dsn := pgtest.Run(ctx, pgtest.Durable())
		var err error
		pool, err = pgxpool.New(ctx, dsn)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(pool.Close)
		for _, stmt := range []string{
			`DO $$ BEGIN CREATE ROLE koinon_app NOLOGIN; EXCEPTION WHEN duplicate_object THEN NULL; END $$`,
			`ALTER DEFAULT PRIVILEGES IN SCHEMA public GRANT SELECT, INSERT, UPDATE, DELETE ON TABLES TO koinon_app`,
			`ALTER DEFAULT PRIVILEGES IN SCHEMA public GRANT EXECUTE ON FUNCTIONS TO koinon_app`,
			`GRANT USAGE ON SCHEMA public TO koinon_app`,
		} {
			Expect(owner(ctx, stmt)).To(Succeed(), stmt)
		}
		pgtest.Migrate(ctx, dsn)
		db := stdlib.OpenDBFromPool(pool)
		DeferCleanup(db.Close)
		for _, r := range []string{migrations.GatewayRole, migrations.GatewayKeyAdminRole, migrations.GatewayResealRole} {
			Expect(pgtest.EnsureRole(ctx, db, r)).To(Succeed())
		}
		ok, err := migrations.GrantGateway(ctx, db)
		Expect(err).NotTo(HaveOccurred())
		Expect(ok).To(BeTrue())
		_, err = migrations.GrantGatewayKeyRoles(ctx, db)
		Expect(err).NotTo(HaveOccurred())

		n := signInRoleSeq.Add(1)
		api, gateway, reseal = fmt.Sprintf("signin_api_%d", n), fmt.Sprintf("signin_gateway_%d", n), fmt.Sprintf("signin_reseal_%d", n)
		for _, stmt := range []string{
			`CREATE ROLE ` + api + ` NOLOGIN IN ROLE koinon_app`,
			`CREATE ROLE ` + gateway + ` NOLOGIN IN ROLE ` + migrations.GatewayRole,
			`CREATE ROLE ` + reseal + ` NOLOGIN IN ROLE ` + migrations.GatewayResealRole,
		} {
			Expect(owner(ctx, stmt)).To(Succeed(), stmt)
		}

		org, user, _ = pgtest.NewOrg(ctx, pool)
		signerID = user
		otherOrg, _, _ = pgtest.NewOrg(ctx, pool)
		for _, id := range []*pgtype.UUID{&server, &otherServer} {
			Expect(pool.QueryRow(ctx, `INSERT INTO mcp_servers (org_id, name, url) VALUES ($1, 'm-'||substr(md5(random()::text), 1, 8),
				'https://mcp.example.com/mcp') RETURNING id`, org).Scan(id)).To(Succeed())
		}
		Expect(owner(ctx, `INSERT INTO gateway_recipient_keys (key_id, recipient, public_key, state, activated_at)
			VALUES ($1, 'hpke-aaaa-bbbb-cccc', 'koinon_test_not-a-real-public-key-0001-padding'::bytea, 'active', now())`, liveKey)).To(Succeed())
		Expect(owner(ctx, `INSERT INTO gateway_recipient_keys (key_id, recipient, public_key, state)
			VALUES ($1, 'hpke-aaaa-bbbb-cccc', 'koinon_test_not-a-real-public-key-0002-padding'::bytea, 'pending')`, pendingKey)).To(Succeed())
		Expect(owner(ctx, `INSERT INTO gateway_recipient_keys (key_id, recipient, public_key, state, retired_at)
			VALUES ($1, 'hpke-aaaa-bbbb-cccc', 'koinon_test_not-a-real-public-key-0003-padding'::bytea, 'retired', now())`, retiredKey)).To(Succeed())
	}, NodeTimeout(5*time.Minute))

	BeforeEach(func(ctx SpecContext) {
		for _, t := range []string{"mcp_sign_ins", "mcp_sign_in_flows", "mcp_oauth_clients"} {
			Expect(owner(ctx, `DELETE FROM `+t)).To(Succeed())
		}
	})

	Describe("the store function", func() {
		It("takes the owner, the server and the resource from the pending flow, and deletes the flow", func(ctx SpecContext) {
			flow := newFlow(ctx, server, "https://mcp.example.com/mcp")
			id, err := store(ctx, gateway, flow, v2(liveKey, "a"), v2(liveKey, "r"))
			Expect(err).NotTo(HaveOccurred())
			var (
				gotOrg, gotServer, gotSigner pgtype.UUID
				resource, status, kind       string
				version                      int64
			)
			Expect(pool.QueryRow(ctx, `SELECT org_id, mcp_server_id, signed_in_by, resource, status, owner_kind, refresh_version
				FROM mcp_sign_ins WHERE id = $1`, id).Scan(&gotOrg, &gotServer, &gotSigner, &resource, &status, &kind, &version)).To(Succeed())
			Expect([]any{gotOrg, gotServer, gotSigner, resource, status, kind, version}).To(Equal(
				[]any{org, server, signerID, "https://mcp.example.com/mcp", "active", "org", int64(1)}))
			var flows int
			Expect(pool.QueryRow(ctx, `SELECT count(*) FROM mcp_sign_in_flows`).Scan(&flows)).To(Succeed())
			Expect(flows).To(BeZero(), "the flow is spent")

			_, err = store(ctx, gateway, flow, v2(liveKey, "a2"), "")
			Expect(code(err)).To(Equal("P0002"), "a flow redeems once")
		})

		It("replaces the one sign-in of the server, clears the lease and increases the refresh version", func(ctx SpecContext) {
			id := newSignIn(ctx, server)
			Expect(execAs(ctx, gateway, `UPDATE mcp_sign_ins SET lease_holder = 'gw-0/boot', lease_until = now() + interval '30 seconds'
				WHERE org_id = $1 AND id = $2 AND status = 'active' AND (lease_until IS NULL OR lease_until < now())`, org, id)).To(Succeed())

			again, err := store(ctx, gateway, newFlow(ctx, server, "https://mcp.example.com/v2/mcp"), v2(liveKey, "a3"), "")
			Expect(err).NotTo(HaveOccurred())
			Expect(again).To(Equal(id), "a sign-in again replaces the row, it does not add one")
			var (
				version  int64
				holder   pgtype.Text
				refresh  []byte
				resource string
			)
			Expect(pool.QueryRow(ctx, `SELECT refresh_version, lease_holder, refresh_token, resource FROM mcp_sign_ins WHERE id = $1`, id).
				Scan(&version, &holder, &refresh, &resource)).To(Succeed())
			Expect(version).To(Equal(int64(2)))
			Expect(holder.Valid).To(BeFalse(), "the lease is free")
			Expect(refresh).To(BeNil(), "the AS gave no refresh token this time")
			Expect(resource).To(Equal("https://mcp.example.com/v2/mcp"), "the resource comes from the new flow")
		})

		It("refuses to overwrite a revoked sign-in and keeps the pending flow", func(ctx SpecContext) {
			id := newSignIn(ctx, server)
			Expect(execAs(ctx, api, `UPDATE mcp_sign_ins SET status = 'revoked' WHERE org_id = $1 AND id = $2`, org, id)).To(Succeed())

			flow := newFlow(ctx, server, "https://mcp.example.com/mcp")
			_, err := store(ctx, gateway, flow, v2(liveKey, "new"), v2(liveKey, "newr"))
			Expect(err).To(MatchError(ContainSubstring("revoked")))
			Expect(code(err)).To(Equal("55000"))
			var status string
			var access []byte
			Expect(pool.QueryRow(ctx, `SELECT status, access_token FROM mcp_sign_ins WHERE id = $1`, id).Scan(&status, &access)).To(Succeed())
			Expect(status).To(Equal("revoked"))
			Expect(string(access)).To(ContainSubstring("envelope-a\""), "the old envelope stays until the delete")
			var flows int
			Expect(pool.QueryRow(ctx, `SELECT count(*) FROM mcp_sign_in_flows WHERE id = $1`, flow.id).Scan(&flows)).To(Succeed())
			Expect(flows).To(Equal(1))

			By("the person signs in again after the delete")
			Expect(execAs(ctx, api, `DELETE FROM mcp_sign_ins WHERE org_id = $1 AND id = $2`, org, id)).To(Succeed())
			_, err = store(ctx, gateway, flow, v2(liveKey, "new"), "")
			Expect(err).NotTo(HaveOccurred())
		})

		It("refuses an expired flow, a flow that does not exist and a token under a KEK", func(ctx SpecContext) {
			flow := newFlow(ctx, server, "https://mcp.example.com/mcp")
			_, err := store(ctx, gateway, flow, v1, "")
			Expect(err).To(MatchError(ContainSubstring("envelope v2")))
			Expect(owner(ctx, `UPDATE mcp_sign_in_flows SET expires_at = now() - interval '1 second' WHERE id = $1`, flow.id)).To(Succeed())
			_, err = store(ctx, gateway, flow, v2(liveKey, "a"), "")
			Expect(err).To(MatchError(ContainSubstring("expired")))
			Expect(code(err)).To(Equal("P0002"))
			none := flow
			Expect(none.id.Scan("018f0000-0000-7000-8000-000000000000")).To(Succeed())
			_, err = store(ctx, gateway, none, v2(liveKey, "a"), "")
			Expect(code(err)).To(Equal("P0002"))
		})

		// A1.5 relies on this: the stored resource is the one that the gateway sent to the AS.
		It("refuses a flow whose org, server, issuer or resource is not what the gateway used, and keeps the flow", func(ctx SpecContext) {
			flow := newFlow(ctx, server, "https://mcp.example.com/mcp")
			other := otherOrg
			for name, f := range map[string]flowRef{
				"resource": {id: flow.id, org: org, server: server, issuer: flow.issuer, resource: "https://other.example.com/mcp"},
				"issuer":   {id: flow.id, org: org, server: server, issuer: "https://other.example.com", resource: flow.resource},
				"server":   {id: flow.id, org: org, server: otherServer, issuer: flow.issuer, resource: flow.resource},
				"org":      {id: flow.id, org: other, server: server, issuer: flow.issuer, resource: flow.resource},
			} {
				_, err := store(ctx, gateway, f, v2(liveKey, "a"), "")
				Expect(err).To(MatchError(ContainSubstring("does not match the token request")), name)
				Expect(code(err)).To(Equal("22023"), name)
			}
			var flows, signIns int
			Expect(pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM mcp_sign_in_flows WHERE id = $1), (SELECT count(*) FROM mcp_sign_ins)`, flow.id).
				Scan(&flows, &signIns)).To(Succeed())
			Expect([]int{flows, signIns}).To(Equal([]int{1, 0}))
			_, err := store(ctx, gateway, flow, v2(liveKey, "a"), "")
			Expect(err).NotTo(HaveOccurred(), "the values the gateway used")
		})
	})

	Describe("the grants of koinon-gateway", func() {
		It("lets it read a sign-in and update its refresh columns, and nothing more", func(ctx SpecContext) {
			id := newSignIn(ctx, server)
			Expect(execAs(ctx, gateway, `SELECT access_token, refresh_token, resource, refresh_version FROM mcp_sign_ins`)).To(Succeed())
			Expect(execAs(ctx, gateway, `UPDATE mcp_sign_ins SET access_token = $3::jsonb, refresh_token = $4::jsonb,
				expires_at = now() + interval '1 hour', scopes = '{read,write}', refreshed_at = now(), last_error = NULL,
				refresh_version = refresh_version + 1, lease_holder = NULL, lease_until = NULL
				WHERE org_id = $1 AND id = $2 AND status = 'active'`, org, id, v2(liveKey, "a2"), v2(liveKey, "r2"))).To(Succeed())

			for _, set := range []string{
				`resource = 'https://other.example.com/mcp'`, `issuer = 'https://other.example.com'`,
				`owner_id = owner_id`, `owner_kind = owner_kind`, `mcp_server_id = mcp_server_id`,
				`signed_in_by = NULL`, `signed_in_at = now()`, `org_id = org_id`,
			} {
				Expect(execAs(ctx, gateway, `UPDATE mcp_sign_ins SET `+set+` WHERE id = $1`, id)).To(denied, set)
			}
			Expect(execAs(ctx, gateway, `DELETE FROM mcp_sign_ins WHERE id = $1`, id)).To(denied)
			Expect(execAs(ctx, gateway, `INSERT INTO mcp_sign_ins (org_id, owner_kind, owner_id, mcp_server_id, issuer, resource,
				access_token, status) VALUES ($1, 'org', $1, $2, 'https://as.example.com', 'https://mcp.example.com/mcp', $3::jsonb, 'active')`,
				org, otherServer, v2(liveKey, "x"))).To(denied, "it stores a sign-in only through the store function")
		})

		It("lets it read the inputs of the token request of a pending flow, not its verifier", func(ctx SpecContext) {
			newFlow(ctx, server, "https://mcp.example.com/mcp")
			Expect(execAs(ctx, gateway, `SELECT org_id, id, mcp_server_id, issuer, resource, redirect_uri, scopes, expires_at
				FROM mcp_sign_in_flows`)).To(Succeed())
			for _, col := range []string{"code_verifier", "state", "started_by"} {
				Expect(execAs(ctx, gateway, `SELECT `+col+` FROM mcp_sign_in_flows`)).To(denied, col)
			}
			Expect(execAs(ctx, gateway, `UPDATE mcp_sign_in_flows SET expires_at = now()`)).To(denied)
			Expect(execAs(ctx, gateway, `DELETE FROM mcp_sign_in_flows`)).To(denied)
		})

		It("lets it add and update its DCR registrations only", func(ctx SpecContext) {
			Expect(execAs(ctx, gateway, `INSERT INTO mcp_oauth_clients (org_id, issuer, source, client_id, token_endpoint_auth_method,
				client_secret, registration_access_token, registration_client_uri)
				VALUES ($1, 'https://as.example.com', 'dcr', 'dcr-client', 'client_secret_basic', $2::jsonb, $3::jsonb,
					'https://as.example.com/register/dcr-client')`, org, v2(liveKey, "cs"), v2(liveKey, "rat"))).To(Succeed())
			Expect(execAs(ctx, gateway, `UPDATE mcp_oauth_clients SET client_secret = $2::jsonb WHERE org_id = $1 AND issuer = 'https://as.example.com'`,
				org, v2(liveKey, "cs2"))).To(Succeed())
			Expect(execAs(ctx, gateway, `UPDATE mcp_oauth_clients SET issuer = 'https://other.example.com'`)).To(denied)
			Expect(execAs(ctx, gateway, `UPDATE mcp_oauth_clients SET source = 'admin'`)).To(denied)
			Expect(execAs(ctx, gateway, `DELETE FROM mcp_oauth_clients`)).To(denied)
			Expect(execAs(ctx, gateway, `INSERT INTO mcp_oauth_clients (org_id, issuer, source, client_id, token_endpoint_auth_method)
				VALUES ($1, 'https://as2.example.com', 'admin', 'admin-client', 'none')`, org)).
				To(MatchError(ContainSubstring("only the clients it registers")))

			Expect(owner(ctx, `INSERT INTO mcp_oauth_clients (org_id, issuer, source, client_id, token_endpoint_auth_method)
				VALUES ($1, 'https://as3.example.com', 'admin', 'admin-client', 'none')`, org)).To(Succeed())
			Expect(execAs(ctx, gateway, `UPDATE mcp_oauth_clients SET client_id = 'taken' WHERE issuer = 'https://as3.example.com'`)).
				To(MatchError(ContainSubstring("only the clients it registers")))
		})
	})

	Describe("the grants of koinon-api", func() {
		It("lets it read a sign-in without its tokens, revoke it and delete it, and write nothing else", func(ctx SpecContext) {
			id := newSignIn(ctx, server)
			Expect(execAs(ctx, api, `SELECT org_id, id, owner_kind, owner_id, mcp_server_id, issuer, resource, signed_in_by, signed_in_at,
				expires_at, scopes, status, refreshed_at, last_error, refresh_version, lease_holder, lease_until, created_at, updated_at
				FROM mcp_sign_ins`)).To(Succeed())
			for _, col := range []string{"access_token", "refresh_token", "*"} {
				Expect(execAs(ctx, api, `SELECT `+col+` FROM mcp_sign_ins`)).To(denied, col)
			}
			for _, set := range []string{
				`resource = 'https://other.example.com/mcp'`, `access_token = NULL`, `refresh_token = NULL`,
				`refresh_version = refresh_version + 1`, `lease_holder = NULL`, `mcp_server_id = mcp_server_id`,
			} {
				Expect(execAs(ctx, api, `UPDATE mcp_sign_ins SET `+set+` WHERE id = $1`, id)).To(denied, set)
			}
			Expect(execAs(ctx, api, `INSERT INTO mcp_sign_ins (org_id, owner_kind, owner_id, mcp_server_id, issuer, resource, status)
				VALUES ($1, 'org', $1, $2, 'https://as.example.com', 'https://mcp.example.com/mcp', 'needs_sign_in')`, org, otherServer)).To(denied)
			_, err := store(ctx, api, newFlow(ctx, otherServer, "https://mcp.example.com/mcp"), v2(liveKey, "a"), "")
			Expect(err).To(denied, "the store function is the gateway's")

			Expect(execAs(ctx, api, `UPDATE mcp_sign_ins SET status = 'revoked' WHERE org_id = $1 AND id = $2`, org, id)).To(Succeed())
			Expect(execAs(ctx, api, `DELETE FROM mcp_sign_ins WHERE org_id = $1 AND id = $2`, org, id)).To(Succeed())
		})

		It("lets it write the pending flows", func(ctx SpecContext) {
			Expect(execAs(ctx, api, `INSERT INTO mcp_sign_in_flows (org_id, state, started_by, owner_kind, owner_id,
				mcp_server_id, issuer, resource, redirect_uri, code_verifier)
				VALUES ($1, 'koinon_test_state_0001', $2, 'org', $1, $3, 'https://as.example.com', 'https://mcp.example.com/mcp',
					'https://koinon.example.com/oauth/callback', $4::jsonb)`, org, signerID, server, v1)).To(Succeed())
			Expect(execAs(ctx, api, `SELECT code_verifier FROM mcp_sign_in_flows WHERE state = 'koinon_test_state_0001'`)).To(Succeed())
			Expect(execAs(ctx, api, `UPDATE mcp_sign_in_flows SET code_verifier = NULL, expires_at = now() WHERE state = 'koinon_test_state_0001'`)).
				To(Succeed(), "keys forget expires the flow of a lost verifier")
			for _, set := range []string{
				`resource = 'https://other.example.com/mcp'`, `issuer = 'https://other.example.com'`, `mcp_server_id = mcp_server_id`,
				`org_id = org_id`, `owner_id = owner_id`, `redirect_uri = 'https://other.example.com/cb'`, `scopes = '{}'`, `started_by = started_by`,
			} {
				Expect(execAs(ctx, api, `UPDATE mcp_sign_in_flows SET `+set+` WHERE state = 'koinon_test_state_0001'`)).To(denied, set)
			}
			Expect(execAs(ctx, api, `DELETE FROM mcp_sign_in_flows WHERE state = 'koinon_test_state_0001'`)).To(Succeed())
		})

		It("lets it write an admin-entered client, with its secret sealed, and never read a secret", func(ctx SpecContext) {
			Expect(execAs(ctx, api, `INSERT INTO mcp_oauth_clients (org_id, issuer, source, client_id, token_endpoint_auth_method, client_secret)
				VALUES ($1, 'https://as.example.com', 'admin', 'admin-client', 'client_secret_basic', $2::jsonb)`, org, v2(liveKey, "cs"))).To(Succeed())
			Expect(execAs(ctx, api, `UPDATE mcp_oauth_clients SET client_secret = $2::jsonb WHERE org_id = $1 AND issuer = 'https://as.example.com'`,
				org, v2(liveKey, "cs2"))).To(Succeed())
			Expect(execAs(ctx, api, `SELECT id, issuer, source, client_id, token_endpoint_auth_method FROM mcp_oauth_clients`)).To(Succeed())
			for _, col := range []string{"client_secret", "registration_access_token", "*"} {
				Expect(execAs(ctx, api, `SELECT `+col+` FROM mcp_oauth_clients`)).To(denied, col)
			}
			Expect(execAs(ctx, api, `UPDATE mcp_oauth_clients SET registration_access_token = NULL`)).To(denied)
			Expect(execAs(ctx, api, `UPDATE mcp_oauth_clients SET issuer = 'https://other.example.com'`)).To(denied)
			Expect(execAs(ctx, api, `INSERT INTO mcp_oauth_clients (org_id, issuer, source, client_id, token_endpoint_auth_method)
				VALUES ($1, 'https://as2.example.com', 'dcr', 'dcr-client', 'none')`, org)).
				To(MatchError(ContainSubstring("only the clients that an admin entered")))

			Expect(owner(ctx, `INSERT INTO mcp_oauth_clients (org_id, issuer, source, client_id, token_endpoint_auth_method)
				VALUES ($1, 'https://as3.example.com', 'dcr', 'dcr-client', 'none')`, org)).To(Succeed())
			Expect(execAs(ctx, api, `UPDATE mcp_oauth_clients SET client_id = 'taken' WHERE issuer = 'https://as3.example.com'`)).
				To(MatchError(ContainSubstring("only the clients that an admin entered")))
			Expect(execAs(ctx, api, `DELETE FROM mcp_oauth_clients WHERE org_id = $1`, org)).To(Succeed(), "a deleted server or a changed issuer")
		})
	})

	Describe("the grants of the re-seal Job", func() {
		It("lets it read and write the sealed columns only", func(ctx SpecContext) {
			id := newSignIn(ctx, server)
			Expect(owner(ctx, `INSERT INTO mcp_oauth_clients (org_id, issuer, source, client_id, token_endpoint_auth_method, client_secret)
				VALUES ($1, 'https://as.example.com', 'dcr', 'c', 'client_secret_basic', $2::jsonb)`, org, v2(liveKey, "cs"))).To(Succeed())
			Expect(execAs(ctx, reseal, `UPDATE mcp_sign_ins SET access_token = $3::jsonb, refresh_token = $3::jsonb
				WHERE org_id = $1 AND id = $2 AND access_token = (SELECT access_token FROM mcp_sign_ins WHERE org_id = $1 AND id = $2)`,
				org, id, v2(liveKey, "resealed"))).To(Succeed())
			Expect(execAs(ctx, reseal, `UPDATE mcp_oauth_clients SET client_secret = $2::jsonb, registration_access_token = NULL
				WHERE org_id = $1`, org, v2(liveKey, "cs-resealed"))).To(Succeed())
			for _, q := range []string{
				`SELECT resource FROM mcp_sign_ins`, `UPDATE mcp_sign_ins SET status = 'lost'`, `DELETE FROM mcp_sign_ins`,
				`SELECT client_id FROM mcp_oauth_clients`, `UPDATE mcp_oauth_clients SET client_id = 'x'`, `SELECT id FROM mcp_sign_in_flows`,
			} {
				Expect(execAs(ctx, reseal, q)).To(denied, q)
			}
		})
	})

	Describe("the status trigger", func() {
		It("lets koinon-gateway set only needs_sign_in or lost", func(ctx SpecContext) {
			id := newSignIn(ctx, server)
			set := func(status string) error {
				return execAs(ctx, gateway, `UPDATE mcp_sign_ins SET status = $3 WHERE org_id = $1 AND id = $2`, org, id, status)
			}
			Expect(set("needs_sign_in")).To(Succeed())
			Expect(set("active")).To(MatchError(ContainSubstring("only to needs_sign_in or lost")))
			Expect(set("revoked")).To(MatchError(ContainSubstring("only to needs_sign_in or lost")))
			Expect(set("lost")).To(Succeed())
		})

		It("lets koinon-api set only revoked", func(ctx SpecContext) {
			id := newSignIn(ctx, server)
			set := func(status string) error {
				return execAs(ctx, api, `UPDATE mcp_sign_ins SET status = $3 WHERE org_id = $1 AND id = $2`, org, id, status)
			}
			Expect(set("needs_sign_in")).To(MatchError(ContainSubstring("only to revoked")))
			Expect(set("lost")).To(MatchError(ContainSubstring("only to revoked")))
			Expect(set("revoked")).To(Succeed())
			Expect(set("revoked")).To(Succeed(), "a second revoke changes nothing")
		})

		It("keeps new tokens off a revoked sign-in, and moves no revoked sign-in back", func(ctx SpecContext) {
			id := newSignIn(ctx, server)
			Expect(execAs(ctx, api, `UPDATE mcp_sign_ins SET status = 'revoked' WHERE org_id = $1 AND id = $2`, org, id)).To(Succeed())
			Expect(execAs(ctx, gateway, `UPDATE mcp_sign_ins SET access_token = $3::jsonb, refresh_version = refresh_version + 1
				WHERE org_id = $1 AND id = $2`, org, id, v2(liveKey, "late"))).To(MatchError(ContainSubstring("revoked sign-in does not change")))
			Expect(execAs(ctx, gateway, `UPDATE mcp_sign_ins SET status = 'needs_sign_in' WHERE org_id = $1 AND id = $2`, org, id)).
				To(MatchError(ContainSubstring("revoked sign-in does not change")))
		})

		It("keeps the re-seal Job off a revoked sign-in", func(ctx SpecContext) {
			id := newSignIn(ctx, server)
			Expect(execAs(ctx, api, `UPDATE mcp_sign_ins SET status = 'revoked' WHERE org_id = $1 AND id = $2`, org, id)).To(Succeed())
			Expect(execAs(ctx, reseal, `UPDATE mcp_sign_ins SET access_token = $3::jsonb WHERE org_id = $1 AND id = $2`, org, id, v2(liveKey, "resealed"))).
				To(MatchError(ContainSubstring("revoked sign-in does not change")))
		})

		It("needs a new refresh version for new tokens from the gateway", func(ctx SpecContext) {
			id := newSignIn(ctx, server)
			Expect(execAs(ctx, gateway, `UPDATE mcp_sign_ins SET access_token = $3::jsonb WHERE org_id = $1 AND id = $2`, org, id, v2(liveKey, "same-version"))).
				To(MatchError(ContainSubstring("new refresh version")))
			Expect(execAs(ctx, gateway, `UPDATE mcp_sign_ins SET refresh_version = 0 WHERE org_id = $1 AND id = $2`, org, id)).
				To(HaveOccurred(), "the version never goes down")
		})
	})

	Describe("the key check", func() {
		It("refuses a v1 envelope and a v2 envelope whose key is not active or retiring, on both tables", func(ctx SpecContext) {
			id := newSignIn(ctx, server)
			setToken := func(col, value string) error {
				return owner(ctx, `UPDATE mcp_sign_ins SET `+col+` = $3::jsonb WHERE org_id = $1 AND id = $2`, org, id, value)
			}
			Expect(owner(ctx, `INSERT INTO mcp_oauth_clients (org_id, issuer, source, client_id, token_endpoint_auth_method)
				VALUES ($1, 'https://as.example.com', 'dcr', 'c', 'client_secret_basic')`, org)).To(Succeed())
			setClient := func(col, value string) error {
				return owner(ctx, `UPDATE mcp_oauth_clients SET `+col+` = $2::jsonb WHERE org_id = $1`, org, value)
			}
			for _, t := range []struct {
				set  func(col, value string) error
				cols []string
			}{
				{setToken, []string{"access_token", "refresh_token"}},
				{setClient, []string{"client_secret", "registration_access_token"}},
			} {
				set := t.set
				for _, col := range t.cols {
					Expect(set(col, v1)).To(MatchError(ContainSubstring("only an envelope v2")), col)
					Expect(set(col, v2("gk-00000000000000ff", "x"))).To(MatchError(ContainSubstring("active or retiring")), col+": no such key")
					Expect(set(col, v2(pendingKey, "x"))).To(MatchError(ContainSubstring("active or retiring")), col+": a pending key")
					Expect(set(col, v2(retiredKey, "x"))).To(MatchError(ContainSubstring("active or retiring")), col+": a retired key")
					Expect(set(col, v2(liveKey, "x"))).To(Succeed(), col)
				}
			}
		})

		It("counts the tokens, the client secrets and the registration access tokens that name a key", func(ctx SpecContext) {
			inUse := func(key string) int64 {
				GinkgoHelper()
				var n int64
				Expect(pool.QueryRow(ctx, `SELECT gateway_recipient_key_in_use($1)`, key).Scan(&n)).To(Succeed())
				return n
			}
			Expect(inUse(liveKey)).To(BeZero())
			newSignIn(ctx, server) // an access token and a refresh token
			Expect(inUse(liveKey)).To(Equal(int64(2)))
			Expect(owner(ctx, `INSERT INTO mcp_oauth_clients (org_id, issuer, source, client_id, token_endpoint_auth_method,
				client_secret, registration_access_token) VALUES ($1, 'https://as.example.com', 'dcr', 'c', 'client_secret_basic', $2::jsonb, $2::jsonb)`,
				org, v2(liveKey, "c"))).To(Succeed())
			Expect(inUse(liveKey)).To(Equal(int64(4)))
			Expect(inUse(pendingKey)).To(BeZero())
		})
	})

	It("classes a member of both koinon_gateway and koinon_app as the gateway, which cannot set active, revive a revoked row or write the resource", func(ctx SpecContext) {
		both := fmt.Sprintf("signin_both_%d", signInRoleSeq.Add(1))
		Expect(owner(ctx, `CREATE ROLE `+both+` NOLOGIN IN ROLE koinon_app, `+migrations.GatewayRole)).To(Succeed())
		var class string
		Expect(as(ctx, both, func(c *pgxpool.Conn) error {
			return c.QueryRow(ctx, `SELECT mcp_sign_in_writer('mcp_sign_ins')`).Scan(&class)
		})).To(Succeed())
		Expect(class).To(Equal("gateway"))

		id := newSignIn(ctx, server)
		Expect(execAs(ctx, both, `UPDATE mcp_sign_ins SET status = 'needs_sign_in' WHERE org_id = $1 AND id = $2`, org, id)).To(Succeed())
		Expect(execAs(ctx, both, `UPDATE mcp_sign_ins SET status = 'active' WHERE org_id = $1 AND id = $2`, org, id)).
			To(MatchError(ContainSubstring("only to needs_sign_in or lost")))
		Expect(execAs(ctx, both, `UPDATE mcp_sign_ins SET resource = 'https://other.example.com/mcp' WHERE org_id = $1 AND id = $2`, org, id)).To(denied)
		Expect(execAs(ctx, api, `UPDATE mcp_sign_ins SET status = 'revoked' WHERE org_id = $1 AND id = $2`, org, id)).To(Succeed())
		for _, status := range []string{"active", "needs_sign_in"} {
			Expect(execAs(ctx, both, `UPDATE mcp_sign_ins SET status = $3 WHERE org_id = $1 AND id = $2`, org, id, status)).
				To(MatchError(ContainSubstring("revoked sign-in does not change")), status)
		}
	})

	// The migration grants koinon_app nothing: every migrate narrows it again (grantAppMCPSignIns).
	It("narrows koinon_app again on each migrate, after default privileges widened it", func(ctx SpecContext) {
		for _, stmt := range []string{
			`GRANT ALL ON mcp_sign_ins, mcp_sign_in_flows, mcp_oauth_clients TO koinon_app`,
			`GRANT EXECUTE ON FUNCTION mcp_sign_in_store(uuid, uuid, uuid, text, text, jsonb, jsonb, timestamptz, text[]) TO koinon_app`,
		} {
			Expect(owner(ctx, stmt)).To(Succeed(), stmt)
		}
		Expect(execAs(ctx, api, `SELECT access_token FROM mcp_sign_ins`)).To(Succeed(), "the widened state")

		db := stdlib.OpenDBFromPool(pool)
		DeferCleanup(db.Close)
		for range 2 {
			_, err := migrations.GrantGatewayKeyRoles(ctx, db)
			Expect(err).NotTo(HaveOccurred())
		}
		for _, q := range []string{
			`SELECT access_token FROM mcp_sign_ins`, `SELECT refresh_token FROM mcp_sign_ins`, `UPDATE mcp_sign_ins SET resource = resource`,
			`INSERT INTO mcp_sign_ins (org_id) VALUES (NULL)`, `TRUNCATE mcp_sign_ins`,
			`UPDATE mcp_sign_in_flows SET resource = resource`, `UPDATE mcp_sign_in_flows SET issuer = issuer`,
			`UPDATE mcp_sign_in_flows SET mcp_server_id = mcp_server_id`,
			`SELECT client_secret FROM mcp_oauth_clients`, `SELECT registration_access_token FROM mcp_oauth_clients`,
			`UPDATE mcp_oauth_clients SET registration_access_token = NULL`, `UPDATE mcp_oauth_clients SET issuer = issuer`,
		} {
			Expect(execAs(ctx, api, q)).To(denied, q)
		}
		_, err := store(ctx, api, newFlow(ctx, otherServer, "https://mcp.example.com/mcp"), v2(liveKey, "a"), "")
		Expect(err).To(denied, "the store function is the gateway's")
		for _, q := range []string{
			`SELECT status, resource FROM mcp_sign_ins`, `UPDATE mcp_sign_ins SET status = 'revoked' WHERE false`, `DELETE FROM mcp_sign_ins WHERE false`,
			`SELECT * FROM mcp_sign_in_flows`, `UPDATE mcp_sign_in_flows SET expires_at = now() WHERE false`,
			`SELECT client_id FROM mcp_oauth_clients`, `UPDATE mcp_oauth_clients SET client_secret = NULL WHERE false`,
		} {
			Expect(execAs(ctx, api, q)).To(Succeed(), q)
		}
	})

	It("refuses a second org sign-in of one server and an org owner that is not the org", func(ctx SpecContext) {
		newSignIn(ctx, server)
		err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `INSERT INTO mcp_sign_ins (org_id, owner_kind, owner_id, mcp_server_id, issuer, resource, status)
				VALUES ($1, 'org', $1, $2, 'https://as.example.com', 'https://mcp.example.com/mcp', 'needs_sign_in')`, org, server)
			return err
		})
		Expect(err).To(MatchError(ContainSubstring("mcp_sign_ins_one_per_owner")))
		Expect(owner(ctx, `INSERT INTO mcp_sign_ins (org_id, owner_kind, owner_id, mcp_server_id, issuer, resource, status)
			VALUES ($1, 'org', $2, $3, 'https://as.example.com', 'https://mcp.example.com/mcp', 'needs_sign_in')`, org, signerID, otherServer)).
			To(MatchError(ContainSubstring("mcp_sign_ins_org_owner")))
	})
})
