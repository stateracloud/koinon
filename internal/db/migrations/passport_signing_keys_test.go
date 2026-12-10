// SPDX-License-Identifier: Apache-2.0

package migrations_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"fmt"
	"io/fs"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/pressly/goose/v3"

	"github.com/stateracloud/koinon/internal/db/migrations"
	"github.com/stateracloud/koinon/internal/jws"
	"github.com/stateracloud/koinon/internal/testing/pgtest"
)

var passportRoleSeq atomic.Int64

const passportStoreSQL = `SELECT passport_signing_key_store($1, $2::jsonb, $3::jsonb, 'v0.0.0-test')`

// The passport signing keys (ADR 0073, amendment of 2026-12-10, P1.2, P1.3, P1.6 and P1.10; issue #1844). Each
// spec acts as the login of a component: a member of the chart's group role (koinon_app for koinon-api,
// koinon_gateway for koinon-gateway). The database is migrated in the chart's order: koinon_app and its
// default privileges exist before the first migration.
var _ = Describe("passport signing keys", Ordered, func() {
	const (
		liveKey    = "gk-00000000000000b1"
		pendingKey = "gk-00000000000000b2"
	)
	var (
		pool         *pgxpool.Pool
		api, gateway string
	)
	v2 := func(key, note string) string {
		return `{"fmt":2,"recipient_key_id":"` + key + `","note":"koinon_test_not-a-real-envelope-` + note + `"}`
	}
	const v1 = `{"fmt":1,"kek_id":"k1","note":"koinon_test_not-a-real-envelope"}`
	// newJWK returns the public JWK of a new P-256 key, as the gateway stores it.
	newJWK := func() (string, string) {
		GinkgoHelper()
		k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		Expect(err).NotTo(HaveOccurred())
		j, err := jws.PublicJWKOf(&k.PublicKey)
		Expect(err).NotTo(HaveOccurred())
		b, err := json.Marshal(j)
		Expect(err).NotTo(HaveOccurred())
		return j.Kid, string(b)
	}
	owner := func(ctx context.Context, q string, args ...any) error {
		_, err := pool.Exec(ctx, q, args...)
		return err
	}
	execAs := func(ctx context.Context, role, q string, args ...any) error {
		GinkgoHelper()
		c, err := pool.Acquire(ctx)
		Expect(err).NotTo(HaveOccurred())
		defer c.Release()
		_, err = c.Exec(ctx, `SET ROLE `+role)
		Expect(err).NotTo(HaveOccurred())
		defer func() { _, _ = c.Exec(context.Background(), `RESET ROLE`) }()
		_, err = c.Exec(ctx, q, args...)
		return err
	}
	// store calls the store function as role and returns the kid of the current key.
	store := func(ctx context.Context, role, kid, jwk, env string) (string, error) {
		GinkgoHelper()
		c, err := pool.Acquire(ctx)
		Expect(err).NotTo(HaveOccurred())
		defer c.Release()
		_, err = c.Exec(ctx, `SET ROLE `+role)
		Expect(err).NotTo(HaveOccurred())
		defer func() { _, _ = c.Exec(context.Background(), `RESET ROLE`) }()
		var current *string
		err = c.QueryRow(ctx, passportStoreSQL, kid, jwk, env).Scan(&current)
		if current == nil {
			return "", err
		}
		return *current, err
	}
	denied := MatchError(ContainSubstring("permission denied"))
	stateOf := func(ctx context.Context, kid string) (string, bool) {
		GinkgoHelper()
		var state string
		var sealed bool
		Expect(pool.QueryRow(ctx, `SELECT state, envelope IS NOT NULL FROM passport_signing_keys WHERE kid = $1`, kid).Scan(&state, &sealed)).To(Succeed())
		return state, sealed
	}
	// firstKey stores the first key as the gateway and returns its kid.
	firstKey := func(ctx context.Context) string {
		GinkgoHelper()
		kid, jwk := newJWK()
		got, err := store(ctx, gateway, kid, jwk, v2(liveKey, "first"))
		Expect(err).NotTo(HaveOccurred())
		Expect(got).To(Equal(kid))
		return kid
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

		n := passportRoleSeq.Add(1)
		api, gateway = fmt.Sprintf("passport_api_%d", n), fmt.Sprintf("passport_gateway_%d", n)
		for _, stmt := range []string{
			`CREATE ROLE ` + api + ` NOLOGIN IN ROLE koinon_app`,
			`CREATE ROLE ` + gateway + ` NOLOGIN IN ROLE ` + migrations.GatewayRole,
		} {
			Expect(owner(ctx, stmt)).To(Succeed(), stmt)
		}
		Expect(owner(ctx, `INSERT INTO gateway_recipient_keys (key_id, recipient, public_key, state, activated_at)
			VALUES ($1, 'hpke-aaaa-bbbb-cccc', 'koinon_test_not-a-real-public-key-0001-padding'::bytea, 'active', now())`, liveKey)).To(Succeed())
		Expect(owner(ctx, `INSERT INTO gateway_recipient_keys (key_id, recipient, public_key, state)
			VALUES ($1, 'hpke-aaaa-bbbb-cccc', 'koinon_test_not-a-real-public-key-0002-padding'::bytea, 'pending')`, pendingKey)).To(Succeed())
	}, NodeTimeout(5*time.Minute))

	BeforeEach(func(ctx SpecContext) {
		Expect(owner(ctx, `DELETE FROM passport_signing_keys`)).To(Succeed())
	})

	Describe("the store function", func() {
		It("stores the first key as current, so it signs at once, and writes one install audit event", func(ctx SpecContext) {
			var before int
			Expect(pool.QueryRow(ctx, `SELECT count(*) FROM install_audit_events WHERE action = 'passport.key.create'`).Scan(&before)).To(Succeed())
			kid := firstKey(ctx)
			state, sealed := stateOf(ctx, kid)
			Expect(state).To(Equal("current"))
			Expect(sealed).To(BeTrue())

			var (
				actorKind, target string
				summary           map[string]any
			)
			Expect(pool.QueryRow(ctx, `SELECT actor_kind, target_id, summary FROM install_audit_events
				WHERE action = 'passport.key.create' ORDER BY chain_seq DESC LIMIT 1`).Scan(&actorKind, &target, &summary)).To(Succeed())
			Expect(actorKind).To(Equal("system"))
			Expect(target).To(Equal(kid))
			Expect(summary).To(HaveKeyWithValue("after", map[string]any{"kid": kid, "state": "current"}))
			Expect(fmt.Sprint(summary)).NotTo(ContainSubstring("koinon_test_not-a-real-envelope"), "an event holds the kid, never key material")
			var after int
			Expect(pool.QueryRow(ctx, `SELECT count(*) FROM install_audit_events WHERE action = 'passport.key.create'`).Scan(&after)).To(Succeed())
			Expect(after - before).To(Equal(1))
		})

		It("adds nothing while a key is published, and returns the current key", func(ctx SpecContext) {
			kid := firstKey(ctx)
			other, jwk := newJWK()
			got, err := store(ctx, gateway, other, jwk, v2(liveKey, "second"))
			Expect(err).NotTo(HaveOccurred())
			Expect(got).To(Equal(kid))
			var n int
			Expect(pool.QueryRow(ctx, `SELECT count(*) FROM passport_signing_keys`).Scan(&n)).To(Succeed())
			Expect(n).To(Equal(1))
		})

		// The function lists pg_temp last in its search_path, as 00019 does.
		It("writes its audit event to the real table while the session has a temp table of the same name", func(ctx SpecContext) {
			c, err := pool.Acquire(ctx)
			Expect(err).NotTo(HaveOccurred())
			defer c.Release()
			_, err = c.Exec(ctx, `SET ROLE `+gateway)
			Expect(err).NotTo(HaveOccurred())
			defer func() {
				_, _ = c.Exec(context.Background(), `DROP TABLE IF EXISTS pg_temp.install_audit_events`)
				_, _ = c.Exec(context.Background(), `RESET ROLE`)
			}()
			_, err = c.Exec(ctx, `CREATE TEMP TABLE install_audit_events (actor_kind text, actor_id text, action text,
				target_kind text, target_id text, summary jsonb)`)
			Expect(err).NotTo(HaveOccurred())

			kid, jwk := newJWK()
			var got string
			Expect(c.QueryRow(ctx, passportStoreSQL, kid, jwk, v2(liveKey, "temp")).Scan(&got)).To(Succeed())
			Expect(got).To(Equal(kid))

			var inTemp, inReal int
			Expect(c.QueryRow(ctx, `SELECT count(*) FROM pg_temp.install_audit_events`).Scan(&inTemp)).To(Succeed())
			Expect(inTemp).To(BeZero(), "the temp table stays empty")
			Expect(pool.QueryRow(ctx, `SELECT count(*) FROM public.install_audit_events
				WHERE action = 'passport.key.create' AND target_id = $1`, kid).Scan(&inReal)).To(Succeed())
			Expect(inReal).To(Equal(1), "the event lands in the real table")
		})

		It("refuses an envelope that is not v2 sealed to an active gateway key", func(ctx SpecContext) {
			kid, jwk := newJWK()
			_, err := store(ctx, gateway, kid, jwk, v1)
			Expect(err).To(MatchError(ContainSubstring("only an envelope v2")))
			_, err = store(ctx, gateway, kid, jwk, v2(pendingKey, "pending"))
			Expect(err).To(MatchError(ContainSubstring("active or retiring")))
		})

		It("refuses a public JWK with a private member or another kid", func(ctx SpecContext) {
			kid, jwk := newJWK()
			var j map[string]any
			Expect(json.Unmarshal([]byte(jwk), &j)).To(Succeed())
			j["d"] = "koinon_test_not-a-real-private-key"
			withD, _ := json.Marshal(j)
			_, err := store(ctx, gateway, kid, string(withD), v2(liveKey, "d"))
			Expect(err).To(MatchError(ContainSubstring("passport_signing_keys_public_jwk")))
			other, _ := newJWK()
			_, err = store(ctx, gateway, other, jwk, v2(liveKey, "kid"))
			Expect(err).To(MatchError(ContainSubstring("passport_signing_keys_public_jwk")))
		})
	})

	Describe("the grants of koinon-gateway", func() {
		It("lets it read every column, including the envelope, and write only through the store function", func(ctx SpecContext) {
			kid := firstKey(ctx)
			Expect(execAs(ctx, gateway, `SELECT kid, public_jwk, state, envelope FROM passport_signing_keys`)).To(Succeed())
			k2, jwk := newJWK()
			for _, q := range []string{
				`INSERT INTO passport_signing_keys (kid, public_jwk, state, envelope) VALUES ('` + k2 + `', '` + jwk + `', 'next', '` + v2(liveKey, "x") + `')`,
				`UPDATE passport_signing_keys SET state = 'revoked' WHERE kid = '` + kid + `'`,
				`DELETE FROM passport_signing_keys`,
			} {
				Expect(execAs(ctx, gateway, q)).To(denied, q)
			}
		})
	})

	Describe("the grants of koinon-api", func() {
		It("lets it read the public columns and set a key to revoked, and nothing more", func(ctx SpecContext) {
			kid := firstKey(ctx)
			Expect(execAs(ctx, api, `SELECT kid, alg, public_jwk, state, created_at, current_at, previous_at, retired_at, revoked_at, updated_at
				FROM passport_signing_keys`)).To(Succeed())
			k2, jwk := newJWK()
			for _, q := range []string{
				`SELECT envelope FROM passport_signing_keys`,
				`SELECT * FROM passport_signing_keys`,
				`INSERT INTO passport_signing_keys (kid, public_jwk, state, envelope) VALUES ('` + k2 + `', '` + jwk + `', 'current', '` + v2(liveKey, "x") + `')`,
				`UPDATE passport_signing_keys SET envelope = NULL`,
				`UPDATE passport_signing_keys SET public_jwk = public_jwk`,
				`DELETE FROM passport_signing_keys`,
				`TRUNCATE passport_signing_keys`,
			} {
				Expect(execAs(ctx, api, q)).To(denied, q)
			}
			_, err := store(ctx, api, k2, jwk, v2(liveKey, "api"))
			Expect(err).To(denied, "the store function is the gateway's")
			for _, s := range []string{"next", "previous", "retired"} {
				Expect(execAs(ctx, api, `UPDATE passport_signing_keys SET state = $2 WHERE kid = $1`, kid, s)).
					To(MatchError(ContainSubstring("only to revoked")), s)
			}
			Expect(execAs(ctx, api, `UPDATE passport_signing_keys SET state = 'revoked' WHERE kid = $1`, kid)).To(Succeed())
		})

		// The migration grants koinon_app nothing it should not have: every migrate narrows it again.
		It("narrows koinon_app again on each migrate, after default privileges widened it", func(ctx SpecContext) {
			firstKey(ctx)
			for _, stmt := range []string{
				`GRANT ALL ON passport_signing_keys TO koinon_app`,
				`GRANT EXECUTE ON FUNCTION passport_signing_key_store(text, jsonb, jsonb, text) TO koinon_app`,
			} {
				Expect(owner(ctx, stmt)).To(Succeed(), stmt)
			}
			Expect(execAs(ctx, api, `SELECT envelope FROM passport_signing_keys`)).To(Succeed(), "the widened state")

			db := stdlib.OpenDBFromPool(pool)
			DeferCleanup(db.Close)
			for range 2 {
				_, err := migrations.GrantGatewayKeyRoles(ctx, db)
				Expect(err).NotTo(HaveOccurred())
			}
			k2, jwk := newJWK()
			for _, q := range []string{
				`SELECT envelope FROM passport_signing_keys`,
				`INSERT INTO passport_signing_keys (kid, public_jwk, state, envelope) VALUES ('` + k2 + `', '` + jwk + `', 'current', '` + v2(liveKey, "x") + `')`,
				`UPDATE passport_signing_keys SET envelope = NULL`,
				`DELETE FROM passport_signing_keys`,
				`TRUNCATE passport_signing_keys`,
			} {
				Expect(execAs(ctx, api, q)).To(denied, q)
			}
			_, err := store(ctx, api, k2, jwk, v2(liveKey, "api"))
			Expect(err).To(denied, "the store function is the gateway's")
			for _, q := range []string{
				`SELECT kid, public_jwk, state FROM passport_signing_keys`,
				`UPDATE passport_signing_keys SET state = 'revoked' WHERE false`,
			} {
				Expect(execAs(ctx, api, q)).To(Succeed(), q)
			}
		})
	})

	Describe("the state trigger", func() {
		It("clears the envelope of a revoked or retired key, whichever role writes it", func(ctx SpecContext) {
			kid := firstKey(ctx)
			Expect(execAs(ctx, api, `UPDATE passport_signing_keys SET state = 'revoked' WHERE kid = $1`, kid)).To(Succeed())
			state, sealed := stateOf(ctx, kid)
			Expect(state).To(Equal("revoked"))
			Expect(sealed).To(BeFalse(), "a revoked key has no envelope")
			var revokedAt *time.Time
			Expect(pool.QueryRow(ctx, `SELECT revoked_at FROM passport_signing_keys WHERE kid = $1`, kid).Scan(&revokedAt)).To(Succeed())
			Expect(revokedAt).NotTo(BeNil())

			k2 := firstKey(ctx) // no key is published any more, so the next key is current at once (P1.8)
			Expect(owner(ctx, `UPDATE passport_signing_keys SET state = 'retired' WHERE kid = $1`, k2)).To(Succeed())
			state, sealed = stateOf(ctx, k2)
			Expect(state).To(Equal("retired"))
			Expect(sealed).To(BeFalse(), "a retired key has no envelope")
		})

		It("never brings a revoked or retired key back, and never changes a key's kid or public key", func(ctx SpecContext) {
			kid := firstKey(ctx)
			Expect(owner(ctx, `UPDATE passport_signing_keys SET public_jwk = public_jwk || '{"use":"enc"}' WHERE kid = $1`, kid)).
				To(MatchError(ContainSubstring("changes only its state")))
			Expect(execAs(ctx, api, `UPDATE passport_signing_keys SET state = 'revoked' WHERE kid = $1`, kid)).To(Succeed())
			for _, s := range []string{"current", "retired"} {
				Expect(owner(ctx, `UPDATE passport_signing_keys SET state = $2, envelope = $3::jsonb WHERE kid = $1`, kid, s, v2(liveKey, "back"))).
					To(MatchError(ContainSubstring("does not change")), s)
			}
			Expect(execAs(ctx, api, `UPDATE passport_signing_keys SET state = 'revoked' WHERE kid = $1`, kid)).To(Succeed(), "a second revoke changes nothing")
		})

		It("keeps at most one current key", func(ctx SpecContext) {
			firstKey(ctx)
			k2, jwk := newJWK()
			Expect(owner(ctx, `INSERT INTO passport_signing_keys (kid, public_jwk, state, envelope, current_at) VALUES ($1, $2::jsonb, 'current', $3::jsonb, now())`,
				k2, jwk, v2(liveKey, "two"))).To(MatchError(ContainSubstring("passport_signing_keys_one_current")))
		})
	})

	It("keeps a gateway key in use while a published passport key is sealed to it", func(ctx SpecContext) {
		inUse := func() int64 {
			GinkgoHelper()
			var n int64
			Expect(pool.QueryRow(ctx, `SELECT gateway_recipient_key_in_use($1)`, liveKey).Scan(&n)).To(Succeed())
			return n
		}
		usage := func() int64 {
			GinkgoHelper()
			var n int64
			Expect(pool.QueryRow(ctx, `SELECT passport_keys FROM gateway_recipient_key_usage($1)`, liveKey).Scan(&n)).To(Succeed())
			return n
		}
		Expect(inUse()).To(BeZero())
		kid := firstKey(ctx)
		Expect(inUse()).To(Equal(int64(1)))
		Expect(usage()).To(Equal(int64(1)))
		Expect(execAs(ctx, api, `UPDATE passport_signing_keys SET state = 'revoked' WHERE kid = $1`, kid)).To(Succeed())
		Expect(inUse()).To(BeZero(), "a revoked key has no envelope")
		Expect(usage()).To(BeZero())
	})
})

// The migration itself keeps the grants of the roles that exist, before GrantGateway and GrantGatewayKeyRoles run
// again after goose: the default privileges give koinon_app EXECUTE on each new function, and the usage function
// is made again, which drops the key-admin role's grant.
var _ = Describe("the passport signing keys migration", func() {
	It("closes its functions to koinon_app and keeps the key-admin role's count of usage", func(ctx SpecContext) {
		names, err := fs.Glob(migrations.FS, "*_passport_signing_keys.sql")
		Expect(err).NotTo(HaveOccurred())
		Expect(names).To(HaveLen(1))
		version, err := strconv.ParseInt(strings.SplitN(names[0], "_", 2)[0], 10, 64)
		Expect(err).NotTo(HaveOccurred())

		db, err := sql.Open("pgx", pgtest.Run(ctx))
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(db.Close)
		for _, stmt := range []string{
			`DO $$ BEGIN CREATE ROLE koinon_app NOLOGIN; EXCEPTION WHEN duplicate_object THEN NULL; END $$`,
			`ALTER DEFAULT PRIVILEGES IN SCHEMA public GRANT EXECUTE ON FUNCTIONS TO koinon_app`,
			`GRANT USAGE ON SCHEMA public TO koinon_app`,
		} {
			_, err := db.ExecContext(ctx, stmt)
			Expect(err).NotTo(HaveOccurred(), stmt)
		}
		Expect(pgtest.EnsureRole(ctx, db, migrations.GatewayKeyAdminRole)).To(Succeed())
		provider, err := goose.NewProvider(goose.DialectPostgres, db, migrations.FS)
		Expect(err).NotTo(HaveOccurred())
		_, err = provider.UpTo(ctx, version-1)
		Expect(err).NotTo(HaveOccurred())
		_, err = db.ExecContext(ctx, `GRANT EXECUTE ON FUNCTION gateway_recipient_key_usage(text) TO `+migrations.GatewayKeyAdminRole)
		Expect(err).NotTo(HaveOccurred())

		_, err = provider.UpTo(ctx, version)
		Expect(err).NotTo(HaveOccurred())
		can := func(role, fn string) (ok bool) {
			GinkgoHelper()
			Expect(db.QueryRowContext(ctx, `SELECT has_function_privilege($1, $2, 'EXECUTE')`, role, fn).Scan(&ok)).To(Succeed())
			return ok
		}
		Expect(can("koinon_app", migrations.PassportKeyStoreFunction)).To(BeFalse(), "only the gateway stores a passport key")
		Expect(can("koinon_app", "passport_signing_keys_state_guard()")).To(BeFalse(), "only its trigger runs the guard")
		Expect(can("koinon_app", "gateway_recipient_key_usage(text)")).To(BeFalse())
		Expect(can(migrations.GatewayKeyAdminRole, "gateway_recipient_key_usage(text)")).To(BeTrue(),
			"keys status works between the migration and the grants of koinon-api")
	})
})
