// SPDX-License-Identifier: Apache-2.0

package migrations_test

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"io/fs"
	"math/big"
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

// RSA client-assertion keys (ADR 0096, amendment of 2026-12-15 for #1931): the key check of the table for each
// purpose and algorithm, the size floor of an RSA key, the certificate, the key type of a client, and the down
// migration back to the ES256 key table.
var _ = Describe("the RSA client-assertion key migration", func() {
	It("takes ES256 for a passport key and ES256, PS256 or RS256 for a client-assertion key, and goes down and up again", func(ctx SpecContext) {
		names, err := fs.Glob(migrations.FS, "*_client_assertion_rsa_keys.sql")
		Expect(err).NotTo(HaveOccurred())
		Expect(names).To(HaveLen(1))
		version, err := strconv.ParseInt(strings.SplitN(names[0], "_", 2)[0], 10, 64)
		Expect(err).NotTo(HaveOccurred())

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
			VALUES ('gk-00000000000000e1', 'hpke-aaaa-bbbb-cccc', 'koinon_test_not-a-real-public-key-0001-padding'::bytea, 'active', now())`)
		Expect(err).NotTo(HaveOccurred())

		const sealed = `{"fmt":2,"recipient_key_id":"gk-00000000000000e1","note":"koinon_test_not-a-real-envelope"}`
		key := func(purpose, alg, state, kid, jwk string, cert []byte) error {
			_, err := pool.Exec(ctx, `INSERT INTO passport_signing_keys (kid, alg, public_jwk, state, envelope, purpose, current_at, x509_certificate)
				VALUES ($1, $2, $3::jsonb, $4, $5::jsonb, $6, CASE WHEN $4 = 'current' THEN now() END, $7)`,
				kid, alg, jwk, state, sealed, purpose, cert)
			return err
		}

		By("an RSA key of 2048 bits signs client assertions with PS256 or RS256, one current key for each algorithm")
		ps := newRSAKeyRow(2048, jws.AlgPS256)
		rs := newRSAKeyRow(2048, jws.AlgRS256)
		Expect(key("client_assertion", "PS256", "current", ps.kid, ps.jwk, ps.cert)).To(Succeed())
		Expect(key("client_assertion", "RS256", "current", rs.kid, rs.jwk, rs.cert)).To(Succeed())
		ecKid, ecJWK := newPurposeJWK()
		Expect(key("client_assertion", "ES256", "current", ecKid, ecJWK, nil)).To(Succeed())
		second := newRSAKeyRow(2048, jws.AlgPS256)
		Expect(key("client_assertion", "PS256", "current", second.kid, second.jwk, second.cert)).
			To(MatchError(ContainSubstring("passport_signing_keys_one_current")))
		Expect(key("client_assertion", "PS256", "next", second.kid, second.jwk, second.cert)).To(Succeed())

		By("a passport key is ES256 only: the table refuses an RSA key with the passport purpose")
		pp := newRSAKeyRow(2048, jws.AlgPS256)
		Expect(key("passport", "PS256", "next", pp.kid, pp.jwk, pp.cert)).To(MatchError(ContainSubstring("passport_signing_keys_purpose_alg")))
		Expect(key("passport", "RS256", "next", pp.kid, strings.Replace(pp.jwk, `"PS256"`, `"RS256"`, 1), pp.cert)).
			To(MatchError(ContainSubstring("passport_signing_keys_purpose_alg")))

		By("the table refuses an RSA key under 2048 bits, an algorithm that the JWK does not name, and a key without its certificate")
		short := newRSAKeyRow(2047, jws.AlgPS256)
		Expect(key("client_assertion", "PS256", "next", short.kid, short.jwk, short.cert)).To(MatchError(ContainSubstring("passport_signing_keys_public_jwk")))
		small := newRSAKeyRow(1024, jws.AlgRS256)
		Expect(key("client_assertion", "RS256", "next", small.kid, small.jwk, small.cert)).To(MatchError(ContainSubstring("passport_signing_keys_public_jwk")))
		other := newRSAKeyRow(2048, jws.AlgRS256)
		Expect(key("client_assertion", "PS256", "next", other.kid, other.jwk, other.cert)).To(MatchError(ContainSubstring("passport_signing_keys_public_jwk")))
		Expect(key("client_assertion", "RS256", "next", other.kid, other.jwk, nil)).To(MatchError(ContainSubstring("passport_signing_keys_certificate")))
		ec2Kid, ec2JWK := newPurposeJWK()
		Expect(key("client_assertion", "ES256", "next", ec2Kid, ec2JWK, other.cert)).To(MatchError(ContainSubstring("passport_signing_keys_certificate")))

		By("the certificate of a key never changes")
		_, err = pool.Exec(ctx, `UPDATE passport_signing_keys SET x509_certificate = $2 WHERE kid = $1`, ps.kid, other.cert)
		Expect(err).To(MatchError(ContainSubstring("changes only its state")))

		By("the rotate function refuses an RSA algorithm for a passport key")
		_, err = pool.Exec(ctx, `SELECT * FROM passport_signing_key_rotate('passport', 'PS256', NULL, NULL, NULL, NULL, 'v0.0.0-test')`)
		Expect(err).To(MatchError(ContainSubstring("does not sign with PS256")))

		By("only an admin-entered private_key_jwt client has an RSA key")
		org, _, _ := pgtest.NewOrg(ctx, pool)
		client := func(source, method, keyType string) error {
			_, err := pool.Exec(ctx, `INSERT INTO mcp_oauth_clients (org_id, issuer, source, client_id, token_endpoint_auth_method, assertion_key)
				VALUES ($1, 'https://as-'||gen_random_uuid()||'.example.com', $2, 'c', $3, $4)`, org, source, method, keyType)
			return err
		}
		Expect(client("admin", "private_key_jwt", "rsa")).To(Succeed())
		Expect(client("dcr", "private_key_jwt", "ec")).To(Succeed())
		Expect(client("dcr", "private_key_jwt", "rsa")).To(MatchError(ContainSubstring("mcp_oauth_clients_rsa_of_admin_key")))
		Expect(client("admin", "none", "rsa")).To(MatchError(ContainSubstring("mcp_oauth_clients_rsa_of_admin_key")))
		Expect(client("admin", "private_key_jwt", "ed25519")).To(MatchError(ContainSubstring("mcp_oauth_clients_assertion_key")))

		By("down: the RSA keys and the RSA clients go, and the rotate function of 00148 is back")
		_, err = provider.DownTo(ctx, version-1)
		Expect(err).NotTo(HaveOccurred())
		var algs []string
		Expect(pool.QueryRow(ctx, `SELECT coalesce(array_agg(DISTINCT alg), '{}') FROM passport_signing_keys`).Scan(&algs)).To(Succeed())
		Expect(algs).To(Equal([]string{"ES256"}))
		var n int
		Expect(pool.QueryRow(ctx, `SELECT count(*) FROM mcp_oauth_clients`).Scan(&n)).To(Succeed())
		Expect(n).To(Equal(1), "the DCR client stays")
		var oldRotate, newRotate *string
		Expect(pool.QueryRow(ctx, `SELECT to_regprocedure('passport_signing_key_rotate(text, text, jsonb, jsonb, text)')::text,
			to_regprocedure('passport_signing_key_rotate(text, text, text, jsonb, jsonb, bytea, text)')::text`).Scan(&oldRotate, &newRotate)).To(Succeed())
		Expect(oldRotate).NotTo(BeNil())
		Expect(newRotate).To(BeNil())
		var ok bool
		Expect(pool.QueryRow(ctx, `SELECT has_function_privilege('koinon_app', 'passport_signing_key_rotate(text, text, jsonb, jsonb, text)', 'EXECUTE')`).
			Scan(&ok)).To(Succeed())
		Expect(ok).To(BeFalse(), "only the gateway rotates a key")
		ec3Kid, ec3JWK := newPurposeJWK()
		_, err = pool.Exec(ctx, `INSERT INTO passport_signing_keys (kid, public_jwk, state, envelope, purpose) VALUES ($1, $2::jsonb, 'next', $3::jsonb, 'passport')`,
			ec3Kid, ec3JWK, sealed)
		Expect(err).NotTo(HaveOccurred(), "the key table of 00148 takes an ES256 key")

		By("and up again")
		_, err = provider.Up(ctx)
		Expect(err).NotTo(HaveOccurred())
	}, NodeTimeout(5*time.Minute))
})

// rsaKeyRow is the kid, the public JWK and a self-signed certificate of a new RSA key.
type rsaKeyRow struct {
	kid, jwk string
	cert     []byte
}

// newRSAKeyRow makes an RSA key of bits and the row values of a key of alg. Under jws.MinRSABits it writes the JWK by
// hand, as the jws package refuses such a key.
func newRSAKeyRow(bits int, alg string) rsaKeyRow {
	GinkgoHelper()
	k, err := rsa.GenerateKey(rand.Reader, bits)
	Expect(err).NotTo(HaveOccurred())
	Expect(k.N.BitLen()).To(Equal(bits))
	kid, err := jws.RSAThumbprint(&k.PublicKey)
	Expect(err).NotTo(HaveOccurred())
	j := jws.RSAJWK{
		Kty: "RSA", N: base64.RawURLEncoding.EncodeToString(k.N.Bytes()), E: base64.RawURLEncoding.EncodeToString(big.NewInt(int64(k.E)).Bytes()),
		Kid: kid, Alg: alg, Use: "sig",
	}
	b, err := json.Marshal(j)
	Expect(err).NotTo(HaveOccurred())
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: kid}, NotBefore: time.Now().Add(-time.Minute),
		NotAfter: time.Now().Add(time.Hour), KeyUsage: x509.KeyUsageDigitalSignature,
	}
	cert, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &k.PublicKey, k)
	Expect(err).NotTo(HaveOccurred())
	return rsaKeyRow{kid: kid, jwk: string(b), cert: cert}
}
