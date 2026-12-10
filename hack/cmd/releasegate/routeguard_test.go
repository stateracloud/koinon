// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strconv"
	"strings"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// ghScript answers a child by its command line. A key holds the answers in order; the last one repeats.
// The answer "!fail" fails the call, "!exit N" ends it with exit code N. Every call is recorded; a command with no key fails, except `gh issue
// create`, `gh issue comment` and `gh issue edit`, which succeed.
type ghScript struct {
	mu      sync.Mutex // the bisect reads its runs in parallel
	answers map[string][]string
	seen    map[string]int
	calls   []cmdSpec
}

func newGhScript(answers map[string]string) *ghScript {
	s := &ghScript{answers: map[string][]string{}, seen: map[string]int{}}
	for k, v := range answers {
		s.answers[k] = []string{v}
	}
	return s
}

func (s *ghScript) run(_ context.Context, spec cmdSpec) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, spec)
	key := spec.name + " " + strings.Join(spec.args, " ")
	if spec.stdin != "" {
		key += " <<" + spec.stdin
	}
	list, ok := s.answers[key]
	if !ok && len(spec.args) > 1 && spec.args[0] == "issue" && (spec.args[1] == "create" || spec.args[1] == "comment" || spec.args[1] == "edit") {
		return nil, nil // opening or commenting works unless a key says otherwise
	}
	if !ok {
		return nil, errors.New("not served: " + key)
	}
	i := min(s.seen[key], len(list)-1)
	s.seen[key]++
	if list[i] == "!fail" {
		return nil, errors.New("served a failure")
	}
	if code, ok := strings.CutPrefix(list[i], "!exit "); ok {
		n, _ := strconv.Atoi(code)
		return nil, exitErr(n)
	}
	if spec.out != nil { // the child writes to its own stdout, as execRun lets it
		_, _ = io.WriteString(spec.out, list[i])
		return nil, nil
	}
	return []byte(list[i]), nil
}

// exitErr is a child's exit code.
type exitErr int

func (e exitErr) Error() string { return "exit status " + strconv.Itoa(int(e)) }
func (e exitErr) ExitCode() int { return int(e) }

// issueCalls are the `gh issue create` and `gh issue comment` calls, one line of arguments each.
func (s *ghScript) issueCalls() []string {
	var out []string
	for _, c := range s.calls {
		if len(c.args) > 1 && c.args[0] == "issue" && c.args[1] != "list" {
			out = append(out, strings.Join(c.args, " "))
		}
	}
	return out
}

const (
	rgSHA     = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	rgCommit  = "gh api repos/o/r/git/commits/" + rgSHA
	rgRuns    = "gh api repos/o/r/actions/workflows/ci.yml/runs?event=merge_group&per_page=30"
	rgJobs    = "gh api --paginate repos/o/r/actions/runs/9/jobs?per_page=100"
	rgPulls   = "gh api repos/o/r/commits/" + rgSHA + "/pulls"
	rgIssues  = `gh issue list --state open --search "route-guard: aaaaaaaaaaaa" in:title --json number`
	rgChecks  = "gh api --paginate repos/o/r/commits/headsha/check-runs?per_page=100"
	rgReq     = "# c\naggregator go\nquick checks\nexternal dco\nadvisory harnesses\n"
	greenJobs = `{"jobs":[{"name":"go","status":"completed","conclusion":"success"},{"name":"quick checks","status":"completed","conclusion":"success"},{"name":"harnesses","status":"completed","conclusion":"failure"}]}`
	queueRun  = `{"workflow_runs":[{"id":9,"head_commit":{"tree_id":"tree1"}}]}`
)

func newRouteGuard(s *ghScript, env map[string]string) (*routeGuard, *bytes.Buffer, *bytes.Buffer, *[]time.Duration) {
	var out, errb bytes.Buffer
	var slept []time.Duration
	r := &routeGuard{
		ctx: context.Background(), getenv: func(k string) string { return env[k] }, run: s.run,
		sleep:    func(_ context.Context, d time.Duration) { slept = append(slept, d) },
		readFile: func(string) ([]byte, error) { return []byte(rgReq), nil },
		root:     func() (string, error) { return "/nowhere", nil },
		stdout:   &out, stderr: &errb,
	}
	return r, &out, &errb, &slept
}

var rgEnv = map[string]string{"SHA": rgSHA, "REPO": "o/r", "POLL_MAX": "0", "POLL_SLEEP": "0"}

// rgAnswers is a push with no queue run, merged by pull request 42 that changes no .github/ file.
func rgAnswers() map[string]string {
	return map[string]string{
		rgCommit:                    `{"tree":{"sha":"tree1"},"message":"fix: a thing"}`,
		rgRuns:                      `{"workflow_runs":[]}`,
		rgJobs:                      greenJobs,
		rgPulls:                     `[{"number":42}]`,
		"gh api repos/o/r/pulls/42": `{"head":{"sha":"headsha"}}`,
		"gh api --paginate repos/o/r/pulls/42/files": `[{"filename":"hack/x.sh"}]`,
		rgIssues: `[]`,
		rgChecks: `{"check_runs":[]}`,
	}
}

// issueOf is the one issue create call, as title and body.
func issueOf(s *ghScript) (string, string) {
	for _, c := range s.calls {
		if len(c.args) >= 6 && c.args[0] == "issue" && c.args[1] == "create" {
			return c.args[3], c.args[5]
		}
	}
	return "", ""
}

var _ = Describe("route-guard", func() {
	It("exits 0 and checks nothing when SHA or REPO is not set", func() {
		r, out, errb, _ := newRouteGuard(newGhScript(nil), map[string]string{"REPO": "o/r"})
		Expect(r.main()).To(Equal(0))
		Expect(errb.String()).To(Equal("route-guard: SHA and REPO are required; nothing checked\n"))
		Expect(out.String()).To(BeEmpty())
	})

	It("reports nothing for a queue merge whose required jobs passed (an advisory job red)", func() {
		a := rgAnswers()
		a[rgRuns] = queueRun
		s := newGhScript(a)
		r, out, _, _ := newRouteGuard(s, rgEnv)
		Expect(r.main()).To(Equal(0))
		Expect(out.String()).To(Equal("route-guard: " + rgSHA + " came out of the merge queue (every required job passed on a merge_group build of its tree); nothing to report\n"))
		Expect(s.issueCalls()).To(BeEmpty())
	})

	It("polls a run whose required jobs still run, and stops at once on a stop signal without an issue", func() {
		a := rgAnswers()
		a[rgRuns] = queueRun
		s := newGhScript(a)
		s.answers[rgJobs] = []string{`{"jobs":[{"name":"go","status":"in_progress","conclusion":null},{"name":"quick checks","status":"completed","conclusion":"success"}]}`, greenJobs}
		env := map[string]string{"SHA": rgSHA, "REPO": "o/r", "POLL_MAX": "60", "POLL_SLEEP": "20"}
		r, out, _, slept := newRouteGuard(s, env)
		Expect(r.main()).To(Equal(0))
		Expect(*slept).To(Equal([]time.Duration{20 * time.Second}))
		Expect(out.String()).To(ContainSubstring("came out of the merge queue"))

		s = newGhScript(a)
		s.answers[rgJobs] = []string{`{"jobs":[{"name":"go","status":"in_progress","conclusion":null}]}`}
		ctx, cancel := context.WithCancel(context.Background())
		r, out, _, _ = newRouteGuard(s, env)
		r.ctx = ctx
		r.sleep = func(context.Context, time.Duration) { cancel() }
		r.main()
		Expect(s.issueCalls()).To(BeEmpty())
		Expect(out.String()).To(BeEmpty())
		Expect(s.seen[rgJobs]).To(Equal(1), "no read after the stop")
	})

	// #1641: GitHub listed no pull request for the merge commit of #1640 right after the merge.
	It("counts the merge commit of a merged pull request as reached through that pull request", func() {
		a := rgAnswers()
		a[rgPulls] = `[]`
		a[rgCommit] = `{"tree":{"sha":"tree1"},"message":"Merge pull request #1640 from o/fix/1639-x\n\nfix: the title"}`
		a["gh api repos/o/r/pulls/1640"] = `{"merged_at":"2026-12-02T18:32:58Z","merge_commit_sha":"` + rgSHA + `","head":{"sha":"headsha"}}`
		a["gh api --paginate repos/o/r/pulls/1640/files"] = `[{"filename":"hack/x.sh"}]`
		s := newGhScript(a)
		r, out, _, _ := newRouteGuard(s, rgEnv)
		Expect(r.main()).To(Equal(0))
		title, body := issueOf(s)
		Expect(title).To(Equal("route-guard: aaaaaaaaaaaa reached main without a merge queue build"))
		Expect(body).To(ContainSubstring("\n- Pull request: #1640\n"))
		Expect(body).NotTo(ContainSubstring("no pull request is associated"))
		Expect(body).NotTo(ContainSubstring("a real hit"))
		Expect(out.String()).To(Equal("route-guard: route-guard: aaaaaaaaaaaa reached main without a merge queue build (break-glass)\n"))
	})

	DescribeTable("a merge message is not enough: the pull request must be merged with this very commit",
		func(pull string, wantTitle string) {
			a := rgAnswers()
			a[rgPulls] = `[]`
			a[rgCommit] = `{"tree":{"sha":"tree1"},"message":"Merge pull request #7 from o/b"}`
			a["gh api repos/o/r/pulls/7"] = pull
			s := newGhScript(a)
			r, _, _, _ := newRouteGuard(s, rgEnv)
			Expect(r.main()).To(Equal(0))
			title, _ := issueOf(s)
			Expect(title).To(Equal(wantTitle))
		},
		Entry("another merge commit", `{"merged_at":"2026-12-02T18:32:58Z","merge_commit_sha":"bbbb"}`, "route-guard: aaaaaaaaaaaa reached main by a direct push"),
		Entry("not merged", `{"merged_at":null,"merge_commit_sha":"`+rgSHA+`"}`, "route-guard: aaaaaaaaaaaa reached main by a direct push"),
		Entry("unreadable", `!fail`, "route-guard: aaaaaaaaaaaa could not verify the route to main"),
		Entry("a merge_commit_sha that is an object", `{"merged_at":"x","merge_commit_sha":{"a":1}}`, "route-guard: aaaaaaaaaaaa could not verify the route to main"),
	)

	It("follows only a merge subject on the first line, not the same words later in the message", func() {
		a := rgAnswers()
		a[rgPulls] = `[]`
		a[rgCommit] = `{"tree":{"sha":"tree1"},"message":"fix: x\n\nMerge pull request #7 from o/b"}`
		a["gh api repos/o/r/pulls/7"] = `{"merged_at":"2026-12-02T18:32:58Z","merge_commit_sha":"` + rgSHA + `","head":{"sha":"headsha"}}`
		a["gh api --paginate repos/o/r/pulls/7/files"] = `[{"filename":"hack/x.sh"}]`
		s := newGhScript(a)
		r, _, _, _ := newRouteGuard(s, rgEnv)
		Expect(r.main()).To(Equal(0))
		title, _ := issueOf(s)
		Expect(title).To(Equal("route-guard: aaaaaaaaaaaa reached main by a direct push"))
	})

	// #1676: the bash form wrote "#16751675".
	It("names the pull request once in the issue", func() {
		a := rgAnswers()
		a[rgPulls] = `[{"number":1675}]`
		a["gh api repos/o/r/pulls/1675"] = `{"head":{"sha":"headsha"}}`
		a["gh api --paginate repos/o/r/pulls/1675/files"] = `[{"filename":"internal/x.go"}]`
		s := newGhScript(a)
		r, _, _, _ := newRouteGuard(s, rgEnv)
		Expect(r.main()).To(Equal(0))
		_, body := issueOf(s)
		Expect(body).To(ContainSubstring("\n- Pull request: #1675\n"))
	})

	It("comments on the open issue of the same sha instead of opening a second one", func() {
		a := rgAnswers()
		a[rgIssues] = `[{"number":77}]`
		s := newGhScript(a)
		r, out, _, _ := newRouteGuard(s, rgEnv)
		Expect(r.main()).To(Equal(0))
		Expect(s.issueCalls()).To(HaveLen(1))
		Expect(s.issueCalls()[0]).To(HavePrefix("issue comment 77 --body Seen again for the same sha. no merge_group ci run"))
		Expect(out.String()).To(Equal("route-guard: commented on issue #77\n"))
	})

	// Fail closed (#1693 review): where jq failed on any item of an answer (and so the gh call), the Go
	// form fails too, also after an item that already decided.
	DescribeTable("malformed answers make the verdict 'could not verify'",
		func(key, answer string, github bool, wantUnknown bool) {
			a := rgAnswers()
			a[rgRuns] = `{"workflow_runs":[{"id":8,"head_commit":{"tree_id":"other"}}]}`
			if github {
				a["gh api --paginate repos/o/r/pulls/42/files"] = `[{"filename":".github/workflows/ci.yml"}]`
				a[rgChecks] = `{"check_runs":[{"id":1,"name":"go","status":"completed","conclusion":"success","app":{"id":15368}},{"id":2,"name":"quick checks","status":"completed","conclusion":"success","app":{"id":15368}},{"id":3,"name":"dco","status":"completed","conclusion":"success","app":{"id":15368}}]}`
			}
			a[key] = answer
			s := newGhScript(a)
			r, out, _, _ := newRouteGuard(s, rgEnv)
			Expect(r.main()).To(Equal(0))
			title, _ := issueOf(s)
			if wantUnknown {
				Expect(title).To(Equal("route-guard: aaaaaaaaaaaa could not verify the route to main"))
			} else {
				Expect(title).NotTo(Equal("route-guard: aaaaaaaaaaaa could not verify the route to main"))
				Expect(title + out.String()).NotTo(BeEmpty())
			}
		},
		Entry("control: runs", rgRuns, `{"workflow_runs":[{"id":8,"head_commit":{"tree_id":"other"}},{"id":10,"head_commit":null}]}`, false, false),
		Entry("a later run that is a string", rgRuns, `{"workflow_runs":[{"id":8,"head_commit":{"tree_id":"other"}},"x"]}`, false, true),
		Entry("a later run whose head_commit is a number", rgRuns, `{"workflow_runs":[{"id":8,"head_commit":{"tree_id":"other"}},{"id":10,"head_commit":5}]}`, false, true),
		Entry("a matching run whose id is an object (its jobs cannot be read)", rgRuns, `{"workflow_runs":[{"id":{"a":1},"head_commit":{"tree_id":"tree1"}}]}`, false, true),
		Entry("control: a queue run", rgRuns, queueRun, false, false),
		Entry("pulls that is an object", rgPulls, `{"number":42}`, false, true),
		Entry("a file after the first that is a number", "gh api --paginate repos/o/r/pulls/42/files", `[{"filename":"hack/x.sh"},5]`, false, true),
		Entry("control: checks of a .github pull request", rgChecks, `{"check_runs":[{"id":1,"name":"go","status":"completed","conclusion":"success","app":{"id":15368}},{"id":2,"name":"quick checks","status":"completed","conclusion":"success","app":{"id":15368}},{"id":3,"name":"dco","status":"completed","conclusion":"success","app":{"id":15368}},{"id":4,"name":{"a":1},"status":"completed","app":{"id":99}}]}`, true, false),
		Entry("a later Actions check whose name is an object", rgChecks, `{"check_runs":[{"id":1,"name":"go","status":"completed","conclusion":"success","app":{"id":15368}},{"id":2,"name":"quick checks","status":"completed","conclusion":"success","app":{"id":15368}},{"id":3,"name":"dco","status":"completed","conclusion":"success","app":{"id":15368}},{"id":4,"name":{"a":1},"status":"completed","app":{"id":15368}}]}`, true, true),
		Entry("a later check whose app is a string", rgChecks, `{"check_runs":[{"id":1,"name":"go","status":"completed","conclusion":"success","app":{"id":15368}},{"id":2,"name":"quick checks","status":"completed","conclusion":"success","app":{"id":15368}},{"id":3,"name":"dco","status":"completed","conclusion":"success","app":{"id":15368}},{"id":4,"name":"x","app":"y"}]}`, true, true),
	)

	It("reads a job that breaks the schema after the green ones as 'could not verify'", func() {
		a := rgAnswers()
		a[rgRuns] = queueRun
		a[rgJobs] = `{"jobs":[{"name":"go","status":"completed","conclusion":"success"},{"name":"quick checks","status":"completed","conclusion":"success"},"x"]}`
		s := newGhScript(a)
		r, _, _, _ := newRouteGuard(s, rgEnv)
		Expect(r.main()).To(Equal(0))
		title, _ := issueOf(s)
		Expect(title).To(Equal("route-guard: aaaaaaaaaaaa could not verify the route to main"))
	})

	It("takes the newest check run (highest id) of a name, and only from the Actions app", func() {
		a := rgAnswers()
		a["gh api --paginate repos/o/r/pulls/42/files"] = `[{"filename":".github/workflows/ci.yml"}]`
		a[rgChecks] = `{"check_runs":[{"id":7,"name":"go","status":"completed","conclusion":"failure","app":{"id":15368}},{"id":1,"name":"go","status":"completed","conclusion":"success","app":{"id":15368}},{"id":2,"name":"quick checks","status":"completed","conclusion":"success","app":{"id":15368}},{"id":3,"name":"dco","status":"completed","conclusion":"success","app":{"id":15368}},{"id":9,"name":"go","status":"completed","conclusion":"success","app":{"id":99}}]}`
		s := newGhScript(a)
		r, _, _, _ := newRouteGuard(s, rgEnv)
		Expect(r.main()).To(Equal(0))
		title, body := issueOf(s)
		Expect(title).To(Equal("route-guard: aaaaaaaaaaaa reached main without a merge queue build"))
		Expect(body).To(ContainSubstring("check 'go' was not green on the head of PR #42 (failure)"))

		a[rgChecks] = `{"check_runs":[{"id":1,"name":"go","status":"completed","conclusion":"failure","app":{"id":15368}},{"id":7,"name":"go","status":"completed","conclusion":"success","app":{"id":15368}},{"id":2,"name":"quick checks","status":"completed","conclusion":"skipped","app":{"id":15368}},{"id":3,"name":"dco","status":"completed","conclusion":"success","app":{"id":15368}}]}`
		s = newGhScript(a)
		r, out, _, _ := newRouteGuard(s, rgEnv)
		Expect(r.main()).To(Equal(0))
		Expect(s.issueCalls()).To(BeEmpty())
		Expect(out.String()).To(Equal("route-guard: " + rgSHA + " is the --admin merge of .github PR #42 with every required check green on its head; expected route, nothing to report\n"))
	})

	It("reads the required jobs from hack/ci-required.txt under the module root by default", func() {
		a := rgAnswers()
		a[rgRuns] = queueRun
		s := newGhScript(a)
		r, out, _, _ := newRouteGuard(s, rgEnv)
		var read string
		r.readFile = func(p string) ([]byte, error) { read = p; return []byte(rgReq), nil }
		Expect(r.main()).To(Equal(0))
		Expect(read).To(Equal("/nowhere/hack/ci-required.txt"))
		Expect(out.String()).To(ContainSubstring("came out of the merge queue"))
	})
})
