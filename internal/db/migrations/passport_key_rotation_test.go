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
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/pressly/goose/v3"

	"github.com/stateracloud/koinon/internal/db/migrations"
	"github.com/stateracloud/koinon/internal/jws"
	"github.com/stateracloud/koinon/internal/testing/pgtest"
)

// The rotation of the passport signing keys (ADR 0073, amendment of 2026-12-10, P1.6, P1.7, P1.10; issue #1845).
// Every time is a database time: a spec writes a key as the table owner with times relative to now(), and the
// rotate function compares them with now(). The spec acts as the gateway's login, a member of koinon_gateway.
var _ = Describe("passport signing key rotation", Ordered, func() {
	const (
		liveKey = "gk-00000000000000c1" // the active gateway key
		oldKey  = "gk-00000000000000c2" // the gateway key before it, now retiring
		rotate  = `SELECT current_kid, needs_next FROM passport_signing_key_rotate('passport', 'ES256', $1::text, $2::jsonb, $3::jsonb, NULL, 'v0.0.0-test')`
	)
	var (
		pool         *pgxpool.Pool
		api, gateway string
	)
	env := func(key string) string {
		return `{"fmt":2,"recipient_key_id":"` + key + `","note":"koinon_test_not-a-real-envelope"}`
	}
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
	// key writes a key as the table owner. ago gives each time column as an interval before now(), so the spec
	// sets the database times; the column created_at is when the key entered the JWK set.
	key := func(ctx context.Context, state, sealedTo string, ago map[string]string) string {
		GinkgoHelper()
		kid, jwk := newJWK()
		cols, vals := []string{"kid", "public_jwk", "state", "envelope"}, []string{"$1", "$2::jsonb", "$3", "$4::jsonb"}
		for _, c := range []string{"created_at", "current_at", "previous_at"} {
			if iv, ok := ago[c]; ok {
				cols, vals = append(cols, c), append(vals, `now() - interval '`+iv+`'`)
			}
		}
		_, err := pool.Exec(ctx, `INSERT INTO passport_signing_keys (`+strings.Join(cols, ", ")+`) VALUES (`+strings.Join(vals, ", ")+`)`,
			kid, jwk, state, env(sealedTo))
		Expect(err).NotTo(HaveOccurred())
		return kid
	}
	type result struct {
		current   string
		needsNext bool
	}
	// rotateAs calls the rotate function as role, with a new key or with none.
	rotateAs := func(ctx context.Context, role string, kid, jwk, envelope *string) (result, error) {
		GinkgoHelper()
		c, err := pool.Acquire(ctx)
		Expect(err).NotTo(HaveOccurred())
		defer c.Release()
		_, err = c.Exec(ctx, `SET ROLE `+role)
		Expect(err).NotTo(HaveOccurred())
		defer func() { _, _ = c.Exec(context.Background(), `RESET ROLE`) }()
		var (
			cur  *string
			next bool
		)
		err = c.QueryRow(ctx, rotate, kid, jwk, envelope).Scan(&cur, &next)
		r := result{needsNext: next}
		if cur != nil {
			r.current = *cur
		}
		return r, err
	}
	step := func(ctx context.Context) result {
		GinkgoHelper()
		r, err := rotateAs(ctx, gateway, nil, nil, nil)
		Expect(err).NotTo(HaveOccurred())
		return r
	}
	// addNext offers a new key sealed to sealedTo.
	addNext := func(ctx context.Context, sealedTo string) (string, result, error) {
		GinkgoHelper()
		kid, jwk := newJWK()
		e := env(sealedTo)
		r, err := rotateAs(ctx, gateway, &kid, &jwk, &e)
		return kid, r, err
	}
	stateOf := func(ctx context.Context, kid string) string {
		GinkgoHelper()
		var s string
		Expect(pool.QueryRow(ctx, `SELECT state FROM passport_signing_keys WHERE kid = $1`, kid).Scan(&s)).To(Succeed())
		return s
	}
	// events returns the reason of each install audit event of action about kid.
	events := func(ctx context.Context, action, kid string) []string {
		GinkgoHelper()
		rows, err := pool.Query(ctx, `SELECT coalesce(summary ->> 'reason', ''), summary::text FROM install_audit_events
			WHERE action = $1 AND target_id = $2 ORDER BY chain_seq`, action, kid)
		Expect(err).NotTo(HaveOccurred())
		defer rows.Close()
		var out []string
		for rows.Next() {
			var reason, summary string
			Expect(rows.Scan(&reason, &summary)).To(Succeed())
			Expect(summary).NotTo(ContainSubstring("koinon_test_not-a-real-envelope"), "an event holds kids, never key material")
			out = append(out, reason)
		}
		Expect(rows.Err()).NotTo(HaveOccurred())
		return out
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
			_, err := pool.Exec(ctx, stmt)
			Expect(err).NotTo(HaveOccurred(), stmt)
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
			_, err := pool.Exec(ctx, stmt)
			Expect(err).NotTo(HaveOccurred(), stmt)
		}
		_, err = pool.Exec(ctx, `INSERT INTO gateway_recipient_keys (key_id, recipient, public_key, state, activated_at)
			VALUES ($1, 'hpke-aaaa-bbbb-cccc', 'koinon_test_not-a-real-public-key-0001-padding'::bytea, 'active', now())`, liveKey)
		Expect(err).NotTo(HaveOccurred())
		_, err = pool.Exec(ctx, `INSERT INTO gateway_recipient_keys (key_id, recipient, public_key, state, activated_at, retiring_at)
			VALUES ($1, 'hpke-aaaa-bbbb-cccc', 'koinon_test_not-a-real-public-key-0002-padding'::bytea, 'retiring', now(), now())`, oldKey)
		Expect(err).NotTo(HaveOccurred())
	}, NodeTimeout(5*time.Minute))

	BeforeEach(func(ctx SpecContext) {
		_, err := pool.Exec(ctx, `DELETE FROM passport_signing_keys`)
		Expect(err).NotTo(HaveOccurred())
	})

	Describe("the next key", func() {
		It("asks for a next key while the current key has none, and adds exactly one", func(ctx SpecContext) {
			cur := key(ctx, "current", liveKey, map[string]string{"current_at": "1 day"})
			Expect(step(ctx)).To(Equal(result{current: cur, needsNext: true}))

			// Gateway copies offer their keys at the same time: each copy holds its own connection and waits at a
			// barrier, so the calls race. The table lock makes one key next, and the other calls add nothing.
			const copies = 16
			var (
				wg      sync.WaitGroup
				ready   sync.WaitGroup
				barrier = make(chan struct{})
			)
			ready.Add(copies)
			for range copies {
				wg.Go(func() {
					defer GinkgoRecover()
					c, err := pgx.Connect(ctx, pool.Config().ConnString())
					Expect(err).NotTo(HaveOccurred())
					defer func() { _ = c.Close(context.Background()) }()
					_, err = c.Exec(ctx, `SET ROLE `+gateway)
					Expect(err).NotTo(HaveOccurred())
					kid, jwk := newJWK()
					e := env(liveKey)
					ready.Done()
					<-barrier
					var (
						got  *string
						more bool
					)
					Expect(c.QueryRow(ctx, rotate, kid, jwk, e).Scan(&got, &more)).To(Succeed())
					Expect(got).To(HaveValue(Equal(cur)))
					Expect(more).To(BeFalse())
				})
			}
			ready.Wait()
			close(barrier)
			wg.Wait()
			var next []string
			rows, err := pool.Query(ctx, `SELECT kid FROM passport_signing_keys WHERE state = 'next'`)
			Expect(err).NotTo(HaveOccurred())
			for rows.Next() {
				var k string
				Expect(rows.Scan(&k)).To(Succeed())
				next = append(next, k)
			}
			Expect(next).To(HaveLen(1), "one key for each step")
			Expect(stateOf(ctx, cur)).To(Equal("current"), "a new next key signs nothing")
			Expect(events(ctx, "passport.key.create", next[0])).To(HaveLen(1))
			Expect(step(ctx)).To(Equal(result{current: cur}))
		})

		It("takes a new next key only when it is sealed to the active gateway key", func(ctx SpecContext) {
			key(ctx, "current", liveKey, map[string]string{"current_at": "1 day"})
			_, _, err := addNext(ctx, oldKey)
			Expect(err).To(MatchError(ContainSubstring("the active gateway key")))
			var n int
			Expect(pool.QueryRow(ctx, `SELECT count(*) FROM passport_signing_keys WHERE state = 'next'`).Scan(&n)).To(Succeed())
			Expect(n).To(BeZero())
		})
	})

	Describe("the current key", func() {
		It("signs for 30 days, then the next key becomes current and it becomes previous", func(ctx SpecContext) {
			cur := key(ctx, "current", liveKey, map[string]string{"current_at": "29 days 23 hours 59 minutes", "created_at": "31 days"})
			next := key(ctx, "next", liveKey, map[string]string{"created_at": "2 days"})
			Expect(step(ctx)).To(Equal(result{current: cur}), "29 days and 23 hours 59 minutes")
			Expect(stateOf(ctx, next)).To(Equal("next"))

			_, err := pool.Exec(ctx, `DELETE FROM passport_signing_keys`)
			Expect(err).NotTo(HaveOccurred())
			cur = key(ctx, "current", liveKey, map[string]string{"current_at": "30 days 1 second", "created_at": "31 days"})
			next = key(ctx, "next", liveKey, map[string]string{"created_at": "2 days"})
			Expect(step(ctx)).To(Equal(result{current: next, needsNext: true}), "the gateway adds a new next key at once")
			Expect(stateOf(ctx, cur)).To(Equal("previous"))
			var fresh bool
			Expect(pool.QueryRow(ctx, `SELECT bool_and(now() - coalesce(previous_at, current_at) < interval '1 minute')
				FROM passport_signing_keys WHERE kid IN ($1, $2)`, cur, next).Scan(&fresh)).To(Succeed())
			Expect(fresh).To(BeTrue(), "the new key signs from now, and the old one stopped now")
			Expect(events(ctx, "passport.key.rotate", next)).To(Equal([]string{"schedule"}))
		})

		It("waits until the next key has been in the JWK set for 24 hours", func(ctx SpecContext) {
			cur := key(ctx, "current", liveKey, map[string]string{"current_at": "40 days", "created_at": "41 days"})
			next := key(ctx, "next", liveKey, map[string]string{"created_at": "23 hours 59 minutes"})
			Expect(step(ctx)).To(Equal(result{current: cur}))
			Expect(stateOf(ctx, next)).To(Equal("next"))

			_, err := pool.Exec(ctx, `DELETE FROM passport_signing_keys`)
			Expect(err).NotTo(HaveOccurred())
			cur = key(ctx, "current", liveKey, map[string]string{"current_at": "40 days", "created_at": "41 days"})
			next = key(ctx, "next", liveKey, map[string]string{"created_at": "24 hours 1 second"})
			Expect(step(ctx).current).To(Equal(next))
			Expect(stateOf(ctx, cur)).To(Equal("previous"))
		})

		It("makes the next key current at once when no key is current", func(ctx SpecContext) {
			next := key(ctx, "next", liveKey, map[string]string{"created_at": "1 minute"})
			Expect(step(ctx)).To(Equal(result{current: next, needsNext: true}))
			Expect(events(ctx, "passport.key.rotate", next)).To(Equal([]string{"no_current"}))
		})
	})

	Describe("the previous key", func() {
		It("stays published for the longest passport lifetime plus the clock skew, 960 s, then retires", func(ctx SpecContext) {
			key(ctx, "current", liveKey, map[string]string{"current_at": "1 hour"})
			key(ctx, "next", liveKey, map[string]string{"created_at": "1 hour"})
			prev := key(ctx, "previous", liveKey, map[string]string{"current_at": "31 days", "previous_at": "959 seconds"})
			step(ctx)
			Expect(stateOf(ctx, prev)).To(Equal("previous"))

			prev = key(ctx, "previous", liveKey, map[string]string{"current_at": "31 days", "previous_at": "961 seconds"})
			step(ctx)
			Expect(stateOf(ctx, prev)).To(Equal("retired"))
			var sealed bool
			Expect(pool.QueryRow(ctx, `SELECT envelope IS NOT NULL FROM passport_signing_keys WHERE kid = $1`, prev).Scan(&sealed)).To(Succeed())
			Expect(sealed).To(BeFalse(), "a retired key has no envelope")
			Expect(events(ctx, "passport.key.retire", prev)).To(Equal([]string{"verification_window"}))
		})
	})

	Describe("a gateway key change", func() {
		It("replaces a next key sealed to the old gateway key with one sealed to the new one", func(ctx SpecContext) {
			cur := key(ctx, "current", oldKey, map[string]string{"current_at": "1 day"})
			stale := key(ctx, "next", oldKey, map[string]string{"created_at": "1 day"})
			Expect(step(ctx)).To(Equal(result{current: cur, needsNext: true}))
			Expect(stateOf(ctx, stale)).To(Equal("retired"), "it never signed")
			Expect(events(ctx, "passport.key.retire", stale)).To(Equal([]string{"gateway_key"}))
			next, r, err := addNext(ctx, liveKey)
			Expect(err).NotTo(HaveOccurred())
			Expect(r).To(Equal(result{current: cur}))
			Expect(stateOf(ctx, next)).To(Equal("next"))
		})

		It("makes the new next key current after its 24 hours, before the 30 days end", func(ctx SpecContext) {
			cur := key(ctx, "current", oldKey, map[string]string{"current_at": "3 days"})
			next := key(ctx, "next", liveKey, map[string]string{"created_at": "23 hours"})
			Expect(step(ctx)).To(Equal(result{current: cur}))
			Expect(stateOf(ctx, next)).To(Equal("next"), "23 hours in the JWK set")

			_, err := pool.Exec(ctx, `DELETE FROM passport_signing_keys`)
			Expect(err).NotTo(HaveOccurred())
			cur = key(ctx, "current", oldKey, map[string]string{"current_at": "3 days"})
			next = key(ctx, "next", liveKey, map[string]string{"created_at": "24 hours 1 second"})
			Expect(step(ctx)).To(Equal(result{current: next, needsNext: true}))
			Expect(stateOf(ctx, cur)).To(Equal("previous"))
			Expect(events(ctx, "passport.key.rotate", next)).To(Equal([]string{"gateway_key"}))
		})
	})

	// The earliest time at which the next key becomes current (issue #1964): koinon-api reads it for the admin
	// page. It is the rule of the rotate function, so each case checks both sides of its boundary against a
	// rotation.
	Describe("the earliest time at which the next key becomes current", func() {
		// due reads the time as koinon_app, and says whether it is not later than now().
		due := func(ctx context.Context) (*time.Time, bool) {
			GinkgoHelper()
			c, err := pool.Acquire(ctx)
			Expect(err).NotTo(HaveOccurred())
			defer c.Release()
			_, err = c.Exec(ctx, `SET ROLE `+api)
			Expect(err).NotTo(HaveOccurred())
			defer func() { _, _ = c.Exec(context.Background(), `RESET ROLE`) }()
			var (
				at  *time.Time
				now bool
			)
			Expect(c.QueryRow(ctx, `SELECT passport_signing_key_next_due('passport', 'ES256'),
				coalesce(passport_signing_key_next_due('passport', 'ES256') <= now(), false)`).Scan(&at, &now)).To(Succeed())
			return at, now
		}
		// timeOf is a database time of a key column plus an interval.
		timeOf := func(ctx context.Context, kid, col, plus string) time.Time {
			GinkgoHelper()
			var t time.Time
			Expect(pool.QueryRow(ctx, `SELECT `+col+` + interval '`+plus+`' FROM passport_signing_keys WHERE kid = $1`, kid).Scan(&t)).To(Succeed())
			return t
		}
		reset := func(ctx context.Context) {
			GinkgoHelper()
			_, err := pool.Exec(ctx, `DELETE FROM passport_signing_keys`)
			Expect(err).NotTo(HaveOccurred())
		}

		It("is 30 days after the current key became current, when that is after the 24 hours of the next key", func(ctx SpecContext) {
			cur := key(ctx, "current", liveKey, map[string]string{"current_at": "29 days 23 hours 59 minutes", "created_at": "31 days"})
			next := key(ctx, "next", liveKey, map[string]string{"created_at": "2 days"})
			at, now := due(ctx)
			Expect(at).NotTo(BeNil())
			Expect(*at).To(BeTemporally("==", timeOf(ctx, cur, "current_at", "30 days")))
			Expect(now).To(BeFalse())
			Expect(step(ctx).current).To(Equal(cur), "the rotation keeps the current key")
			Expect(stateOf(ctx, next)).To(Equal("next"))

			reset(ctx)
			key(ctx, "current", liveKey, map[string]string{"current_at": "30 days 1 second", "created_at": "31 days"})
			next = key(ctx, "next", liveKey, map[string]string{"created_at": "2 days"})
			_, now = due(ctx)
			Expect(now).To(BeTrue())
			Expect(step(ctx).current).To(Equal(next), "the rotation makes the next key current")
		})

		It("is 24 hours after the next key was made, when that is after the 30 days of the current key", func(ctx SpecContext) {
			cur := key(ctx, "current", liveKey, map[string]string{"current_at": "40 days", "created_at": "41 days"})
			next := key(ctx, "next", liveKey, map[string]string{"created_at": "23 hours 59 minutes"})
			at, now := due(ctx)
			Expect(*at).To(BeTemporally("==", timeOf(ctx, next, "created_at", "24 hours")))
			Expect(now).To(BeFalse())
			Expect(step(ctx).current).To(Equal(cur))

			reset(ctx)
			key(ctx, "current", liveKey, map[string]string{"current_at": "40 days", "created_at": "41 days"})
			next = key(ctx, "next", liveKey, map[string]string{"created_at": "24 hours 1 second"})
			_, now = due(ctx)
			Expect(now).To(BeTrue())
			Expect(step(ctx).current).To(Equal(next))
		})

		It("is 24 hours after the next key was made when the current key is sealed to an older gateway key, and 30 days after it became current when it is not", func(ctx SpecContext) {
			cur := key(ctx, "current", oldKey, map[string]string{"current_at": "3 days"})
			next := key(ctx, "next", liveKey, map[string]string{"created_at": "23 hours"})
			at, now := due(ctx)
			Expect(*at).To(BeTemporally("==", timeOf(ctx, next, "created_at", "24 hours")))
			Expect(now).To(BeFalse())
			Expect(step(ctx).current).To(Equal(cur))

			reset(ctx)
			key(ctx, "current", oldKey, map[string]string{"current_at": "3 days"})
			next = key(ctx, "next", liveKey, map[string]string{"created_at": "24 hours 1 second"})
			_, now = due(ctx)
			Expect(now).To(BeTrue())
			Expect(step(ctx).current).To(Equal(next))

			By("the same keys with the current key sealed to the active gateway key")
			reset(ctx)
			cur = key(ctx, "current", liveKey, map[string]string{"current_at": "3 days"})
			key(ctx, "next", liveKey, map[string]string{"created_at": "24 hours 1 second"})
			at, now = due(ctx)
			Expect(*at).To(BeTemporally("==", timeOf(ctx, cur, "current_at", "30 days")))
			Expect(now).To(BeFalse())
			Expect(step(ctx).current).To(Equal(cur))
		})

		It("lists pg_temp last in its search_path, and is closed to PUBLIC", func(ctx SpecContext) {
			var setting string
			var public bool
			Expect(pool.QueryRow(ctx, `SELECT coalesce((SELECT c FROM unnest(proconfig) c WHERE c LIKE 'search_path=%'), ''),
				coalesce((SELECT bool_or(a.grantee = 0) FROM pg_proc p2, aclexplode(p2.proacl) a WHERE p2.oid = p.oid AND a.privilege_type = 'EXECUTE'), true)
				FROM pg_proc p WHERE p.oid = '`+migrations.PassportKeyNextDueFunction+`'::regprocedure`).Scan(&setting, &public)).To(Succeed())
			Expect(setting).To(Equal("search_path=pg_catalog, public, pg_temp"))
			Expect(public).To(BeFalse(), "only koinon_app may run it")
		})

		It("is now when no key is current, and there is none without a next key or for a next key that the rotation replaces", func(ctx SpecContext) {
			next := key(ctx, "next", liveKey, map[string]string{"created_at": "1 minute"})
			_, now := due(ctx)
			Expect(now).To(BeTrue())
			Expect(step(ctx).current).To(Equal(next))

			reset(ctx)
			key(ctx, "current", liveKey, map[string]string{"current_at": "1 day"})
			at, _ := due(ctx)
			Expect(at).To(BeNil(), "no next key")

			reset(ctx)
			key(ctx, "current", oldKey, map[string]string{"current_at": "1 day"})
			key(ctx, "next", oldKey, map[string]string{"created_at": "2 days"})
			at, _ = due(ctx)
			Expect(at).To(BeNil(), "a next key sealed to an older gateway key never becomes current: the rotation replaces it")
		})
	})

	Describe("a key with no current and no next key", func() {
		It("adds the offered key as current at once when only previous keys are published: they never sign again", func(ctx SpecContext) {
			prev := key(ctx, "previous", liveKey, map[string]string{"current_at": "31 days", "previous_at": "100 seconds"})
			Expect(step(ctx)).To(Equal(result{needsNext: true}))
			kid, r, err := addNext(ctx, liveKey)
			Expect(err).NotTo(HaveOccurred())
			Expect(r).To(Equal(result{current: kid, needsNext: true}), "then the gateway offers its next key")
			Expect(stateOf(ctx, kid)).To(Equal("current"))
			Expect(stateOf(ctx, prev)).To(Equal("previous"))
			Expect(events(ctx, "passport.key.create", kid)).To(HaveLen(1))
		})
	})

	Describe("the one-next index", func() {
		It("refuses a second next key, whichever role writes it", func(ctx SpecContext) {
			key(ctx, "next", liveKey, map[string]string{"created_at": "1 hour"})
			kid, jwk := newJWK()
			_, err := pool.Exec(ctx, `INSERT INTO passport_signing_keys (kid, public_jwk, state, envelope) VALUES ($1, $2::jsonb, 'next', $3::jsonb)`,
				kid, jwk, env(liveKey))
			Expect(err).To(MatchError(SatisfyAll(ContainSubstring("passport_signing_keys_one_next"), ContainSubstring("23505"))))
		})
	})

	Describe("the search path", func() {
		It("lists pg_temp last in the search_path of the rotate function, as 00019 does", func(ctx SpecContext) {
			var setting string
			Expect(pool.QueryRow(ctx, `SELECT coalesce((SELECT c FROM unnest(proconfig) c WHERE c LIKE 'search_path=%'), '')
				FROM pg_proc WHERE oid = '`+migrations.PassportKeyRotateFunction+`'::regprocedure`).Scan(&setting)).To(Succeed())
			Expect(setting).To(Equal("search_path=pg_catalog, public, pg_temp"))
		})
	})

	Describe("the grants", func() {
		It("lets only the gateway run the rotate function", func(ctx SpecContext) {
			key(ctx, "current", liveKey, map[string]string{"current_at": "1 day"})
			_, err := rotateAs(ctx, gateway, nil, nil, nil)
			Expect(err).NotTo(HaveOccurred())
			_, err = rotateAs(ctx, api, nil, nil, nil)
			Expect(err).To(MatchError(ContainSubstring("permission denied")))
		})

		It("takes EXECUTE from koinon_app again on each migrate", func(ctx SpecContext) {
			_, err := pool.Exec(ctx, `GRANT EXECUTE ON FUNCTION `+migrations.PassportKeyRotateFunction+` TO koinon_app`)
			Expect(err).NotTo(HaveOccurred())
			can := func() (ok bool) {
				GinkgoHelper()
				Expect(pool.QueryRow(ctx, `SELECT has_function_privilege('koinon_app', $1, 'EXECUTE')`, migrations.PassportKeyRotateFunction).
					Scan(&ok)).To(Succeed())
				return ok
			}
			Expect(can()).To(BeTrue(), "the widened state")
			db := stdlib.OpenDBFromPool(pool)
			DeferCleanup(db.Close)
			_, err = migrations.GrantGatewayKeyRoles(ctx, db)
			Expect(err).NotTo(HaveOccurred())
			Expect(can()).To(BeFalse())
		})
	})
})

// The migration closes the rotate function to koinon_app itself, before the grants run again after goose.
var _ = Describe("the passport signing key rotation migration", func() {
	It("closes the rotate function to koinon_app", func(ctx SpecContext) {
		names, err := fs.Glob(migrations.FS, "*_passport_signing_key_rotate.sql")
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
		provider, err := goose.NewProvider(goose.DialectPostgres, db, migrations.FS)
		Expect(err).NotTo(HaveOccurred())
		_, err = provider.UpTo(ctx, version)
		Expect(err).NotTo(HaveOccurred())
		var ok bool
		Expect(db.QueryRowContext(ctx, `SELECT has_function_privilege('koinon_app', $1, 'EXECUTE')`, `passport_signing_key_rotate(text, jsonb, jsonb, text)`).
			Scan(&ok)).To(Succeed())
		Expect(ok).To(BeFalse(), "only the gateway rotates a passport key")
	})
})
