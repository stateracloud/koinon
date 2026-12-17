// SPDX-License-Identifier: Apache-2.0

package passportkeys_test

import (
	"context"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/audit"
	"github.com/stateracloud/koinon/internal/db/migrations"
	"github.com/stateracloud/koinon/internal/db/store"
	"github.com/stateracloud/koinon/internal/jws"
	"github.com/stateracloud/koinon/internal/mcpsignin"
	"github.com/stateracloud/koinon/internal/passportkeys"
	"github.com/stateracloud/koinon/internal/secretstore"
	"github.com/stateracloud/koinon/internal/testing/pgtest"
	"github.com/stateracloud/koinon/internal/testing/racescale"
)

// The rotation as koinon-gateway and koinon-api run it (ADR 0073, amendment of 2026-12-10, P1.5, P1.7, P1.9; issue
// #1845): the gateway's read of the key table and its "current key changed" signal, a gateway key change, and the
// emergency rotation. Each process acts as its own database role.
var _ = Describe("passport signing key rotation", func() {
	var (
		pool, gateway, api *pgxpool.Pool
		gk1, gk2           *secretstore.RecipientKey
		keyring            *secretstore.RecipientKeyring
	)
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
	keeper := func() *passportkeys.Keeper {
		return passportkeys.NewKeeper(passportkeys.Gateway{DB: gateway, Keyring: keyring, Version: "v0.0.0-test"},
			slog.New(slog.NewTextHandler(GinkgoWriter, nil)))
	}
	// keys returns the state of each key, by kid.
	keys := func(ctx context.Context) map[string]string {
		GinkgoHelper()
		rows, err := pool.Query(ctx, `SELECT kid, state FROM passport_signing_keys`)
		Expect(err).NotTo(HaveOccurred())
		out, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) ([2]string, error) {
			var kv [2]string
			return kv, r.Scan(&kv[0], &kv[1])
		})
		Expect(err).NotTo(HaveOccurred())
		m := map[string]string{}
		for _, kv := range out {
			m[kv[0]] = kv[1]
		}
		return m
	}
	kidIn := func(ctx context.Context, state string) string {
		GinkgoHelper()
		var kid string
		Expect(pool.QueryRow(ctx, `SELECT kid FROM passport_signing_keys WHERE state = $1`, state).Scan(&kid)).To(Succeed())
		return kid
	}
	sealedTo := func(ctx context.Context, kid string) string {
		GinkgoHelper()
		var raw []byte
		Expect(pool.QueryRow(ctx, `SELECT envelope FROM passport_signing_keys WHERE kid = $1`, kid).Scan(&raw)).To(Succeed())
		var env secretstore.EnvelopeV2
		Expect(json.Unmarshal(raw, &env)).To(Succeed())
		_, err := keyring.Open(passportkeys.Binding(kid), env)
		Expect(err).NotTo(HaveOccurred(), "the gateway opens it in its own row")
		return env.RecipientKeyID
	}
	closed := func(ch <-chan struct{}) bool {
		select {
		case <-ch:
			return true
		default:
			return false
		}
	}

	BeforeEach(func(ctx SpecContext) {
		pool = pgtest.Start(ctx)
		db := stdlib.OpenDBFromPool(pool)
		DeferCleanup(func() { _ = db.Close() })
		for _, r := range []string{migrations.GatewayRole, migrations.AppRole, migrations.InstallAuditWriterRole} {
			Expect(pgtest.EnsureRole(ctx, db, r)).To(Succeed())
		}
		ok, err := migrations.GrantGateway(ctx, db)
		Expect(err).NotTo(HaveOccurred())
		Expect(ok).To(BeTrue())
		_, err = migrations.GrantGatewayKeyRoles(ctx, db)
		Expect(err).NotTo(HaveOccurred())
		_, err = migrations.GrantInstallAuditWriter(ctx, db)
		Expect(err).NotTo(HaveOccurred())
		// koinon-api's login is a member of the install audit writer role (ADR 0100 decision 1.1a).
		_, err = pool.Exec(ctx, `GRANT `+migrations.InstallAuditWriterRole+` TO `+migrations.AppRole)
		Expect(err).NotTo(HaveOccurred())
		gateway = asRole(ctx, migrations.GatewayRole)
		api = asRole(ctx, migrations.AppRole)

		gk1, err = secretstore.GenerateRecipientKey(secretstore.DefaultRecipientSuite())
		Expect(err).NotTo(HaveOccurred())
		gk2, err = secretstore.GenerateRecipientKey(secretstore.DefaultRecipientSuite())
		Expect(err).NotTo(HaveOccurred())
		keyring = secretstore.NewRecipientKeyring(gk1, gk2)
		_, err = pool.Exec(ctx, `INSERT INTO gateway_recipient_keys (key_id, recipient, public_key, state, activated_at)
			VALUES ($1, $2, $3, 'active', now())`, gk1.ID(), gk1.Suite(), gk1.Public().Bytes())
		Expect(err).NotTo(HaveOccurred())
	})

	It("makes the first key, which signs at once, and a next key at the first read", func(ctx SpecContext) {
		k := keeper()
		Expect(k.Current()).To(BeNil())
		Expect(k.Refresh(ctx)).To(Succeed())
		Expect(k.Current()).NotTo(BeNil())
		cur := kidIn(ctx, passportkeys.Current)
		Expect(k.Current().KeyID()).To(Equal(cur))
		next := kidIn(ctx, passportkeys.Next)
		Expect(keys(ctx)).To(Equal(map[string]string{cur: "current", next: "next"}))
		Expect(sealedTo(ctx, next)).To(Equal(gk1.ID()))

		By("a second read changes nothing")
		held, _, ch := k.Watch()
		Expect(held.KeyID()).To(Equal(cur))
		Expect(k.Refresh(ctx)).To(Succeed())
		Expect(keys(ctx)).To(HaveLen(2))
		Expect(closed(ch)).To(BeFalse(), "the current key did not change")
	})

	It("keeps the client-assertion keys apart from the passport keys: their own current key, never in the passport JWK set (#1806)", func(ctx SpecContext) {
		passports := keeper()
		assertions := passportkeys.NewAssertionKeeper(passportkeys.Gateway{
			DB: gateway, Keyring: keyring, Version: "v0.0.0-test", Purpose: passportkeys.PurposeClientAssertion,
		}, slog.New(slog.NewTextHandler(GinkgoWriter, nil)))
		Expect(passports.Refresh(ctx)).To(Succeed())
		Expect(assertions.Refresh(ctx)).To(Succeed())
		Expect(passports.Current()).NotTo(BeNil())
		Expect(assertions.Current()).NotTo(BeNil())
		Expect(assertions.Current().KeyID()).NotTo(Equal(passports.Current().KeyID()))
		var n int
		Expect(pool.QueryRow(ctx, `SELECT count(*) FROM passport_signing_keys WHERE state = 'current'`).Scan(&n)).To(Succeed())
		Expect(n).To(Equal(2), "one current key for each purpose")

		By("the passport JWK set and the client-assertion JWK set each hold their own keys only")
		kids := func(t passportkeys.Table) []string {
			GinkgoHelper()
			set, err := t.PassportKeys(ctx)
			Expect(err).NotTo(HaveOccurred())
			out := []string{}
			for _, k := range set {
				out = append(out, k.Kid)
			}
			return out
		}
		passportSet, assertionSet := kids(passportkeys.Table{DB: api}), kids(passportkeys.Table{DB: api, Purpose: passportkeys.PurposeClientAssertion})
		Expect(passportSet).To(HaveLen(2))
		Expect(assertionSet).To(HaveLen(2))
		Expect(passportSet).To(ContainElement(passports.Current().KeyID()))
		Expect(passportSet).NotTo(ContainElements(assertionSet))
		Expect(assertionSet).To(ContainElement(assertions.Current().KeyID()))

		By("a key never changes its purpose")
		_, err := pool.Exec(ctx, `UPDATE passport_signing_keys SET purpose = 'passport' WHERE kid = $1`, assertions.Current().KeyID())
		Expect(err).To(HaveOccurred())

		By("the emergency rotation revokes the published keys of both purposes")
		_, err = passportkeys.RevokeAll(ctx, api, audit.CLI("keys passport-rotate"))
		Expect(err).NotTo(HaveOccurred())
		Expect(kids(passportkeys.Table{DB: api})).To(BeEmpty())
		Expect(kids(passportkeys.Table{DB: api, Purpose: passportkeys.PurposeClientAssertion})).To(BeEmpty())
	})

	// #1931: an authorization server that takes an uploaded RSA key (Auth0) or certificate (Microsoft Entra ID).
	DescribeTable("makes a sealed RSA client-assertion key with its certificate, whose downloaded public key and certificate verify its assertions (#1931)",
		func(ctx SpecContext, alg string, sigAlg x509.SignatureAlgorithm) {
			k := passportkeys.NewAssertionKeeper(passportkeys.Gateway{
				DB: gateway, Keyring: keyring, Version: "v0.0.0-test", Purpose: passportkeys.PurposeClientAssertion, Alg: alg,
			}, slog.New(slog.NewTextHandler(GinkgoWriter, nil)))
			Expect(k.Refresh(ctx)).To(Succeed())
			signer := k.Current()
			Expect(signer).NotTo(BeNil())
			Expect(signer.Alg()).To(Equal(alg))
			Expect(sealedTo(ctx, signer.KeyID())).To(Equal(gk1.ID()), "sealed to the gateway key in its own row")
			var n int
			Expect(pool.QueryRow(ctx, `SELECT count(*) FROM passport_signing_keys WHERE alg = $1 AND state IN ('current', 'next')`, alg).Scan(&n)).To(Succeed())
			Expect(n).To(Equal(2), "a current and a next key, as for the other keys")

			By("koinon-api reads the public key and the certificate of each published key, and no private key")
			up, err := passportkeys.Table{DB: api, Purpose: passportkeys.PurposeClientAssertion}.UploadKeys(ctx)
			Expect(err).NotTo(HaveOccurred())
			Expect(up).To(HaveLen(2))
			var cur, next passportkeys.UploadKey
			for _, u := range up {
				Expect(u.Alg).To(Equal(alg))
				Expect(u.PublicKeyPEM + u.CertificatePEM).NotTo(ContainSubstring("PRIVATE"))
				switch u.State {
				case passportkeys.Current:
					cur = u
				case passportkeys.Next:
					next = u
				}
			}
			Expect(cur.Kid).To(Equal(signer.KeyID()))

			By("the time each key was made, and the earliest time at which the next key becomes current (#1964): database times, by the rule of the rotation")
			var curMade, nextMade, due time.Time
			Expect(pool.QueryRow(ctx, `SELECT c.created_at, n.created_at, greatest(n.created_at + interval '24 hours', c.current_at + interval '30 days')
				FROM passport_signing_keys c, passport_signing_keys n
				WHERE c.kid = $1 AND n.kid = $2`, cur.Kid, next.Kid).Scan(&curMade, &nextMade, &due)).To(Succeed())
			Expect(cur.CreatedAt).To(BeTemporally("==", curMade))
			Expect(next.CreatedAt).To(BeTemporally("==", nextMade))
			Expect(next.EarliestCurrentAt).To(BeTemporally("==", due), "30 days after the current key became current")
			Expect(cur.EarliestCurrentAt.IsZero()).To(BeTrue(), "only the next key has the time")
			_, err = api.Exec(ctx, `SELECT envelope FROM passport_signing_keys LIMIT 1`)
			Expect(err).To(HaveOccurred(), "koinon-api cannot read a private key")

			By("the PEM public key: 2048 bits or more")
			blk, _ := pem.Decode([]byte(cur.PublicKeyPEM))
			Expect(blk).NotTo(BeNil())
			Expect(blk.Type).To(Equal("PUBLIC KEY"))
			parsed, err := x509.ParsePKIXPublicKey(blk.Bytes)
			Expect(err).NotTo(HaveOccurred())
			pemKey, ok := parsed.(*rsa.PublicKey)
			Expect(ok).To(BeTrue())
			Expect(pemKey.N.BitLen()).To(BeNumerically(">=", 2048))

			By("the certificate: self-signed with the algorithm of the key, a signature key, not a CA, valid for a year")
			blk, _ = pem.Decode([]byte(cur.CertificatePEM))
			Expect(blk).NotTo(BeNil())
			Expect(blk.Type).To(Equal("CERTIFICATE"))
			cert, err := x509.ParseCertificate(blk.Bytes)
			Expect(err).NotTo(HaveOccurred())
			Expect(cert.CheckSignature(cert.SignatureAlgorithm, cert.RawTBSCertificate, cert.Signature)).To(Succeed(), "self-signed")
			Expect(cert.SignatureAlgorithm).To(Equal(sigAlg))
			Expect(cert.KeyUsage).To(Equal(x509.KeyUsageDigitalSignature))
			Expect(cert.ExtKeyUsage).To(Equal([]x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}))
			Expect(cert.IsCA).To(BeFalse())
			Expect(cert.NotBefore).To(BeTemporally("<", time.Now()))
			Expect(cert.NotAfter).To(BeTemporally("~", time.Now().Add(passportkeys.CertificateLifetime), time.Hour))
			certKey, ok := cert.PublicKey.(*rsa.PublicKey)
			Expect(ok).To(BeTrue())
			Expect(certKey.Equal(pemKey)).To(BeTrue())
			sum := sha256.Sum256(blk.Bytes)
			Expect(cur.X5tS256).To(Equal(base64.RawURLEncoding.EncodeToString(sum[:])))

			By("the gateway signs a client assertion; the PEM key and the certificate verify it, and its x5t#S256 names the certificate")
			token, err := mcpsignin.BuildClientAssertion(signer, mcpsignin.ClientAssertionInput{
				ClientID: "koinon-client", Audience: "https://login.example.com/tenant/oauth2/v2.0/token", Alg: alg, Now: time.Now(), NoType: true,
			})
			Expect(err).NotTo(HaveOccurred())
			for _, pub := range []*rsa.PublicKey{pemKey, certKey} {
				parsed, err := jose.ParseSignedCompact(token, []jose.SignatureAlgorithm{jose.SignatureAlgorithm(alg)})
				Expect(err).NotTo(HaveOccurred())
				_, err = parsed.Verify(pub)
				Expect(err).NotTo(HaveOccurred())
				Expect(parsed.Signatures[0].Protected.ExtraHeaders).To(HaveKeyWithValue(jose.HeaderKey("x5t#S256"), base64.RawURLEncoding.EncodeToString(sum[:])))
				Expect(parsed.Signatures[0].Protected.KeyID).To(BeEmpty())
			}

			By("the client-assertion JWK set holds no RSA key: an admin uploads it")
			set, err := passportkeys.Table{DB: api, Purpose: passportkeys.PurposeClientAssertion}.PassportKeys(ctx)
			Expect(err).NotTo(HaveOccurred())
			Expect(set).To(BeEmpty())
		},
		Entry("PS256", jws.AlgPS256, x509.SHA256WithRSAPSS),
		Entry("RS256", jws.AlgRS256, x509.SHA256WithRSA),
	)

	It("never makes or opens an RSA key for passports (#1931)", func(ctx SpecContext) {
		for _, alg := range []string{jws.AlgPS256, jws.AlgRS256} {
			_, err := passportkeys.Gateway{DB: gateway, Keyring: keyring, Version: "v0.0.0-test", Alg: alg}.Rotate(ctx)
			Expect(err).To(MatchError(passportkeys.ErrPurposeAlg), alg)
		}
		Expect(keys(ctx)).To(BeEmpty(), "no key was made")

		By("a passport keeper opens no client-assertion key, and an assertion keeper no passport key")
		wrong := passportkeys.NewKeeper(passportkeys.Gateway{
			DB: gateway, Keyring: keyring, Version: "v0.0.0-test", Purpose: passportkeys.PurposeClientAssertion, Alg: jws.AlgPS256,
		}, nil)
		Expect(wrong.Refresh(ctx)).To(MatchError(passportkeys.ErrPurposeAlg))
		Expect(wrong.Current()).To(BeNil())
		rsaPassport := passportkeys.NewKeeper(passportkeys.Gateway{DB: gateway, Keyring: keyring, Version: "v0.0.0-test", Alg: jws.AlgPS256}, nil)
		Expect(rsaPassport.Refresh(ctx)).To(MatchError(passportkeys.ErrPurposeAlg))
		Expect(rsaPassport.Current()).To(BeNil())
		assertion := passportkeys.NewAssertionKeeper(passportkeys.Gateway{DB: gateway, Keyring: keyring, Version: "v0.0.0-test"}, nil)
		Expect(assertion.Refresh(ctx)).To(MatchError(passportkeys.ErrPurposeAlg))
		Expect(assertion.Current()).To(BeNil())

		By("the rotate function refuses it too")
		_, err := gateway.Exec(ctx, `SELECT * FROM passport_signing_key_rotate('passport', 'RS256', NULL, NULL, NULL, NULL, 'v0.0.0-test')`)
		Expect(err).To(MatchError(ContainSubstring("does not sign with RS256")))
	})

	It("makes a new next key sealed to the new gateway key after a gateway key change", func(ctx SpecContext) {
		k := keeper()
		Expect(k.Refresh(ctx)).To(Succeed())
		cur, stale := kidIn(ctx, passportkeys.Current), kidIn(ctx, passportkeys.Next)
		Expect(sealedTo(ctx, stale)).To(Equal(gk1.ID()))

		By("the key-admin Job activates the new gateway key, and the old one is retiring")
		_, err := pool.Exec(ctx, `UPDATE gateway_recipient_keys SET state = 'retiring', retiring_at = now() WHERE key_id = $1`, gk1.ID())
		Expect(err).NotTo(HaveOccurred())
		_, err = pool.Exec(ctx, `INSERT INTO gateway_recipient_keys (key_id, recipient, public_key, state, activated_at)
			VALUES ($1, $2, $3, 'active', now())`, gk2.ID(), gk2.Suite(), gk2.Public().Bytes())
		Expect(err).NotTo(HaveOccurred())

		_, _, ch := k.Watch()
		Expect(k.Refresh(ctx)).To(Succeed())
		next := kidIn(ctx, passportkeys.Next)
		Expect(next).NotTo(Equal(stale))
		Expect(sealedTo(ctx, next)).To(Equal(gk2.ID()))
		Expect(keys(ctx)).To(Equal(map[string]string{cur: "current", stale: "retired", next: "next"}))
		Expect(k.Current().KeyID()).To(Equal(cur), "the current key signs until the new next key had its 24 hours")
		Expect(closed(ch)).To(BeFalse())
	})

	It("revokes every published key in an emergency; the gateway's next read signals the change and signs with a new key at once", func(ctx SpecContext) {
		k := keeper()
		Expect(k.Refresh(ctx)).To(Succeed())
		old := keys(ctx)
		Expect(old).To(HaveLen(2))
		_, _, ch := k.Watch()

		revoked, err := passportkeys.RevokeAll(ctx, api, audit.CLI("keys passport-rotate"))
		Expect(err).NotTo(HaveOccurred())
		Expect(revoked).To(HaveLen(2))
		for kid := range old {
			Expect(revoked).To(ContainElement(kid))
		}
		var (
			actorKind, actorID string
			summary            map[string]any
		)
		Expect(pool.QueryRow(ctx, `SELECT actor_kind, actor_id, summary FROM install_audit_events
			WHERE action = 'passport.key.rotate_emergency' ORDER BY chain_seq DESC LIMIT 1`).Scan(&actorKind, &actorID, &summary)).To(Succeed())
		Expect(actorKind).To(Equal("cli"))
		Expect(actorID).To(Equal("keys passport-rotate"))
		Expect(summary).To(HaveKey("before"))
		var n int
		Expect(pool.QueryRow(ctx, `SELECT count(*) FROM passport_signing_keys WHERE envelope IS NOT NULL`).Scan(&n)).To(Succeed())
		Expect(n).To(BeZero(), "a revoked key has no envelope")

		By("the gateway reads the key table every interval")
		run, stop := context.WithCancel(ctx)
		DeferCleanup(stop)
		go k.Run(run, 50*time.Millisecond)
		Eventually(ch).WithTimeout(racescale.D(5 * time.Second)).Should(BeClosed())
		Eventually(func() string {
			if s := k.Current(); s != nil {
				return s.KeyID()
			}
			return ""
		}).WithTimeout(racescale.D(5 * time.Second)).ShouldNot(BeEmpty())
		cur := k.Current().KeyID()
		Expect(old).NotTo(HaveKey(cur))
		Eventually(func() int { return len(keys(ctx)) }).WithTimeout(racescale.D(5 * time.Second)).Should(Equal(4))
		Expect(kidIn(ctx, passportkeys.Current)).To(Equal(cur), "the new key signs at once")
		var since bool
		Expect(pool.QueryRow(ctx, `SELECT now() - current_at < interval '1 minute' FROM passport_signing_keys WHERE kid = $1`, cur).Scan(&since)).To(Succeed())
		Expect(since).To(BeTrue())

		By("the JWK set holds only the new keys")
		published, err := passportkeys.Table{DB: api}.PassportKeys(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(published).To(HaveLen(2))
		for _, j := range published {
			Expect(old).NotTo(HaveKey(j.Kid))
		}
		Expect(pool.QueryRow(ctx, `SELECT count(*) FROM install_audit_events WHERE action = 'passport.key.create'`).Scan(&n)).To(Succeed())
		Expect(n).To(Equal(4), "each step writes an event: two keys before, two after")
	})

	It("signs with no revoked key when the emergency rotation is read but the new key cannot be added", func(ctx SpecContext) {
		src := &offerFailing{DBTX: gateway}
		k := passportkeys.NewKeeper(passportkeys.Gateway{DB: src, Keyring: keyring, Version: "v0.0.0-test"},
			slog.New(slog.NewTextHandler(GinkgoWriter, nil)))
		Expect(k.Refresh(ctx)).To(Succeed())
		held, _, ch := k.Watch()
		Expect(held).NotTo(BeNil())

		_, err := passportkeys.RevokeAll(ctx, api, audit.CLI("keys passport-rotate"))
		Expect(err).NotTo(HaveOccurred())
		src.fail.Store(true)
		Expect(k.Refresh(ctx)).To(MatchError(ContainSubstring("koinon_test_database_down")))
		Expect(k.Current()).To(BeNil(), "the read found no current key; the revoked key does not sign")
		Expect(closed(ch)).To(BeTrue())

		By("the next read adds the new key")
		src.fail.Store(false)
		Expect(k.Refresh(ctx)).To(Succeed())
		Expect(k.Current()).NotTo(BeNil())
		Expect(k.Current().KeyID()).NotTo(Equal(held.KeyID()))
	})

	It("drops the current key and signals it after 960 s with no successful read of the key table", func(ctx SpecContext) {
		src := &failing{DBTX: gateway}
		now := time.Now()
		k := passportkeys.NewKeeper(passportkeys.Gateway{DB: src, Keyring: keyring, Version: "v0.0.0-test"},
			slog.New(slog.NewTextHandler(GinkgoWriter, nil)))
		k.Now = func() time.Time { return now }
		Expect(k.Refresh(ctx)).To(Succeed())
		held, until, ch := k.Watch()
		Expect(held).NotTo(BeNil())
		Expect(until).To(Equal(now.Add(960*time.Second)), "the key may sign until its last successful read plus 960 s")

		src.fail.Store(true)
		now = now.Add(959 * time.Second)
		Expect(k.Refresh(ctx)).To(MatchError(ContainSubstring("koinon_test_database_down")))
		Expect(k.Current()).To(BeIdenticalTo(held), "a short outage keeps the key")
		Expect(closed(ch)).To(BeFalse())

		now = now.Add(time.Second)
		Expect(k.Refresh(ctx)).To(HaveOccurred())
		Expect(k.Current()).To(BeNil(), "960 s with no read: the key may be revoked by now")
		Expect(closed(ch)).To(BeTrue())

		By("the next successful read loads the key again")
		src.fail.Store(false)
		Expect(k.Refresh(ctx)).To(Succeed())
		Expect(k.Current().KeyID()).To(Equal(held.KeyID()))
	})

	It("gives up a read of the key table that hangs after the read timeout", func(ctx SpecContext) {
		src := &hanging{DBTX: gateway, release: make(chan struct{})}
		DeferCleanup(func() { close(src.release) })
		k := passportkeys.NewKeeper(passportkeys.Gateway{DB: src, Keyring: keyring, Version: "v0.0.0-test"},
			slog.New(slog.NewTextHandler(GinkgoWriter, nil)))
		passportkeys.SetTimes(k, 100*time.Millisecond, time.Hour)
		Expect(k.Refresh(ctx)).To(Succeed())
		held := k.Current()

		By("the database holds the read, as a lock wait or a full pool does, until the context ends")
		src.mode.Store(hangUntilDone)
		done := make(chan error, 1)
		go func() { done <- k.Refresh(ctx) }()
		Eventually(done).WithTimeout(racescale.D(5 * time.Second)).Should(Receive(MatchError(context.DeadlineExceeded)))
		Expect(k.Current()).To(BeIdenticalTo(held), "a short outage keeps the key")
	})

	It("drops the current key and signals it 960 s after the last successful read, while a read still hangs", func(ctx SpecContext) {
		src := &hanging{DBTX: gateway, release: make(chan struct{})}
		k := passportkeys.NewKeeper(passportkeys.Gateway{DB: src, Keyring: keyring, Version: "v0.0.0-test"},
			slog.New(slog.NewTextHandler(GinkgoWriter, nil)))
		// 960 s shortened to 2 s, and no read timeout: the read below never ends on its own.
		passportkeys.SetTimes(k, time.Hour, 2*time.Second)
		release := sync.OnceFunc(func() { close(src.release) })
		DeferCleanup(release)
		Expect(keeper().Refresh(ctx)).To(Succeed(), "another copy made the keys")
		before := time.Now()
		Expect(k.Refresh(ctx)).To(Succeed())
		after := time.Now()
		held, until, ch := k.Watch()
		Expect(held).NotTo(BeNil())
		Expect(until).To(BeTemporally(">=", before.Add(2*time.Second)), "the key may sign until its last successful read plus 960 s")
		Expect(until).To(BeTemporally("<=", after.Add(2*time.Second)))

		src.mode.Store(hangForever)
		done := make(chan error, 1)
		go func() { done <- k.Refresh(ctx) }()
		Eventually(ch).WithTimeout(racescale.D(10*time.Second)).Should(BeClosed(), "the signal comes with no call of the keeper")
		Expect(done).NotTo(Receive(), "the read still hangs")
		Expect(k.Current()).To(BeNil())
		s, _, _ := k.Watch()
		Expect(s).To(BeNil())

		By("the read returns at last, with an error: the keeper still holds no key")
		release()
		Eventually(done).WithTimeout(racescale.D(5 * time.Second)).Should(Receive(HaveOccurred()))
		Expect(k.Current()).To(BeNil())

		By("the next successful read loads the key again")
		src.mode.Store(hangNever)
		Expect(k.Refresh(ctx)).To(Succeed())
		Expect(k.Current().KeyID()).To(Equal(held.KeyID()))
	})

	It("sets no timer again after the keeper stopped", func(ctx SpecContext) {
		k := keeper()
		Expect(k.Refresh(ctx)).To(Succeed())
		Expect(k.Current()).NotTo(BeNil())
		passportkeys.Stop(k)
		By("the timer fires as the keeper stops")
		passportkeys.Expire(k)
		Expect(passportkeys.TimerArmed(k)).To(BeFalse())
	})

	It("records the emergency rotation with the target kind of the rotate function", func(ctx SpecContext) {
		Expect(keeper().Refresh(ctx)).To(Succeed())
		_, err := passportkeys.RevokeAll(ctx, api, audit.CLI("keys passport-rotate"))
		Expect(err).NotTo(HaveOccurred())
		var kind string
		Expect(pool.QueryRow(ctx, `SELECT target_kind FROM install_audit_events WHERE action = 'passport.key.rotate_emergency'`).Scan(&kind)).To(Succeed())
		Expect(kind).To(Equal("passport_signing_key"))
	})

	It("is not open to the gateway's role", func(ctx SpecContext) {
		Expect(keeper().Refresh(ctx)).To(Succeed())
		_, err := passportkeys.RevokeAll(ctx, gateway, audit.CLI("keys passport-rotate"))
		Expect(err).To(MatchError(ContainSubstring("permission denied")))
	})
})

// failing is a key table source that fails every call while fail is set.
type failing struct {
	store.DBTX
	fail atomic.Bool
}

var errDown = errors.New("koinon_test_database_down")

func (f *failing) Exec(ctx context.Context, q string, args ...any) (pgconn.CommandTag, error) {
	if f.fail.Load() {
		return pgconn.CommandTag{}, errDown
	}
	return f.DBTX.Exec(ctx, q, args...)
}

func (f *failing) Query(ctx context.Context, q string, args ...any) (pgx.Rows, error) {
	if f.fail.Load() {
		return nil, errDown
	}
	return f.DBTX.Query(ctx, q, args...)
}

func (f *failing) QueryRow(ctx context.Context, q string, args ...any) pgx.Row {
	if f.fail.Load() {
		return errRow{}
	}
	return f.DBTX.QueryRow(ctx, q, args...)
}

type errRow struct{ err error }

func (r errRow) Scan(...any) error {
	if r.err != nil {
		return r.err
	}
	return errDown
}

// offerFailing is a key table source that fails each call of the rotate function with a key to add, while fail is
// set. The other reads succeed.
type offerFailing struct {
	store.DBTX
	fail atomic.Bool
}

func (f *offerFailing) QueryRow(ctx context.Context, q string, args ...any) pgx.Row {
	if f.fail.Load() && strings.Contains(q, "passport_signing_key_rotate(") && len(args) > 2 && args[2] != nil {
		return errRow{}
	}
	return f.DBTX.QueryRow(ctx, q, args...)
}

// The ways in which hanging holds a read.
const (
	hangNever int32 = iota
	// hangUntilDone holds the read until its context ends, as a wait on a lock or on a full pool does.
	hangUntilDone
	// hangForever holds the read until release closes, whatever its context: a lost connection with no timeout.
	hangForever
)

// hanging is a key table source that holds each read as its mode says.
type hanging struct {
	store.DBTX
	mode    atomic.Int32
	release chan struct{}
}

func (h *hanging) hold(ctx context.Context) error {
	switch h.mode.Load() {
	case hangUntilDone:
		<-ctx.Done()
		return ctx.Err()
	case hangForever:
		<-h.release
		return errDown
	}
	return nil
}

func (h *hanging) Query(ctx context.Context, q string, args ...any) (pgx.Rows, error) {
	if err := h.hold(ctx); err != nil {
		return nil, err
	}
	return h.DBTX.Query(ctx, q, args...)
}

func (h *hanging) QueryRow(ctx context.Context, q string, args ...any) pgx.Row {
	if err := h.hold(ctx); err != nil {
		return errRow{err: err}
	}
	return h.DBTX.QueryRow(ctx, q, args...)
}
