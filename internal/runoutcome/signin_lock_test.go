// SPDX-License-Identifier: Apache-2.0

package runoutcome_test

import (
	"context"
	"time"

	"github.com/stateracloud/koinon/internal/testing/racescale"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/db/store"
	"github.com/stateracloud/koinon/internal/runoutcome"
)

// A park reads the sign-ins of the agent's servers under a share lock of their rows (ADR 0096 A3.1): a stored sign-in
// (an update of the row) waits for the park to commit, so its resume sees the park; a park that reads while a stored
// sign-in is not committed waits for it, and then does not see that sign-in as unusable.
var _ = Describe("The share lock of the sign-ins that a park reads", func() {
	var (
		w      *world
		server pgtype.UUID
		key    string
	)
	BeforeEach(func(ctx SpecContext) {
		w = newWorld(ctx, false)
		// The database has one active gateway key at most: the spec uses the one that is there, or adds it.
		key = "gk-00000000000000b1"
		if pool.QueryRow(ctx, `SELECT key_id FROM gateway_recipient_keys WHERE state = 'active'`).Scan(&key) != nil {
			_, err := pool.Exec(ctx, `INSERT INTO gateway_recipient_keys (key_id, recipient, public_key, state, activated_at)
				VALUES ($1, 'hpke-aaaa-bbbb-cccc', 'koinon_test_not-a-real-public-key-0001-padding'::bytea, 'active', now())`, key)
			Expect(err).NotTo(HaveOccurred())
		}
		Expect(pool.QueryRow(ctx, `INSERT INTO mcp_servers (org_id, name, url) VALUES ($1, 'files', 'https://mcp.example.com/mcp') RETURNING id`,
			w.org).Scan(&server)).To(Succeed())
		_, err := pool.Exec(ctx, `INSERT INTO agent_mcp_servers (org_id, agent_id, server_id) VALUES ($1, $2, $3)`, w.org, w.agent, server)
		Expect(err).NotTo(HaveOccurred())
		_, err = pool.Exec(ctx, `INSERT INTO mcp_sign_ins (org_id, owner_kind, owner_id, mcp_server_id, issuer, resource, status, client_id)
			VALUES ($1, 'org', $1, $2, 'https://as.example.com', 'https://mcp.example.com/mcp', 'needs_sign_in', 'koinon')`, w.org, server)
		Expect(err).NotTo(HaveOccurred())
	})
	// store is the update of a stored sign-in, as mcp_sign_in_store does it: the row becomes active with a token.
	store_ := func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE mcp_sign_ins SET status = 'active',
			access_token = jsonb_build_object('fmt', 2, 'recipient_key_id', $3::text, 'note', 'koinon_test_not-a-real-envelope')
			WHERE org_id = $1 AND mcp_server_id = $2`, w.org, server, key)
		return err
	}

	It("makes a stored sign-in wait for the park that read the sign-in as unusable", func(ctx SpecContext) {
		park, err := pool.Begin(ctx)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { _ = park.Rollback(context.Background()) })
		waits, err := runoutcome.UnusableSignIns(ctx, store.New(park), w.org, w.agent)
		Expect(err).NotTo(HaveOccurred())
		Expect(waits).To(HaveLen(1))

		stored := make(chan error, 1)
		go func() {
			defer GinkgoRecover()
			stored <- pgx.BeginFunc(context.Background(), pool, func(tx pgx.Tx) error { return store_(context.Background(), tx) })
		}()
		Consistently(stored).WithTimeout(500*time.Millisecond).ShouldNot(Receive(), "the store waits for the park")
		Expect(park.Commit(ctx)).To(Succeed())
		Eventually(stored).WithTimeout(racescale.D(10 * time.Second)).Should(Receive(BeNil()))
	})

	It("makes a park wait for a stored sign-in that is not committed, and then not see it as unusable", func(ctx SpecContext) {
		sign, err := pool.Begin(ctx)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { _ = sign.Rollback(context.Background()) })
		Expect(store_(ctx, sign)).To(Succeed())

		read := make(chan []runoutcome.SignInWait, 1)
		go func() {
			defer GinkgoRecover()
			Expect(pgx.BeginFunc(context.Background(), pool, func(tx pgx.Tx) error {
				waits, err := runoutcome.UnusableSignIns(context.Background(), store.New(tx), w.org, w.agent)
				read <- waits
				return err
			})).To(Succeed())
		}()
		Consistently(read).WithTimeout(500*time.Millisecond).ShouldNot(Receive(), "the park waits for the store")
		Expect(sign.Commit(ctx)).To(Succeed())
		Eventually(read).WithTimeout(racescale.D(10*time.Second)).Should(Receive(BeEmpty()), "the sign-in is active: nothing to park on")
	})
})
