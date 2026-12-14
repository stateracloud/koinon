// SPDX-License-Identifier: Apache-2.0

package koinonapi

import (
	"bytes"
	"os"
	"path/filepath"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/passportmint"
	"github.com/stateracloud/koinon/internal/secretstore"
	"github.com/stateracloud/koinon/internal/testing/pgtest"
)

// The rotation of the passport pairwise secret after a leak (ADR 0073, amendment of 2026-12-10, P4.7; issue #1846).
var _ = Describe("koinon-api keys passport-pairwise-rotate", func() {
	run := func(args ...string) (string, error) {
		var out bytes.Buffer
		cmd := newKeysCommand()
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		cmd.SetArgs(append([]string{"passport-pairwise-rotate"}, args...))
		err := cmd.Execute()
		return out.String(), err
	}
	kekDir := func() (string, *secretstore.Keyring) {
		GinkgoHelper()
		dir := GinkgoT().TempDir()
		raw := make([]byte, secretstore.KeySize)
		copy(raw, "koinon_test_not-a-real-kek-pairwise")
		Expect(os.WriteFile(filepath.Join(dir, "kek-20261214-aaaa"), secretstore.EncodeKey(raw), 0o600)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(dir, secretstore.ActiveFile), []byte("kek-20261214-aaaa"), 0o600)).To(Succeed())
		ring, err := secretstore.NewKeyring(map[string][]byte{"kek-20261214-aaaa": raw}, "kek-20261214-aaaa")
		Expect(err).NotTo(HaveOccurred())
		return dir, ring
	}

	It("needs the database", func() {
		_, err := run("--yes", "--kek-dir=/nonexistent")
		Expect(err).To(MatchError(ContainSubstring("--database-url is required")))
	})

	It("makes the v2 secret and writes one install audit event", func(ctx SpecContext) {
		pool := pgtest.Start(ctx)
		dir, ring := kekDir()
		v1, err := passportmint.CurrentPairwise(ctx, pool, ring)
		Expect(err).NotTo(HaveOccurred())
		Expect(v1.Version()).To(Equal(1))

		out, err := run("--yes", "--kek-dir="+dir, "--database-url="+pool.Config().ConnString())
		Expect(err).NotTo(HaveOccurred(), out)
		Expect(out).To(ContainSubstring("v2"))

		v2, err := passportmint.CurrentPairwise(ctx, pool, ring)
		Expect(err).NotTo(HaveOccurred())
		Expect(v2.Version()).To(Equal(2))
		const aud, org, agent = "https://mcp.example.com/mcp", "0193f6a0-0000-7000-8000-000000000001", "0193f6a0-0000-7000-8000-0000000000aa"
		Expect(v2.Value("sub", aud, org, agent)).NotTo(Equal(v1.Value("sub", aud, org, agent)))

		var actorKind, actorID string
		Expect(pool.QueryRow(ctx, `SELECT actor_kind, actor_id FROM install_audit_events WHERE action = 'passport.pairwise.rotate'`).
			Scan(&actorKind, &actorID)).To(Succeed())
		Expect(actorKind).To(Equal("cli"))
		Expect(actorID).To(Equal("keys passport-pairwise-rotate"))
	})
})
