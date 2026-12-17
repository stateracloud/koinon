// SPDX-License-Identifier: Apache-2.0

package migrations_test

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/db/migrations"
	"github.com/stateracloud/koinon/internal/testing/pgtest"
)

var forgetRoleSeq atomic.Int64

// The forget of a lost gateway key (ADR 0097, amendment of 2026-12-17, items 1 and 3; issue #1829). Only the
// key-admin role runs the function, and the key row takes `active` to `retired` and `lost_at` only through it.
var _ = Describe("gateway key forget function", Ordered, ContinueOnFailure, func() {
	const forget = `SELECT gateway_recipient_key_forget($1)`
	var pool *pgxpool.Pool

	// as runs q as role on one connection and returns its error.
	as := func(ctx context.Context, role, q string, args ...any) error {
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
	codeOf := func(err error) string {
		var pg *pgconn.PgError
		if errors.As(err, &pg) {
			return pg.Code
		}
		return ""
	}
	// key writes a key row as the table owner, active or retiring.
	key := func(ctx context.Context, state string) string {
		GinkgoHelper()
		id := fmt.Sprintf("gk-%016x", forgetRoleSeq.Add(1)+0xf000)
		q := `INSERT INTO gateway_recipient_keys (key_id, recipient, public_key, state, activated_at)
			VALUES ($1, 'hpke-aaaa-bbbb-cccc', 'koinon_test_not-a-real-public-key-0001-padding'::bytea, 'active', now())`
		if state == "retiring" {
			q = `INSERT INTO gateway_recipient_keys (key_id, recipient, public_key, state, activated_at, retiring_at)
			VALUES ($1, 'hpke-aaaa-bbbb-cccc', 'koinon_test_not-a-real-public-key-0001-padding'::bytea, 'retiring', now(), now())`
		}
		_, err := pool.Exec(ctx, q, id)
		Expect(err).NotTo(HaveOccurred())
		return id
	}

	var admin, api, gateway, reseal string
	var appRight bool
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
		// Before koinon-api migrate gives the grants again: the migration itself took EXECUTE back from koinon_app.
		Expect(pool.QueryRow(ctx, `SELECT has_function_privilege('koinon_app', 'gateway_recipient_key_forget(text, text)', 'EXECUTE')`).
			Scan(&appRight)).To(Succeed())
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

		n := forgetRoleSeq.Add(1)
		admin, api = fmt.Sprintf("forget_admin_%d", n), fmt.Sprintf("forget_api_%d", n)
		gateway, reseal = fmt.Sprintf("forget_gateway_%d", n), fmt.Sprintf("forget_reseal_%d", n)
		for _, stmt := range []string{
			`CREATE ROLE ` + admin + ` NOLOGIN IN ROLE ` + migrations.GatewayKeyAdminRole,
			`CREATE ROLE ` + api + ` NOLOGIN IN ROLE koinon_app`,
			`CREATE ROLE ` + gateway + ` NOLOGIN IN ROLE ` + migrations.GatewayRole,
			`CREATE ROLE ` + reseal + ` NOLOGIN IN ROLE ` + migrations.GatewayResealRole,
		} {
			_, err := pool.Exec(ctx, stmt)
			Expect(err).NotTo(HaveOccurred(), stmt)
		}
	})

	It("gives koinon_app no EXECUTE, also before the grants run", func() {
		Expect(appRight).To(BeFalse())
	})

	It("runs as the key-admin role only", func(ctx SpecContext) {
		id := key(ctx, "retiring")
		for _, r := range []string{api, gateway, reseal} {
			err := as(ctx, r, forget, id)
			Expect(codeOf(err)).To(Equal("42501"), r+" gets permission denied")
		}
		By("the control: the key-admin role runs it")
		Expect(as(ctx, admin, forget, id)).To(Succeed())
		var state string
		var lost bool
		Expect(pool.QueryRow(ctx, `SELECT state, lost_at IS NOT NULL FROM gateway_recipient_keys WHERE key_id = $1`, id).Scan(&state, &lost)).To(Succeed())
		Expect(state).To(Equal("retired"))
		Expect(lost).To(BeTrue())
	})

	It("takes an active key to retired inside the function only", func(ctx SpecContext) {
		id := key(ctx, "active")
		err := as(ctx, admin, `UPDATE gateway_recipient_keys SET state = 'retired', retired_at = now() WHERE key_id = $1`, id)
		Expect(err).To(HaveOccurred(), "a plain update as the key-admin role")
		_, err = pool.Exec(ctx, `UPDATE gateway_recipient_keys SET state = 'retired', retired_at = now() WHERE key_id = $1`, id)
		Expect(err).To(HaveOccurred(), "a plain update as the table owner")
		By("the control: the function does it")
		Expect(as(ctx, admin, forget, id)).To(Succeed())
	})

	// The refusals have their own codes, which gatewaykeys.Forget maps to its errors.
	It("refuses an unknown, a pending and a rotated-out key with its own code", func(ctx SpecContext) {
		Expect(codeOf(as(ctx, admin, forget, "gk-00000000000fffff"))).To(Equal("KG001"))
		pending := fmt.Sprintf("gk-%016x", forgetRoleSeq.Add(1)+0xf000)
		_, err := pool.Exec(ctx, `INSERT INTO gateway_recipient_keys (key_id, recipient, public_key, state)
			VALUES ($1, 'hpke-aaaa-bbbb-cccc', 'koinon_test_not-a-real-public-key-0001-padding'::bytea, 'pending')`, pending)
		Expect(err).NotTo(HaveOccurred())
		Expect(codeOf(as(ctx, admin, forget, pending))).To(Equal("KG002"))
		rotated := key(ctx, "retiring")
		_, err = pool.Exec(ctx, `UPDATE gateway_recipient_keys SET state = 'retired', retired_at = now() WHERE key_id = $1`, rotated)
		Expect(err).NotTo(HaveOccurred())
		Expect(codeOf(as(ctx, admin, forget, rotated))).To(Equal("KG003"))
		By("the control: a retiring key is forgotten")
		Expect(as(ctx, admin, forget, key(ctx, "retiring"))).To(Succeed())
	})

	It("sets lost_at only inside the function", func(ctx SpecContext) {
		id := key(ctx, "retiring")
		_, err := pool.Exec(ctx, `UPDATE gateway_recipient_keys SET lost_at = now() WHERE key_id = $1`, id)
		Expect(err).To(HaveOccurred())
		Expect(codeOf(err)).NotTo(Equal("42703"), "the column exists; the trigger refuses the write")
		By("the control: the function sets it")
		Expect(as(ctx, admin, forget, id)).To(Succeed())
	})
})
