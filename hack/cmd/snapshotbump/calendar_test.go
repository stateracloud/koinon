// SPDX-License-Identifier: Apache-2.0

package main

import (
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// The seams are the clock (--today replaces it) and the pure date arithmetic. ADR 0079: a snapshot ID
// resolves to the latest publication at or before it, so "today minus 3 days at midnight" is old enough.
var _ = Describe("the snapshot picker", func() {
	pick := func(today string) string {
		now, err := nowEpoch(today, time.Now)
		Expect(err).NotTo(HaveOccurred())
		return pickSnapshot(now)
	}

	DescribeTable("picks midnight UTC of today minus 3 days",
		func(today, want string) { Expect(pick(today)).To(Equal(want)) },
		Entry("a plain day", "2026-11-11", "20261108T000000Z"),
		Entry("month rollover", "2026-03-02", "20260227T000000Z"),
		Entry("year rollover", "2026-01-02", "20251230T000000Z"),
		Entry("year rollover on 1 January", "2026-01-01", "20251229T000000Z"),
		Entry("the leap day", "2024-03-02", "20240228T000000Z"),
		Entry("the day after the leap day", "2024-03-03", "20240229T000000Z"),
		Entry("a 30-day month", "2026-05-01", "20260428T000000Z"),
	)

	It("uses the clock when --today is empty", func() {
		now, err := nowEpoch("", func() time.Time { return time.Date(2026, 11, 11, 13, 14, 15, 0, time.UTC) })
		Expect(err).NotTo(HaveOccurred())
		Expect(pickSnapshot(now)).To(Equal("20261108T000000Z"))
	})

	DescribeTable("refuses a --today that is not a day, with the words of the script",
		func(today, msg string) {
			_, err := nowEpoch(today, time.Now)
			Expect(err).To(MatchError(msg))
		},
		Entry("month 13", "2026-13-40", "bad --today '2026-13-40' (no such day)"),
		Entry("30 February", "2026-02-30", "bad --today '2026-02-30' (no such day)"),
		Entry("29 February of a common year", "2026-02-29", "bad --today '2026-02-29' (no such day)"),
		Entry("day zero", "2026-01-00", "bad --today '2026-01-00' (no such day)"),
		Entry("the wrong shape", "11.11.2026", "bad --today '11.11.2026' (want YYYY-MM-DD)"),
	)

	It("reads a snapshot ID as seconds since the epoch, and refuses other text", func() {
		ts, ok := snapshotEpoch("20261108T000001Z")
		Expect(ok).To(BeTrue())
		Expect(ts).To(Equal(time.Date(2026, 11, 8, 0, 0, 1, 0, time.UTC).Unix()))
		_, ok = snapshotEpoch("yesterday")
		Expect(ok).To(BeFalse())
	})
})
