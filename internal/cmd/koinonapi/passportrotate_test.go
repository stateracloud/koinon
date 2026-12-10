// SPDX-License-Identifier: Apache-2.0

package koinonapi

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/json"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/jws"
	"github.com/stateracloud/koinon/internal/testing/pgtest"
)

// The emergency passport key rotation (ADR 0073, amendment of 2026-12-10, P1.9, P1.10; issue #1845).
var _ = Describe("koinon-api keys passport-rotate", func() {
	run := func(args ...string) (string, error) {
		var out bytes.Buffer
		cmd := newKeysCommand()
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		cmd.SetArgs(append([]string{"passport-rotate"}, args...))
		err := cmd.Execute()
		return out.String(), err
	}

	It("runs only as an emergency rotation: koinon-gateway rotates on its schedule", func() {
		_, err := run("--database-url=postgres://x")
		Expect(err).To(MatchError(ContainSubstring("emergency")))
		_, err = run("--emergency")
		Expect(err).To(MatchError(ContainSubstring("--database-url is required")))
	})

	It("revokes every published key and writes one install audit event", func(ctx SpecContext) {
		pool := pgtest.Start(ctx)
		_, err := pool.Exec(ctx, `INSERT INTO gateway_recipient_keys (key_id, recipient, public_key, state, activated_at)
			VALUES ('gk-00000000000000d1', 'hpke-aaaa-bbbb-cccc', 'koinon_test_not-a-real-public-key-0001-padding'::bytea, 'active', now())`)
		Expect(err).NotTo(HaveOccurred())
		published := map[string]bool{}
		for _, state := range []string{"current", "next", "previous", "retired"} {
			k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
			Expect(err).NotTo(HaveOccurred())
			j, err := jws.PublicJWKOf(&k.PublicKey)
			Expect(err).NotTo(HaveOccurred())
			jb, err := json.Marshal(j)
			Expect(err).NotTo(HaveOccurred())
			_, err = pool.Exec(ctx, `INSERT INTO passport_signing_keys (kid, public_jwk, state, envelope, current_at)
				VALUES ($1, $2, $3, CASE WHEN $3 <> 'retired' THEN '{"fmt":2,"recipient_key_id":"gk-00000000000000d1"}'::jsonb END,
					CASE WHEN $3 = 'current' THEN now() END)`, j.Kid, jb, state)
			Expect(err).NotTo(HaveOccurred())
			if state != "retired" {
				published[j.Kid] = true
			}
		}

		out, err := run("--emergency", "--database-url="+pool.Config().ConnString())
		Expect(err).NotTo(HaveOccurred(), out)
		for kid := range published {
			Expect(out).To(ContainSubstring(kid))
		}
		var n int
		Expect(pool.QueryRow(ctx, `SELECT count(*) FROM passport_signing_keys WHERE state IN ('next', 'current', 'previous') OR envelope IS NOT NULL`).
			Scan(&n)).To(Succeed())
		Expect(n).To(BeZero(), "no key is published, and no envelope is left")
		var (
			actorKind, actorID string
			summary            map[string]any
		)
		Expect(pool.QueryRow(ctx, `SELECT actor_kind, actor_id, summary FROM install_audit_events WHERE action = 'passport.key.rotate_emergency'`).
			Scan(&actorKind, &actorID, &summary)).To(Succeed())
		Expect(actorKind).To(Equal("cli"))
		Expect(actorID).To(Equal("keys passport-rotate"))
		Expect(summary).To(HaveKeyWithValue("after", HaveKeyWithValue("revoked", HaveLen(len(published)))))
	})
})
