// SPDX-License-Identifier: Apache-2.0

package migrations_test

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/json"
	"io/fs"
	"strconv"
	"strings"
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

// The purpose of a signing key and private_key_jwt clients (ADR 0096, amendment of 2026-12-14 for #1806): the
// constraints of a key client, and the down migrations back to the passport-only key table.
var _ = Describe("the signing key purpose and private_key_jwt migrations", func() {
	versionOf := func(glob string) int64 {
		GinkgoHelper()
		names, err := fs.Glob(migrations.FS, glob)
		Expect(err).NotTo(HaveOccurred())
		Expect(names).To(HaveLen(1))
		v, err := strconv.ParseInt(strings.SplitN(names[0], "_", 2)[0], 10, 64)
		Expect(err).NotTo(HaveOccurred())
		return v
	}

	It("keeps a key client without a secret, and goes down to passport keys only and up again", func(ctx SpecContext) {
		purpose := versionOf("*_signing_key_purpose.sql")
		dsn := pgtest.Run(ctx)
		pool, err := pgxpool.New(ctx, dsn)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(pool.Close)
		for _, stmt := range []string{
			`DO $$ BEGIN CREATE ROLE koinon_app NOLOGIN; EXCEPTION WHEN duplicate_object THEN NULL; END $$`,
			`ALTER DEFAULT PRIVILEGES IN SCHEMA public GRANT EXECUTE ON FUNCTIONS TO koinon_app`,
			`GRANT USAGE ON SCHEMA public TO koinon_app`,
		} {
			_, err := pool.Exec(ctx, stmt)
			Expect(err).NotTo(HaveOccurred(), stmt)
		}
		db := stdlib.OpenDBFromPool(pool)
		DeferCleanup(db.Close)
		provider, err := goose.NewProvider(goose.DialectPostgres, db, migrations.FS)
		Expect(err).NotTo(HaveOccurred())
		_, err = provider.Up(ctx)
		Expect(err).NotTo(HaveOccurred())

		_, err = pool.Exec(ctx, `INSERT INTO gateway_recipient_keys (key_id, recipient, public_key, state, activated_at)
			VALUES ('gk-00000000000000d1', 'hpke-aaaa-bbbb-cccc', 'koinon_test_not-a-real-public-key-0001-padding'::bytea, 'active', now())`)
		Expect(err).NotTo(HaveOccurred())

		By("a private_key_jwt client has no secret, and only an admin-entered one sends the token endpoint")
		org, _, _ := pgtest.NewOrg(ctx, pool)
		client := func(source, method, audience, secret string) error {
			var sec any
			if secret != "" {
				sec = secret
			}
			_, err := pool.Exec(ctx, `INSERT INTO mcp_oauth_clients (org_id, issuer, source, client_id, token_endpoint_auth_method,
				assertion_audience, client_secret) VALUES ($1, 'https://as-'||gen_random_uuid()||'.example.com', $2, 'c', $3, $4, $5::jsonb)`,
				org, source, method, audience, sec)
			return err
		}
		const sealed = `{"fmt":2,"recipient_key_id":"gk-00000000000000d1","note":"koinon_test_not-a-real-envelope"}`
		Expect(client("admin", "private_key_jwt", "token_endpoint", "")).To(Succeed())
		Expect(client("dcr", "private_key_jwt", "issuer", "")).To(Succeed())
		Expect(client("admin", "private_key_jwt", "issuer", sealed)).To(MatchError(ContainSubstring("mcp_oauth_clients_key_no_secret")))
		Expect(client("dcr", "private_key_jwt", "token_endpoint", "")).To(MatchError(ContainSubstring("mcp_oauth_clients_audience_of_admin_key")))
		Expect(client("admin", "none", "token_endpoint", "")).To(MatchError(ContainSubstring("mcp_oauth_clients_audience_of_admin_key")))
		Expect(client("admin", "none", "both", "")).To(MatchError(ContainSubstring("mcp_oauth_clients_assertion_audience")))

		By("a current and a next key of each purpose")
		for _, p := range []string{"passport", "client_assertion"} {
			for _, state := range []string{"current", "next"} {
				kid, jwk := newPurposeJWK()
				_, err := pool.Exec(ctx, `INSERT INTO passport_signing_keys (kid, public_jwk, state, envelope, purpose, current_at)
					VALUES ($1, $2::jsonb, $3, $4::jsonb, $5, CASE WHEN $3 = 'current' THEN now() END)`,
					kid, jwk, state, sealed, p)
				Expect(err).NotTo(HaveOccurred(), p+" "+state)
			}
		}

		By("down to the passport-only key table")
		_, err = provider.DownTo(ctx, purpose-1)
		Expect(err).NotTo(HaveOccurred())
		var n int
		Expect(pool.QueryRow(ctx, `SELECT count(*) FROM passport_signing_keys`).Scan(&n)).To(Succeed())
		Expect(n).To(Equal(2), "the passport keys stay; the client-assertion keys go")
		var oldRotate, newRotate *string
		Expect(pool.QueryRow(ctx, `SELECT to_regprocedure('passport_signing_key_rotate(text, jsonb, jsonb, text)')::text,
			to_regprocedure('passport_signing_key_rotate(text, text, jsonb, jsonb, text)')::text`).Scan(&oldRotate, &newRotate)).To(Succeed())
		Expect(oldRotate).NotTo(BeNil(), "the rotate function of the older binary is back")
		Expect(newRotate).To(BeNil())
		_, err = pool.Exec(ctx, `UPDATE passport_signing_keys SET state = 'previous', previous_at = now() WHERE state = 'current'`)
		Expect(err).NotTo(HaveOccurred(), "the state guard of the older table works on its rows")
		var ok bool
		Expect(pool.QueryRow(ctx, `SELECT has_function_privilege('koinon_app', 'passport_signing_key_rotate(text, jsonb, jsonb, text)', 'EXECUTE')`).
			Scan(&ok)).To(Succeed())
		Expect(ok).To(BeFalse(), "only the gateway rotates a key")

		var stored *string
		kid, jwk := newPurposeJWK()
		Expect(pool.QueryRow(ctx, `SELECT passport_signing_key_store($1, $2::jsonb, $3::jsonb, 'v0.0.0-test')::text`, kid, jwk, sealed).
			Scan(&stored)).To(Succeed(), "the store function of the older table works")
		Expect(pool.QueryRow(ctx, `SELECT has_function_privilege('public', 'passport_signing_key_rotate(text, jsonb, jsonb, text)', 'EXECUTE')`).
			Scan(&ok)).To(Succeed())
		Expect(ok).To(BeFalse())

		By("and up again")
		_, err = provider.Up(ctx)
		Expect(err).NotTo(HaveOccurred())
	}, NodeTimeout(5*time.Minute))
})

// newPurposeJWK is a new public ES256 JWK and its kid.
func newPurposeJWK() (string, string) {
	GinkgoHelper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	Expect(err).NotTo(HaveOccurred())
	j, err := jws.PublicJWKOf(&k.PublicKey)
	Expect(err).NotTo(HaveOccurred())
	b, err := json.Marshal(j)
	Expect(err).NotTo(HaveOccurred())
	return j.Kid, string(b)
}
