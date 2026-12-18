// SPDX-License-Identifier: Apache-2.0

package migrations_test

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/pressly/goose/v3"

	"github.com/stateracloud/koinon/internal/db/migrations"
	"github.com/stateracloud/koinon/internal/db/store"
	"github.com/stateracloud/koinon/internal/testing/pgtest"
)

var registryRoleSeq atomic.Int64

// The storage of registry connections (ADR 0139 decision 9, #2005; migration 00163). The sealed login follows the
// path of the MCP sign-in tokens (ADR 0096 A1.1, A1.4, A6.3): koinon_app writes it but never reads it, koinon-gateway
// reads it with its own role, and the re-seal Job reads and rewrites it. Each spec acts as the login of a component: a
// member of the chart's group role. The database is migrated in the chart's order: koinon_app and its default
// privileges exist before the first migration.
var _ = Describe("Registry connections", Ordered, func() {
	const (
		liveKey  = "gk-00000000000000b1"
		otherKey = "gk-00000000000000b2"
	)
	var (
		pool                       *pgxpool.Pool
		db                         *sql.DB
		api, gateway, reseal, keys string
		org                        pgtype.UUID
	)
	v2 := func(key, note string) string {
		return `{"fmt":2,"recipient_key_id":"` + key + `","note":"koinon_test_not-a-real-envelope-` + note + `"}`
	}
	owner := func(ctx context.Context, q string, args ...any) error {
		_, err := pool.Exec(ctx, q, args...)
		return err
	}
	// as runs q on a connection that has switched to role, and scans one row into dest when dest is given.
	as := func(ctx context.Context, role, q string, args []any, dest ...any) error {
		GinkgoHelper()
		c, err := pool.Acquire(ctx)
		Expect(err).NotTo(HaveOccurred())
		defer c.Release()
		_, err = c.Exec(ctx, `SET ROLE `+role)
		Expect(err).NotTo(HaveOccurred())
		defer func() { _, _ = c.Exec(context.Background(), `RESET ROLE`) }()
		if len(dest) == 0 {
			_, err = c.Exec(ctx, q, args...)
			return err
		}
		return c.QueryRow(ctx, q, args...).Scan(dest...)
	}
	denied := MatchError(ContainSubstring("permission denied"))
	hashOf := func(text string) string {
		sum := sha256.Sum256([]byte(text))
		return "sha256:" + hex.EncodeToString(sum[:])
	}
	// add stores a connection with a login sealed to key, as koinon-api, and returns its ID.
	add := func(ctx context.Context, host, key string) pgtype.UUID {
		GinkgoHelper()
		var id pgtype.UUID
		Expect(as(ctx, api, `INSERT INTO registry_connections (org_id, id, name, host, login_scheme, login)
			VALUES ($1, gen_random_uuid(), 'r', $2, 'bearer', $3::jsonb) RETURNING id`,
			[]any{org, host, v2(key, host)}, &id)).To(Succeed())
		return id
	}

	BeforeAll(func(ctx SpecContext) {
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
		db = stdlib.OpenDBFromPool(pool)
		DeferCleanup(db.Close)
		for _, r := range []string{migrations.GatewayRole, migrations.GatewayKeyAdminRole, migrations.GatewayResealRole} {
			Expect(pgtest.EnsureRole(ctx, db, r)).To(Succeed())
		}
		ok, err := migrations.GrantGateway(ctx, db)
		Expect(err).NotTo(HaveOccurred())
		Expect(ok).To(BeTrue())
		_, err = migrations.GrantGatewayKeyRoles(ctx, db)
		Expect(err).NotTo(HaveOccurred())

		n := registryRoleSeq.Add(1)
		api, gateway = fmt.Sprintf("registry_api_%d", n), fmt.Sprintf("registry_gateway_%d", n)
		reseal, keys = fmt.Sprintf("registry_reseal_%d", n), fmt.Sprintf("registry_keys_%d", n)
		for _, stmt := range []string{
			`CREATE ROLE ` + api + ` NOLOGIN IN ROLE koinon_app`,
			`CREATE ROLE ` + gateway + ` NOLOGIN IN ROLE ` + migrations.GatewayRole,
			`CREATE ROLE ` + reseal + ` NOLOGIN IN ROLE ` + migrations.GatewayResealRole,
			`CREATE ROLE ` + keys + ` NOLOGIN IN ROLE ` + migrations.GatewayKeyAdminRole,
		} {
			Expect(owner(ctx, stmt)).To(Succeed(), stmt)
		}
		org, _, _ = pgtest.NewOrg(ctx, pool)
		Expect(owner(ctx, `INSERT INTO gateway_recipient_keys (key_id, recipient, public_key, state, activated_at)
			VALUES ($1, 'hpke-aaaa-bbbb-cccc', 'koinon_test_not-a-real-public-key-0001-padding'::bytea, 'active', now())`, liveKey)).To(Succeed())
		Expect(owner(ctx, `INSERT INTO gateway_recipient_keys (key_id, recipient, public_key, state, activated_at, retiring_at)
			VALUES ($1, 'hpke-aaaa-bbbb-cccc', 'koinon_test_not-a-real-public-key-0002-padding'::bytea, 'retiring', now(), now())`, otherKey)).To(Succeed())
	}, NodeTimeout(5*time.Minute))

	BeforeEach(func(ctx SpecContext) {
		Expect(owner(ctx, `DELETE FROM registry_connections`)).To(Succeed())
	})

	It("lets koinon-api write the login but never read it", func(ctx SpecContext) {
		id := add(ctx, "a.example.com", liveKey)
		var s string
		Expect(as(ctx, api, `SELECT login::text FROM registry_connections WHERE id = $1`, []any{id}, &s)).To(denied)
		Expect(as(ctx, api, `SELECT * FROM registry_connections WHERE id = $1`, []any{id}, &s)).To(denied)
		Expect(as(ctx, api, `SELECT login_hash FROM registry_connections WHERE id = $1`, []any{id}, &s)).To(Succeed())
		Expect(s).To(HavePrefix("sha256:"))
		Expect(as(ctx, api, `UPDATE registry_connections SET login = $2::jsonb WHERE id = $1`, []any{id, v2(liveKey, "new")})).To(Succeed())
		// A RETURNING of the login is a read too.
		Expect(as(ctx, api, `UPDATE registry_connections SET name = 'x' WHERE id = $1 RETURNING login::text`, []any{id}, &s)).To(denied)
		Expect(as(ctx, api, `DELETE FROM registry_connections WHERE id = $1`, []any{id})).To(Succeed())
	})

	It("runs every query of koinon-api and the reconciler as koinon_app", func(ctx SpecContext) {
		c, err := pool.Acquire(ctx)
		Expect(err).NotTo(HaveOccurred())
		defer c.Release()
		_, err = c.Exec(ctx, `SET ROLE `+api)
		Expect(err).NotTo(HaveOccurred())
		defer func() { _, _ = c.Exec(context.Background(), `RESET ROLE`) }()
		q := store.New(c)
		none := []string{}

		var id pgtype.UUID
		Expect(id.Scan("0b9f1a2c-4444-4c2d-8e3f-0000000000a1")).To(Succeed())
		row, err := q.CreateRegistryConnection(ctx, store.CreateRegistryConnectionParams{
			OrgID: org, ID: id, Name: "r", Host: "q.example.com", Port: 443, LoginScheme: "bearer", Login: []byte(v2(liveKey, "q")),
			PathPrefixes: none, Formats: none, DownloadHosts: none, GoHosts: none, Placeholders: none,
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(row.Host).To(Equal("q.example.com"))
		_, err = q.GetRegistryConnection(ctx, store.GetRegistryConnectionParams{OrgID: org, ID: id})
		Expect(err).NotTo(HaveOccurred())
		_, err = q.ListRegistryConnections(ctx, org)
		Expect(err).NotTo(HaveOccurred())
		_, err = q.UpdateRegistryConnection(ctx, store.UpdateRegistryConnectionParams{
			OrgID: org, ID: id, Name: "r2", Host: "q.example.com", Port: 443, LoginScheme: "bearer",
			PathPrefixes: none, Formats: none, DownloadHosts: none, GoHosts: none, Placeholders: none,
		})
		Expect(err).NotTo(HaveOccurred())
		_, err = q.UpdateRegistryConnectionWithLogin(ctx, store.UpdateRegistryConnectionWithLoginParams{
			OrgID: org, ID: id, Name: "r3", Host: "q2.example.com", Port: 443, LoginScheme: "bearer", Login: []byte(v2(liveKey, "q2")),
			PathPrefixes: none, Formats: none, DownloadHosts: none, GoHosts: none, Placeholders: none,
		})
		Expect(err).NotTo(HaveOccurred())
		_, err = q.ListGrantedRegistryConnections(ctx, org)
		Expect(err).NotTo(HaveOccurred())
		_, err = q.ListRegistryConnectionGrants(ctx, store.ListRegistryConnectionGrantsParams{OrgID: org, RegistryConnectionID: id})
		Expect(err).NotTo(HaveOccurred())
		n, err := q.DeleteRegistryConnection(ctx, store.DeleteRegistryConnectionParams{OrgID: org, ID: id})
		Expect(err).NotTo(HaveOccurred())
		Expect(n).To(Equal(int64(1)))
	})

	It("keeps a login with its registry: a new host, port, scheme or user name needs a new login in the same UPDATE", func(ctx SpecContext) {
		id := add(ctx, "l.example.com", liveKey)
		follows := MatchError(ContainSubstring("needs a new login"))
		for _, set := range []string{`host = 'attacker.example.com'`, `port = 8443`, `login_scheme = 'basic', login_user = 'u'`} {
			Expect(as(ctx, api, `UPDATE registry_connections SET `+set+` WHERE id = $1`, []any{id})).To(follows, set)
		}
		Expect(as(ctx, api, `UPDATE registry_connections SET name = 'renamed' WHERE id = $1`, []any{id})).To(Succeed())
		Expect(as(ctx, api, `UPDATE registry_connections SET host = 'm.example.com', login = $2::jsonb WHERE id = $1`,
			[]any{id, v2(liveKey, "m")})).To(Succeed())
		// The re-seal Job writes the login only.
		Expect(as(ctx, reseal, `UPDATE registry_connections SET login = $3::jsonb WHERE org_id = $1 AND id = $2`,
			[]any{org, id, v2(otherKey, "m2")})).To(Succeed())
	})

	It("sets the login hash itself, as a gateway copy reads the login", func(ctx SpecContext) {
		id := add(ctx, "b.example.com", liveKey)
		Expect(as(ctx, api, `UPDATE registry_connections SET login_hash = 'sha256:00' WHERE id = $1`, []any{id})).To(denied)
		var login, hash string
		Expect(as(ctx, gateway, `SELECT login::text, login_hash FROM registry_connections WHERE id = $1`, []any{id}, &login, &hash)).To(Succeed())
		Expect(hash).To(Equal(hashOf(login)))
	})

	It("lets koinon-gateway read the login and change nothing", func(ctx SpecContext) {
		id := add(ctx, "c.example.com", liveKey)
		var login string
		Expect(as(ctx, gateway, `SELECT login::text FROM registry_connections WHERE id = $1`, []any{id}, &login)).To(Succeed())
		Expect(login).To(ContainSubstring(liveKey))
		Expect(as(ctx, gateway, `UPDATE registry_connections SET login = $2::jsonb WHERE id = $1`, []any{id, v2(liveKey, "gw")})).To(denied)
		Expect(as(ctx, gateway, `DELETE FROM registry_connections WHERE id = $1`, []any{id})).To(denied)
		Expect(as(ctx, gateway, `INSERT INTO registry_connections (org_id, id, name, host, login_scheme, login)
			VALUES ($1, gen_random_uuid(), 'r', 'd.example.com', 'bearer', $2::jsonb)`, []any{org, v2(liveKey, "gw")})).To(denied)
	})

	It("lets the re-seal Job read and rewrite the login only, which changes its hash", func(ctx SpecContext) {
		id := add(ctx, "e.example.com", liveKey)
		var before, after, name string
		Expect(as(ctx, api, `SELECT login_hash FROM registry_connections WHERE id = $1`, []any{id}, &before)).To(Succeed())
		Expect(as(ctx, reseal, `SELECT login::text FROM registry_connections WHERE org_id = $1 AND id = $2`, []any{org, id}, &name)).To(Succeed())
		Expect(as(ctx, reseal, `UPDATE registry_connections SET login = $3::jsonb WHERE org_id = $1 AND id = $2`,
			[]any{org, id, v2(otherKey, "resealed")})).To(Succeed())
		Expect(as(ctx, api, `SELECT login_hash FROM registry_connections WHERE id = $1`, []any{id}, &after)).To(Succeed())
		Expect(after).NotTo(Equal(before))
		Expect(as(ctx, reseal, `SELECT name FROM registry_connections WHERE id = $1`, []any{id}, &name)).To(denied)
		Expect(as(ctx, reseal, `UPDATE registry_connections SET host = 'f.example.com' WHERE id = $1`, []any{id})).To(denied)
	})

	It("counts a sealed login for its key, so the key cannot retire while it is in use", func(ctx SpecContext) {
		add(ctx, "g.example.com", liveKey)
		add(ctx, "h.example.com", liveKey)
		add(ctx, "i.example.com", otherKey)
		var inUse, logins int64
		Expect(pool.QueryRow(ctx, `SELECT gateway_recipient_key_in_use($1)`, liveKey).Scan(&inUse)).To(Succeed())
		Expect(inUse).To(Equal(int64(2)))
		Expect(as(ctx, keys, `SELECT registry_logins FROM gateway_recipient_key_usage($1)`, []any{liveKey}, &logins)).To(Succeed())
		Expect(logins).To(Equal(int64(2)))
		Expect(as(ctx, api, `SELECT registry_logins FROM gateway_recipient_key_usage($1)`, []any{liveKey}, &logins)).To(denied)
	})

	It("refuses a host that is not a DNS name or is a short form of an IP address", func(ctx SpecContext) {
		for _, host := range []string{"10.1", "127.1", "registry.127", "10.0x1", "1.2.3.0xa", "10.0.0.5", "a_b.example.com", "localhost"} {
			Expect(as(ctx, api, `INSERT INTO registry_connections (org_id, id, name, host, login_scheme, login)
				VALUES ($1, gen_random_uuid(), 'r', $2, 'bearer', $3::jsonb)`,
				[]any{org, host, v2(liveKey, host)})).To(MatchError(ContainSubstring("registry_connections_host")), host)
		}
		add(ctx, "registry.example2.com", liveKey)
	})

	It("refuses a login that is not sealed to an active gateway key", func(ctx SpecContext) {
		Expect(as(ctx, api, `INSERT INTO registry_connections (org_id, id, name, host, login_scheme, login)
			VALUES ($1, gen_random_uuid(), 'r', 'j.example.com', 'bearer', $2::jsonb)`,
			[]any{org, `{"fmt":1,"kek_id":"k1","note":"koinon_test_not-a-real-envelope"}`})).To(HaveOccurred())
		Expect(as(ctx, api, `INSERT INTO registry_connections (org_id, id, name, host, login_scheme, login)
			VALUES ($1, gen_random_uuid(), 'r', 'k.example.com', 'bearer', $2::jsonb)`,
			[]any{org, v2("gk-00000000000000ff", "unknown")})).To(HaveOccurred())
	})

	// The forget of a lost gateway key (migration 00161, ADR 0097 amendment of 2026-12-17): it retires otherKey, so
	// it runs after every spec that seals to that key.
	It("clears a login sealed to a forgotten key, marks it lost, counts it and keeps it out of the State", func(ctx SpecContext) {
		lost := add(ctx, "o.example.com", otherKey)
		kept := add(ctx, "p.example.com", liveKey)
		var (
			before                string
			already               bool
			mcp, env, si, rsi, oc int64
			pk, logins            int64
		)
		Expect(as(ctx, keys, `SELECT state_before, already, mcp_credentials, state_envelopes, sign_ins, revoked_sign_ins,
			oauth_clients, passport_keys, registry_logins FROM gateway_recipient_key_forget($1)`, []any{otherKey},
			&before, &already, &mcp, &env, &si, &rsi, &oc, &pk, &logins)).To(Succeed())
		Expect(before).To(Equal("retiring"))
		Expect(logins).To(Equal(int64(1)))

		var hash string
		var loginNull, lostSet bool
		Expect(pool.QueryRow(ctx, `SELECT login IS NULL, login_lost_at IS NOT NULL, login_hash FROM registry_connections WHERE id = $1`,
			lost).Scan(&loginNull, &lostSet, &hash)).To(Succeed())
		Expect([]any{loginNull, lostSet, hash}).To(Equal([]any{true, true, ""}))
		Expect(pool.QueryRow(ctx, `SELECT login IS NULL FROM registry_connections WHERE id = $1`, kept).Scan(&loginNull)).To(Succeed())
		Expect(loginNull).To(BeFalse(), "a login under another key stays")

		var audited int64
		Expect(pool.QueryRow(ctx, `SELECT (summary -> 'after' ->> 'registry_logins_lost')::bigint FROM audit_events
			WHERE org_id = $1 AND action = 'gateway_key.forget' AND target_id = $2`, org, otherKey).Scan(&audited)).To(Succeed())
		Expect(audited).To(Equal(int64(1)))

		// The reconciler's query leaves the lost connection out, even with a grant.
		var agent pgtype.UUID
		Expect(pool.QueryRow(ctx, `INSERT INTO agents (org_id, display_name, harness) VALUES ($1, 'r', 'opencode')
			RETURNING id`, org).Scan(&agent)).To(Succeed())
		for _, id := range []pgtype.UUID{lost, kept} {
			Expect(owner(ctx, `INSERT INTO agent_registry_connections (org_id, agent_id, registry_connection_id) VALUES ($1, $2, $3)`,
				org, agent, id)).To(Succeed())
		}
		rows, err := store.New(pool).ListGrantedRegistryConnections(ctx, org)
		Expect(err).NotTo(HaveOccurred())
		Expect(rows).To(HaveLen(1))
		Expect(rows[0].ID).To(Equal(kept))

		// koinon-api cannot clear the mark by hand; a new login clears it.
		Expect(as(ctx, api, `UPDATE registry_connections SET login_lost_at = NULL WHERE id = $1`, []any{lost})).To(denied)
		Expect(as(ctx, api, `UPDATE registry_connections SET login = $2::jsonb WHERE id = $1`, []any{lost, v2(liveKey, "again")})).To(Succeed())
		Expect(pool.QueryRow(ctx, `SELECT login_lost_at IS NOT NULL, login_hash FROM registry_connections WHERE id = $1`,
			lost).Scan(&lostSet, &hash)).To(Succeed())
		Expect(lostSet).To(BeFalse())
		Expect(hash).To(HavePrefix("sha256:"))
	})

	It("goes down to 00162 and up again", func(ctx SpecContext) {
		add(ctx, "n.example.com", liveKey)
		provider, err := goose.NewProvider(goose.DialectPostgres, db, migrations.FS)
		Expect(err).NotTo(HaveOccurred())
		_, err = provider.DownTo(ctx, 162)
		Expect(err).NotTo(HaveOccurred())
		var table, hashFn, followsFn *string
		Expect(pool.QueryRow(ctx, `SELECT to_regclass('registry_connections')::text, to_regprocedure('registry_connections_login_hash()')::text,
			to_regprocedure('registry_connections_login_follows()')::text`).Scan(&table, &hashFn, &followsFn)).To(Succeed())
		Expect([]*string{table, hashFn, followsFn}).To(Equal([]*string{nil, nil, nil}))
		var inUse int64
		Expect(pool.QueryRow(ctx, `SELECT gateway_recipient_key_in_use($1)`, liveKey).Scan(&inUse)).To(Succeed())
		var usageCols int
		Expect(pool.QueryRow(ctx, `SELECT count(*) FROM gateway_recipient_key_usage($1)`, liveKey).Scan(&usageCols)).To(Succeed())
		var keyAdmin bool
		Expect(pool.QueryRow(ctx, `SELECT has_function_privilege($1, 'gateway_recipient_key_usage(text)', 'EXECUTE')`,
			migrations.GatewayKeyAdminRole).Scan(&keyAdmin)).To(Succeed())
		Expect(keyAdmin).To(BeTrue())
		// The forget of a lost gateway key comes back as migration 00161 made it: 8 result columns, with the grant
		// of the key-admin role.
		forgetCols := func() int {
			GinkgoHelper()
			var n int
			Expect(pool.QueryRow(ctx, `SELECT count(*) FROM pg_proc p, unnest(p.proargmodes) m
				WHERE p.oid = to_regprocedure($1) AND m = 't'`, "gateway_recipient_key_forget(text,text)").Scan(&n)).To(Succeed())
			return n
		}
		Expect(forgetCols()).To(Equal(8))
		Expect(pool.QueryRow(ctx, `SELECT has_function_privilege($1, 'gateway_recipient_key_forget(text,text)', 'EXECUTE')`,
			migrations.GatewayKeyAdminRole).Scan(&keyAdmin)).To(Succeed())
		Expect(keyAdmin).To(BeTrue())

		_, err = provider.Up(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(forgetCols()).To(Equal(9))
		var logins int64
		Expect(pool.QueryRow(ctx, `SELECT registry_logins FROM gateway_recipient_key_usage($1)`, liveKey).Scan(&logins)).To(Succeed())
		Expect(logins).To(BeZero())
	})
})
