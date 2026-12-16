// SPDX-License-Identifier: Apache-2.0

package pgrecords_test

import (
	"context"
	"sync"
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
	var (
		admin, restricted               *pgxpool.Pool
		org, user, agent, version, task pgtype.UUID
	)
	// newRun adds a run of acme in the attempt epoch and returns its ID.
	newRun := func(ctx context.Context, epoch int64) string {
		GinkgoHelper()
		Expect(admin.QueryRow(ctx, `INSERT INTO tasks (org_id, title, agent_id, created_by_kind, created_by_user_id) VALUES ($1, 't', $2, 'user', $3) RETURNING id`,
			org, agent, user).Scan(&task)).To(Succeed())
		var run string
		Expect(admin.QueryRow(ctx, `INSERT INTO runs (org_id, agent_id, agent_version_id, task_id, ready_at, max_tokens, epoch) VALUES ($1, $2, $3, $4, now(), 1000, $5) RETURNING id::text`,
			org, agent, version, task, epoch).Scan(&run)).To(Succeed())
		return run
	}
	setEpoch := func(ctx context.Context, run string, epoch int64) {
		GinkgoHelper()
		_, err := admin.Exec(ctx, `UPDATE runs SET epoch = $2 WHERE id::text = $1`, run, epoch)
		Expect(err).NotTo(HaveOccurred())
	}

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
		_, err = admin.Exec(ctx, `UPDATE agents SET status = 'active', active_version_id = $2, activated_at = now() WHERE id = $1`, agent, version)
		Expect(err).NotTo(HaveOccurred())
	})

	const call = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	// keyAt is the key of the spec's call in run at attempt.
	keyAt := func(run string, attempt int64) mcpgateway.RecordKey {
		return mcpgateway.RecordKey{Org: "acme", Run: run, Call: call, Attempt: attempt}
	}
	begin := func(ctx context.Context, s *pgrecords.Store, k mcpgateway.RecordKey) (mcpgateway.RecordState, mcpgateway.Record) {
		GinkgoHelper()
		state, rec, _, err := s.Begin(ctx, k)
		Expect(err).NotTo(HaveOccurred())
		return state, rec
	}

	It("shares one record between two gateway copies, as the gateway role", func(ctx SpecContext) {
		key := keyAt(newRun(ctx, 1), 1)
		a, b := pgrecords.New(restricted), pgrecords.New(restricted)
		Expect(begin(ctx, a, key)).To(Equal(mcpgateway.RecordNew))
		Expect(begin(ctx, b, key)).To(Equal(mcpgateway.RecordPending), "the other copy sees the started call")

		Expect(a.Finish(ctx, key, mcpgateway.Record{Outcome: mcpgateway.OutcomeOK})).To(Succeed())
		Expect(a.Finish(ctx, key, mcpgateway.Record{Outcome: mcpgateway.OutcomeOK})).To(MatchError(mcpgateway.ErrRecordMoved), "a record ends once")

		var cols []string
		rows, err := admin.Query(ctx, `SELECT column_name FROM information_schema.columns WHERE table_name = 'mcp_write_records'`)
		Expect(err).NotTo(HaveOccurred())
		cols, err = pgx.CollectRows(rows, pgx.RowTo[string])
		Expect(err).NotTo(HaveOccurred())
		Expect(cols).To(ConsistOf("org_slug", "run_id", "call_hash", "attempt", "started_at", "finished_at", "outcome", "prior_outcome"),
			"the table has no column for an argument, a result or a token")

		By("another run is another record")
		other := keyAt(newRun(ctx, 1), 1)
		Expect(begin(ctx, b, other)).To(Equal(mcpgateway.RecordNew))
	})

	It("starts a finished record again in the same attempt, and blocks the first repeat of a later attempt", func(ctx SpecContext) {
		run := newRun(ctx, 1)
		s := pgrecords.New(restricted)
		Expect(begin(ctx, s, keyAt(run, 1))).To(Equal(mcpgateway.RecordNew))
		Expect(s.Finish(ctx, keyAt(run, 1), mcpgateway.Record{Outcome: mcpgateway.OutcomeToolError})).To(Succeed())
		Expect(begin(ctx, s, keyAt(run, 1))).To(Equal(mcpgateway.RecordNew), "the same attempt sends the call again")
		Expect(s.Finish(ctx, keyAt(run, 1), mcpgateway.Record{Outcome: mcpgateway.OutcomeOK})).To(Succeed())

		setEpoch(ctx, run, 2)
		state, rec := begin(ctx, s, keyAt(run, 2))
		Expect(state).To(Equal(mcpgateway.RecordDone))
		Expect(rec.Outcome).To(Equal(mcpgateway.OutcomeOK), "the newest outcome")
		Expect(begin(ctx, s, keyAt(run, 2))).To(Equal(mcpgateway.RecordNew), "the blocked repeat moved the record to attempt 2")
	})

	It("blocks the first repeat of a call that an earlier attempt left without a result, and ignores the late end", func(ctx SpecContext) {
		run := newRun(ctx, 1)
		s := pgrecords.New(restricted)
		Expect(begin(ctx, s, keyAt(run, 1))).To(Equal(mcpgateway.RecordNew))
		setEpoch(ctx, run, 2)
		Expect(begin(ctx, s, keyAt(run, 2))).To(Equal(mcpgateway.RecordUnknown))
		Expect(s.Finish(ctx, keyAt(run, 1), mcpgateway.Record{Outcome: mcpgateway.OutcomeOK})).To(MatchError(mcpgateway.ErrRecordMoved))
		Expect(s.Abandon(ctx, keyAt(run, 1))).To(Succeed())
		Expect(begin(ctx, s, keyAt(run, 2))).To(Equal(mcpgateway.RecordNew), "the record is in attempt 2")
	})

	It("refuses an attempt that is not the run's, and a run it cannot read", func(ctx SpecContext) {
		run := newRun(ctx, 2)
		s := pgrecords.New(restricted)
		Expect(begin(ctx, s, keyAt(run, 1))).To(Equal(mcpgateway.RecordStale))
		Expect(begin(ctx, s, keyAt(run, 3))).To(Equal(mcpgateway.RecordStale))
		for _, r := range []string{"run-1", "0195f3b4-0000-7000-8000-000000000000"} {
			_, _, _, err := s.Begin(ctx, keyAt(r, 1))
			Expect(err).To(HaveOccurred(), r)
		}
		var n int
		Expect(admin.QueryRow(ctx, `SELECT count(*) FROM mcp_write_records`).Scan(&n)).To(Succeed())
		Expect(n).To(BeZero(), "a refused call starts no record")
	})

	It("blocks one of parallel repeats after a resume, and starts the next only after that", func(ctx SpecContext) {
		run := newRun(ctx, 1)
		s := pgrecords.New(restricted)
		Expect(begin(ctx, s, keyAt(run, 1))).To(Equal(mcpgateway.RecordNew))
		Expect(s.Finish(ctx, keyAt(run, 1), mcpgateway.Record{Outcome: mcpgateway.OutcomeOK})).To(Succeed())
		setEpoch(ctx, run, 2)
		const n = 8
		states := make(chan mcpgateway.RecordState, n)
		var wg sync.WaitGroup
		for range n {
			wg.Go(func() {
				defer GinkgoRecover()
				state, _, _, err := s.Begin(ctx, keyAt(run, 2))
				Expect(err).NotTo(HaveOccurred())
				states <- state
			})
		}
		wg.Wait()
		close(states)
		count := map[mcpgateway.RecordState]int{}
		for st := range states {
			count[st]++
		}
		Expect(count).To(Equal(map[mcpgateway.RecordState]int{mcpgateway.RecordDone: 1, mcpgateway.RecordNew: 1, mcpgateway.RecordPending: n - 2}),
			"one repeat is blocked, one is sent after it, and the others wait for its result")
	})

	It("removes an abandoned new record, and gives an abandoned restart its earlier outcome back", func(ctx SpecContext) {
		run := newRun(ctx, 1)
		s := pgrecords.New(restricted)
		begin(ctx, s, keyAt(run, 1))
		Expect(s.Abandon(ctx, keyAt(run, 1))).To(Succeed())
		Expect(begin(ctx, s, keyAt(run, 1))).To(Equal(mcpgateway.RecordNew), "the call can start again")
		Expect(s.Finish(ctx, keyAt(run, 1), mcpgateway.Record{Outcome: mcpgateway.OutcomeUpstreamError})).To(Succeed())
		Expect(begin(ctx, s, keyAt(run, 1))).To(Equal(mcpgateway.RecordNew))
		Expect(s.Abandon(ctx, keyAt(run, 1))).To(Succeed())
		setEpoch(ctx, run, 2)
		state, rec := begin(ctx, s, keyAt(run, 2))
		Expect(state).To(Equal(mcpgateway.RecordDone), "the restart sent nothing: the call of attempt 1 still counts")
		Expect(rec.Outcome).To(Equal(mcpgateway.OutcomeUpstreamError))
	})

	It("keeps a record while its run can resume, and prunes it 72 hours after the run finished", func(ctx SpecContext) {
		parked, finishedOld, finishedNew := newRun(ctx, 1), newRun(ctx, 1), newRun(ctx, 1)
		_, err := admin.Exec(ctx, `UPDATE runs SET state = 'canceled', outcome_reason = 'spec', finished_at = now() - interval '73 hours', ready_at = NULL, lease_expires_at = NULL WHERE id::text = $1`, finishedOld)
		Expect(err).NotTo(HaveOccurred())
		_, err = admin.Exec(ctx, `UPDATE runs SET state = 'canceled', outcome_reason = 'spec', finished_at = now() - interval '1 hour', ready_at = NULL, lease_expires_at = NULL WHERE id::text = $1`, finishedNew)
		Expect(err).NotTo(HaveOccurred())

		s := pgrecords.New(restricted)
		for _, run := range []string{parked, finishedOld, finishedNew, "unknown-old", "unknown-new"} {
			_, err := admin.Exec(ctx, `INSERT INTO mcp_write_records (org_slug, run_id, call_hash, attempt) VALUES ('acme', $1, $2, 1)`, run, call)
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
