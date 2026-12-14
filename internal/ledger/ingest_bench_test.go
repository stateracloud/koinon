// SPDX-License-Identifier: Apache-2.0

//go:build bench

package ledger_test

// The ingest benchmark of #1877: the time to ingest one batch of 256 entries of a run that already has many
// entries. It runs only with the build tag "bench" and the Ginkgo label "bench":
//
//	KOINON_REQUIRE=docker go test -tags bench ./internal/ledger/ --ginkgo.label-filter=bench -v
//
// It prints the median and the spread of the batch time, so a run on main and a run on a change compare.

import (
	"os"
	"strconv"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/onsi/gomega/gmeasure"

	"github.com/stateracloud/koinon/internal/ledger"
)

const (
	benchBatch = 256
	// benchHistory is how many entries the run has before the measured batches: a long run of an agent.
	benchHistory = 50_000
	benchRounds  = 8
)

// history is benchHistory, or KOINON_BENCH_HISTORY to see how the time grows with the run.
func history() int {
	if v, err := strconv.Atoi(os.Getenv("KOINON_BENCH_HISTORY")); err == nil {
		return v
	}
	return benchHistory
}

var _ = Describe("the ingest of one batch on a long run", Label("bench"), func() {
	It("measures the time of a batch of 256 entries on a run with many entries", func(ctx SpecContext) {
		needDocker()
		e := newEnv(ctx, uniq("bench"), "", "1000000.00")
		run := e.startLimitedRun(ctx, e.task(ctx), runLimits{requests: 10_000_000, spendUSD: "1000000.00"}, time.Now().Add(-time.Hour))
		_ = e.tokens(time.Now(), 1, 1) // serves the unit model in the org

		// The history goes in with one statement: the ledger's own path would take minutes. Its rows are what
		// the budget sums read: the run's entries in the agent's day and the org's month.
		_, err := db.Exec(ctx, `INSERT INTO spend_entries (org_id, agent_id, principal, run_id, task_id, request_id, key_id, model,
				input_tokens, output_tokens, cache_read_tokens, cache_write_tokens, reasoning_tokens, reasoning_known,
				cost_usd, priced, estimated, cost_flagged, occurred_at, provisional, reserve_usd)
			SELECT $1, $2, 'agent', $3, $4, 'bench-history-' || g, 'k-test', $5, 10, 10, 0, 0, 0, false,
				0.00002, true, false, false, now() - interval '30 minutes' + g * interval '1 millisecond', false, 0
			FROM generate_series(1, $6::int) AS g`,
			e.org, e.agent.ID, run.ID, run.TaskID, unit, history())
		Expect(err).NotTo(HaveOccurred())
		// Autovacuum keeps a busy table's visibility map current; the benchmark does it once.
		_, err = db.Exec(ctx, `VACUUM ANALYZE spend_entries`)
		Expect(err).NotTo(HaveOccurred())

		exp := gmeasure.NewExperiment("ingest of one batch")
		AddReportEntry(exp.Name, exp)
		exp.Sample(func(int) {
			batch := make([]ledger.Entry, benchBatch)
			for i := range batch {
				batch[i] = of(run, e.tokens(time.Now(), 10, 10))
			}
			exp.MeasureDuration("batch", func() {
				res, err := ing.Ingest(ctx, batch)
				Expect(err).NotTo(HaveOccurred())
				Expect(res.Recorded).To(Equal(benchBatch))
			})
		}, gmeasure.SamplingConfig{N: benchRounds})
		st := exp.GetStats("batch")
		GinkgoWriter.Printf("ingest of %d entries on a run with %d entries: median %s, min %s, max %s\n",
			benchBatch, history(), st.DurationFor(gmeasure.StatMedian), st.DurationFor(gmeasure.StatMin), st.DurationFor(gmeasure.StatMax))
	}, SpecTimeout(20*time.Minute))
})
