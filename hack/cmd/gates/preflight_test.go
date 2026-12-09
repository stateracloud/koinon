// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/testing/gitenv"
	"github.com/stateracloud/koinon/internal/testing/racescale"
)

// The cases of hack/preflight-test.sh and hack/preflight-stop-test.sh run against this form in the parity
// test. These specs hold what is hard to write in shell: the pid-file claim under each answer of kill -0,
// a run stopped by a signal, and the selection and reuse of the script checks.

var _ = Describe("claimGate", func() {
	var logdir, pf string
	BeforeEach(func() {
		logdir = GinkgoT().TempDir()
		pf = filepath.Join(logdir, "preflight.adr.pid")
	})
	holder := func(pid string) { Expect(os.WriteFile(pf, []byte(pid+"\n"), 0o644)).To(Succeed()) }
	answer := func(err error) func(int) error { return func(int) error { return err } }

	It("takes a free gate and writes its pid", func() {
		_, ok := claimGate(logdir, "adr", 4242, answer(syscall.ESRCH))
		Expect(ok).To(BeTrue())
		Expect(readPidFile(pf)).To(Equal("4242"))
	})
	It("refuses a gate a live run holds and names that run", func() {
		holder("777")
		h, ok := claimGate(logdir, "adr", 4242, answer(nil))
		Expect(ok).To(BeFalse())
		Expect(h).To(Equal("777"))
		Expect(readPidFile(pf)).To(Equal("777"))
	})
	It("refuses a gate whose run answers EPERM: alive, only not ours to signal (a run in another sandbox)", func() {
		holder("777")
		h, ok := claimGate(logdir, "adr", 4242, answer(syscall.EPERM))
		Expect(ok).To(BeFalse())
		Expect(h).To(Equal("777"))
	})
	It("takes over the pid file of a run that died and leaves no lock", func() {
		holder("777")
		_, ok := claimGate(logdir, "adr", 4242, answer(syscall.ESRCH))
		Expect(ok).To(BeTrue())
		Expect(readPidFile(pf)).To(Equal("4242"))
		Expect(pf + ".lock").NotTo(BeAnExistingFile())
	})
	It("takes over a file that holds no pid", func() {
		holder("garbage")
		_, ok := claimGate(logdir, "adr", 4242, answer(nil))
		Expect(ok).To(BeTrue())
	})
	It("fails closed while another run holds the takeover lock, and keeps the file", func() {
		holder("777")
		Expect(os.Mkdir(pf+".lock", 0o750)).To(Succeed())
		h, ok := claimGate(logdir, "adr", 4242, answer(syscall.ESRCH))
		Expect(ok).To(BeFalse())
		Expect(h).To(BeEmpty())
		Expect(readPidFile(pf)).To(Equal("777"))
		Expect(pf+".lock").To(BeADirectory(), "the lock is the other run's")
	})
})

var _ = Describe("inNestedModule", func() {
	It("finds a go.mod at or above the directory, never the root's", func() {
		dir := GinkgoT().TempDir()
		GinkgoT().Chdir(dir)
		Expect(os.WriteFile("go.mod", []byte("module r\n"), 0o644)).To(Succeed())
		Expect(os.MkdirAll("hack/spike/x/y", 0o750)).To(Succeed())
		Expect(os.WriteFile("hack/spike/go.mod", []byte("module s\n"), 0o644)).To(Succeed())
		Expect(os.MkdirAll("internal/foo", 0o750)).To(Succeed())
		Expect(inNestedModule(".")).To(BeFalse())
		Expect(inNestedModule("./internal/foo")).To(BeFalse())
		Expect(inNestedModule("./hack/spike")).To(BeTrue())
		Expect(inNestedModule("./hack/spike/x/y")).To(BeTrue())
		Expect(inNestedModule("./hack")).To(BeFalse())
	})
})

// fixtureRepo makes a git repository with one commit of the files (path: body; a body that starts with
// "#!" is an executable script) and returns its physical path.
func fixtureRepo(files map[string]string) string {
	dir, err := filepath.EvalSymlinks(GinkgoT().TempDir())
	Expect(err).NotTo(HaveOccurred())
	for p, body := range files {
		Expect(os.MkdirAll(filepath.Dir(filepath.Join(dir, p)), 0o750)).To(Succeed())
		mode := os.FileMode(0o644)
		if strings.HasPrefix(body, "#!") {
			mode = 0o755
		}
		Expect(os.WriteFile(filepath.Join(dir, p), []byte(body), mode)).To(Succeed())
	}
	gitIn(dir, "init", "-q")
	gitIn(dir, "add", "-A")
	gitIn(dir, "commit", "-q", "-m", "seed")
	return dir
}

// gitIdent is the commit identity of the fixture repositories; gitenv.Env leaves it out.
var gitIdent = []string{
	"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.invalid",
	"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.invalid",
}

// gitIn runs git in dir with the isolated environment of internal/testing/gitenv (#1427).
func gitIn(dir string, args ...string) {
	c := gitenv.Command(context.Background(), GinkgoT().TempDir(), dir, args...)
	c.Env = append(c.Env, gitIdent...)
	out, err := c.CombinedOutput()
	Expect(err).NotTo(HaveOccurred(), "git %v: %s", args, out)
}

// rulesFile is the rules of this checkout.
func rulesFile() string {
	p, err := filepath.Abs("../../paths.rules")
	Expect(err).NotTo(HaveOccurred())
	return p
}

// preflightCmd is this test binary as `gates preflight` in dir (TestMain runs main with KOINON_GATES_MAIN=1).
func preflightCmd(dir string, env []string, args ...string) *exec.Cmd {
	c := exec.CommandContext(context.Background(), os.Args[0], append([]string{"preflight"}, args...)...)
	c.Dir = dir
	// preflight starts git, so it gets the isolated environment of gitenv too.
	c.Env = gitenv.Env(GinkgoT().TempDir(), append(append(slices.Clone(gitIdent),
		"KOINON_GATES_MAIN=1", "PWD="+dir, "CI=",
		"HACK_PATHS_RULES="+rulesFile(), "TMPDIR="+GinkgoT().TempDir(),
	), env...)...)
	return c
}

var _ = Describe("gates preflight stopped by a signal", func() {
	type ended struct {
		ws     syscall.WaitStatus
		output string
		mark   string
		later  bool
		pids   []string
		part   int
	}
	// runStopped starts preflight with two gates; the first (adr) blocks in its first command until the
	// spec sends sigs (and, with release, lets the command end with 0).
	runStopped := func(release bool, sigs ...syscall.Signal) ended {
		started, block := mkfifo("started"), mkfifo("block")
		dir := fixtureRepo(map[string]string{
			"hack/adr-lint-test.sh": "#!/bin/sh\n" + blockingPart(`trap 'echo TERM >"$FAKE_MARK"; exit 7' TERM
trap 'echo QUIT >"$FAKE_MARK"; exit 7' QUIT
trap 'exit 0' USR1`) + "\n",
			"hack/adr-lint.sh":           "#!/bin/sh\nexit 0\n",
			"hack/doc-meta-lint-test.sh": "#!/bin/sh\nexit 0\n",
			"hack/doc-meta-lint.sh":      "#!/bin/sh\nexit 0\n",
			"hack/mktemp-lint-test.sh":   "#!/bin/sh\ntouch \"$FAKE_LATER\"\n",
			"hack/mktemp-lint.sh":        "#!/bin/sh\nexit 0\n",
		})
		meta := GinkgoT().TempDir()
		mark, later, gc := filepath.Join(meta, "mark"), filepath.Join(meta, "later"), filepath.Join(meta, "gc")
		c := preflightCmd(dir, []string{
			"KOINON_GATE_REUSE=0", "FAKE_STARTED=" + started, "FAKE_BLOCK=" + block,
			"FAKE_MARK=" + mark, "FAKE_LATER=" + later, "FAKE_GC=" + gc,
		}, "--base", "HEAD", "--only", "adr,mktemp")
		tmp := envOf(c, "TMPDIR")
		logf, err := os.Create(filepath.Join(meta, "out"))
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(logf.Close)
		c.Stdout, c.Stderr = logf, logf
		Expect(c.Start()).To(Succeed())
		waited := make(chan error, 1)
		go func() { waited <- c.Wait() }()
		DeferCleanup(func() { _ = c.Process.Kill() })

		var e ended
		var line string
		Eventually(fromFIFO(started)).WithTimeout(racescale.D(30 * time.Second)).Should(Receive(&line))
		e.part, err = strconv.Atoi(line)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { _ = syscall.Kill(-e.part, syscall.SIGKILL) })
		e.pids, _ = filepath.Glob(filepath.Join(tmp, "koinon-preflight", "*", "preflight.*.pid"))
		Expect(e.pids).To(HaveLen(2), "the run claims both gates up front")
		for _, sig := range sigs {
			Expect(c.Process.Signal(sig)).To(Succeed())
		}
		if release {
			Expect(syscall.Kill(e.part, syscall.SIGUSR1)).To(Succeed())
		}
		Eventually(waited).WithTimeout(racescale.D(30 * time.Second)).Should(Receive())
		e.ws = c.ProcessState.Sys().(syscall.WaitStatus)
		read := func(p string) string { b, _ := os.ReadFile(p); return string(b) }
		e.output, e.mark = read(filepath.Join(meta, "out")), read(mark)
		_, err = os.Stat(later)
		e.later = err == nil
		e.pids, _ = filepath.Glob(filepath.Join(tmp, "koinon-preflight", "*", "preflight.*.pid"))
		return e
	}

	It("ends by the SIGTERM it got: the gate's command got it, no later gate ran, no line was printed, the pid files are gone", func() {
		e := runStopped(false, syscall.SIGTERM)
		Expect(e.ws.Signaled()).To(BeTrue(), "exit status %d, output:\n%s", e.ws.ExitStatus(), e.output)
		Expect(e.ws.Signal()).To(Equal(syscall.SIGTERM))
		Expect(e.mark).To(Equal("TERM\n"))
		Expect(e.later).To(BeFalse(), "the mktemp gate started after the signal")
		Expect(e.output).NotTo(ContainSubstring("adr "), "a line for the stopped gate")
		Expect(e.output).NotTo(ContainSubstring("preflight "), "a summary for a stopped run")
		Expect(e.pids).To(BeEmpty())
		Expect(alive(e.part)()).To(MatchError(syscall.ESRCH))
	})
	It("ignores SIGQUIT: the gate gets none, both gates run and the run is ok", func() {
		e := runStopped(true, syscall.SIGQUIT)
		Expect(e.ws.Exited()).To(BeTrue(), "signal %v, output:\n%s", e.ws.Signal(), e.output)
		Expect(e.ws.ExitStatus()).To(Equal(0), "output:\n%s", e.output)
		Expect(e.mark).To(BeEmpty())
		Expect(e.later).To(BeTrue())
		Expect(e.output).To(ContainSubstring("preflight ok (2 gates)"))
		Expect(e.pids).To(BeEmpty())
	})
})

var _ = Describe("the scripts gate", func() {
	// Three script-check lines: one per input file, one guard line; each logs its name when it runs.
	rules := func() string {
		b, err := os.ReadFile(rulesFile())
		Expect(err).NotTo(HaveOccurred())
		var keep []string
		for l := range strings.SplitSeq(string(b), "\n") {
			if !strings.HasPrefix(l, "script-check ") {
				keep = append(keep, l)
			}
		}
		keep = append(keep,
			"script-check - inputs=hack/a.txt hack/run.sh a",
			"script-check - inputs=hack/b.txt,hack/sub/ hack/run.sh b @BASE@",
			"script-check - inputs=guard hack/run.sh guard")
		p := filepath.Join(GinkgoT().TempDir(), "paths.rules")
		Expect(os.WriteFile(p, []byte(strings.Join(keep, "\n")+"\n"), 0o644)).To(Succeed())
		return p
	}
	It("runs the lines a changed input hits and the guard line, and reuses a green line until its input changes", func() {
		dir := fixtureRepo(map[string]string{
			"hack/run.sh":     "#!/bin/sh\necho \"$1\" >>\"$FAKE_CALLS\"\n",
			"hack/a.txt":      "a\n",
			"hack/b.txt":      "b\n",
			"hack/sub/c.txt":  "c\n",
			"hack/newtool.sh": "#!/bin/sh\n",
		})
		gitIn(dir, "update-ref", "refs/remotes/origin/main", "HEAD")
		calls := filepath.Join(GinkgoT().TempDir(), "calls")
		tmp := GinkgoT().TempDir()
		run := func() []string {
			_ = os.Remove(calls)
			c := preflightCmd(dir, []string{"HACK_PATHS_RULES=" + rules(), "FAKE_CALLS=" + calls, "TMPDIR=" + tmp}, "--only", "scripts")
			out, err := c.CombinedOutput()
			Expect(err).NotTo(HaveOccurred(), "output:\n%s", out)
			b, _ := os.ReadFile(calls)
			got := strings.Fields(string(b))
			sort.Strings(got)
			return got
		}
		Expect(os.WriteFile(filepath.Join(dir, "hack/a.txt"), []byte("a2\n"), 0o644)).To(Succeed())
		Expect(run()).To(Equal([]string{"a", "guard"}), "b's inputs did not change")
		// The gate verdict is stored too; a new untracked file moves it, so the gate runs again.
		Expect(os.WriteFile(filepath.Join(dir, "hack/sub/new.txt"), []byte("n\n"), 0o644)).To(Succeed())
		Expect(run()).To(Equal([]string{"b", "guard"}), "a is reused; b's directory input has a new file")
		Expect(os.WriteFile(filepath.Join(dir, "hack/a.txt"), []byte("a3\n"), 0o644)).To(Succeed())
		Expect(run()).To(Equal([]string{"a", "guard"}), "a's input changed again; b is reused")
	})
})
