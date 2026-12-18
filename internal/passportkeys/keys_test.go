// SPDX-License-Identifier: Apache-2.0

package passportkeys_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"math/big"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/db/migrations"
	"github.com/stateracloud/koinon/internal/jws"
	"github.com/stateracloud/koinon/internal/passport"
	"github.com/stateracloud/koinon/internal/passportkeys"
	"github.com/stateracloud/koinon/internal/secretstore"
	"github.com/stateracloud/koinon/internal/testing/pgtest"
)

// The first passport signing key (ADR 0073, amendment of 2026-12-10, P1.1, P1.2, P1.5, P1.8; issues #1844 and
// #1845), and the key table as the key source of koinon-api (P3.5, P3.6). The gateway and koinon-api each act as
// their own database role.
var _ = Describe("passport signing keys", func() {
	var (
		pool, gateway, api *pgxpool.Pool
		gk                 *secretstore.RecipientKey
	)
	// asRole returns a pool whose connections act as role.
	asRole := func(ctx context.Context, role string) *pgxpool.Pool {
		GinkgoHelper()
		cfg, err := pgxpool.ParseConfig(pool.Config().ConnString())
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
	addGatewayKey := func(ctx context.Context, k *secretstore.RecipientKey, state string) {
		GinkgoHelper()
		_, err := pool.Exec(ctx, `INSERT INTO gateway_recipient_keys (key_id, recipient, public_key, state, activated_at)
			VALUES ($1, $2, $3, $4, CASE WHEN $4 = 'active' THEN now() END)`, k.ID(), k.Suite(), k.Public().Bytes(), state)
		Expect(err).NotTo(HaveOccurred())
	}
	gw := func(keyring *secretstore.RecipientKeyring) passportkeys.Gateway {
		return passportkeys.Gateway{DB: gateway, Keyring: keyring, Version: "v0.0.0-test"}
	}
	// signer reads the key table once as a gateway copy, and returns the signer of the current key.
	signer := func(ctx context.Context, keyring *secretstore.RecipientKeyring) (*jws.PassportSigner, error) {
		k := passportkeys.NewKeeper(gw(keyring), nil)
		err := k.Refresh(ctx)
		return k.Current(), err
	}
	envelopeOf := func(ctx context.Context, kid string) secretstore.EnvelopeV2 {
		GinkgoHelper()
		var raw []byte
		Expect(pool.QueryRow(ctx, `SELECT envelope FROM passport_signing_keys WHERE kid = $1`, kid).Scan(&raw)).To(Succeed())
		var env secretstore.EnvelopeV2
		Expect(json.Unmarshal(raw, &env)).To(Succeed())
		return env
	}

	BeforeEach(func(ctx SpecContext) {
		pool = pgtest.Start(ctx)
		db := stdlib.OpenDBFromPool(pool)
		DeferCleanup(func() { _ = db.Close() })
		for _, r := range []string{migrations.GatewayRole, migrations.AppRole} {
			Expect(pgtest.EnsureRole(ctx, db, r)).To(Succeed())
		}
		ok, err := migrations.GrantGateway(ctx, db)
		Expect(err).NotTo(HaveOccurred())
		Expect(ok).To(BeTrue())
		_, err = migrations.GrantGatewayKeyRoles(ctx, db)
		Expect(err).NotTo(HaveOccurred())
		gateway = asRole(ctx, migrations.GatewayRole)
		api = asRole(ctx, migrations.AppRole)

		gk, err = secretstore.GenerateRecipientKey(secretstore.DefaultRecipientSuite())
		Expect(err).NotTo(HaveOccurred())
		addGatewayKey(ctx, gk, "active")
	})

	It("makes the first key once and seals it to the active gateway key, bound to the platform and its kid", func(ctx SpecContext) {
		keyring := secretstore.NewRecipientKeyring(gk)
		// Gateway copies start together: one key is made current, and each copy gets it.
		var (
			wg   sync.WaitGroup
			mu   sync.Mutex
			kids []string
		)
		for range 4 {
			wg.Go(func() {
				defer GinkgoRecover()
				kid, err := gw(keyring).Rotate(ctx)
				Expect(err).NotTo(HaveOccurred())
				mu.Lock()
				kids = append(kids, kid)
				mu.Unlock()
			})
		}
		wg.Wait()
		Expect(kids).To(HaveLen(4))
		kid := kids[0]
		Expect(kids).To(HaveEach(kid))
		again, err := gw(keyring).Rotate(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(again).To(Equal(kid))
		var n int
		Expect(pool.QueryRow(ctx, `SELECT count(*) FROM passport_signing_keys WHERE state = 'current'`).Scan(&n)).To(Succeed())
		Expect(n).To(Equal(1), "the first key is made once")
		Expect(pool.QueryRow(ctx, `SELECT count(*) FROM passport_signing_keys`).Scan(&n)).To(Succeed())
		Expect(n).To(Equal(2), "and one next key")
		Expect(pool.QueryRow(ctx, `SELECT count(*) FROM install_audit_events WHERE action = 'passport.key.create' AND target_id = $1`, kid).Scan(&n)).To(Succeed())
		Expect(n).To(Equal(1))

		env := envelopeOf(ctx, kid)
		Expect(env.Format).To(Equal(secretstore.FormatV2))
		Expect(env.RecipientKeyID).To(Equal(gk.ID()))
		b := passportkeys.Binding(kid)
		Expect(b).To(Equal(secretstore.Binding{OrgID: "platform", Table: "passport_signing_keys", RowID: kid, Column: "envelope"}))
		plain, err := keyring.Open(b, env)
		Expect(err).NotTo(HaveOccurred())
		priv, err := ecdsa.ParseRawPrivateKey(elliptic.P256(), plain)
		Expect(err).NotTo(HaveOccurred())
		Expect(jws.Thumbprint(&priv.PublicKey)).To(Equal(kid))
		for _, other := range []secretstore.Binding{
			{OrgID: "platform", Table: "passport_signing_keys", RowID: "another-kid", Column: "envelope"},
			{OrgID: "00000000-0000-0000-0000-000000000001", Table: "passport_signing_keys", RowID: kid, Column: "envelope"},
		} {
			_, err := keyring.Open(other, env)
			Expect(err).To(HaveOccurred(), "the envelope opens only in its own row: %+v", other)
		}
	})

	It("signs at once with the first key, and the key table verifies it as koinon-api", func(ctx SpecContext) {
		s, err := signer(ctx, secretstore.NewRecipientKeyring(gk))
		Expect(err).NotTo(HaveOccurred())
		var state string
		Expect(pool.QueryRow(ctx, `SELECT state FROM passport_signing_keys WHERE kid = $1`, s.KeyID()).Scan(&state)).To(Succeed())
		Expect(state).To(Equal("current"))

		now := time.Now()
		payload, err := json.Marshal(map[string]any{
			"iss": "https://koinon.example.com", "sub": "koinon:org:agent", "aud": "https://tools.example.com/mcp",
			"iat": now.Unix(), "exp": now.Add(5 * time.Minute).Unix(), "jti": "koinon_test_jti_000000",
		})
		Expect(err).NotTo(HaveOccurred())
		token, err := s.Sign(payload)
		Expect(err).NotTo(HaveOccurred())
		v, err := passport.NewVerifier(passport.Config{
			Issuer: "https://koinon.example.com", Audience: "https://tools.example.com/mcp", Keys: passportkeys.Table{DB: api},
		})
		Expect(err).NotTo(HaveOccurred())
		claims, err := v.Verify(ctx, token)
		Expect(err).NotTo(HaveOccurred())
		Expect(claims.KeyID).To(Equal(s.KeyID()))
	})

	It("waits for an active gateway key that it holds", func(ctx SpecContext) {
		_, err := gw(secretstore.NewRecipientKeyring()).Rotate(ctx)
		Expect(err).To(MatchError(passportkeys.ErrNoGatewayKey), "the gateway does not hold the active key yet")
		_, err = pool.Exec(ctx, `UPDATE gateway_recipient_keys SET state = 'retiring', retiring_at = now() WHERE key_id = $1`, gk.ID())
		Expect(err).NotTo(HaveOccurred())
		_, err = gw(secretstore.NewRecipientKeyring(gk)).Rotate(ctx)
		Expect(err).To(MatchError(passportkeys.ErrNoGatewayKey), "no gateway key is active")
		var n int
		Expect(pool.QueryRow(ctx, `SELECT count(*) FROM passport_signing_keys`).Scan(&n)).To(Succeed())
		Expect(n).To(BeZero())
	})

	It("refuses a stored key whose private key is not the key of its kid", func(ctx SpecContext) {
		a, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		Expect(err).NotTo(HaveOccurred())
		b, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		Expect(err).NotTo(HaveOccurred())
		jwk, err := jws.PublicJWKOf(&a.PublicKey)
		Expect(err).NotTo(HaveOccurred())
		other, err := b.Bytes()
		Expect(err).NotTo(HaveOccurred())
		env, err := secretstore.SealV2(gk.Public(), passportkeys.Binding(jwk.Kid), other)
		Expect(err).NotTo(HaveOccurred())
		jb, _ := json.Marshal(jwk)
		eb, _ := json.Marshal(env)
		_, err = pool.Exec(ctx, `INSERT INTO passport_signing_keys (kid, public_jwk, state, envelope, current_at) VALUES ($1, $2, 'current', $3, now())`,
			jwk.Kid, jb, eb)
		Expect(err).NotTo(HaveOccurred())
		s, err := signer(ctx, secretstore.NewRecipientKeyring(gk))
		Expect(err).To(MatchError(passportkeys.ErrKeyMismatch))
		Expect(s).To(BeNil(), "the gateway holds no key")
	})

	// An RSA client-assertion key row (ADR 0096, amendment for #1931) whose sealed private key, or whose certificate,
	// is of another key: the gateway refuses to sign with it, and koinon-api leaves a row whose certificate is of
	// another key out of the keys that an admin downloads.
	DescribeTable("refuses a stored RSA key whose private key or certificate is not the key of its kid (#1931)",
		func(ctx SpecContext, sealOther, certOther, listed bool) {
			a, err := rsa.GenerateKey(rand.Reader, 2048)
			Expect(err).NotTo(HaveOccurred())
			b, err := rsa.GenerateKey(rand.Reader, 2048)
			Expect(err).NotTo(HaveOccurred())
			jwk, err := jws.RSAPublicJWKOf(&a.PublicKey, jws.AlgPS256)
			Expect(err).NotTo(HaveOccurred())
			sealed, certKey := a, a
			if sealOther {
				sealed = b
			}
			if certOther {
				certKey = b
			}
			tmpl := &x509.Certificate{
				SerialNumber: big.NewInt(1), Subject: pkix.Name{Organization: []string{"Koinon"}, CommonName: jwk.Kid},
				NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(time.Hour),
				KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
			}
			cert, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &certKey.PublicKey, certKey)
			Expect(err).NotTo(HaveOccurred())
			plain, err := x509.MarshalPKCS8PrivateKey(sealed)
			Expect(err).NotTo(HaveOccurred())
			env, err := secretstore.SealV2(gk.Public(), passportkeys.Binding(jwk.Kid), plain)
			Expect(err).NotTo(HaveOccurred())
			jb, _ := json.Marshal(jwk)
			eb, _ := json.Marshal(env)
			_, err = pool.Exec(ctx, `INSERT INTO passport_signing_keys (kid, purpose, alg, public_jwk, state, envelope, x509_certificate, current_at)
				VALUES ($1, 'client_assertion', 'PS256', $2, 'current', $3, $4, now())`, jwk.Kid, jb, eb, cert)
			Expect(err).NotTo(HaveOccurred())

			k := passportkeys.NewAssertionKeeper(passportkeys.Gateway{
				DB: gateway, Keyring: secretstore.NewRecipientKeyring(gk), Version: "v0.0.0-test",
				Purpose: passportkeys.PurposeClientAssertion, Alg: jws.AlgPS256,
			}, nil)
			Expect(k.Refresh(ctx)).To(MatchError(passportkeys.ErrKeyMismatch))
			Expect(k.Current()).To(BeNil(), "the gateway holds no key")

			keys, err := passportkeys.Table{DB: api, Purpose: passportkeys.PurposeClientAssertion}.UploadKeys(ctx)
			Expect(err).NotTo(HaveOccurred())
			var kids []string
			for _, u := range keys {
				kids = append(kids, u.Kid)
			}
			if listed {
				Expect(kids).To(ContainElement(jwk.Kid), "its public columns agree; only the gateway can open the private key")
			} else {
				Expect(kids).NotTo(ContainElement(jwk.Kid), "an admin never downloads the certificate of another key")
			}
		},
		Entry("a sealed private key of another key", true, false, true),
		Entry("a certificate of another key", false, true, false),
	)

	It("gives koinon-api the public keys of the published keys only, with no private member", func(ctx SpecContext) {
		_, err := gw(secretstore.NewRecipientKeyring(gk)).Rotate(ctx)
		Expect(err).NotTo(HaveOccurred())
		rows, err := pool.Query(ctx, `SELECT kid, state FROM passport_signing_keys`)
		Expect(err).NotTo(HaveOccurred())
		kids := map[string]string{}
		for rows.Next() {
			var kid, state string
			Expect(rows.Scan(&kid, &state)).To(Succeed())
			kids[kid] = state
		}
		Expect(rows.Err()).To(Succeed())
		Expect(kids).To(HaveLen(2), "a current key and a next key")
		for _, state := range []string{"previous", "retired", "revoked"} {
			k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
			Expect(err).NotTo(HaveOccurred())
			jwk, err := jws.PublicJWKOf(&k.PublicKey)
			Expect(err).NotTo(HaveOccurred())
			jb, _ := json.Marshal(jwk)
			_, err = pool.Exec(ctx, `INSERT INTO passport_signing_keys (kid, public_jwk, state, envelope)
				VALUES ($1, $2, $3, CASE WHEN $3 IN ('next', 'previous') THEN $4::jsonb END)`,
				jwk.Kid, jb, state, `{"fmt":2,"recipient_key_id":"`+gk.ID()+`"}`)
			Expect(err).NotTo(HaveOccurred())
			kids[jwk.Kid] = state
		}
		keys, err := passportkeys.Table{DB: api}.PassportKeys(ctx)
		Expect(err).NotTo(HaveOccurred())
		var states []string
		for _, k := range keys {
			states = append(states, kids[k.Kid])
			_, err := k.PublicKey()
			Expect(err).NotTo(HaveOccurred())
		}
		Expect(states).To(ConsistOf("current", "next", "previous"))
		b, err := json.Marshal(keys)
		Expect(err).NotTo(HaveOccurred())
		Expect(strings.Contains(string(b), `"d"`)).To(BeFalse())
	})
})
