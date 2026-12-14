// SPDX-License-Identifier: Apache-2.0

package ledger_test

import (
	"context"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/db/store"
	"github.com/stateracloud/koinon/internal/gateway"
	"github.com/stateracloud/koinon/internal/ledger"
)

// One batch of the usage export is one transaction (#1877): the sums of the budget checks are read once in it
// and carried forward, and each entry is still checked on its own. These specs hold the results of a batch to
// the results of its entries one by one.
var _ = Describe("the ingest of a batch", func() {
	BeforeEach(needDocker)

	It("records every entry of a batch that crosses the run's spend limit in its middle, and names the entry that crossed it", func(ctx SpecContext) {
		e := newEnv(ctx, uniq("org"), "", "10.00")
		r := e.startLimitedRun(ctx, e.task(ctx), runLimits{requests: 1000, spendUSD: "0.05"}, time.Now().Add(-time.Minute))
		batch := make([]ledger.Entry, 10)
		for i := range batch {
			batch[i] = of(r, e.entry(time.Now(), "0.011")) // the fifth reaches $0.055
		}
		res, err := ing.Ingest(ctx, batch)
		Expect(err).NotTo(HaveOccurred())
		Expect(res.Recorded).To(Equal(10))
		Expect(e.spendEntries(ctx)).To(Equal(10))
		run := e.run(ctx, r.ID)
		Expect(run.State).To(Equal(store.RunStateCanceled))
		Expect(run.OutcomeReason.String).To(Equal("run spend limit reached ($0.055 of $0.05)"),
			"the entry that crossed the limit names the stop, with the spend of the run up to it")
	})

	It("cancels at the request limit inside a batch, counting the entries of the batch before it", func(ctx SpecContext) {
		e := newEnv(ctx, uniq("org"), "", "10.00")
		r := e.startLimitedRun(ctx, e.task(ctx), runLimits{requests: 3, spendUSD: "2.00"}, time.Now().Add(-time.Minute))
		_, err := ing.Ingest(ctx, []ledger.Entry{of(r, e.entry(time.Now(), "0.001"))})
		Expect(err).NotTo(HaveOccurred())
		_, err = ing.Ingest(ctx, []ledger.Entry{of(r, e.entry(time.Now(), "0.001")), of(r, e.entry(time.Now(), "0.001")), of(r, e.entry(time.Now(), "0.001"))})
		Expect(err).NotTo(HaveOccurred())
		run := e.run(ctx, r.ID)
		Expect(run.OutcomeReason.String).To(Equal("model request limit reached (3 of 3 requests)"))
		Expect(e.spendEntries(ctx)).To(Equal(4))
	})

	It("stops the agent at its daily limit inside a batch that also holds entries of no run", func(ctx SpecContext) {
		e := newEnv(ctx, uniq("org"), "", "0.05")
		r := e.startLimitedRun(ctx, e.task(ctx), runLimits{requests: 1000, spendUSD: "5.00"}, time.Now().Add(-time.Minute))
		batch := []ledger.Entry{
			e.entry(time.Now(), "0.02"), of(r, e.entry(time.Now(), "0.02")), e.entry(time.Now(), "0.02"),
		}
		_, err := ing.Ingest(ctx, batch)
		Expect(err).NotTo(HaveOccurred())
		run := e.run(ctx, r.ID)
		Expect(run.State).To(Equal(store.RunStateCanceled), "$0.06 of the agent's $0.05 a day")
		Expect(run.OutcomeReason.String).To(ContainSubstring("daily"))
	})

	It("records the other entries of a batch that holds an entry of an unknown agent", func(ctx SpecContext) {
		e := newEnv(ctx, uniq("org"), "", "10.00")
		ghost := e.entry(time.Now(), "0.001")
		ghost.Agent = gateway.AgentRef{Org: e.slug, Name: "00000000-0000-7000-8000-0000000000ff"}
		res, err := ing.Ingest(ctx, []ledger.Entry{e.entry(time.Now(), "0.001"), ghost, e.entry(time.Now(), "0.001")})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.Recorded).To(Equal(2))
		Expect(res.Unattributed).To(Equal(1))
		Expect(e.spendEntries(ctx)).To(Equal(2))
	})

	It("records a batch sent again once, as duplicates", func(ctx SpecContext) {
		e := newEnv(ctx, uniq("org"), "", "10.00")
		r := e.startLimitedRun(ctx, e.task(ctx), runLimits{requests: 1000, spendUSD: "5.00"}, time.Now().Add(-time.Minute))
		batch := []ledger.Entry{of(r, e.entry(time.Now(), "0.001")), of(r, e.entry(time.Now(), "0.001"))}
		_, err := ing.Ingest(ctx, batch)
		Expect(err).NotTo(HaveOccurred())
		res, err := ing.Ingest(ctx, batch)
		Expect(err).NotTo(HaveOccurred())
		Expect(res.Duplicates).To(Equal(2))
		u, err := q.GetRunUsage(ctx, store.GetRunUsageParams{OrgID: e.org, RunID: r.ID})
		Expect(err).NotTo(HaveOccurred())
		Expect(u.Requests).To(Equal(int64(2)))
	})

	// Two exports at once whose batches hold entries of the same runs in another order: each batch locks the rows
	// of its runs, so the ingest must take them in one order, or the two transactions wait for each other.
	It("ingests two batches of the same runs at once, in opposite orders, without an error", func(ctx SpecContext) {
		e := newEnv(ctx, uniq("org"), "", "100.00")
		a := e.startLimitedRun(ctx, e.task(ctx), runLimits{requests: 100000, spendUSD: "50.00"}, time.Now().Add(-time.Minute))
		other := e.sibling(ctx, "100.00")
		b := other.startLimitedRun(ctx, other.task(ctx), runLimits{requests: 100000, spendUSD: "50.00"}, time.Now().Add(-time.Minute))
		mk := func(first, second func() ledger.Entry) []ledger.Entry {
			var out []ledger.Entry
			for range 40 {
				out = append(out, first(), second())
			}
			return out
		}
		ea := func() ledger.Entry { return of(a, e.entry(time.Now(), "0.001")) }
		eb := func() ledger.Entry { return of(b, other.entry(time.Now(), "0.001")) }
		var wg sync.WaitGroup
		errs := make([]error, 8)
		for i := range errs {
			wg.Add(1)
			go func() {
				defer wg.Done()
				batch := mk(ea, eb)
				if i%2 == 1 {
					batch = mk(eb, ea)
				}
				_, errs[i] = ing.Ingest(context.WithoutCancel(ctx), batch)
			}()
		}
		wg.Wait()
		for _, err := range errs {
			Expect(err).NotTo(HaveOccurred())
		}
		Expect(e.spendEntries(ctx)).To(Equal(8 * 80))
	})
})
