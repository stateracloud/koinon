// SPDX-License-Identifier: Apache-2.0

package ledger_test

import (
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/ledger"
)

// The cost of a run is settled only after its late requests can no longer arrive (#1059).
var _ = Describe("CostSettled", func() {
	end := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	DescribeTable("says when the cost of a run stops growing",
		func(finished *time.Time, provisional int64, now time.Time, want bool) {
			Expect(ledger.CostSettled(finished, provisional, now)).To(Equal(want))
		},
		Entry("a run that has not ended", nil, int64(0), end.Add(time.Hour), false),
		Entry("just after the end", &end, int64(0), end.Add(time.Second), false),
		Entry("while a request in flight at the end can still complete", &end, int64(0), end.Add(ledger.InFlightAfterEnd), false),
		Entry("one second before the settle time", &end, int64(0), end.Add(ledger.CostSettledAfter-time.Second), false),
		Entry("at the settle time", &end, int64(0), end.Add(ledger.CostSettledAfter), true),
		Entry("long after the end", &end, int64(0), end.Add(24*time.Hour), true),
		Entry("a request waits for its provider's bill", &end, int64(1), end.Add(24*time.Hour), false),
	)

	It("leaves the requests in flight at the end time to arrive", func() {
		Expect(ledger.CostSettledAfter).To(BeNumerically(">", ledger.InFlightAfterEnd+ledger.IngestLag-time.Nanosecond))
	})
})
