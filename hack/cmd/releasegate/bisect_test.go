// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"strings"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// A first-parent history g0..c5 on main: c2 and c4 change the chart (the e2e needs them), c1, c3 and c5
// change docs or web.
const (
	bsG  = "0000000000aaaaaa"
	bsC1 = "1111111111aaaaaa"
	bsC2 = "2222222222aaaaaa"
	bsC3 = "3333333333aaaaaa"
	bsC4 = "4444444444aaaaaa"
	bsC5 = "5555555555aaaaaa"
)

func bisectAnswers() map[string]string {
	a := map[string]string{
		"git rev-parse --show-toplevel": "/top\n",
		"git rev-parse HEAD":            bsC5 + "\n",
		"git log --first-parent --reverse --format=%H " + bsG + ".." + bsC5: strings.Join([]string{bsC1, bsC2, bsC3, bsC4, bsC5}, "\n") + "\n",
		"/chg e2e --stdin <<docs/a.md\n":                                    "!exit 1",
		"/chg e2e --stdin <<web/app.ts\n":                                   "!exit 1",
		"/chg e2e --stdin <<charts/values.yaml\n":                           "",
	}
	files := map[string]string{bsC1: "docs/a.md", bsC2: "charts/values.yaml", bsC3: "web/app.ts", bsC4: "charts/values.yaml", bsC5: "docs/a.md"}
	titles := map[string]string{bsC1: "docs: tweak", bsC2: "feat(chart): a value", bsC3: "feat(web): a button", bsC4: "fix(chart): the culprit", bsC5: "docs: more"}
	for c, f := range files {
		a["git -c core.quotePath=false diff --name-only --no-renames "+c+"^1 "+c] = f + "\n"
		a["git log -1 --format=%s "+c] = titles[c] + "\n"
		a["git log -1 --format=%an "+c] = "t\n"
		a["git log -1 --format=%h "+c] = c[:7] + "\n"
	}
	for _, c := range []string{bsC1, bsC2, bsC3, bsC4, bsC5} {
		a["/disp --dry-run --ref main --suite go --backup-restore --commit "+c+" --bisect-id 0"] = "would dispatch: " + c[:7] + "\n"
	}
	return a
}

func newBisect(s *ghScript, env map[string]string) (*bisect, *bytes.Buffer, *bytes.Buffer, *[]time.Duration) {
	var out, errb bytes.Buffer
	var slept []time.Duration
	var mu sync.Mutex
	b := &bisect{
		ctx: context.Background(), getenv: func(k string) string { return env[k] }, run: s.run,
		sleep: func(_ context.Context, d time.Duration) {
			mu.Lock()
			defer mu.Unlock()
			slept = append(slept, d)
		},
		root:   func() (string, error) { return "/nowhere", nil },
		stdout: &out, stderr: &errb,
	}
	return b, &out, &errb, &slept
}

var bsEnv = map[string]string{"CHANGES": "/chg", "E2E_DISPATCH": "/disp"}

var _ = Describe("bisect", func() {
	It("plans a dry run: the e2e-relevant merges, the issue before any dispatch, the culprit from --results", func() {
		s := newGhScript(bisectAnswers())
		b, out, _, _ := newBisect(s, bsEnv)
		Expect(b.main([]string{"--dry-run", "--green", bsG, "--head", "HEAD", "--results", bsC4[:7] + "=fail"})).To(Equal(0))
		Expect(out.String()).To(Equal("baseline " + bsG + "; e2e-relevant candidates: 2; untested older: 0\n" +
			"--- issue opened (label e2e-regression) ---\n" +
			"e2e regression on main (555555555)\n" +
			"The kind e2e failed on main at 5555555555aa.\n\n" +
			"Bisecting: the e2e is being re-run on each candidate. This issue is updated with the result.\n\n" +
			"Candidates tested (oldest first):\n- 222222222 feat(chart): a value (t)\n- 444444444 fix(chart): the culprit (t)\n\n" +
			"**Policy: fix forward within 2 hours of this issue opening, otherwise revert the merge.** Release candidate tags are only cut from a commit with a green kind e2e run.\n" +
			"would dispatch: 2222222\nwould dispatch: 4444444\n" +
			"candidate 2222222222aa: pass\ncandidate 4444444444aa: fail\n" +
			"--- issue updated ---\n" +
			"e2e regression on main: fix(chart): the culprit\n" +
			"The kind e2e failed on main at 5555555555aa.\n\n" +
			"Culprit: 4444444 fix(chart): the culprit (t). The e2e fails on that commit by itself.\n\n" +
			"Candidates tested (oldest first):\n- 222222222 feat(chart): a value (t)\n- 444444444 fix(chart): the culprit (t)\n\n" +
			"**Policy: fix forward within 2 hours of this issue opening, otherwise revert the merge.** Release candidate tags are only cut from a commit with a green kind e2e run.\n"))
	})

	It("names the oldest failing candidate as the culprit when more than one fails", func() {
		s := newGhScript(bisectAnswers())
		b, out, _, _ := newBisect(s, bsEnv)
		Expect(b.main([]string{"--dry-run", "--green", bsG, "--head", "HEAD", "--results", bsC2[:7] + "=fail," + bsC4[:7] + "=fail"})).To(Equal(0))
		Expect(out.String()).To(ContainSubstring("candidate 2222222222aa: fail\ncandidate 4444444444aa: fail\n"))
		Expect(out.String()).To(ContainSubstring("e2e regression on main: feat(chart): a value\n"))
		Expect(out.String()).To(ContainSubstring("Culprit: 2222222 feat(chart): a value (t). The e2e fails on that commit by itself."))
		Expect(out.String()).NotTo(ContainSubstring("fix(chart): the culprit. The e2e fails"))
	})

	It("tests only the newest MAX_CANDIDATES and lists the older ones", func() {
		s := newGhScript(bisectAnswers())
		env := map[string]string{"CHANGES": "/chg", "E2E_DISPATCH": "/disp", "MAX_CANDIDATES": "1"}
		b, out, _, _ := newBisect(s, env)
		Expect(b.main([]string{"--dry-run", "--green", bsG})).To(Equal(0))
		Expect(out.String()).To(HavePrefix("baseline " + bsG + "; e2e-relevant candidates: 1; untested older: 1\n"))
		Expect(out.String()).To(ContainSubstring("Older e2e-relevant merges, not tested (more than 1):\n- 222222222 feat(chart): a value (t)\n\n"))
		Expect(out.String()).To(ContainSubstring("Suspected: 4444444 fix(chart): the culprit. Its confirming re-run did not fail (pass)"))
	})

	// The bash form piped `git diff` into the rule under pipefail: the rule's exit decides unless it is 0,
	// then git's does. Only exit 1 ("not needed") drops a merge.
	It("keeps a merge when the rule cannot say (exit 2), and reads the pipe's status as pipefail did", func() {
		a := bisectAnswers()
		a["/chg e2e --stdin <<web/app.ts\n"] = "!exit 2"
		a["git -c core.quotePath=false diff --name-only --no-renames "+bsC1+"^1 "+bsC1] = "!exit 128"
		a["git -c core.quotePath=false diff --name-only --no-renames "+bsC5+"^1 "+bsC5] = "!exit 1"
		a["/chg e2e --stdin"] = "" // the empty list of a failed git diff: the rule says needed
		s := newGhScript(a)
		b, out, _, _ := newBisect(s, bsEnv)
		Expect(b.main([]string{"--dry-run", "--green", bsG})).To(Equal(0))
		// c1 (rule 0, git 128) and c3 (rule 2) are kept; c5 (rule 0, git 1) is dropped: the pipe exits 1.
		Expect(out.String()).To(HavePrefix("baseline " + bsG + "; e2e-relevant candidates: 4; untested older: 0\n"))
		Expect(out.String()).To(ContainSubstring("- 111111111 docs: tweak (t)\n"))
		Expect(out.String()).NotTo(ContainSubstring("- 555555555 docs: more (t)\n"))
	})

	It("stops on a red previous run and comments on an open issue without dispatching", func() {
		s := newGhScript(bisectAnswers())
		b, out, _, _ := newBisect(s, bsEnv)
		Expect(b.main([]string{"--dry-run", "--green", bsG, "--prev", "failure"})).To(Equal(0))
		Expect(out.String()).To(Equal("main was already red at the previous completed run: not a new regression, not bisecting.\n"))

		b, out, _, _ = newBisect(s, map[string]string{"STORIES_RED": "1", "GITHUB_RUN_URL": "https://x/r/1"})
		Expect(b.main([]string{"--dry-run", "--open-issue", "42"})).To(Equal(0))
		Expect(out.String()).To(Equal("would comment on #42: The advisory story suite is red on main (the quickstart is green) again at 5555555555aa ([run](https://x/r/1)). Not bisecting again while this issue is open.\n"))
	})

	It("exits 2 on an unknown argument", func() {
		b, _, errb, _ := newBisect(newGhScript(nil), bsEnv)
		Expect(b.main([]string{"--nope"})).To(Equal(2))
		Expect(errb.String()).To(Equal("e2e-bisect: unknown argument --nope\n"))
	})

	Context("against GitHub", func() {
		const runs = "gh run list --workflow e2e-kind.yml --branch main --limit 50 --json databaseId,headSha,event,conclusion"
		const issues = "gh issue list --label e2e-regression --state open --limit 1 --json number"
		ghAnswers := func() map[string]string {
			a := bisectAnswers()
			a[runs] = `[{"databaseId":60,"headSha":"` + bsC5 + `","event":"schedule","conclusion":"success"},` +
				`{"databaseId":65,"headSha":"` + bsC4 + `","event":"schedule","conclusion":"success"},` +
				`{"databaseId":999,"headSha":"` + bsC5 + `","event":"push","conclusion":"failure"},` +
				`{"databaseId":55,"headSha":"x","event":"workflow_dispatch","conclusion":"success"},` +
				`{"databaseId":50,"headSha":"` + bsC3 + `","event":"push","conclusion":"success"},` +
				`{"databaseId":40,"headSha":"` + bsG + `","event":"schedule","conclusion":"success"}]`
			a[issues] = `[]`
			a["gh api repos/x/y/actions/runs/60/artifacts"] = "!fail"
			a["gh api repos/x/y/actions/runs/65/artifacts"] = `{"artifacts":[{"name":"stories-green","expired":true}]}`
			a["gh api repos/x/y/actions/runs/40/artifacts"] = `{"artifacts":[{"name":"other","expired":false},{"name":"stories-green","expired":false}]}`
			a["gh label create e2e-regression --color B60205 --description The kind e2e is red on main"] = ""
			for _, c := range []string{bsC2, bsC4} {
				a["/disp --timeout 5m --ref main --suite go --backup-restore --stories --commit "+c+" --bisect-id 999"] = "run=7" + c[:1] + " url=https://x/runs/7" + c[:1] + "\n"
			}
			a["gh run view 72 --json status,conclusion"] = `{"status":"completed","conclusion":"success"}`
			a["gh run view 74 --json status,conclusion"] = `{"status":"completed","conclusion":"failure"}`
			return a
		}
		env := map[string]string{"CHANGES": "/chg", "E2E_DISPATCH": "/disp", "GITHUB_RUN_ID": "999", "GH_REPO": "x/y", "STORIES_RED": "1"}

		It("takes the newest nightly with an unexpired stories-green artifact as the baseline when the stories are red", func() {
			a := ghAnswers()
			a["git log --first-parent --reverse --format=%H "+bsG+".."+bsC5] = strings.Join([]string{bsC1, bsC2, bsC3, bsC4, bsC5}, "\n") + "\n"
			s := newGhScript(a)
			b, out, errb, _ := newBisect(s, env)
			Expect(b.main([]string{"--head", "HEAD"})).To(Equal(0), errb.String())
			Expect(out.String()).To(HavePrefix("baseline " + bsG + "; e2e-relevant candidates: 2; untested older: 0\n"))
			Expect(errb.String()).To(ContainSubstring("e2e-bisect: warning: cannot list the artifacts of run 60; no stories-green artifact for this run\n"))
			Expect(out.String()).To(ContainSubstring("candidate 2222222222aa: pass\ncandidate 4444444444aa: fail\n"))
			var edit []string
			for _, c := range s.calls {
				if len(c.args) > 1 && c.args[0] == "issue" && c.args[1] == "edit" {
					edit = c.args
				}
			}
			Expect(edit).To(HaveLen(7))
			Expect(edit[4]).To(Equal("e2e story suite red on main, advisory: fix(chart): the culprit"))
		})

		It("reads a cancelled run as unknown, never as the culprit", func() {
			a := ghAnswers()
			a["gh run view 74 --json status,conclusion"] = `{"status":"completed","conclusion":"cancelled"}`
			s := newGhScript(a)
			b, out, _, _ := newBisect(s, env)
			Expect(b.main([]string{"--head", "HEAD"})).To(Equal(0))
			Expect(out.String()).To(ContainSubstring("candidate 2222222222aa: pass\ncandidate 4444444444aa: unknown\n"))
			var edit []string
			for _, c := range s.calls {
				if len(c.args) > 1 && c.args[0] == "issue" && c.args[1] == "edit" {
					edit = c.args
				}
			}
			Expect(edit).To(HaveLen(7))
			Expect(edit[4]).To(Equal("e2e story suite red on main, advisory (555555555)"))
			Expect(edit[6]).NotTo(ContainSubstring("Culprit:"))
			Expect(edit[6]).To(ContainSubstring("Outcome unknown (cancelled, timed out or not found) for: 444444444 ."))
		})

		It("polls a run until it completes and reads an unfinished one as unknown after the timeout", func() {
			a := ghAnswers()
			s := newGhScript(a)
			s.answers["gh run view 72 --json status,conclusion"] = []string{`{"status":"in_progress","conclusion":null}`, `{"status":"completed","conclusion":"success"}`}
			s.answers["gh run view 74 --json status,conclusion"] = []string{`{"status":"queued","conclusion":null}`}
			e := map[string]string{"CHANGES": "/chg", "E2E_DISPATCH": "/disp", "GITHUB_RUN_ID": "999", "GH_REPO": "x/y", "STORIES_RED": "1", "POLL_SECONDS": "30", "CANDIDATE_TIMEOUT": "90"}
			b, out, _, slept := newBisect(s, e)
			Expect(b.main([]string{"--head", "HEAD"})).To(Equal(0))
			Expect(out.String()).To(ContainSubstring("candidate 2222222222aa: pass\ncandidate 4444444444aa: unknown\n"))
			Expect(*slept).To(HaveLen(4)) // one for 72, three for 74
		})

		DescribeTable("a run list that breaks the schema fails the run, as the jq filter did",
			func(list string, wantRC int) {
				a := ghAnswers()
				a[runs] = list
				b, _, _, _ := newBisect(newGhScript(a), env)
				Expect(b.main([]string{"--head", "HEAD", "--green", bsG})).To(Equal(wantRC))
			},
			Entry("control", `[{"databaseId":50,"headSha":"x","event":"push","conclusion":"success"},null]`, 0),
			Entry("a later item that is a string", `[{"databaseId":50,"headSha":"x","event":"push","conclusion":"success"},"x"]`, 1),
			Entry("an object, not a list", `{"a":"b"}`, 1),
		)
	})
})
