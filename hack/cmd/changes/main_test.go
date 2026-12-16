// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/testing/gitenv"
)

func TestChanges(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "changes")
}

// fakeRunner answers git and go from the recorded build graphs, and gh from a table keyed by the
// first API path or subcommand words. Anything else fails, as an unknown command would.
type fakeRunner struct {
	graphs map[string]string // harnesses, chartsmoke, e2e: newline-separated repo-relative dirs
	gh     map[string]string // a substring of the joined gh arguments -> its stdout
	fail   map[string]string // the same, but the command also fails (gh api writes an HTTP error body to stdout)
	exit1  map[string]string // the same, but the command exits 1 (a rule script's "not needed")
	calls  []string
}

const fakeRoot = "/repo"

func absDirs(dirs string) string {
	var b strings.Builder
	for _, d := range strings.Split(strings.TrimRight(dirs, "\n"), "\n") {
		b.WriteString(fakeRoot + "/" + d + "\n")
	}
	b.WriteString("\n/other/module/pkg\n") // a dependency outside the checkout is dropped
	return b.String()
}

func (f *fakeRunner) run(c cmd) ([]byte, error) {
	all := c.name + " " + strings.Join(c.args, " ")
	f.calls = append(f.calls, all)
	switch {
	case all == "git rev-parse --show-toplevel":
		return []byte(fakeRoot + "\n"), nil
	case c.name == "go" && strings.Contains(all, "./test/harnesses/..."):
		return []byte(absDirs(f.graphs["harnesses"])), nil
	case c.name == "go" && strings.Contains(all, "./test/chartsmoke/..."):
		return []byte(absDirs(f.graphs["chartsmoke"])), nil
	case c.name == "go" && strings.Contains(all, "./test/e2e"):
		return nil, nil
	case c.name == "go" && contains(c.env, "CGO_ENABLED=0"):
		return []byte(absDirs(f.graphs["e2e"])), nil
	case c.name == "go": // the chartsmoke binaries: already in the recorded graph
		return nil, nil
	}
	for k, v := range f.fail {
		if strings.Contains(all, k) {
			return []byte(v), errors.New("fake: exit 1")
		}
	}
	for k, v := range f.exit1 {
		if strings.Contains(all, k) {
			// A real exit status 1, so exitCode reads it as the script's "not needed".
			return []byte(v), exec.CommandContext(context.Background(), "sh", "-c", "exit 1").Run()
		}
	}
	for k, v := range f.gh {
		if strings.Contains(all, k) {
			return []byte(v), nil
		}
	}
	return nil, errors.New("fake: unexpected " + all)
}

func newApp(env map[string]string, stdin string, r runner) (*app, *bytes.Buffer) {
	var out bytes.Buffer
	return &app{
		getenv: func(k string) (string, bool) { v, ok := env[k]; return v, ok },
		stdin:  strings.NewReader(stdin), stdout: &out, stderr: GinkgoWriter, r: r,
	}, &out
}

// recorded is one call of the bash tests, with the bash script's answer. The parity harness that
// recorded them was removed with the bash scripts; the cases and testdata/paths.rules are a frozen record.
type recorded struct {
	Sub            string   `json:"sub"`
	Args           []string `json:"args"`
	Stdin          string   `json:"stdin"`
	Harnesses      *string  `json:"harnesses"`
	Chartsmoke     *string  `json:"chartsmoke"`
	IgnorePlumbing string   `json:"ignore_plumbing"`
	RC             int      `json:"rc"`
	Out            string   `json:"out"`
}

func readFile(name string) string {
	b, err := os.ReadFile(filepath.Join("testdata", name))
	Expect(err).NotTo(HaveOccurred())
	return string(b)
}

func loadCases() []recorded {
	f, err := os.Open("testdata/cases.jsonl")
	if err != nil {
		panic(err)
	}
	defer func() { _ = f.Close() }()
	var cs []recorded
	sc := bufio.NewScanner(f)
	sc.Buffer(nil, 16<<20)
	for sc.Scan() {
		var c recorded
		if err := json.Unmarshal(sc.Bytes(), &c); err != nil {
			panic(err)
		}
		cs = append(cs, c)
	}
	return cs
}

var _ = Describe("the cases of the bash tests", func() {
	// Expected values are the bash scripts' own answers, recorded (by the parity harness that was removed
	// with the scripts) against testdata/paths.rules and the build graphs of the same run. A frozen record:
	// a new case goes into a spec of its own.
	cases := loadCases()
	It("has the recorded cases", func() {
		Expect(len(cases)).To(BeNumerically(">", 400))
	})
	graphs := func() map[string]string {
		return map[string]string{"harnesses": readFile("harnesses.dirs"), "chartsmoke": readFile("chartsmoke.dirs"), "e2e": readFile("e2e.dirs")}
	}
	for i, c := range cases {
		name := strings.TrimSpace(c.Sub + " " + strings.Join(c.Args, " ") + " <- " + strings.ReplaceAll(strings.TrimRight(c.Stdin, "\n"), "\n", ","))
		It(name, func() {
			g := graphs()
			env := map[string]string{"HACK_PATHS_RULES": "testdata/paths.rules"}
			set := func(k string, v *string) {
				if v == nil {
					return
				}
				switch *v {
				case "@harnesses.dirs@":
					env[k] = strings.TrimRight(g["harnesses"], "\n")
				case "@chartsmoke.dirs@":
					env[k] = strings.TrimRight(g["chartsmoke"], "\n")
				default:
					env[k] = *v
				}
			}
			set("CI_CHANGES_HARNESSES_DIRS", c.Harnesses)
			set("CI_CHANGES_CHARTSMOKE_DIRS", c.Chartsmoke)
			if c.IgnorePlumbing != "" {
				env["CI_CHANGES_IGNORE_PLUMBING"] = c.IgnorePlumbing
			}
			a, out := newApp(env, c.Stdin, &fakeRunner{graphs: g})
			rc := run(append([]string{"--root", fakeRoot, c.Sub}, c.Args...), a)
			Expect(rc).To(Equal(c.RC), "case %d", i)
			Expect(out.String()).To(Equal(c.Out), "case %d", i)
		})
	}
})

// isolatedGit runs the tool's commands as execRunner does, with the environment of gitenv.Env added
// (the added entries win over the process environment).
type isolatedGit struct{ home string }

func (r isolatedGit) run(c cmd) ([]byte, error) {
	c.env = append(c.env, gitenv.Env(r.home)...)
	return execRunner{}.run(c)
}

var _ = Describe("the changed files from git", func() {
	It("lists a path with a non-ASCII name as it is, not quoted", func() {
		if _, err := exec.LookPath("git"); err != nil {
			Skip("git not installed")
		}
		dir, home := GinkgoT().TempDir(), GinkgoT().TempDir()
		g := func(args ...string) {
			c := gitenv.Command(context.Background(), home, dir, append([]string{"-c", "user.name=t", "-c", "user.email=t@example.invalid", "-c", "commit.gpgsign=false"}, args...)...)
			out, err := c.CombinedOutput()
			Expect(err).NotTo(HaveOccurred(), string(out))
		}
		g("init", "-q", "-b", "main")
		Expect(os.WriteFile(filepath.Join(dir, "a.txt"), []byte("a\n"), 0o600)).To(Succeed())
		g("add", "-A")
		g("commit", "-q", "-m", "base")
		Expect(os.MkdirAll(filepath.Join(dir, "cmd", "koinon-api"), 0o750)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(dir, "cmd", "koinon-api", "é.go"), []byte("package main\n"), 0o600)).To(Succeed())
		g("add", "-A")
		g("commit", "-q", "-m", "change")
		// The tool's own git calls get the isolated environment too, so no person's or runner's
		// core.quotePath setting decides the result.
		a, _ := newApp(map[string]string{}, "", isolatedGit{home: home})
		files, err := a.changedFiles(dir, "HEAD~1", false)
		Expect(err).NotTo(HaveOccurred())
		Expect(files).To(Equal("cmd/koinon-api/é.go"))
	})
})

var _ = Describe("ci", func() {
	It("runs every job with no base ref (a push to main)", func() {
		a, out := newApp(map[string]string{"HACK_PATHS_RULES": "testdata/paths.rules"}, "", &fakeRunner{})
		Expect(run([]string{"ci"}, a)).To(Equal(0))
		Expect(strings.Count(out.String(), "=true\n")).To(Equal(13))
		Expect(out.String()).NotTo(ContainSubstring("=false"))
	})
	It("fails with exit 2 on a rules file it cannot read", func() {
		a, _ := newApp(map[string]string{"HACK_PATHS_RULES": "testdata/missing.rules"}, "x\n", &fakeRunner{})
		Expect(run([]string{"ci", "--stdin"}, a)).To(Equal(2))
	})
	It("fails with exit 1 when the graph lacks its own suite", func() {
		a, _ := newApp(map[string]string{"CI_CHANGES_HARNESSES_DIRS": "internal/execution"}, "", &fakeRunner{})
		Expect(run([]string{"ci", "--harnesses-dirs"}, a)).To(Equal(1))
	})
	It("runs a graph job when go list fails (fail closed)", func() {
		a, out := newApp(map[string]string{"HACK_PATHS_RULES": "testdata/paths.rules", "CI_CHANGES_CHARTSMOKE_DIRS": "test/chartsmoke"}, "docs/x.md\n", failingGo{})
		Expect(run([]string{"ci", "--stdin"}, a)).To(Equal(0))
		Expect(out.String()).To(ContainSubstring("harnesses=true\n"))
		Expect(out.String()).To(ContainSubstring("chartsmoke=false\n"))
	})
	It("diffs from the merge base without rename detection", func() {
		f := &fakeRunner{gh: map[string]string{"git merge-base main HEAD": "mb\n", "git -c core.quotePath=false diff --name-only --no-renames mb HEAD": "docs/x.md\n"}}
		a, out := newApp(map[string]string{"HACK_PATHS_RULES": "testdata/paths.rules", "CI_CHANGES_HARNESSES_DIRS": "test/harnesses", "CI_CHANGES_CHARTSMOKE_DIRS": "test/chartsmoke"}, "", f)
		Expect(run([]string{"ci", "main"}, a)).To(Equal(0))
		Expect(out.String()).To(ContainSubstring("go=false\n"))
	})
	It("exits 2 without a merge base", func() {
		a, _ := newApp(map[string]string{"HACK_PATHS_RULES": "testdata/paths.rules"}, "", &fakeRunner{})
		Expect(run([]string{"ci", "nobase"}, a)).To(Equal(2))
	})
})

var _ = Describe("scripts", func() {
	const rules = "everything ci ^(ci\\.yml|hack/paths\\.rules)$\neverything - ^go\\.mod$\njob go .\n" +
		"script-check - inputs=hack/a-test.sh,hack/a.sh hack/a-test.sh\n" +
		"script-check - inputs=guard go tool x lint\n" +
		"script-skip - inputs=hack/slow.sh,docs/ hack/slow-test.sh\n"
	every := "scripts_steps=,go tool x lint,hack/a-test.sh,hack/slow-test.sh,\n"
	withA := "scripts_steps=,go tool x lint,hack/a-test.sh,\n"
	var env map[string]string
	BeforeEach(func() {
		f := filepath.Join(GinkgoT().TempDir(), "paths.rules")
		Expect(os.WriteFile(f, []byte(rules), 0o600)).To(Succeed())
		env = map[string]string{"HACK_PATHS_RULES": f}
	})

	DescribeTable("prints the steps a change selects, as a comma list with a comma at both ends",
		func(stdin, want string) {
			a, out := newApp(env, stdin, &fakeRunner{})
			Expect(run([]string{"scripts", "--stdin"}, a)).To(Equal(0))
			Expect(out.String()).To(Equal(want))
		},
		Entry("an input of a step", "hack/a.sh\n", withA),
		Entry("an input of a skip line", "docs/x.md\n", "scripts_steps=,go tool x lint,hack/slow-test.sh,\n"),
		Entry("no input hit: the guards only", "web/src/a.ts\n", "scripts_steps=,go tool x lint,\n"),
		Entry("the rules file: every step", "web/src/a.ts\nhack/paths.rules\n", every),
		Entry("no change at all (a diff that failed): every step", "\n", every),
	)

	It("runs every step with no base, or an empty one (a merge group, a push to main)", func() {
		for _, args := range [][]string{{"scripts"}, {"scripts", ""}} {
			a, out := newApp(env, "", &fakeRunner{})
			Expect(run(args, a)).To(Equal(0))
			Expect(out.String()).To(Equal(every))
		}
	})

	It("selects from the diff against the merge base of the pull request", func() {
		f := &fakeRunner{gh: map[string]string{"git merge-base origin/main HEAD": "mb\n", "git -c core.quotePath=false diff --name-only --no-renames mb HEAD": "hack/a.sh\nweb/x.ts\n"}}
		a, out := newApp(env, "", f)
		Expect(run([]string{"scripts", "origin/main"}, a)).To(Equal(0))
		Expect(out.String()).To(Equal(withA))
	})

	It("can ignore the plumbing rule, as ci does", func() {
		env["CI_CHANGES_IGNORE_PLUMBING"] = "1"
		a, out := newApp(env, "ci.yml\n", &fakeRunner{})
		Expect(run([]string{"scripts", "--stdin"}, a)).To(Equal(0))
		Expect(out.String()).To(Equal("scripts_steps=,go tool x lint,\n"))
	})

	It("fails with exit 2, and prints no list, without a rules file or without a merge base", func() {
		a, out := newApp(map[string]string{"HACK_PATHS_RULES": "testdata/missing.rules"}, "x\n", &fakeRunner{})
		Expect(run([]string{"scripts", "--stdin"}, a)).To(Equal(2))
		Expect(out.String()).To(BeEmpty())
		a, out = newApp(env, "", &fakeRunner{})
		Expect(run([]string{"scripts", "nobase"}, a)).To(Equal(2))
		Expect(out.String()).To(BeEmpty())
	})
})

type failingGo struct{}

func (failingGo) run(c cmd) ([]byte, error) { return nil, errors.New("no toolchain") }

var _ = Describe("e2e", func() {
	It("exits 2 when go list fails, so callers run the e2e", func() {
		a, _ := newApp(map[string]string{"HACK_PATHS_RULES": "testdata/paths.rules"}, "docs/x.md\n", gitOnly{})
		Expect(run([]string{"e2e", "--stdin"}, a)).To(Equal(2))
	})
	It("needs no toolchain with --forced-only", func() {
		a, out := newApp(map[string]string{"HACK_PATHS_RULES": "testdata/paths.rules"}, "docs/x.md\n", gitOnly{})
		Expect(run([]string{"e2e", "--stdin", "--forced-only"}, a)).To(Equal(1))
		Expect(out.String()).To(Equal("kind e2e not needed\n"))
	})
	It("rejects an unknown option with exit 2", func() {
		a, _ := newApp(map[string]string{"HACK_PATHS_RULES": "testdata/paths.rules"}, "", gitOnly{})
		Expect(run([]string{"e2e", "--nope"}, a)).To(Equal(2))
	})
	// The case of the removed bash test "copied script without its rules": no rules is never "not needed".
	It("exits 2 on a rules file it cannot read, so callers run the e2e", func() {
		a, _ := newApp(map[string]string{"HACK_PATHS_RULES": "testdata/missing.rules"}, "docs/x.md\n", gitOnly{})
		Expect(run([]string{"e2e", "--stdin", "--forced-only"}, a)).To(Equal(2))
	})
})

type gitOnly struct{}

func (gitOnly) run(c cmd) ([]byte, error) {
	if c.name == "git" {
		return []byte(fakeRoot + "\n"), nil
	}
	return nil, errors.New("no toolchain")
}

var _ = Describe("skip-heavy", func() {
	It("apply switches the heavy jobs off and keeps harnesses for publish", func() {
		a, out := newApp(map[string]string{"SKIP": "true"}, "go=true\nharnesses=true\nnewjob=true\nodd\n\nlast=true", &fakeRunner{})
		Expect(run([]string{"skip-heavy", "apply"}, a)).To(Equal(0))
		Expect(out.String()).To(Equal("go=false\nharnesses=false\nnewjob=true\nodd=odd\nharnesses_publish=true\n"))
	})
	It("apply without SKIP passes the lines through", func() {
		a, out := newApp(map[string]string{}, "go=true\nharnesses=false\n", &fakeRunner{})
		Expect(run([]string{"skip-heavy", "apply"}, a)).To(Equal(0))
		Expect(out.String()).To(Equal("go=true\nharnesses=false\nharnesses_publish=false\n"))
	})
	It("rejects an unknown subcommand with exit 2", func() {
		a, _ := newApp(map[string]string{}, "", &fakeRunner{})
		Expect(run([]string{"skip-heavy", "lab"}, a)).To(Equal(2))
	})
	DescribeTable("decide",
		func(env map[string]string, skip, reason string) {
			a, out := newApp(env, "", &fakeRunner{})
			Expect(run([]string{"skip-heavy", "decide"}, a)).To(Equal(0))
			Expect(out.String()).To(Equal("skip=" + skip + "\nreason=" + reason + "\n"))
		},
		Entry("a draft pull request", map[string]string{"EVENT_NAME": "pull_request", "PR_DRAFT": "true"}, "true", "draft pull request: the heavy jobs run when it is marked ready for review"),
		Entry("an odd draft flag", map[string]string{"EVENT_NAME": "pull_request", "PR_DRAFT": "maybe"}, "false", "no draft flag in the event ('maybe'): running everything"),
		Entry("a push not to main", map[string]string{"EVENT_NAME": "push", "REF": "refs/heads/x", "SHA": "s", "REPO": "o/r"}, "false", "not a push to main: running everything"),
		Entry("a push whose commit cannot be read", map[string]string{"EVENT_NAME": "push", "REF": "refs/heads/main", "SHA": "s", "REPO": "o/r"}, "false", "cannot read s (shallow clone?): running everything"),
		Entry("another event", map[string]string{"EVENT_NAME": "schedule"}, "false", "event 'schedule': running everything"),
	)
	DescribeTable("the last harnesses check run",
		func(tsv, want string) { Expect(lastHarnessesConclusion(tsv)).To(Equal(want)) },
		Entry("the highest id wins", "harnesses\t9\tcompleted\tfailure\nharnesses\t10\tcompleted\tsuccess\ngo\t11\tcompleted\tfailure\n", "success"),
		Entry("a later failed re-run", "harnesses\t10\tcompleted\tsuccess\nharnesses\t12\tcompleted\tfailure\n", "failure"),
		Entry("still running", "harnesses\t10\tin_progress\tnone\n", ""),
		Entry("no harnesses run", "go\t1\tcompleted\tsuccess\n", ""),
	)
})

var _ = Describe("e2e-decide", func() {
	DescribeTable("the label check (jq -e 'index(\"e2e\")')",
		func(text string, want bool) { Expect(hasE2E(text)).To(Equal(want)) },
		Entry("an array with the label", `["bug","e2e"]`, true),
		Entry("an array without it", `["bug","e2e-x"]`, false),
		Entry("empty", ``, false),
		Entry("not JSON", `e2e`, false),
		Entry("null", `null`, false),
		Entry("a string containing it", `"xe2e"`, true),
	)
	run1 := func(env map[string]string, f *fakeRunner) string {
		a, out := newApp(env, "", f)
		Expect(run([]string{"e2e-decide"}, a)).To(Equal(0))
		return out.String()
	}
	It("exits 1 without EVENT", func() {
		a, _ := newApp(map[string]string{}, "", &fakeRunner{})
		Expect(run([]string{"e2e-decide"}, a)).To(Equal(1))
	})
	It("a pull request without the label does not run", func() {
		Expect(run1(map[string]string{"EVENT": "pull_request", "LABELS": `["bug"]`}, &fakeRunner{})).To(HaveSuffix("needed=false\n"))
	})
	It("a pull request labelled after it opened runs", func() {
		f := &fakeRunner{gh: map[string]string{"issues/7/labels": `["e2e"]`}}
		Expect(run1(map[string]string{"EVENT": "pull_request", "PR": "7", "GH_REPO": "o/r"}, f)).To(HaveSuffix("needed=true\n"))
	})
	It("a queue entry whose labels cannot be read runs (fail closed)", func() {
		out := run1(map[string]string{"EVENT": "merge_group", "QUEUE_REF": "refs/heads/gh-readonly-queue/main/pr-12-abc123", "GH_REPO": "o/r", "MG_BASE": "b"}, &fakeRunner{})
		Expect(out).To(Equal("Runs: pull request #12 has the `e2e` label (or its labels could not be read).\nneeded=true\n"))
	})
	It("a queue ref without a number runs", func() {
		out := run1(map[string]string{"EVENT": "merge_group", "QUEUE_REF": "refs/heads/x"}, &fakeRunner{})
		Expect(out).To(HaveSuffix("needed=true\n"))
	})
	It("a rule script that fails runs the e2e", func() {
		f := &fakeRunner{gh: map[string]string{"issues/12/labels": `[]`}}
		env := map[string]string{"EVENT": "merge_group", "QUEUE_REF": "q/pr-12-abc", "GH_REPO": "o/r", "MG_BASE": "b", "NEEDS_E2E": "/nonexistent/needs"}
		Expect(run1(env, f)).To(Equal("::warning::the e2e rule exited 2; running the e2e to be safe\nneeded=true\n"))
	})
	It("a push with no green run on main runs", func() {
		Expect(run1(map[string]string{"EVENT": "push"}, &fakeRunner{})).To(Equal("Runs: no green e2e run on main to compare with.\nneeded=true\n"))
	})
	It("writes the decision to GITHUB_OUTPUT and the hint to the summary", func() {
		dir := GinkgoT().TempDir()
		o, s := filepath.Join(dir, "out"), filepath.Join(dir, "sum")
		run1(map[string]string{"EVENT": "schedule", "GITHUB_OUTPUT": o, "GITHUB_STEP_SUMMARY": s}, &fakeRunner{})
		Expect(os.ReadFile(o)).To(Equal([]byte("needed=true\n")))
		Expect(os.ReadFile(s)).To(Equal([]byte("## Kind e2e\n\nRuns: the nightly run always runs, to catch drift nothing in the tree explains.\n")))
	})
	It("exits 1 when the summary cannot be written", func() {
		a, out := newApp(map[string]string{"EVENT": "schedule", "GITHUB_STEP_SUMMARY": "/nonexistent/dir/sum"}, "", &fakeRunner{})
		Expect(run([]string{"e2e-decide"}, a)).To(Equal(1))
		Expect(out.String()).To(BeEmpty())
	})
})

var _ = Describe("skip-heavy decide on a push to main", func() {
	push := map[string]string{
		"EVENT_NAME": "push", "REF": "refs/heads/main", "SHA": "m", "REPO": "o/r",
		"HACK_PATHS_RULES": "testdata/paths.rules", "CI_CHANGES_HARNESSES_DIRS": "test/harnesses\ninternal/db",
		"CI_CHANGES_CHARTSMOKE_DIRS": "test/chartsmoke",
	}
	queueRuns := "repos/o/r/actions/workflows/ci.yml/runs?event=merge_group&status=success&per_page=30 --jq .workflow_runs[] | select(.conclusion == \"success\" and .head_commit.tree_id == \"t1\") | .head_sha"
	answers := func(extra map[string]string) map[string]string {
		m := map[string]string{"git rev-list --parents -n1 m": "m p1\n", "git rev-parse m^{tree}": "t1\n"}
		for k, v := range extra {
			m[k] = v
		}
		return m
	}
	decide := func(gh map[string]string) string {
		a, out := newApp(push, "", &fakeRunner{gh: gh})
		Expect(run([]string{"skip-heavy", "decide"}, a)).To(Equal(0))
		return out.String()
	}
	It("runs everything for a commit without a parent", func() {
		Expect(decide(map[string]string{"git rev-list --parents -n1 m": "m\n"})).To(Equal("skip=false\nreason=m has no parent: running everything\n"))
	})
	It("runs everything when the tree cannot be read", func() {
		Expect(decide(map[string]string{"git rev-list --parents -n1 m": "m p1\n"})).To(Equal("skip=false\nreason=cannot read the tree of m: running everything\n"))
	})
	It("runs everything when the runs cannot be listed", func() {
		Expect(decide(answers(nil))).To(Equal("skip=false\nreason=cannot list the merge_group runs of ci: running everything\n"))
	})
	It("runs everything without a queue run on the tree", func() {
		Expect(decide(answers(map[string]string{queueRuns: ""}))).To(Equal("skip=false\nreason=no successful merge_group ci run on the tree of m (an admin merge, or a run older than the last 30): running everything\n"))
	})
	It("runs everything when the check runs cannot be read", func() {
		Expect(decide(answers(map[string]string{queueRuns: "q1\nq0\n"}))).To(Equal("skip=false\nreason=cannot read the check runs of the queue commit q1: running everything\n"))
	})
	It("skips when the queue run passed harnesses", func() {
		Expect(decide(answers(map[string]string{queueRuns: "q1\n", "commits/q1/check-runs": "harnesses\t5\tcompleted\tsuccess\n"}))).
			To(Equal("skip=true\nreason=a successful merge_group ci run (commit q1) tested the tree of m\n"))
	})
	It("skips when harnesses did not run but nothing it builds from changed", func() {
		Expect(decide(answers(map[string]string{queueRuns: "q1\n", "commits/q1/check-runs": "", "git -c core.quotePath=false diff --name-only p1 m": "docs/x.md\n"}))).
			To(Equal("skip=true\nreason=a successful merge_group ci run (commit q1) tested the tree of m\n"))
	})
	It("runs everything when harnesses failed and its inputs changed", func() {
		Expect(decide(answers(map[string]string{queueRuns: "q1\n", "commits/q1/check-runs": "harnesses\t5\tcompleted\tfailure\n", "git -c core.quotePath=false diff --name-only p1 m": "internal/db/x.go\n"}))).
			To(Equal("skip=false\nreason=harnesses did not pass on the queue commit q1 (failure) and files it builds from may have changed: running everything\n"))
	})
	It("runs everything when the diff cannot be read", func() {
		Expect(decide(answers(map[string]string{queueRuns: "q1\n", "commits/q1/check-runs": ""}))).
			To(Equal("skip=false\nreason=harnesses did not pass on the queue commit q1 (no completed run) and files it builds from may have changed: running everything\n"))
	})
	It("rejects no subcommand with exit 2", func() {
		a, _ := newApp(map[string]string{}, "", &fakeRunner{})
		Expect(run([]string{"skip-heavy"}, a)).To(Equal(2))
	})
	DescribeTable("ties and odd ids of the check runs",
		func(tsv, want string) { Expect(lastHarnessesConclusion(tsv)).To(Equal(want)) },
		Entry("the same id: the greater line wins", "harnesses\t7\tcompleted\tfailure\nharnesses\t7\tcompleted\tsuccess\n", "success"),
		Entry("the same id, other order", "harnesses\t7\tcompleted\tsuccess\nharnesses\t7\tcompleted\tfailure\n", "success"),
		Entry("a first run with id 0", "harnesses\t0\tcompleted\tfailure\n", "failure"),
		Entry("numeric, not text, order", "harnesses\t100\tcompleted\tsuccess\nharnesses\t99\tcompleted\tfailure\n", "success"),
		Entry("a line without an id", "harnesses\n", ""),
		Entry("a completed run without a conclusion", "harnesses\t1\tcompleted\n", ""),
	)
	DescribeTable("leadingInt reads numbers as sort -n",
		func(s string, want int) { Expect(leadingInt(s)).To(Equal(want)) },
		Entry("a number", "12", 12), Entry("a prefix", "12ab", 12), Entry("none", "ab", 0), Entry("empty", "", 0),
	)
})

var _ = Describe("e2e-decide on a push", func() {
	env := map[string]string{"EVENT": "push", "PUSH_SHA": "pushsha", "GH_REPO": "o/r", "NEEDS_E2E": "needs"}
	mgList := `run list --workflow e2e-kind.yml --event merge_group --status success --limit 20 --json databaseId,headSha --jq .[] | "\(.databaseId) \(.headSha)"`
	covered := `run list --workflow e2e-kind.yml --branch main --status success --limit 30`
	decide := func(gh map[string]string) string {
		a, out := newApp(env, "", &fakeRunner{gh: gh})
		Expect(run([]string{"e2e-decide"}, a)).To(Equal(0))
		return out.String()
	}
	It("does not run when a green queue run tested the same tree", func() {
		out := decide(map[string]string{
			"git/commits/pushsha": "tree0123456789abc\n", mgList: "\n41 mgsha\n", "git/commits/mgsha": "tree0123456789abc\n",
			"actions/runs/41/jobs": "9\n",
		})
		Expect(out).To(Equal("Does not run: the merge queue's e2e run 41 passed on a commit with this commit's tree (tree01234567).\nneeded=false\n"))
	})
	It("compares with the last green run on main when the queue run had another tree", func() {
		out := decide(map[string]string{
			"git/commits/pushsha": "t1\n", mgList: "41 mgsha\n", "git/commits/mgsha": "t2\n", covered: "cov0123456789abcdef\n",
			"needs cov0123456789abcdef": "kind e2e needed; these changed paths matter:\n  x\n",
		})
		Expect(out).To(Equal("Runs: changes since the last green e2e on main (cov012345678):\n\nkind e2e needed; these changed paths matter:\n  x\nneeded=true\n"))
	})
	It("runs when the queue run's quickstart did not pass", func() {
		out := decide(map[string]string{
			"git/commits/pushsha": "t1\n", mgList: "41 mgsha\n", "git/commits/mgsha": "t1\n", "actions/runs/41/jobs": "", covered: "",
		})
		Expect(out).To(Equal("Runs: no green e2e run on main to compare with.\nneeded=true\n"))
	})
})

var _ = Describe("gh errors on the e2e-decide push path", func() {
	It("a failed tree read is unknown, never equal to another failed read (fail closed)", func() {
		limit := `{"message":"API rate limit exceeded"}` + "\n"
		f := &fakeRunner{
			fail: map[string]string{"git/commits/pushsha": limit, "git/commits/mgsha": limit, "--branch main": limit},
			gh: map[string]string{
				`--event merge_group --status success --limit 20`: "41 mgsha\n",
				"actions/runs/41/jobs":                            "9\n",
			},
		}
		a, out := newApp(map[string]string{"EVENT": "push", "PUSH_SHA": "pushsha", "GH_REPO": "o/r", "NEEDS_E2E": "needs"}, "", f)
		Expect(run([]string{"e2e-decide"}, a)).To(Equal(0))
		Expect(out.String()).To(HaveSuffix("needed=true\n"))
	})
	// #1673: a lookup of the queue check that fails cannot decide, so the e2e runs, even when the
	// last green run on main can be read and the rule says nothing e2e-relevant changed since it.
	limit := `{"message":"API rate limit exceeded"}` + "\n"
	mgList := `--event merge_group --status success --limit 20`
	notNeeded := map[string]string{"needs cov0123456789abcdef": "kind e2e not needed\n"}
	DescribeTable("a failed lookup of the queue check runs the e2e (fail closed, #1673)",
		func(fail, gh map[string]string, what string) {
			gh["--branch main"] = "cov0123456789abcdef\n"
			f := &fakeRunner{fail: fail, gh: gh, exit1: notNeeded}
			a, out := newApp(map[string]string{"EVENT": "push", "PUSH_SHA": "pushsha", "GH_REPO": "o/r", "NEEDS_E2E": "needs"}, "", f)
			Expect(run([]string{"e2e-decide"}, a)).To(Equal(0))
			Expect(out.String()).To(Equal("::warning::cannot read " + what + " (gh failed); running the e2e to be safe\nneeded=true\n"))
		},
		Entry("both tree reads fail with the same body",
			map[string]string{"git/commits/pushsha": limit, "git/commits/mgsha": limit},
			map[string]string{mgList: "41 mgsha\n", "actions/runs/41/jobs": "9\n"}, "the tree of the pushed commit"),
		Entry("the queue run's tree read fails",
			map[string]string{"git/commits/mgsha": limit},
			map[string]string{"git/commits/pushsha": "t1\n", mgList: "41 mgsha\n"}, "the tree of mgsha"),
		Entry("the queue runs cannot be listed",
			map[string]string{mgList: limit},
			map[string]string{"git/commits/pushsha": "t1\n"}, "the merge queue's e2e runs"),
		Entry("the queue run's jobs cannot be read",
			map[string]string{"actions/runs/41/jobs": limit},
			map[string]string{"git/commits/pushsha": "t1\n", mgList: "41 mgsha\n", "git/commits/mgsha": "t1\n"}, "the jobs of run 41"),
	)
	It("without a failed lookup the same fixture does not run (the cases above differ only by the failure)", func() {
		f := &fakeRunner{exit1: notNeeded, gh: map[string]string{
			"git/commits/pushsha": "t1\n", mgList: "41 mgsha\n", "git/commits/mgsha": "t2\n", "--branch main": "cov0123456789abcdef\n",
		}}
		a, out := newApp(map[string]string{"EVENT": "push", "PUSH_SHA": "pushsha", "GH_REPO": "o/r", "NEEDS_E2E": "needs"}, "", f)
		Expect(run([]string{"e2e-decide"}, a)).To(Equal(0))
		Expect(out.String()).To(Equal("Does not run: nothing e2e-relevant changed since the last green e2e on main (cov012345678).\nneeded=false\n"))
	})
})

var _ = Describe("exitCode", func() {
	It("reads a command killed by a signal as 2 (cannot say)", func() {
		_, err := execRunner{}.run(cmd{name: "sh", args: []string{"-c", "kill -9 $$"}})
		Expect(err).To(HaveOccurred())
		Expect(exitCode(err)).To(Equal(2))
	})
	It("keeps a normal exit status", func() {
		_, err := execRunner{}.run(cmd{name: "sh", args: []string{"-c", "exit 3"}})
		Expect(exitCode(err)).To(Equal(3))
	})
})
