// SPDX-License-Identifier: Apache-2.0

package koinongateway

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/prometheus/client_golang/prometheus"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/stateracloud/koinon/internal/db/migrations"
	"github.com/stateracloud/koinon/internal/gatewaykeys"
	"github.com/stateracloud/koinon/internal/jws"
	"github.com/stateracloud/koinon/internal/passportkeys"
	"github.com/stateracloud/koinon/internal/secretstore"
	"github.com/stateracloud/koinon/internal/secretstore/wrapping"
	"github.com/stateracloud/koinon/internal/testing/pgtest"
	"github.com/stateracloud/koinon/internal/testing/racescale"
)

// The gateway makes the first passport key once its gateway key is active (ADR 0073 P1.1, P1.8).
var _ = Describe("ensurePassportKey", func() {
	var (
		buf bytes.Buffer
		log *slog.Logger
	)
	BeforeEach(func() {
		buf.Reset()
		log = slog.New(slog.NewTextHandler(&buf, nil))
	})

	It("tries again until the gateway key is active, then reports the current key", func(ctx SpecContext) {
		k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		Expect(err).NotTo(HaveOccurred())
		want, err := jws.NewPassportSigner(k)
		Expect(err).NotTo(HaveOccurred())
		calls := 0
		got := ensurePassportKey(ctx, func(context.Context) (*jws.PassportSigner, error) {
			calls++
			switch calls {
			case 1:
				return nil, passportkeys.ErrNoGatewayKey
			case 2:
				return nil, errors.New("koinon_test_database_down")
			}
			return want, nil
		}, time.Millisecond, log)
		Expect(got).To(BeIdenticalTo(want))
		Expect(calls).To(Equal(3))
		Expect(buf.String()).To(ContainSubstring("koinon_test_database_down"))
		Expect(buf.String()).To(ContainSubstring(want.KeyID()))
	})

	It("stops when the gateway stops", func() {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		got := ensurePassportKey(ctx, func(context.Context) (*jws.PassportSigner, error) {
			return nil, passportkeys.ErrNoGatewayKey
		}, time.Hour, log)
		Expect(got).To(BeNil())
	})
})

// The gateway's start-up path with its key mount (ADR 0073 P1.1): the copy loads its gateway keys and makes the
// first passport key with them, as its own database role.
var _ = Describe("startRecipientKeys", func() {
	It("loads the active gateway key and makes the current passport key", func(ctx SpecContext) {
		owner := pgtest.Start(ctx)
		db := stdlib.OpenDBFromPool(owner)
		DeferCleanup(func() { _ = db.Close() })
		Expect(pgtest.EnsureRole(ctx, db, migrations.GatewayRole)).To(Succeed())
		ok, err := migrations.GrantGateway(ctx, db)
		Expect(err).NotTo(HaveOccurred())
		Expect(ok).To(BeTrue())
		_, err = migrations.GrantGatewayKeyRoles(ctx, db)
		Expect(err).NotTo(HaveOccurred())

		By("the key-admin Job adds and activates a gateway key, and the Secret mount holds it")
		ws, err := secretstore.NewKeyAdminWrappers(secretstore.StaticBoundOnly(secretstore.BoundOnly{}), secretstore.Local{})
		Expect(err).NotTo(HaveOccurred())
		sec := gatewaykeys.SecretStore{Client: fake.NewClientset(), Namespace: "koinon", Name: "rel-gateway-recipient-key"}
		admin := gatewaykeys.Admin{DB: owner, Secrets: sec, Wrap: ws, Replicas: 1, Now: time.Now}
		id, err := admin.Add(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(gatewaykeys.ReportLoaded(ctx, owner, id, "gw-a")).To(Succeed())
		_, err = admin.Activate(ctx)
		Expect(err).NotTo(HaveOccurred())
		entries, _, err := sec.Read(ctx)
		Expect(err).NotTo(HaveOccurred())
		enc, err := entries[id].Encode()
		Expect(err).NotTo(HaveOccurred())
		dir := GinkgoT().TempDir()
		Expect(os.WriteFile(filepath.Join(dir, id), enc, 0o600)).To(Succeed())

		By("the gateway starts on its own database role")
		pcfg, err := pgxpool.ParseConfig(owner.Config().ConnString())
		Expect(err).NotTo(HaveOccurred())
		pcfg.AfterConnect = func(ctx context.Context, c *pgx.Conn) error {
			_, err := c.Exec(ctx, `SET ROLE `+migrations.GatewayRole)
			return err
		}
		pool, err := pgxpool.NewWithConfig(ctx, pcfg)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(pool.Close)
		run, stop := context.WithCancel(ctx)
		DeferCleanup(stop)
		cfg := config{recipientKeyDir: dir, podUID: "gw-a", wrapping: wrapping.Config{Backend: wrapping.BackendLocal}}
		log := slog.New(slog.NewTextHandler(GinkgoWriter, nil))
		keys, err := startRecipientKeys(run, cfg, pool, prometheus.NewRegistry(), log)
		Expect(err).NotTo(HaveOccurred())
		Eventually(func() bool { return keys.Keyring.Has(id) }).WithTimeout(racescale.D(10 * time.Second)).Should(BeTrue())

		current := func() (n int) {
			Expect(owner.QueryRow(ctx, `SELECT count(*) FROM passport_signing_keys WHERE state = 'current'`).Scan(&n)).To(Succeed())
			return n
		}
		Eventually(current).WithTimeout(racescale.D(2 * passportKeyInterval)).WithPolling(100 * time.Millisecond).Should(Equal(1))
	})
})
