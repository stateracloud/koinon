// SPDX-License-Identifier: Apache-2.0

package mcpsignin_test

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/db/migrations"
	"github.com/stateracloud/koinon/internal/mcpsignin"
	"github.com/stateracloud/koinon/internal/testing/pgtest"
)

// A sign-in under a lost gateway key becomes `lost` (ADR 0096 A1.7, issue #1804). The gateway does it as its own
// database role: the status trigger lets it set only `needs_sign_in` or `lost`.
var _ = Describe("marking sign-ins under a lost gateway key lost", func() {
	const (
		liveKey     = "gk-00000000000000b1"
		retiringKey = "gk-00000000000000b2"
		retiredKey  = "gk-00000000000000b3"
		unknownKey  = "gk-00000000000000b4"
	)
	var (
		pool, gateway *pgxpool.Pool
		org           pgtype.UUID
	)
	v2 := func(key string) string {
		return `{"fmt":2,"recipient_key_id":"` + key + `","note":"koinon_test_not-a-real-envelope"}`
	}
	addKey := func(ctx SpecContext, id, state string, n int) {
		GinkgoHelper()
		_, err := pool.Exec(ctx, `INSERT INTO gateway_recipient_keys (key_id, recipient, public_key, state, activated_at, retiring_at, retired_at)
			VALUES ($1, 'hpke-aaaa-bbbb-cccc', ('koinon_test_not-a-real-public-key-padding-' || $2::text)::bytea, $3, now(),
				CASE WHEN $3 IN ('retiring', 'retired') THEN now() END, CASE WHEN $3 = 'retired' THEN now() END)`, id, fmt.Sprint(n), state)
		Expect(err).NotTo(HaveOccurred())
	}
	BeforeEach(func(ctx SpecContext) {
		pool = pgtest.Start(ctx)
		db := stdlib.OpenDBFromPool(pool)
		DeferCleanup(func() { _ = db.Close() })
		Expect(pgtest.EnsureRole(ctx, db, migrations.GatewayRole)).To(Succeed())
		ok, err := migrations.GrantGateway(ctx, db)
		Expect(err).NotTo(HaveOccurred())
		Expect(ok).To(BeTrue())
		cfg, err := pgxpool.ParseConfig(pool.Config().ConnString())
		Expect(err).NotTo(HaveOccurred())
		cfg.AfterConnect = func(ctx context.Context, c *pgx.Conn) error {
			_, err := c.Exec(ctx, `SET ROLE `+migrations.GatewayRole)
			return err
		}
		gateway, err = pgxpool.NewWithConfig(ctx, cfg)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(gateway.Close)

		org, _, _ = pgtest.NewOrg(ctx, pool)
		addKey(ctx, liveKey, "active", 1)
		addKey(ctx, retiringKey, "retiring", 2)
		addKey(ctx, retiredKey, "retired", 3)
	})
	// signIn stores a sign-in of a new server in status, with its access token under accessKey and its refresh token
	// under refreshKey (empty: none). The key-check trigger refuses an envelope under a key that is not active or
	// retiring, and a key retires only when nothing names it, so no supported command leaves such a row. Only the
	// table owner can write it: the rows are written with the triggers off.
	signIn := func(ctx SpecContext, status, accessKey, refreshKey string) pgtype.UUID {
		GinkgoHelper()
		var server, id pgtype.UUID
		Expect(pool.QueryRow(ctx, `INSERT INTO mcp_servers (org_id, name, url) VALUES ($1, $2, 'https://mcp.example.com/mcp') RETURNING id`,
			org, pgtest.Uniq("m")).Scan(&server)).To(Succeed())
		var refresh *string
		if refreshKey != "" {
			r := v2(refreshKey)
			refresh = &r
		}
		tx, err := pool.Begin(ctx)
		Expect(err).NotTo(HaveOccurred())
		defer func() { _ = tx.Rollback(ctx) }()
		_, err = tx.Exec(ctx, `SET LOCAL session_replication_role = replica`)
		Expect(err).NotTo(HaveOccurred())
		Expect(tx.QueryRow(ctx, `INSERT INTO mcp_sign_ins (org_id, owner_kind, owner_id, mcp_server_id, issuer, resource, access_token,
			refresh_token, status, lease_holder, lease_until) VALUES ($1, 'org', $1, $2, 'https://as.example.com', 'https://mcp.example.com/mcp',
			$3::jsonb, $4::jsonb, $5, 'gateway-copy-1', now() + interval '30 seconds') RETURNING id`,
			org, server, v2(accessKey), refresh, status).Scan(&id)).To(Succeed())
		Expect(tx.Commit(ctx)).To(Succeed())
		return id
	}
	type row struct {
		Status         string
		Access, Refres bool
		Version        int64
		Lease          bool
		Error          string
	}
	read := func(ctx SpecContext, id pgtype.UUID) row {
		GinkgoHelper()
		var r row
		var lastError *string
		Expect(pool.QueryRow(ctx, `SELECT status, access_token IS NOT NULL, refresh_token IS NOT NULL, refresh_version,
			lease_holder IS NOT NULL, last_error FROM mcp_sign_ins WHERE org_id = $1 AND id = $2`, org, id).
			Scan(&r.Status, &r.Access, &r.Refres, &r.Version, &r.Lease, &lastError)).To(Succeed())
		if lastError != nil {
			r.Error = *lastError
		}
		return r
	}

	It("marks a sign-in lost when a token names a retired key or a key the table does not list, and clears its tokens", func(ctx SpecContext) {
		retired := signIn(ctx, "active", liveKey, retiredKey)
		unknown := signIn(ctx, "needs_sign_in", unknownKey, "")

		n, err := mcpsignin.MarkLost(ctx, gateway)
		Expect(err).NotTo(HaveOccurred())
		Expect(n).To(BeEquivalentTo(2))
		for _, id := range []pgtype.UUID{retired, unknown} {
			r := read(ctx, id)
			Expect(r.Status).To(Equal("lost"))
			Expect([]bool{r.Access, r.Refres, r.Lease}).To(Equal([]bool{false, false, false}), "no token and no lease stay")
			Expect(r.Version).To(BeEquivalentTo(2), "a copy that opened the old token drops it")
			Expect(r.Error).To(ContainSubstring("gateway key"))
		}

		By("a second pass changes nothing")
		n, err = mcpsignin.MarkLost(ctx, gateway)
		Expect(err).NotTo(HaveOccurred())
		Expect(n).To(BeZero())
	})

	It("keeps a sign-in under an active or retiring key, and leaves a revoked sign-in to its delete", func(ctx SpecContext) {
		live := signIn(ctx, "active", liveKey, liveKey)
		retiring := signIn(ctx, "active", retiringKey, retiringKey)
		revoked := signIn(ctx, "revoked", unknownKey, unknownKey)

		n, err := mcpsignin.MarkLost(ctx, gateway)
		Expect(err).NotTo(HaveOccurred(), "the trigger refuses a write to a revoked row, so the update must not touch one")
		Expect(n).To(BeZero())
		Expect(read(ctx, live).Status).To(Equal("active"))
		Expect(read(ctx, retiring).Status).To(Equal("active"))
		Expect(read(ctx, revoked)).To(Equal(row{Status: "revoked", Access: true, Refres: true, Version: 1, Lease: true}))
	})
})
