// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// fakeGh is a gh command for the stories-issue specs: it appends each call to $CALLS (the arguments one per
// line, then a line `--end--`), prints $FAKE_OPEN for `issue list` and an issue URL for `issue create`.
const fakeGh = `#!/usr/bin/env bash
{ printf '%s\n' "$@"; echo --end--; } >>"$CALLS"
case "$1 $2" in
"issue list") printf '%s' "$FAKE_OPEN" ;;
"issue create") echo https://github.com/o/r/issues/7 ;;
esac
`

// storiesJUnit is a Ginkgo JUnit report of a story pass with two failed specs, one passed and one skipped.
const storiesJUnit = `<?xml version="1.0" encoding="UTF-8"?>
<testsuites tests="4" failures="2">
  <testsuite name="e2e" tests="4" failures="2">
    <testcase name="[It] the run-1 stories S1. makes an agent from a template [stories]" status="passed"></testcase>
    <testcase name="[It] the run-1 stories S2. puts every new MCP tool in the ask tier [stories]" status="failed">
      <failure message="Expected healthy" type="failed">the prober timed out</failure>
    </testcase>
    <testcase name="[It] the run-1 stories S3. asks the task's creator [stories]" status="skipped"><skipped message="skipped"></skipped></testcase>
    <testcase name="[It] the run-1 stories S4. cancels a run mid-turn [stories]" status="panicked">
      <error message="panic" type="panicked">boom</error>
    </testcase>
  </testsuite>
</testsuites>
`

const (
	siRunURL = "https://github.com/o/r/actions/runs/123"
	siCommit = "0123456789abcdef0123456789abcdef01234567"
)

type siRun struct {
	code     int
	out, err string
	calls    []string // one line per gh call: its arguments joined by spaces
	bodies   []string // the --body or --comment value of each write call, in order
}

// runStoriesIssue runs `releasegate stories-issue args...` as the workflow does, with the fake gh.
func runStoriesIssue(env map[string]string, args ...string) siRun {
	GinkgoHelper()
	dir := GinkgoT().TempDir()
	gh := filepath.Join(dir, "gh")
	Expect(os.WriteFile(gh, []byte(fakeGh), 0o755)).To(Succeed())
	calls := filepath.Join(dir, "calls")
	base := map[string]string{
		"GH": gh, "CALLS": calls, "FAKE_OPEN": "[]", "GITHUB_RUN_URL": siRunURL, "STORIES_COMMIT": siCommit,
		"STORIES_OUT": "", "GITHUB_SHA": "", "GITHUB_RUN_ATTEMPT": "1",
	}
	for k, v := range env {
		base[k] = v
	}
	for k, v := range base {
		GinkgoT().Setenv(k, v)
	}
	var out, errb bytes.Buffer
	r := siRun{code: run(append([]string{"stories-issue"}, args...), &out, &errb), out: out.String(), err: errb.String()}
	raw, err := os.ReadFile(calls)
	if err != nil {
		return r
	}
	for _, c := range strings.Split(strings.TrimSuffix(string(raw), "--end--\n"), "--end--\n") {
		args := strings.Split(strings.TrimSuffix(c, "\n"), "\n")
		r.calls = append(r.calls, strings.Join(args, " "))
		for i, a := range args {
			if (a == "--body" || a == "--comment") && i+1 < len(args) {
				r.bodies = append(r.bodies, strings.Join(args[i+1:], "\n"))
			}
		}
	}
	return r
}

// storiesOut is a folder as the quickstart job leaves it: the given marker files (stories-red, stories-green)
// and, when report is not empty, stories-junit.xml.
func storiesOut(report string, markers ...string) string {
	GinkgoHelper()
	dir := GinkgoT().TempDir()
	for _, m := range markers {
		Expect(os.WriteFile(filepath.Join(dir, m), nil, 0o600)).To(Succeed())
	}
	if report != "" {
		Expect(os.WriteFile(filepath.Join(dir, "stories-junit.xml"), []byte(report), 0o600)).To(Succeed())
	}
	return dir
}

func redOut(report string) string { return storiesOut(report, "stories-red") }

// passedJUnit is the report of a green pass.
const passedJUnit = `<testsuites><testsuite><testcase name="[It] S1" status="passed"></testcase></testsuite></testsuites>`

func greenOut() string { return storiesOut(passedJUnit, "stories-green") }

const listCall = "issue list --label stories-red --state open --limit 1 --json number,title"

var _ = Describe("stories-issue", func() {
	It("opens one stories-red issue for a red pass, with the run, the head commit and the failed specs", func() {
		r := runStoriesIssue(map[string]string{"STORIES_OUT": redOut(storiesJUnit)})
		Expect(r.code).To(Equal(0), r.err)
		Expect(r.calls).To(HaveLen(3))
		Expect(r.calls[0]).To(Equal(listCall))
		Expect(r.calls[1]).To(HavePrefix("label create stories-red"))
		Expect(r.calls[2]).To(HavePrefix("issue create --title Story suite red on main: 1 red night --body "))
		Expect(r.calls[2]).To(HaveSuffix("--label stories-red"))
		body := r.bodies[0]
		Expect(body).To(ContainSubstring("- Run: " + siRunURL + "\n"))
		Expect(body).To(ContainSubstring("- Head commit: " + siCommit + "\n"))
		Expect(body).To(ContainSubstring("- Red nights in a row: 1\n"))
		Expect(body).To(ContainSubstring("Failed specs (2, from `stories-junit.xml`):\n" +
			"- `[It] the run-1 stories S2. puts every new MCP tool in the ask tier [stories]`\n" +
			"- `[It] the run-1 stories S4. cancels a run mid-turn [stories]`\n"))
		Expect(body).NotTo(ContainSubstring("S1."))
		Expect(body).NotTo(ContainSubstring("S3."))
		Expect(r.out).To(Equal("opened https://github.com/o/r/issues/7\n"))
	})

	It("comments on the open issue for a red pass and counts one more red night in its title", func() {
		r := runStoriesIssue(map[string]string{
			"STORIES_OUT": redOut(storiesJUnit),
			"FAKE_OPEN":   `[{"number":42,"title":"Story suite red on main: 2 red nights"}]`,
		})
		Expect(r.code).To(Equal(0), r.err)
		Expect(r.calls).To(HaveLen(3))
		// The title first: a comment that fails then leaves no red night out of the count.
		Expect(r.calls[1]).To(Equal("issue edit 42 --title Story suite red on main: 3 red nights"))
		Expect(r.calls[2]).To(HavePrefix("issue comment 42 --body "))
		Expect(r.bodies[0]).To(ContainSubstring("- Red nights in a row: 3\n"))
		Expect(r.bodies[0]).To(ContainSubstring(siRunURL))
		Expect(r.bodies[0]).To(ContainSubstring("S4. cancels a run mid-turn"))
		Expect(strings.Join(r.calls, "\n")).NotTo(ContainSubstring("issue create"))
	})

	It("counts from 1 when a person changed the title of the open issue", func() {
		r := runStoriesIssue(map[string]string{
			"STORIES_OUT": redOut(storiesJUnit),
			"FAKE_OPEN":   `[{"number":42,"title":"stories are flaky"}]`,
		})
		Expect(r.code).To(Equal(0), r.err)
		Expect(r.calls[1]).To(Equal("issue edit 42 --title Story suite red on main: 2 red nights"))
		Expect(r.err).To(ContainSubstring("has no red-night count"))
	})

	It("closes the open issue on a green pass with a comment that names the run", func() {
		r := runStoriesIssue(map[string]string{
			"STORIES_OUT": greenOut(),
			"FAKE_OPEN":   `[{"number":42,"title":"Story suite red on main: 3 red nights"}]`,
		})
		Expect(r.code).To(Equal(0), r.err)
		Expect(r.calls).To(HaveLen(2))
		Expect(r.calls[1]).To(HavePrefix("issue close 42 --reason completed --comment "))
		Expect(r.bodies[0]).To(Equal("The story suite passed on main at " + siCommit + " (run: " + siRunURL + ") after 3 red nights. This closes the issue."))
		Expect(r.out).To(Equal("closed #42\n"))
	})

	It("writes nothing on a green pass with no open issue", func() {
		r := runStoriesIssue(map[string]string{"STORIES_OUT": greenOut()})
		Expect(r.code).To(Equal(0), r.err)
		Expect(r.calls).To(Equal([]string{listCall}))
	})

	It("calls no gh when the story suite did not run", func() {
		for _, v := range []string{"", storiesOut(""), filepath.Join(GinkgoT().TempDir(), "no-artifact")} {
			r := runStoriesIssue(map[string]string{"STORIES_OUT": v})
			Expect(r.code).To(Equal(0), r.err)
			Expect(r.calls).To(BeEmpty())
			Expect(r.out).To(Equal("no story result: the story suite did not run, or its result could not be downloaded; nothing to do\n"))
		}
	})

	It("refuses an unknown argument", func() {
		Expect(runStoriesIssue(map[string]string{"STORIES_OUT": redOut("")}, "--force").code).To(Equal(2))
	})

	It("fails when gh cannot list the issues, and opens nothing", func() {
		r := runStoriesIssue(map[string]string{"STORIES_OUT": redOut(""), "FAKE_OPEN": "not json"})
		Expect(r.code).To(Equal(1))
		Expect(r.calls).To(Equal([]string{listCall}))
	})

	// The verdict comes from the files the quickstart job left (#1926 review): run.sh writes stories-red for an
	// advisory red pass and stories-green for a passed suite; a report with no marker is a blocking pass that failed.
	DescribeTable("reads the verdict from the quickstart job's files",
		func(out func() string, want string) {
			r := runStoriesIssue(map[string]string{"STORIES_OUT": out(), "FAKE_OPEN": `[{"number":42,"title":"Story suite red on main: 1 red night"}]`})
			Expect(r.code).To(Equal(0), r.err)
			switch want {
			case "red":
				Expect(r.calls).To(HaveLen(3))
				Expect(r.calls[2]).To(HavePrefix("issue comment 42 "))
			case "green":
				Expect(r.calls).To(HaveLen(2))
				Expect(r.calls[1]).To(HavePrefix("issue close 42 "))
			case "none":
				Expect(r.calls).To(BeEmpty())
			}
		},
		Entry("a red marker is red", func() string { return redOut(storiesJUnit) }, "red"),
		Entry("a green marker and a report is green", greenOut, "green"),
		Entry("a report and no marker is red (a blocking pass that failed)", func() string { return storiesOut(storiesJUnit) }, "red"),
		Entry("nothing is none: no gh call", func() string { return storiesOut("") }, "none"),
	)

	It("writes nothing on a re-run of a night (run attempt 2): it would count the night twice or close out of order", func() {
		for _, out := range []string{redOut(storiesJUnit), greenOut()} {
			r := runStoriesIssue(map[string]string{
				"STORIES_OUT": out, "GITHUB_RUN_ATTEMPT": "2",
				"FAKE_OPEN": `[{"number":42,"title":"Story suite red on main: 1 red night"}]`,
			})
			Expect(r.code).To(Equal(0), r.err)
			Expect(r.calls).To(Equal([]string{listCall}))
			Expect(r.out).To(HavePrefix("run attempt 2: a re-run writes nothing; what the first attempt did stands\n"))
		}
	})

	Describe("--dry-run", func() {
		It("prints the issue it would open and writes nothing", func() {
			r := runStoriesIssue(map[string]string{"STORIES_OUT": redOut(storiesJUnit)}, "--dry-run")
			Expect(r.code).To(Equal(0), r.err)
			Expect(r.calls).To(Equal([]string{listCall}))
			Expect(r.out).To(HavePrefix("--- would open an issue (label stories-red) ---\nStory suite red on main: 1 red night\n"))
			Expect(r.out).To(ContainSubstring("- Run: " + siRunURL))
			Expect(r.out).To(ContainSubstring("S2. puts every new MCP tool"))
		})

		It("prints the comment for an open issue", func() {
			r := runStoriesIssue(map[string]string{
				"STORIES_OUT": redOut(storiesJUnit),
				"FAKE_OPEN":   `[{"number":42,"title":"Story suite red on main: 1 red night"}]`,
			}, "--dry-run")
			Expect(r.code).To(Equal(0), r.err)
			Expect(r.calls).To(Equal([]string{listCall}))
			Expect(r.out).To(HavePrefix(`would comment on #42 and set its title to "Story suite red on main: 2 red nights":`))
		})

		It("on a green pass prints the close and the issue a red pass would open", func() {
			r := runStoriesIssue(map[string]string{
				"STORIES_OUT": greenOut(), "FAKE_OPEN": `[{"number":42,"title":"Story suite red on main: 1 red night"}]`,
			}, "--dry-run")
			Expect(r.code).To(Equal(0), r.err)
			Expect(r.calls).To(Equal([]string{listCall}))
			Expect(r.out).To(ContainSubstring("would close #42 with the comment:\nThe story suite passed on main at " + siCommit))
			Expect(r.out).To(ContainSubstring("after 1 red night."))
			Expect(r.out).To(ContainSubstring("--- a red pass would open (label stories-red) ---\nStory suite red on main: 1 red night\n"))
		})
	})

	Describe("untrusted text", func() {
		It("cleans, cuts and caps the spec names", func() {
			var cases strings.Builder
			cases.WriteString(`<testcase name="[It] S1. a ` + "`code`" + ` name&#10;- [x] @someone #1 &#x200B;end" status="failed"><failure/></testcase>`)
			cases.WriteString(`<testcase name="[It] ` + strings.Repeat("x", 300) + `" status="failed"><failure/></testcase>`)
			for i := range 23 {
				fmt.Fprintf(&cases, `<testcase name="[It] spec %d" status="failed"><failure/></testcase>`, i)
			}
			r := runStoriesIssue(map[string]string{
				"STORIES_OUT": redOut(`<testsuites><testsuite>` + cases.String() + `</testsuite></testsuites>`),
			}, "--dry-run")
			Expect(r.code).To(Equal(0), r.err)
			Expect(r.out).To(ContainSubstring("Failed specs (25, from `stories-junit.xml`):\n"))
			Expect(r.out).To(ContainSubstring("- `[It] S1. a 'code' name - [x] @someone #1 end`\n"))
			Expect(r.out).To(ContainSubstring("- `[It] " + strings.Repeat("x", 195) + "...`\n"))
			Expect(r.out).To(ContainSubstring("- `[It] spec 17`\n- and 5 more\n"))
			Expect(r.out).NotTo(ContainSubstring("spec 18"))
		})

		It("puts no run URL or commit that does not look like one into the issue", func() {
			r := runStoriesIssue(map[string]string{
				"STORIES_OUT":    redOut(storiesJUnit),
				"GITHUB_RUN_URL": "https://x.invalid/a b\n@team", "STORIES_COMMIT": "main; rm -rf",
			}, "--dry-run")
			Expect(r.code).To(Equal(0), r.err)
			Expect(r.out).To(ContainSubstring("- Run: unknown\n- Head commit: unknown\n"))
		})

		It("says so when the report is missing or broken", func() {
			for _, p := range []string{redOut(""), redOut("<testsuites><testsuite>")} {
				r := runStoriesIssue(map[string]string{"STORIES_OUT": p}, "--dry-run")
				Expect(r.code).To(Equal(0), r.err)
				Expect(r.out).To(ContainSubstring("Failed specs: the report `stories-junit.xml` is missing or cannot be read"))
			}
		})

		It("says so when the report names no failed spec", func() {
			r := runStoriesIssue(map[string]string{
				"STORIES_OUT": redOut(`<testsuites><testsuite><testcase name="a"/></testsuite></testsuites>`),
			}, "--dry-run")
			Expect(r.out).To(ContainSubstring("Failed specs: the report names no failed spec."))
		})
	})
})
