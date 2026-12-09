// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/stateracloud/koinon/internal/testing/racescale"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// fakeRun answers a child by its command line; an unknown command fails.
type fakeRun map[string]string

func (f fakeRun) run(_ context.Context, spec cmdSpec) ([]byte, error) {
	out, ok := f[spec.name+" "+strings.Join(spec.args, " ")]
	if !ok {
		return nil, errors.New("not served")
	}
	return []byte(out), nil
}

func newGate(f fakeRun, env map[string]string) (*gate, *bytes.Buffer, *bytes.Buffer) {
	var out, errb bytes.Buffer
	g := &gate{
		ctx: context.Background(), getenv: func(k string) string { return env[k] }, run: f.run, stdout: &out, stderr: &errb,
		root: func() (string, error) { return "/nowhere", nil },
	}
	return g, &out, &errb
}

var gateEnv = map[string]string{"TAG": "v1.2.3-rc.1", "SHA": "aaaa111", "GITHUB_REPOSITORY": "o/r", "GH_TOKEN": "koinon_test_not-a-real-token"}

var _ = Describe("gate", func() {
	It("exits 2 and names the variable when one of its environment variables is not set", func() {
		env := map[string]string{"TAG": "v1.2.3", "SHA": "aaaa111", "GITHUB_REPOSITORY": "o/r"}
		g, out, errb := newGate(fakeRun{}, env)
		Expect(g.main()).To(Equal(2))
		Expect(errb.String()).To(Equal("release gate: GH_TOKEN is not set\n"))
		Expect(out.String()).To(BeEmpty())
	})

	// Deliberate difference (#1693): the bash form ended with gh's exit status and no line of its own.
	It("says which commit's check runs it could not read, and exits 1", func() {
		g, out, errb := newGate(fakeRun{
			"git fetch --no-tags --quiet origin main":                                                     "",
			"git merge-base --is-ancestor aaaa111 origin/main":                                            "",
			"git show aaaa111:hack/ci-required.txt":                                                       "aggregator go\n",
			"gh api repos/o/r/git/commits/aaaa111":                                                        `{"tree":{"sha":"treeS"}}`,
			"gh api repos/o/r/actions/workflows/ci.yml/runs?event=merge_group&status=success&per_page=30": `{"workflow_runs":[]}`,
		}, gateEnv)
		Expect(g.main()).To(Equal(1))
		Expect(out.String()).To(Equal("required checks: hack/ci-required.txt of aaaa111\n"))
		Expect(errb.String()).To(Equal("release gate: cannot read the check runs of aaaa111\n"))
	})
})

// The process spec: the test binary runs as `releasegate gate` (TestMain), with a fake git first in the
// PATH that writes its pid and then waits; the spec sends signals to the gate.
var _ = Describe("releasegate gate as a process", func() {
	It("ignores SIGQUIT, and on SIGTERM stops its child and ends by SIGTERM with no verdict line", func() {
		dir := GinkgoT().TempDir()
		mark := filepath.Join(dir, "git.pid")
		fake := "#!/bin/sh\necho $$ >" + strconv.Quote(mark) + ".tmp && mv " + strconv.Quote(mark) + ".tmp " + strconv.Quote(mark) + "\nexec sleep 60\n"
		Expect(os.WriteFile(filepath.Join(dir, "git"), []byte(fake), 0o755)).To(Succeed())
		var stdout, stderr bytes.Buffer
		c := exec.Command(os.Args[0], "gate")
		c.Env = append(os.Environ(), "KOINON_RELEASEGATE_MAIN=1", "PATH="+dir+":"+os.Getenv("PATH"),
			"TAG=v1.2.3-rc.1", "SHA=aaaa111", "GITHUB_REPOSITORY=o/r", "GH_TOKEN=koinon_test_not-a-real-token")
		c.Stdout, c.Stderr = &stdout, &stderr
		Expect(c.Start()).To(Succeed())
		done := make(chan error, 1)
		go func() { done <- c.Wait() }()
		DeferCleanup(func() { _ = c.Process.Kill() })

		var child int
		Eventually(func() error {
			b, err := os.ReadFile(mark)
			if err == nil {
				child, err = strconv.Atoi(strings.TrimSpace(string(b)))
			}
			return err
		}).WithTimeout(racescale.D(30 * time.Second)).Should(Succeed())
		DeferCleanup(func() { _ = syscall.Kill(child, syscall.SIGKILL) })

		Expect(c.Process.Signal(syscall.SIGQUIT)).To(Succeed())
		Consistently(done).WithTimeout(500 * time.Millisecond).ShouldNot(Receive())

		Expect(c.Process.Signal(syscall.SIGTERM)).To(Succeed())
		Eventually(done).WithTimeout(racescale.D(10 * time.Second)).Should(Receive())
		ws, ok := c.ProcessState.Sys().(syscall.WaitStatus)
		Expect(ok).To(BeTrue())
		Expect(ws.Signaled()).To(BeTrue(), "exit status %d, stderr %q", c.ProcessState.ExitCode(), stderr.String())
		Expect(ws.Signal()).To(Equal(syscall.SIGTERM))
		Eventually(func() error { return syscall.Kill(child, 0) }).WithTimeout(racescale.D(5 * time.Second)).Should(MatchError(syscall.ESRCH))
		Expect(stdout.String()).To(BeEmpty())
		Expect(stderr.String()).To(BeEmpty())
	})
})

// Fail closed on answers that break GitHub's schema (#1693 review): where the jq filter of the bash
// form failed (and so the gh call), the Go form fails too. Each table has a well-formed control.
var _ = Describe("malformed API answers", func() {
	const (
		commit  = "gh api repos/o/r/git/commits/aaaa111"
		ciRuns  = "gh api repos/o/r/actions/workflows/ci.yml/runs?event=merge_group&status=success&per_page=30"
		qRuns   = "gh api --paginate repos/o/r/actions/runs?event=merge_group&head_sha=qh&per_page=100"
		e2eRuns = "gh api --paginate repos/o/r/actions/workflows/e2e-kind.yml/runs?head_sha=aaaa111&per_page=100"
		checks  = "gh api --paginate repos/o/r/commits/aaaa111/check-runs?per_page=100"
		mgRuns  = "gh api repos/o/r/actions/workflows/e2e-kind.yml/runs?event=merge_group&status=success&per_page=30"
		jobs    = "gh api repos/o/r/actions/runs/77/jobs?per_page=100"
	)
	gateFor := func(f fakeRun) *gate {
		g, _, _ := newGate(f, gateEnv)
		g.sha, g.repo, g.tag, g.queueRunLimit = "aaaa111", "o/r", "v1.2.3-rc.1", 30
		return g
	}

	DescribeTable("queueCIHead reads every merge_group ci run before the first match decides",
		func(runs string, wantErr bool) {
			err := gateFor(fakeRun{commit: `{"tree":{"sha":"treeS"}}`, ciRuns: runs, qRuns: `{"workflow_runs":[{"id":900}]}`}).queueCIHead()
			if wantErr {
				Expect(err).To(MatchError("cannot list the merge_group ci runs"))
			} else {
				Expect(err).NotTo(HaveOccurred())
			}
		},
		Entry("well-formed", `{"workflow_runs":[{"conclusion":"success","head_sha":"qh","id":900,"head_commit":{"tree_id":"treeS"}},{"conclusion":"success","head_commit":null}]}`, false),
		Entry("a later run whose head_commit is a string", `{"workflow_runs":[{"conclusion":"success","head_sha":"qh","id":900,"head_commit":{"tree_id":"treeS"}},{"conclusion":"success","head_commit":"x"}]}`, true),
		Entry("a later matching run whose id is an object", `{"workflow_runs":[{"conclusion":"success","head_sha":"qh","id":900,"head_commit":{"tree_id":"treeS"}},{"conclusion":"success","head_sha":"qh2","id":{"a":1},"head_commit":{"tree_id":"treeS"}}]}`, true),
		Entry("the matching run's head_sha is an object", `{"workflow_runs":[{"conclusion":"success","head_sha":{"a":1},"id":900,"head_commit":{"tree_id":"treeS"}}]}`, true),
	)

	It("queueCIHead keeps the first matching run when two match, as head -n1 did", func() {
		g := gateFor(fakeRun{
			commit: `{"tree":{"sha":"treeS"}}`, qRuns: `{"workflow_runs":[{"id":900}]}`,
			ciRuns: `{"workflow_runs":[{"conclusion":"success","head_sha":"qh","id":900,"head_commit":{"tree_id":"treeS"}},{"conclusion":"success","head_sha":"qh2","id":901,"head_commit":{"tree_id":"treeS"}}]}`,
		})
		Expect(g.queueCIHead()).To(Succeed())
		Expect(g.qciHead).To(Equal("qh"))
	})

	DescribeTable("quickstartConclusion fails on a total_count or display_title of the wrong type",
		func(runs string, wantErr bool) {
			_, err := gateFor(fakeRun{e2eRuns: runs, checks: `{"check_runs":[]}`}).quickstartConclusion()
			if wantErr {
				Expect(err).To(HaveOccurred())
			} else {
				Expect(err).NotTo(HaveOccurred())
			}
		},
		Entry("well-formed (null title, no total_count)", `{"workflow_runs":[{"id":1,"display_title":null}]}`, false),
		Entry("a display_title that is a number", `{"total_count":1,"workflow_runs":[{"id":1,"display_title":5}]}`, true),
		Entry("a total_count that is a string", `{"total_count":"1","workflow_runs":[{"id":1,"display_title":"e2e-kind"}]}`, true),
	)

	const green = `{"jobs":[{"id":2,"name":"quickstart","conclusion":"success"}]}`
	DescribeTable("queueQuickstartRun is 2 (an API error) for a run with no numeric id or a job that breaks the schema",
		func(runs, jobsJSON string, want int) {
			_, rc := gateFor(fakeRun{
				commit: `{"tree":{"sha":"treeS"}}`, mgRuns: runs, jobs: jobsJSON,
				// the jobs of a run whose id is null (`runs//jobs`) are green too: only the id check can give 2
				"gh api repos/o/r/actions/runs//jobs?per_page=100": green,
			}).queueQuickstartRun()
			Expect(rc).To(Equal(want))
		},
		Entry("well-formed", `{"workflow_runs":[{"id":77,"head_sha":"aaaa111"}]}`, green, 0),
		Entry("an id that is null", `{"workflow_runs":[{"id":null,"head_sha":"aaaa111"}]}`, green, 2),
		Entry("a job after the green quickstart that is not an object", `{"workflow_runs":[{"id":77,"head_sha":"aaaa111"}]}`,
			`{"jobs":[{"id":2,"name":"quickstart","conclusion":"success"},"x"]}`, 2),
	)
})
