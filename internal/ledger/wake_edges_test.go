// SPDX-License-Identifier: Apache-2.0

package ledger_test

import (
	"context"
	"fmt"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/gateway"
	"github.com/stateracloud/koinon/internal/ledger"
)

// The reconciler wakes when an entry takes a level from below its limit to the limit or over it. A
// level is reached at spend >= limit (budget.Level.Reached), so an entry that ends exactly on the
// limit wakes it, and an entry that starts on the limit or over it does not ("later entries of a
// spent window do not wake it again", ingest.go). The limit is $0.05 in every case.
var _ = Describe("The reconciler wake at the limit edges", func() {
	BeforeEach(needDocker)

	type edge struct {
		prior, cost string
		wakes       bool
	}
	edges := []edge{
		{"0.04", "0.009", false},  // ends one thousandth below the limit
		{"0.04", "0.01", true},    // ends exactly on the limit
		{"0.04", "0.011", true},   // ends one thousandth over the limit
		{"0.049", "0.001", true},  // starts one thousandth below the limit, ends on it
		{"0.05", "0.001", false},  // starts exactly on the limit (already reached)
		{"0.051", "0.001", false}, // starts one thousandth over the limit
	}

	// woken reports whether ing.Ingest of the entry, after the prior ones, sent the org on the
	// koinon_reconcile channel.
	woken := func(ctx context.Context, e *env, prior, last ledger.Entry) bool {
		conn, err := db.Acquire(ctx)
		Expect(err).NotTo(HaveOccurred())
		defer conn.Release()
		_, err = conn.Exec(ctx, `LISTEN koinon_reconcile`)
		Expect(err).NotTo(HaveOccurred())
		drain := func() bool {
			got := false
			for {
				wctx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
				n, err := conn.Conn().WaitForNotification(wctx)
				cancel()
				if err != nil {
					return got
				}
				got = got || n.Payload == fmt.Sprint(e.org)
			}
		}
		_, err = ing.Ingest(ctx, []ledger.Entry{prior})
		Expect(err).NotTo(HaveOccurred())
		drain() // the prior entry may have woken it; only the last entry counts
		_, err = ing.Ingest(ctx, []ledger.Entry{last})
		Expect(err).NotTo(HaveOccurred())
		return drain()
	}

	for _, c := range edges {
		It(fmt.Sprintf("agent daily limit $0.05: spent $%s then $%s wakes it: %v", c.prior, c.cost, c.wakes), func(ctx SpecContext) {
			e := newEnv(ctx, uniq("org"), "", "0.05")
			Expect(woken(ctx, e, e.entry(time.Now(), c.prior, 1, 1), e.entry(time.Now(), c.cost, 1, 1))).To(Equal(c.wakes))
		})

		It(fmt.Sprintf("org monthly cap $0.05, system key: spent $%s then $%s wakes it: %v", c.prior, c.cost, c.wakes), func(ctx SpecContext) {
			e := newEnv(ctx, uniq("org"), "", "10.00")
			_, err := db.Exec(ctx, `INSERT INTO org_budgets (org_id, monthly_cap, updated_by) VALUES ($1, 0.05, 'test')`, e.org)
			Expect(err).NotTo(HaveOccurred())
			sys := func(cost string) ledger.Entry {
				x := e.entry(time.Now(), cost, 1, 1)
				x.Agent = gateway.AgentRef{Org: e.slug, Name: gateway.ModelCheckAgentName}
				x.KeyID = "k-system"
				return x
			}
			Expect(woken(ctx, e, sys(c.prior), sys(c.cost))).To(Equal(c.wakes))
		})
	}
})
