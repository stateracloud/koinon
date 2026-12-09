// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/testing/gitenv"
	"github.com/stateracloud/koinon/internal/testing/racescale"
)

// The cases of hack/lane-gates-test.sh run against this form in the parity test. These specs hold what
// is hard to write in shell: --wait on a run that answers kill -0 with EPERM, and a run (or its --start
// supervisor) stopped by a signal.

var _ = Describe("gates lane --wait", func() {
	var file string
	BeforeEach(func() {
		dir := GinkgoT().TempDir()
		file = filepath.Join(dir, "verdict")
		Expect(os.WriteFile(file, nil, 0o644)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(dir, "pid"), []byte("4242\n"), 0o644)).To(Succeed())
	})
	wait := func(probe error) (int, string) {
		var out, errb bytes.Buffer
		l := &lane{stdout: &out, stderr: &errb}
		rc := l.wait([]string{file, "--max", "0"}, func(int) error { return probe }, time.Millisecond)
		return rc, out.String() + errb.String()
	}
	It("reads a run whose pid answers EPERM as still running (a run in another sandbox), not as gone", func() {
		rc, out := wait(syscall.EPERM)
		Expect(rc).To(Equal(75), out)
		Expect(out).To(ContainSubstring("still running after 0s (pid 4242)"))
	})
	It("reads a run whose pid is gone, with no exit code, as a failure", func() {
		rc, out := wait(syscall.ESRCH)
		Expect(rc).To(Equal(1), out)
		Expect(out).To(ContainSubstring("the run (pid 4242) is gone and left no exit code"))
	})
})

// laneCmd is this test binary as `gates lane` in dir (TestMain runs main with KOINON_GATES_MAIN=1), with
// the preflight hook and an empty HOME; lane starts git, so it gets the isolated environment of gitenv.
func laneCmd(dir string, env []string, args ...string) *exec.Cmd {
	c := exec.CommandContext(context.Background(), os.Args[0], append([]string{"lane"}, args...)...)
	c.Dir = dir
	c.Env = gitenv.Env(GinkgoT().TempDir(), append(append(slices.Clone(gitIdent),
		"KOINON_GATES_MAIN=1", "PWD="+dir, "CI=", "HOME="+GinkgoT().TempDir(),
		"HACK_PATHS_RULES="+rulesFile(), "TMPDIR="+GinkgoT().TempDir(),
	), env...)...)
	return c
}

// lanePreflight is a stub `gates preflight`: --list selects adr, mktemp and gitleaks; the adr gate blocks
// until the spec signals it, mktemp marks that it ran.
const lanePreflight = `#!/bin/sh
case "$3" in
--list) echo "adr: because"; echo "mktemp: because"; echo "gitleaks: always"; exit 0 ;;
esac
case "$4" in
adr) ` + "\n" + `%s
;;
mktemp) touch "$FAKE_LATER" ;;
esac
exit 0
`

var _ = Describe("gates lane stopped by a signal", func() {
	type ended struct {
		ws          syscall.WaitStatus
		output      string
		mark, rc    string
		later       bool
		part, super int
	}
	// runStopped starts the run (or, with start, a --start run) with one gate at a time; the first gate
	// (adr) blocks until the spec sends sig to the run (or to the --start supervisor).
	runStopped := func(start bool, sig syscall.Signal) ended {
		started, block := mkfifo("started"), mkfifo("block")
		meta := GinkgoT().TempDir()
		mark, later, gc := filepath.Join(meta, "mark"), filepath.Join(meta, "later"), filepath.Join(meta, "gc")
		stub := filepath.Join(meta, "preflight")
		body := strings.Replace(lanePreflight, "%s", blockingPart(`trap 'echo TERM >"$FAKE_MARK"; exit 7' TERM
trap 'echo QUIT >"$FAKE_MARK"; exit 7' QUIT
trap 'exit 0' USR1`), 1)
		Expect(os.WriteFile(stub, []byte(body), 0o755)).To(Succeed())
		dir := fixtureRepo(map[string]string{"f": "a\n"})
		env := []string{
			"LANE_GATES_PREFLIGHT=" + stub, "LANE_GATES_JOBS=1", "FAKE_STARTED=" + started, "FAKE_BLOCK=" + block,
			"FAKE_MARK=" + mark, "FAKE_LATER=" + later, "FAKE_GC=" + gc,
		}
		args := []string{"HEAD"}
		if start {
			args = []string{"--start", "HEAD"}
		}
		c := laneCmd(dir, env, args...)
		var out bytes.Buffer
		c.Stdout, c.Stderr = &out, &out
		Expect(c.Start()).To(Succeed())
		waited := make(chan error, 1)
		go func() { waited <- c.Wait() }()
		DeferCleanup(func() { _ = c.Process.Kill() })

		var e ended
		var line string
		Eventually(fromFIFO(started)).WithTimeout(racescale.D(30 * time.Second)).Should(Receive(&line))
		var err error
		e.part, err = strconv.Atoi(line)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { _ = syscall.Kill(-e.part, syscall.SIGKILL) })
		target := c.Process.Pid
		var vdir string
		if start {
			Eventually(waited).WithTimeout(racescale.D(30 * time.Second)).Should(Receive())
			vdir = filepath.Dir(strings.TrimSpace(out.String()))
			e.super, err = strconv.Atoi(readPidFile(filepath.Join(vdir, "pid")))
			Expect(err).NotTo(HaveOccurred(), "output:\n%s", out.String())
			DeferCleanup(func() { _ = syscall.Kill(e.super, syscall.SIGKILL) })
			target = e.super
		}
		Expect(syscall.Kill(target, sig)).To(Succeed())
		if sig == syscall.SIGQUIT {
			Expect(syscall.Kill(e.part, syscall.SIGUSR1)).To(Succeed())
		}
		if start {
			Eventually(func() string { return readPidFile(filepath.Join(vdir, "rc")) }).
				WithTimeout(racescale.D(30 * time.Second)).ShouldNot(BeEmpty())
			e.rc = readPidFile(filepath.Join(vdir, "rc"))
			b, _ := os.ReadFile(filepath.Join(vdir, "verdict"))
			e.output = string(b)
		} else {
			Eventually(waited).WithTimeout(racescale.D(30 * time.Second)).Should(Receive())
			e.ws = c.ProcessState.Sys().(syscall.WaitStatus)
			e.output = out.String()
		}
		b, _ := os.ReadFile(mark)
		e.mark = string(b)
		_, err = os.Stat(later)
		e.later = err == nil
		return e
	}

	It("ends by the SIGTERM it got: the gate's command got it, no later gate ran, no gate line or summary was printed", func() {
		e := runStopped(false, syscall.SIGTERM)
		Expect(e.ws.Signaled()).To(BeTrue(), "exit status %d, output:\n%s", e.ws.ExitStatus(), e.output)
		Expect(e.ws.Signal()).To(Equal(syscall.SIGTERM))
		Expect(e.mark).To(Equal("TERM\n"))
		Expect(e.later).To(BeFalse(), "the mktemp gate started after the signal")
		Expect(e.output).NotTo(ContainSubstring("gate=adr"), "a line for the stopped gate")
		Expect(e.output).NotTo(ContainSubstring("lane-gates ok"), "a summary for a stopped run")
		Expect(e.output).NotTo(ContainSubstring("lane-gates FAIL"), "a summary for a stopped run")
		Expect(alive(e.part)()).To(MatchError(syscall.ESRCH))
	})
	It("ignores SIGQUIT: the gate gets none, every gate runs and the run is ok", func() {
		e := runStopped(false, syscall.SIGQUIT)
		Expect(e.ws.Exited()).To(BeTrue(), "signal %v, output:\n%s", e.ws.Signal(), e.output)
		Expect(e.ws.ExitStatus()).To(Equal(3), "the paths gate is notrun (no committed change); output:\n%s", e.output)
		Expect(e.mark).To(BeEmpty())
		Expect(e.later).To(BeTrue())
		Expect(e.output).To(ContainSubstring("gate=adr rc=0"))
	})
	It("--start: a SIGTERM to the detached run reaches the gate, and the exit code 143 is written for --wait", func() {
		e := runStopped(true, syscall.SIGTERM)
		Expect(e.rc).To(Equal("143"), "verdict file:\n%s", e.output)
		Expect(e.mark).To(Equal("TERM\n"))
		Expect(e.later).To(BeFalse())
		Expect(e.output).NotTo(ContainSubstring("gate=adr"))
	})
})
