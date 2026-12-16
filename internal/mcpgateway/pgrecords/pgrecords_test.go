// SPDX-License-Identifier: Apache-2.0

package pgrecords_test

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/db/migrations"
	"github.com/stateracloud/koinon/internal/mcpgateway"
	"github.com/stateracloud/koinon/internal/mcpgateway/pgrecords"
	"github.com/stateracloud/koinon/internal/testing/pgtest"
)

func TestPGRecords(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "MCP gateway Postgres write records suite")
}

var _ = Describe("the Postgres write records (issue #1899)", func() {
	var admin, restricted *pgxpool.Pool

	BeforeEach(func(ctx SpecContext) {
		admin = pgtest.Start(ctx)
		db := stdlib.OpenDBFromPool(admin)
		DeferCleanup(func() { _ = db.Close() })
		Expect(pgtest.EnsureRole(ctx, db, migrations.GatewayRole)).To(Succeed())
		ok, err := migrations.GrantGateway(ctx, db)
		Expect(err).NotTo(HaveOccurred())
		Expect(ok).To(BeTrue())
		cfg, err := pgxpool.ParseConfig(admin.Config().ConnString())
		Expect(err).NotTo(HaveOccurred())
		cfg.AfterConnect = func(ctx context.Context, c *pgx.Conn) error {
			_, err := c.Exec(ctx, `SET ROLE `+migrations.GatewayRole)
			return err
		}
		restricted, err = pgxpool.NewWithConfig(ctx, cfg)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(restricted.Close)
	})

	key := mcpgateway.RecordKey{Org: "acme", Run: "run-1", Call: "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"}

	It("shares one record between two gateway copies, as the gateway role", func(ctx SpecContext) {
		a, b := pgrecords.New(restricted), pgrecords.New(restricted)
		state, _, _, err := a.Begin(ctx, key)
		Expect(err).NotTo(HaveOccurred())
		Expect(state).To(Equal(mcpgateway.RecordNew))

		state, _, _, err = b.Begin(ctx, key)
		Expect(err).NotTo(HaveOccurred())
		Expect(state).To(Equal(mcpgateway.RecordPending), "the other copy sees the started call")

		Expect(a.Finish(ctx, key, mcpgateway.Record{Outcome: mcpgateway.OutcomeOK})).To(Succeed())
		Expect(a.Finish(ctx, key, mcpgateway.Record{Outcome: mcpgateway.OutcomeOK})).NotTo(Succeed(), "a record ends once")

		state, rec, _, err := b.Begin(ctx, key)
		Expect(err).NotTo(HaveOccurred())
		Expect(state).To(Equal(mcpgateway.RecordDone))
		Expect(rec.Outcome).To(Equal(mcpgateway.OutcomeOK))

		var cols []string
		rows, err := admin.Query(ctx, `SELECT column_name FROM information_schema.columns WHERE table_name = 'mcp_write_records'`)
		Expect(err).NotTo(HaveOccurred())
		cols, err = pgx.CollectRows(rows, pgx.RowTo[string])
		Expect(err).NotTo(HaveOccurred())
		Expect(cols).To(ConsistOf("org_slug", "run_id", "call_hash", "started_at", "finished_at", "outcome"),
			"the table has no column for an argument, a result or a token")

		By("another run is another record")
		other := key
		other.Run = "run-2"
		state, _, _, err = b.Begin(ctx, other)
		Expect(err).NotTo(HaveOccurred())
		Expect(state).To(Equal(mcpgateway.RecordNew))
	})

	It("removes an abandoned record, but never a finished one", func(ctx SpecContext) {
		s := pgrecords.New(restricted)
		_, _, _, err := s.Begin(ctx, key)
		Expect(err).NotTo(HaveOccurred())
		Expect(s.Abandon(ctx, key)).To(Succeed())
		state, _, _, err := s.Begin(ctx, key)
		Expect(err).NotTo(HaveOccurred())
		Expect(state).To(Equal(mcpgateway.RecordNew), "the call can start again")
		Expect(s.Finish(ctx, key, mcpgateway.Record{Outcome: mcpgateway.OutcomeUpstreamError})).To(Succeed())
		Expect(s.Abandon(ctx, key)).To(Succeed())
		state, _, _, err = s.Begin(ctx, key)
		Expect(err).NotTo(HaveOccurred())
		Expect(state).To(Equal(mcpgateway.RecordDone))
	})

	It("keeps a record while its run can resume, and prunes it 72 hours after the run finished", func(ctx SpecContext) {
		var org, user, agent, version, task pgtype.UUID
		Expect(pgx.BeginFunc(ctx, admin, func(tx pgx.Tx) error {
			if err := tx.QueryRow(ctx, `INSERT INTO orgs (id, slug, display_name, kind) VALUES (uuidv7(), 'acme', 'Acme', 'personal') RETURNING id`).Scan(&org); err != nil {
				return err
			}
			if err := tx.QueryRow(ctx, `INSERT INTO users (oidc_issuer, oidc_subject, personal_org_id) VALUES ('https://idp.test', 'acme', $1) RETURNING id`, org).Scan(&user); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, `INSERT INTO org_memberships (org_id, user_id, source, role) VALUES ($1, $2, 'manual', 'owner')`, org, user)
			return err
		})).To(Succeed())
		Expect(admin.QueryRow(ctx, `INSERT INTO agents (org_id, display_name, harness) VALUES ($1, 'helper', 'opencode') RETURNING id`, org).Scan(&agent)).To(Succeed())
		Expect(admin.QueryRow(ctx, `INSERT INTO agent_versions (org_id, agent_id, version, config) VALUES ($1, $2, 1, '{}') RETURNING id`, org, agent).Scan(&version)).To(Succeed())
		_, err := admin.Exec(ctx, `UPDATE agents SET status = 'active', active_version_id = $2, activated_at = now() WHERE id = $1`, agent, version)
		Expect(err).NotTo(HaveOccurred())
		newRun := func() string {
			GinkgoHelper()
			Expect(admin.QueryRow(ctx, `INSERT INTO tasks (org_id, title, agent_id, created_by_kind, created_by_user_id) VALUES ($1, 't', $2, 'user', $3) RETURNING id`,
				org, agent, user).Scan(&task)).To(Succeed())
			var run string
			Expect(admin.QueryRow(ctx, `INSERT INTO runs (org_id, agent_id, agent_version_id, task_id, ready_at, max_tokens) VALUES ($1, $2, $3, $4, now(), 1000) RETURNING id::text`,
				org, agent, version, task).Scan(&run)).To(Succeed())
			return run
		}
		parked, finishedOld, finishedNew := newRun(), newRun(), newRun()
		_, err = admin.Exec(ctx, `UPDATE runs SET state = 'canceled', outcome_reason = 'spec', finished_at = now() - interval '73 hours', ready_at = NULL, lease_expires_at = NULL WHERE id::text = $1`, finishedOld)
		Expect(err).NotTo(HaveOccurred())
		_, err = admin.Exec(ctx, `UPDATE runs SET state = 'canceled', outcome_reason = 'spec', finished_at = now() - interval '1 hour', ready_at = NULL, lease_expires_at = NULL WHERE id::text = $1`, finishedNew)
		Expect(err).NotTo(HaveOccurred())

		s := pgrecords.New(restricted)
		for _, run := range []string{parked, finishedOld, finishedNew, "unknown-old", "unknown-new"} {
			k := key
			k.Run = run
			_, _, _, err := s.Begin(ctx, k)
			Expect(err).NotTo(HaveOccurred())
		}
		// Every record started long ago; only the run decides.
		_, err = admin.Exec(ctx, `UPDATE mcp_write_records SET started_at = now() - interval '40 days' WHERE run_id <> 'unknown-new'`)
		Expect(err).NotTo(HaveOccurred())
		n, err := s.Prune(ctx, time.Now())
		Expect(err).NotTo(HaveOccurred())
		Expect(n).To(Equal(int64(2)))
		rows, err := admin.Query(ctx, `SELECT run_id FROM mcp_write_records`)
		Expect(err).NotTo(HaveOccurred())
		runs, err := pgx.CollectRows(rows, pgx.RowTo[string])
		Expect(err).NotTo(HaveOccurred())
		Expect(runs).To(ConsistOf(parked, finishedNew, "unknown-new"),
			"a run that has not finished can resume; a finished run and an unknown run keep the record 72 hours")
	})
})
