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
		}).WithTimeout(30 * time.Second).Should(Succeed())
		DeferCleanup(func() { _ = syscall.Kill(child, syscall.SIGKILL) })

		Expect(c.Process.Signal(syscall.SIGQUIT)).To(Succeed())
		Consistently(done).WithTimeout(500 * time.Millisecond).ShouldNot(Receive())

		Expect(c.Process.Signal(syscall.SIGTERM)).To(Succeed())
		Eventually(done).WithTimeout(10 * time.Second).Should(Receive())
		ws, ok := c.ProcessState.Sys().(syscall.WaitStatus)
		Expect(ok).To(BeTrue())
		Expect(ws.Signaled()).To(BeTrue(), "exit status %d, stderr %q", c.ProcessState.ExitCode(), stderr.String())
		Expect(ws.Signal()).To(Equal(syscall.SIGTERM))
		Eventually(func() error { return syscall.Kill(child, 0) }).WithTimeout(5 * time.Second).Should(MatchError(syscall.ESRCH))
		Expect(stdout.String()).To(BeEmpty())
		Expect(stderr.String()).To(BeEmpty())
	})
})
