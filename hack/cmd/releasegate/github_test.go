// SPDX-License-Identifier: Apache-2.0

package main

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func cr(name, started, conclusion string) checkRun {
	return checkRun{name: name, started: started, conclusion: conclusion}
}

func inRun(name, started, conclusion, app, url string) checkRun {
	return checkRun{name: name, started: started, conclusion: conclusion, app: app, detailsURL: url}
}

var _ = Describe("conclusionOf", func() {
	It("reads the run that started last, whatever the API's order", func() {
		runs := []checkRun{cr("go", "2026-01-02T00:00:00Z", "failure"), cr("go", "2026-01-01T00:00:00Z", "success")}
		Expect(conclusionOf(runs, "go", "")).To(Equal("failure"))
	})

	It("takes the later of two runs that started at the same time (awk `$2 >= t`)", func() {
		runs := []checkRun{cr("go", "2026-01-01T00:00:00Z", "failure"), cr("go", "2026-01-01T00:00:00Z", "success")}
		Expect(conclusionOf(runs, "go", "")).To(Equal("success"))
	})

	It("drops runs that started after until (the merge of a pull request)", func() {
		runs := []checkRun{cr("claim", "2026-01-01T00:00:00Z", "success"), cr("claim", "2026-01-02T00:00:05Z", "skipped")}
		Expect(conclusionOf(runs, "claim", "2026-01-02T00:00:00Z")).To(Equal("success"))
	})

	It("matches the name exactly, and is empty with no run", func() {
		runs := []checkRun{cr("go-test", "2026-01-01T00:00:00Z", "success")}
		Expect(conclusionOf(runs, "go", "")).To(BeEmpty())
	})
})

var _ = Describe("conclusionInRun", func() {
	ids := map[string]bool{"900": true, "910": true}
	url := func(id string) string { return "https://github.com/o/r/actions/runs/" + id + "/job/1" }

	It("reads a run of the Actions app in one of the queue's workflow runs, not a newer one of another run", func() {
		runs := []checkRun{
			inRun("go", "2026-01-01T00:00:00Z", "success", actionsApp, url("900")),
			inRun("go", "2026-01-01T01:00:00Z", "skipped", actionsApp, url("901")),
		}
		Expect(conclusionInRun(runs, "go", ids)).To(Equal("success"))
	})

	It("does not read a run id that only starts with a queue run id", func() {
		runs := []checkRun{inRun("go", "2026-01-01T00:00:00Z", "success", actionsApp, url("9000"))}
		Expect(conclusionInRun(runs, "go", ids)).To(BeEmpty())
	})

	It("does not read a run of another app", func() {
		runs := []checkRun{inRun("go", "2026-01-01T00:00:00Z", "success", "1", url("900"))}
		Expect(conclusionInRun(runs, "go", ids)).To(BeEmpty())
	})
})

var _ = Describe("quickstartOf", func() {
	It("ignores skipped runs, bisect runs and the `quickstart (commit)` job", func() {
		runs := []checkRun{
			inRun("quickstart", "2026-01-03T00:00:00Z", "failure", actionsApp, "https://github.com/o/r/actions/runs/10/job/1"),
			inRun("quickstart", "2026-01-03T01:00:00Z", "success", actionsApp, "https://github.com/o/r/actions/runs/11/job/1"),
			inRun("quickstart", "2026-01-03T02:00:00Z", "skipped", actionsApp, "https://github.com/o/r/actions/runs/12/job/1"),
			inRun("quickstart (commit)", "2026-01-03T03:00:00Z", "success", actionsApp, "https://github.com/o/r/actions/runs/13/job/1"),
		}
		Expect(quickstartOf(runs, map[string]bool{"11": true})).To(Equal("failure"))
		Expect(quickstartOf(runs, map[string]bool{})).To(Equal("success"))
	})
})

var _ = Describe("parseCIRequired", func() {
	It("drops comments, advisory rows and the aggregator and external prefixes, as cir_parse does", func() {
		txt := "# comment\naggregator go\nexternal e2e result   # why\nadvisory fuzz\n  quick checks  \nexternal  dco\n\nharnesses\n"
		Expect(parseCIRequired(txt)).To(Equal([]string{"go", "e2e result", "quick checks", " dco", "harnesses"}))
	})
})

var _ = Describe("decodeStream", func() {
	It("reads every page that gh --paginate writes, objects and arrays", func() {
		docs, err := decodeStream([]byte("{\"a\":1}\n{\"a\":2}\n[1][2]"))
		Expect(err).NotTo(HaveOccurred())
		Expect(docs).To(HaveLen(4))
	})

	It("fails on a page that is not JSON", func() {
		_, err := decodeStream([]byte("{\"a\":1}\nHTTP 502"))
		Expect(err).To(HaveOccurred())
	})
})
