// SPDX-License-Identifier: Apache-2.0

package koinongateway

import (
	"context"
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
	"github.com/stateracloud/koinon/internal/passportkeys"
	"github.com/stateracloud/koinon/internal/secretstore"
	"github.com/stateracloud/koinon/internal/secretstore/wrapping"
	"github.com/stateracloud/koinon/internal/testing/pgtest"
	"github.com/stateracloud/koinon/internal/testing/racescale"
)

// The gateway's start-up path with its key mount (ADR 0073 P1.1, P1.5, P1.9): the copy loads its gateway keys,
// makes the first passport key and its next key with them, as its own database role, and reads the key table every
// 10 s. A change of the current key raises the "current key changed" signal.
var _ = Describe("startRecipientKeys", func() {
	It("loads the active gateway key, makes the current passport key and signals a change of it", func(ctx SpecContext) {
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
		keys, passports, err := startRecipientKeys(run, cfg, pool, prometheus.NewRegistry(), log)
		Expect(err).NotTo(HaveOccurred())
		Eventually(func() bool { return keys.Keyring.Has(id) }).WithTimeout(racescale.D(10 * time.Second)).Should(BeTrue())

		published := func() (n int) {
			Expect(owner.QueryRow(ctx, `SELECT count(*) FROM passport_signing_keys WHERE state IN ('current', 'next')`).Scan(&n)).To(Succeed())
			return n
		}
		Eventually(published).WithTimeout(racescale.D(2 * passportkeys.Interval)).WithPolling(100 * time.Millisecond).Should(Equal(2))
		Eventually(passports.Current).WithTimeout(racescale.D(2 * passportkeys.Interval)).ShouldNot(BeNil())
		first := passports.Current().KeyID()

		By("an emergency rotation revokes every published key; the next read signals it and signs with a new key")
		_, _, changed := passports.Watch()
		_, err = owner.Exec(ctx, `UPDATE passport_signing_keys SET state = 'revoked'`)
		Expect(err).NotTo(HaveOccurred())
		Eventually(changed).WithTimeout(racescale.D(2 * passportkeys.Interval)).Should(BeClosed())
		Eventually(func() string {
			if s := passports.Current(); s != nil {
				return s.KeyID()
			}
			return first
		}).WithTimeout(racescale.D(2 * passportkeys.Interval)).ShouldNot(Equal(first))
	})
})
