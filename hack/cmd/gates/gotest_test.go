// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/project"
	"github.com/stateracloud/koinon/internal/testing/racescale"
)

var _ = Describe("mergeGoflags", func() {
	DescribeTable("joins the testing tag to the tags GOFLAGS has, once (#576)",
		func(in, want string) { Expect(mergeGoflags(in)).To(Equal(want)) },
		Entry("empty", "", "-tags=testing"),
		Entry("other flags", "-race", "-race -tags=testing"),
		Entry("one tag", "-tags=foo", "-tags=testing,foo"),
		Entry("the tag already there", "-tags=testing", "-tags=testing"),
		Entry("--tags and two tags", "-mod=mod --tags=a,b -race", "-mod=mod -race -tags=testing,a,b"),
		Entry("quoted", "'-tags=a'", "-tags=testing,a"),
		Entry("repeated and empty tags", "-tags=a,,a -tags=b", "-tags=testing,a,b"),
	)
})

var _ = Describe("finalRC", func() {
	DescribeTable("combines the run and the verdict",
		func(rc, vrc, want int) { Expect(finalRC(rc, vrc)).To(Equal(want)) },
		Entry("all ok", 0, 0, 0),
		Entry("incomplete", 0, 3, 3),
		Entry("a failed part stays failed when the verdict says incomplete", 2, 3, 2),
		Entry("a failed verdict", 0, 1, 1),
		Entry("a verdict usage error", 0, 2, 1),
		Entry("a failed part with a good verdict", 2, 0, 2),
	)
})

var _ = Describe("splitDirs", func() {
	ginkgo := func(d string) bool { return strings.HasSuffix(d, "suite") }
	It("puts the listed suites under ginkgo -p, other suites and plain packages apart", func() {
		dirs := []string{"/r/internal/agentd", "/r/internal/asuite", "/r/internal/money", "/r", "/r/test/harnesses", ""}
		p, g, pl := splitDirs(dirs, "/r", false, ginkgo)
		Expect(p).To(Equal([]string{"./internal/agentd"}))
		Expect(g).To(Equal([]string{"./internal/asuite"}))
		Expect(pl).To(Equal([]string{"./internal/money", "."}))
	})
	It("keeps test/harnesses when packages are named", func() {
		_, _, pl := splitDirs([]string{"/r/test/harnesses"}, "/r", true, ginkgo)
		Expect(pl).To(Equal([]string{"./test/harnesses"}))
	})
})

// syncBuffer is a bytes.Buffer that several child processes may write at once (exec copies their output
// in goroutines when the writer is not a file).
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func (s *syncBuffer) Reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.b.Reset()
}

// fakeCmds answers the commands of a run with small shell scripts and keeps every command it made.
type fakeCmds struct {
	dirs     string // go list output
	listRC   int
	ginkgoRC int
	restRC   int
	plainRC  int
	verdict  int
	scripts  map[string]string // a script for a command line that contains the key, with its arguments
	made     []*exec.Cmd
	asked    map[*exec.Cmd]string // the command line the run asked for
}

func (f *fakeCmds) cmd(ctx context.Context, name string, args ...string) *exec.Cmd {
	all := name + " " + strings.Join(args, " ")
	sh := func(script string, a ...string) *exec.Cmd {
		c := exec.CommandContext(ctx, "sh", append([]string{"-c", script, "sh"}, a...)...)
		if f.asked == nil {
			f.asked = map[*exec.Cmd]string{}
		}
		f.asked[c] = all
		f.made = append(f.made, c)
		return c
	}
	exit := func(rc int) string { return "exit " + strconv.Itoa(rc) }
	for key, script := range f.scripts {
		if strings.Contains(all, key) {
			return sh(script, args...)
		}
	}
	switch {
	case strings.HasPrefix(all, "go list "):
		return sh(`printf '%s' "$1"; `+exit(f.listRC), f.dirs)
	case strings.HasPrefix(all, "go build "):
		return sh("exit 0")
	case strings.HasSuffix(name, "/pgserver"):
		return sh(`printf postgres://koinon-fake >"$1"; exec sleep 30`, args[1])
	case strings.HasPrefix(all, "go tool ginkgo "):
		return sh(exit(f.ginkgoRC))
	case strings.HasPrefix(all, "go tool gotestsum ") && strings.Contains(all, "-ginkgo.junit-report"):
		return sh(exit(f.restRC))
	case strings.HasPrefix(all, "go tool gotestsum "):
		return sh(exit(f.plainRC))
	case strings.HasSuffix(name, "testverdict.bin"):
		return sh(exit(f.verdict))
	}
	Fail("unexpected command: " + all)
	return nil
}

func (f *fakeCmds) find(prefix string) *exec.Cmd {
	for _, c := range f.made {
		if strings.HasPrefix(f.asked[c], prefix) {
			return c
		}
	}
	return nil
}

// line is the command line the run asked for.
func (f *fakeCmds) line(c *exec.Cmd) string { return f.asked[c] }

// last is the command line of the last command of the run.
func (f *fakeCmds) last() string { return f.asked[f.made[len(f.made)-1]] }

func envOf(c *exec.Cmd, key string) string {
	v := ""
	for _, kv := range c.Env {
		if strings.HasPrefix(kv, key+"=") {
			v = strings.TrimPrefix(kv, key+"=")
		}
	}
	return v
}

var _ = Describe("goTest.run", func() {
	var (
		root       string
		fake       *fakeCmds
		env        map[string]string
		out, errb  syncBuffer
		uname, rcf string
	)
	BeforeEach(func() {
		root = GinkgoT().TempDir()
		prev, err := os.Getwd()
		Expect(err).NotTo(HaveOccurred())
		Expect(os.Chdir(root)).To(Succeed())
		DeferCleanup(func() { _ = os.Chdir(prev) })
		for _, d := range []string{"internal/agentd", "internal/asuite", "internal/money"} {
			Expect(os.MkdirAll(d, 0o755)).To(Succeed())
		}
		Expect(os.WriteFile("internal/asuite/a_suite_test.go", []byte("package a\nfunc T() { RunSpecs(t, \"a\") }\n"), 0o644)).To(Succeed())
		Expect(os.WriteFile("internal/money/m_test.go", []byte("package m\n"), 0o644)).To(Succeed())
		_, stub := stubDir()
		uname = stub("uname", "echo Linux")
		rcf = filepath.Join(GinkgoT().TempDir(), "rc")
		env = map[string]string{
			"KOINON_UNAME": uname, "KOINON_DOCKER": "koinon-no-such-docker", "TMPDIR": GinkgoT().TempDir(),
			"KOINON_RC_FILE": rcf, "GOFLAGS": "-race",
		}
		fake = &fakeCmds{}
		out.Reset()
		errb.Reset()
	})
	run := func(args ...string) int {
		g := &goTest{root: root, args: args, env: env, stdout: &out, stderr: &errb, newCmd: fake.cmd}
		return g.run(context.Background())
	}
	rcFile := func() string { b, _ := os.ReadFile(rcf); return string(b) }

	It("lists the parallel suites and prints GOFLAGS without a run", func() {
		Expect(run("--list")).To(Equal(0))
		Expect(out.String()).To(Equal(strings.Join(parallelSuites, "\n") + "\n"))
		out.Reset()
		Expect(run("--goflags")).To(Equal(0))
		Expect(out.String()).To(Equal("-race -tags=testing\n"))
		Expect(fake.made).To(BeEmpty())
		Expect(rcf).NotTo(BeAnExistingFile())
	})

	It("fails a run whose go list fails and writes the code to KOINON_RC_FILE", func() {
		fake.listRC = 1
		Expect(run("./no/such")).To(Equal(1))
		Expect(errb.String()).To(ContainSubstring("go list ./no/such failed"))
		Expect(rcFile()).To(Equal("1\n"))
	})

	It("names a failing plain part and starts no Postgres for a plain-only run", func() {
		fake.dirs = root + "/internal/money\n"
		fake.plainRC = 1
		Expect(run()).To(Equal(1))
		Expect(errb.String()).To(ContainSubstring("failing part(s): plain packages (exit 1)"))
		Expect(fake.find("go build -o")).To(BeNil())
		plain := fake.find("go tool gotestsum")
		Expect(fake.line(plain)).To(Equal("go tool gotestsum --junitfile reports/go/go-test.xml --jsonfile reports/go/go-test.gotest.jsonl --format pkgname -- -count=1 -timeout 20m ./internal/money"))
		Expect(envOf(plain, "GOFLAGS")).To(Equal("-race -tags=testing"))
		Expect(envOf(plain, "TESTCONTAINERS_SESSION_ID")).To(HavePrefix("koinon-"))
	})

	It("runs every part with the shared Postgres and one session, and passes the verdict's 3", func() {
		fake.dirs = root + "/internal/agentd\n" + root + "/internal/asuite\n" + root + "/internal/money\n" + root + "/test/harnesses\n"
		fake.verdict = 3
		env["GINKGO_FLAGS"] = "--label-filter=x  -v"
		Expect(os.MkdirAll("reports/go", 0o755)).To(Succeed())
		Expect(os.WriteFile("reports/go/stale.xml", nil, 0o644)).To(Succeed())
		Expect(run()).To(Equal(3))
		Expect("reports/go/stale.xml").NotTo(BeAnExistingFile())

		pg := fake.find(filepath.Join(env["TMPDIR"]))
		Expect(pg).NotTo(BeNil())
		sid := envOf(pg, "TESTCONTAINERS_SESSION_ID")
		Expect(sid).To(MatchRegexp(`^koinon-\d+-\d+-\d+$`))
		Expect(envOf(pg, "TESTCONTAINERS_RYUK_DISABLED")).To(BeEmpty())

		gk := fake.find("go tool ginkgo")
		Expect(fake.line(gk)).To(Equal("go tool ginkgo -p --timeout=1h --junit-report=junit.xml --json-report=report.json --keep-separate-reports --output-dir=reports/go --keep-going --randomize-all --fail-on-empty --label-filter=x -v ./internal/agentd"))
		Expect(envOf(gk, "KOINON_PGTEST_DSN")).To(Equal("postgres://koinon-fake"))
		Expect(envOf(gk, "TESTCONTAINERS_SESSION_ID")).To(Equal(sid))

		rest := fake.find("go tool gotestsum --jsonfile")
		Expect(fake.line(rest)).To(Equal("go tool gotestsum --jsonfile reports/go/ginkgo-rest.gotest.jsonl --format standard-quiet -- -count=1 -timeout 20m ./internal/asuite -args -ginkgo.junit-report=junit.xml -ginkgo.json-report=report.json -ginkgo.fail-on-empty"))
		Expect(fake.find("go tool gotestsum --junitfile")).NotTo(BeNil())
		Expect(fake.last()).To(Equal("reports/go/testverdict.bin -reports reports/go -name go-test -expect docker,git,helm -parallel ./internal/agentd ./internal/agentd ./internal/asuite"))
		Expect("reports/go/testverdict.bin").NotTo(BeAnExistingFile())
		Expect(rcFile()).To(Equal("3\n"))
	})

	It("keeps the failing part's exit code and names it", func() {
		fake.dirs = root + "/internal/agentd\n"
		fake.ginkgoRC = 2
		env["KOINON_PGTEST_DSN"] = "postgres://given"
		env["PROCS"] = "3"
		env["GINKGO_TIMEOUT"] = "5m"
		Expect(run()).To(Equal(2))
		Expect(errb.String()).To(ContainSubstring("failing part(s): ginkgo -p (exit 2)"))
		Expect(fake.find("go build")).NotTo(BeNil()) // testverdict only
		Expect(fake.line(fake.find("go tool ginkgo"))).To(HavePrefix("go tool ginkgo --procs=3 --timeout=5m "))
		Expect(envOf(fake.find("go tool ginkgo"), "KOINON_PGTEST_DSN")).To(Equal("postgres://given"))
	})

	It("fails the run on a failed verdict and passes the expected requirements through", func() {
		fake.dirs = root + "/internal/asuite\n"
		fake.verdict = 1
		env["KOINON_PGTEST_DSN"] = "postgres://given"
		env["KOINON_EXPECT"] = "docker"
		Expect(run("./internal/asuite")).To(Equal(1))
		Expect(fake.last()).To(ContainSubstring("-expect docker ./internal/asuite"))
	})

	It("stops a run with a Ginkgo suite with 3 before any test when the Docker clock is off", func() {
		_, stub := stubDir()
		env["KOINON_DOCKER"] = stub("docker", `date -u -v-30S +%Y-%m-%dT%H:%M:%SZ 2>/dev/null || date -u -d "30 seconds ago" +%Y-%m-%dT%H:%M:%SZ`)
		env["KOINON_PGTEST_DSN"] = "postgres://given"
		fake.dirs = root + "/internal/agentd\n"
		Expect(run()).To(Equal(3))
		Expect(errb.String()).To(ContainSubstring("orb restart"))
		Expect(fake.find("go tool")).To(BeNil())
		Expect(rcFile()).To(Equal("3\n"))
	})

	It("turns a run during which a Mac slept into 3 with the notrun verdict line", func() {
		_, stub := stubDir()
		env["KOINON_UNAME"] = stub("uname", "echo Darwin")
		env["KOINON_CAFFEINATE"] = stub("caffeinate", "exit 0")
		env["KOINON_PMSET"] = stub("pmset", `case "$1 $2" in "-g log") for o in 0 1; do echo "$(date -v-"$o"S "+%Y-%m-%d %H:%M:%S" 2>/dev/null || date -d "-$o seconds" "+%Y-%m-%d %H:%M:%S") +0000 Sleep Entering Sleep"; done;; esac`)
		fake.dirs = root + "/internal/money\n"
		fake.plainRC = 1
		Expect(run()).To(Equal(3))
		Expect(out.String()).To(ContainSubstring(`go-test verdict: notrun reason="host slept"`))
		Expect(errb.String()).NotTo(ContainSubstring("failing part(s)"))
	})

	// A signal: the spec cancels the run's context as the signal goroutine of main does, at a point the
	// fake part reports through a FIFO. No time window decides a spec; Eventually only bounds a hang.
	Describe("stopped by a signal", func() {
		// The spec reads its paths from these, not from env: the run writes env while it runs.
		var started, gcFile, slots, tmpdir string
		BeforeEach(func() {
			started, gcFile, slots, tmpdir = mkfifo("started"), filepath.Join(GinkgoT().TempDir(), "gc"), GinkgoT().TempDir(), env["TMPDIR"]
			env["FAKE_STARTED"], env["FAKE_BLOCK"], env["FAKE_GC"] = started, mkfifo("block"), gcFile
			env["KOINON_PGTEST_DSN"] = "postgres://given"
			fake.dirs = root + "/internal/agentd\n" + root + "/internal/asuite\n" + root + "/internal/money\n"
		})
		// start runs the run in the background; stop cancels it as signal sig would; wait returns its code.
		start := func() (stop func(syscall.Signal), wait func() int) {
			ctx, cancel := context.WithCancelCause(context.Background())
			g := &goTest{root: root, env: env, stdout: &out, stderr: &errb, newCmd: fake.cmd}
			done := make(chan int, 1)
			go func() {
				defer GinkgoRecover()
				done <- g.run(ctx)
			}()
			return func(sig syscall.Signal) { cancel(sigCause{sig}) }, func() int {
				var rc int
				Eventually(done).WithTimeout(racescale.D(20 * time.Second)).Should(Receive(&rc))
				return rc
			}
		}
		// running waits until the fake part has started and returns its pid and the pid of its child.
		running := func() (int, int) {
			var line string
			Eventually(fromFIFO(started)).WithTimeout(racescale.D(20 * time.Second)).Should(Receive(&line))
			pid, err := strconv.Atoi(line)
			Expect(err).NotTo(HaveOccurred())
			b, err := os.ReadFile(gcFile)
			Expect(err).NotTo(HaveOccurred())
			gc, err := strconv.Atoi(strings.TrimSpace(string(b)))
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(func() {
				for _, p := range []int{-pid, pid, gc} {
					_ = syscall.Kill(p, syscall.SIGKILL)
				}
			})
			return pid, gc
		}
		noAfterLines := func() {
			Expect(errb.String()).NotTo(ContainSubstring("failing part(s)"))
			Expect(out.String()).NotTo(ContainSubstring("verdict"))
		}

		It("stops ginkgo -p, starts no later part and writes 128+n (SIGTERM: 143)", func() {
			fake.scripts = map[string]string{"go tool ginkgo": blockingPart(`trap 'exit 7' TERM`)}
			stop, wait := start()
			running()
			stop(syscall.SIGTERM)
			Expect(wait()).To(Equal(143))
			Expect(rcFile()).To(Equal("143\n"))
			Expect(fake.last()).To(HavePrefix("go tool ginkgo "))
			noAfterLines()
		})

		It("starts no next part when the part handles SIGINT itself and exits 1", func() {
			fake.scripts = map[string]string{"go tool ginkgo": blockingPart(`trap 'exit 1' INT`)}
			stop, wait := start()
			_, gc := running()
			stop(syscall.SIGINT)
			Expect(wait()).To(Equal(130))
			Expect(rcFile()).To(Equal("130\n"))
			Expect(fake.last()).To(HavePrefix("go tool ginkgo "))
			noAfterLines()
			// The part's child ignores SIGINT (a background job of sh): the SIGKILL to the group ends it.
			Eventually(alive(gc)).WithTimeout(racescale.D(10 * time.Second)).Should(MatchError(syscall.ESRCH))
		})

		It("sends the signal to every process of the part's group and leaves none behind", func() {
			mark := filepath.Join(GinkgoT().TempDir(), "mark")
			env["FAKE_MARK"] = mark
			// The part's child marks the SIGTERM it gets; the part waits for that child, so the SIGKILL
			// after the part cannot end the child before it marks.
			fake.scripts = map[string]string{"go tool ginkgo": `trap ':' TERM
(trap 'echo term >"$FAKE_MARK"; exit 0' TERM; cat "$FAKE_BLOCK" >/dev/null 2>&1 & wait $!) &
echo $! >"$FAKE_GC"
echo $$ >"$FAKE_STARTED"
wait $!
wait $!`}
			stop, wait := start()
			pid, gc := running()
			stop(syscall.SIGTERM)
			Expect(wait()).To(Equal(143))
			Expect(os.ReadFile(mark)).To(Equal([]byte("term\n")))
			Expect(alive(pid)()).To(MatchError(syscall.ESRCH))
			Eventually(alive(gc)).WithTimeout(racescale.D(10 * time.Second)).Should(MatchError(syscall.ESRCH))
		})

		It("starts no Postgres server and removes its directory when the signal comes during its build", func() {
			delete(env, "KOINON_PGTEST_DSN")
			fake.dirs = root + "/internal/agentd\n"
			fake.scripts = map[string]string{"./hack/pgserver": blockingPart("")}
			stop, wait := start()
			running()
			stop(syscall.SIGTERM)
			Expect(wait()).To(Equal(143))
			Expect(fake.find(tmpdir)).To(BeNil())
			Expect(fake.find("go tool")).To(BeNil())
			Expect(filepath.Glob(filepath.Join(tmpdir, "go-test-pg.*"))).To(BeEmpty())
		})

		It("stops the Postgres server and removes its directory when the signal comes before its DSN", func() {
			delete(env, "KOINON_PGTEST_DSN")
			fake.dirs = root + "/internal/agentd\n"
			fake.scripts = map[string]string{"-dsn-file": blockingPart("")} // a server that writes no DSN
			stop, wait := start()
			pid, gc := running()
			stop(syscall.SIGTERM)
			Expect(wait()).To(Equal(143))
			Expect(alive(pid)()).To(MatchError(syscall.ESRCH))
			Eventually(alive(gc)).WithTimeout(racescale.D(10 * time.Second)).Should(MatchError(syscall.ESRCH))
			Expect(fake.find("go tool")).To(BeNil())
			Expect(filepath.Glob(filepath.Join(tmpdir, "go-test-pg.*"))).To(BeEmpty())
		})

		It("stops the wait for a slot, keeps the other owner's slot and checks no Docker", func() {
			owner := liveProcess()
			Expect(os.MkdirAll(filepath.Join(slots, "slot.1"), 0o755)).To(Succeed())
			Expect(os.WriteFile(filepath.Join(slots, "slot.1", "pid"), []byte(strconv.Itoa(owner)+"\n"), 0o644)).To(Succeed())
			_, stub := stubDir()
			asked := filepath.Join(GinkgoT().TempDir(), "docker-asked")
			env["KOINON_DOCKER"] = stub("docker", `touch "`+asked+`"`)
			env["KOINON_GO_SLOTS"], env["KOINON_GO_SLOTS_DIR"], env["KOINON_GO_SLOT_POLL"] = "1", slots, "0.05"
			stop, wait := start()
			Eventually(errb.String).WithTimeout(racescale.D(10 * time.Second)).Should(ContainSubstring("waiting for a slot"))
			stop(syscall.SIGTERM)
			Expect(wait()).To(Equal(143))
			Expect(rcFile()).To(Equal("143\n"))
			b, err := os.ReadFile(filepath.Join(slots, "slot.1", "pid"))
			Expect(err).NotTo(HaveOccurred())
			Expect(string(b)).To(Equal(strconv.Itoa(owner) + "\n"))
			Expect(asked).NotTo(BeAnExistingFile())
			Expect(fake.find("go tool")).To(BeNil())
		})

		It("cleans up after the part ended, in the order of the EXIT trap, and writes the status last", func() {
			delete(env, "KOINON_PGTEST_DSN")
			fake.dirs = root + "/internal/agentd\n"
			log, holdFIFO, rcFIFO := filepath.Join(GinkgoT().TempDir(), "log"), mkfifo("hold"), mkfifo("rc")
			env["FAKE_LOG"], env["FAKE_HOLD"] = log, holdFIFO
			env["KOINON_GO_SLOTS"], env["KOINON_GO_SLOTS_DIR"] = "1", slots
			env["KOINON_RC_FILE"] = rcFIFO
			fake.scripts = map[string]string{
				// The part holds in its trap until the spec closes FAKE_HOLD: stopped, but not ended.
				"go tool ginkgo": blockingPart(`trap 'cat "$FAKE_HOLD" >/dev/null; echo part-ended >>"$FAKE_LOG"; exit 7' TERM`),
				"-dsn-file": `trap 'echo pg-stopped >>"$FAKE_LOG"; exit 0' TERM
printf postgres://koinon-fake >"$2"
cat "$FAKE_BLOCK" >/dev/null 2>&1 &
wait $!`,
			}
			slotHeld := func() string { b, _ := os.ReadFile(filepath.Join(slots, "slot.1", "pid")); return string(b) }
			pgDirs := func() []string { d, _ := filepath.Glob(filepath.Join(tmpdir, "go-test-pg.*")); return d }
			logged := func() string { b, _ := os.ReadFile(log); return string(b) }
			me := strconv.Itoa(os.Getpid()) + "\n"

			stop, wait := start()
			running()
			stop(syscall.SIGTERM)
			var hold *os.File
			Eventually(openFIFO(holdFIFO, os.O_WRONLY)).WithTimeout(racescale.D(20 * time.Second)).Should(Receive(&hold))
			// The part is in its trap: nothing is cleaned up yet.
			Expect(slotHeld()).To(Equal(me))
			Expect(pgDirs()).To(HaveLen(1))
			Expect(logged()).To(BeEmpty())
			Expect(hold.Close()).To(Succeed())

			// The status file opens for writing only after the cleanup.
			var rc *os.File
			Eventually(openFIFO(rcFIFO, os.O_RDONLY)).WithTimeout(racescale.D(20 * time.Second)).Should(Receive(&rc))
			Expect(logged()).To(Equal("part-ended\npg-stopped\n"))
			Expect(filepath.Join(slots, "slot.1")).NotTo(BeADirectory())
			Expect(pgDirs()).To(BeEmpty())
			b, err := io.ReadAll(rc)
			Expect(err).NotTo(HaveOccurred())
			Expect(rc.Close()).To(Succeed())
			Expect(string(b)).To(Equal("143\n"))
			Expect(wait()).To(Equal(143))
		})
	})
})

// blockingPart is the script of a fake part: it runs trap, starts a child that blocks on the FIFO
// FAKE_BLOCK (its pid into FAKE_GC), says that it started (its pid into the FIFO FAKE_STARTED) and waits for
// the child. The child's output goes to /dev/null, so it holds no pipe of the run open.
func blockingPart(trap string) string {
	return trap + `
cat "$FAKE_BLOCK" >/dev/null 2>&1 &
echo $! >"$FAKE_GC"
echo $$ >"$FAKE_STARTED"
wait $!`
}

// mkfifo makes a named pipe in a new temporary directory.
func mkfifo(name string) string {
	p := filepath.Join(GinkgoT().TempDir(), name)
	Expect(syscall.Mkfifo(p, 0o600)).To(Succeed())
	return p
}

// openFIFO opens the FIFO p in the background; the open returns once the other end is open. After the
// spec, an open that still waits gets its other end, so no goroutine stays blocked.
func openFIFO(p string, flag int) <-chan *os.File {
	ch := make(chan *os.File, 1)
	go func() {
		if f, err := os.OpenFile(p, flag, 0); err == nil {
			ch <- f
		}
	}()
	DeferCleanup(func() {
		other := os.O_RDONLY
		if flag == os.O_RDONLY {
			other = os.O_WRONLY
		}
		if f, err := os.OpenFile(p, other|syscall.O_NONBLOCK, 0); err == nil {
			_ = f.Close()
		}
		select {
		case f := <-ch:
			_ = f.Close()
		default:
		}
	})
	return ch
}

// fromFIFO reads the FIFO p in the background, until its writer closes it.
func fromFIFO(p string) <-chan string {
	out := make(chan string, 1)
	opened := openFIFO(p, os.O_RDONLY)
	go func() {
		f := <-opened
		b, _ := io.ReadAll(f)
		out <- strings.TrimSpace(string(b))
	}()
	return out
}

// alive is kill -0 on pid: nil while the process lives, ESRCH when it is gone.
func alive(pid int) func() error {
	return func() error { return syscall.Kill(pid, 0) }
}

// The process itself: TestMain runs this test binary as `gates` when KOINON_GATES_MAIN=1. The run is a
// heavy one (a slot, the shared Postgres server, ginkgo -p) with a fake go on PATH; the spec sends real
// signals to the process.
var _ = Describe("gates go-test as a process", func() {
	type ended struct {
		ws          syscall.WaitStatus
		output      string
		rc, mark    string
		pgDirs      []string
		slot        string
		part, child int
		pg          int
	}
	// runGates starts gates go-test (behind the command prefix, if any), waits until its part runs, sends
	// sigs one after the other and returns how the process and its run ended.
	// With release set, the part ends with status 0 after the signals, so a run that goes on completes.
	release := false
	runGates := func(prefix []string, sigs ...syscall.Signal) ended {
		dir, tmp, slots := GinkgoT().TempDir(), GinkgoT().TempDir(), GinkgoT().TempDir()
		Expect(os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module "+project.ModulePath+"\n"), 0o644)).To(Succeed())
		bin, stub := stubDir()
		started, gcFile, pgFile := mkfifo("started"), filepath.Join(dir, "gc"), filepath.Join(dir, "pg")
		rcf, mark := filepath.Join(dir, "rc"), filepath.Join(dir, "mark")
		stub("go", `case "$1 $2" in
"list -f") echo "$FAKE_ROOT/internal/agentd" ;;
"build -o") [ "$4" = ./hack/pgserver ] && printf '#!/bin/sh\necho $$ >"$FAKE_PG"\nprintf postgres://koinon-fake >"$2"\nexec cat "$FAKE_BLOCK" >/dev/null 2>&1\n' >"$3" && chmod +x "$3"
[ "$4" = ./hack/testverdict ] && printf '#!/bin/sh\nexit 0\n' >"$3" && chmod +x "$3"
true ;;
"tool ginkgo")
trap 'echo TERM >"$FAKE_MARK"; exit 7' TERM
trap 'echo QUIT >"$FAKE_MARK"; exit 7' QUIT
trap 'exit 0' USR1
`+blockingPart("")+` ;;
esac`)
		uname := stub("uname", "echo Linux")
		logf, err := os.Create(filepath.Join(dir, "out"))
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(logf.Close)

		args := append(append([]string{}, prefix...), os.Args[0], "go-test")
		c := exec.CommandContext(context.Background(), args[0], args[1:]...)
		c.Dir = dir
		c.Env = append(os.Environ(), "KOINON_GATES_MAIN=1", "PATH="+bin+":"+os.Getenv("PATH"), "PWD="+dir,
			"FAKE_ROOT="+dir, "FAKE_STARTED="+started, "FAKE_BLOCK="+mkfifo("block"), "FAKE_GC="+gcFile,
			"FAKE_PG="+pgFile, "FAKE_MARK="+mark, "KOINON_UNAME="+uname, "KOINON_RC_FILE="+rcf, "TMPDIR="+tmp,
			"KOINON_DOCKER=koinon-no-such-docker", "KOINON_PGTEST_DSN=", "KOINON_GO_SLOTS=1", "KOINON_GO_SLOTS_DIR="+slots)
		c.Stdout, c.Stderr = logf, logf
		Expect(c.Start()).To(Succeed())
		waited := make(chan error, 1)
		go func() { waited <- c.Wait() }()
		DeferCleanup(func() { _ = c.Process.Kill() })

		var e ended
		var line string
		Eventually(fromFIFO(started)).WithTimeout(racescale.D(30 * time.Second)).Should(Receive(&line))
		atoi := func(s string) int {
			n, err := strconv.Atoi(strings.TrimSpace(s))
			Expect(err).NotTo(HaveOccurred())
			return n
		}
		readInt := func(p string) int {
			b, err := os.ReadFile(p)
			Expect(err).NotTo(HaveOccurred())
			return atoi(string(b))
		}
		e.part, e.child, e.pg = atoi(line), readInt(gcFile), readInt(pgFile)
		DeferCleanup(func() {
			for _, p := range []int{-e.part, e.part, e.child, -e.pg, e.pg} {
				_ = syscall.Kill(p, syscall.SIGKILL)
			}
		})

		for _, sig := range sigs {
			Expect(c.Process.Signal(sig)).To(Succeed())
		}
		if release {
			Expect(syscall.Kill(e.part, syscall.SIGUSR1)).To(Succeed()) // the part exits 0
		}
		Eventually(waited).WithTimeout(racescale.D(30 * time.Second)).Should(Receive())
		ws, ok := c.ProcessState.Sys().(syscall.WaitStatus)
		Expect(ok).To(BeTrue())
		e.ws = ws
		read := func(p string) string { b, _ := os.ReadFile(p); return string(b) }
		e.output, e.rc, e.mark = read(filepath.Join(dir, "out")), read(rcf), read(mark)
		e.pgDirs, _ = filepath.Glob(filepath.Join(tmp, "go-test-pg.*"))
		e.slot = read(filepath.Join(slots, "slot.1", "pid"))
		return e
	}
	// stoppedAll: the part got sig, and nothing of the run is left: the part, its child, the Postgres
	// server, its directory and the slot.
	stoppedAll := func(e ended, sig, rc string) {
		Expect(e.rc).To(Equal(rc), "output:\n%s", e.output)
		Expect(e.mark).To(Equal(sig + "\n"))
		Expect(alive(e.part)()).To(MatchError(syscall.ESRCH))
		Expect(alive(e.pg)()).To(MatchError(syscall.ESRCH))
		Eventually(alive(e.child)).WithTimeout(racescale.D(10 * time.Second)).Should(MatchError(syscall.ESRCH))
		Expect(e.pgDirs).To(BeEmpty())
		Expect(e.slot).To(BeEmpty())
	}

	It("ends by the SIGTERM it got, after it stopped the running part and cleaned up", func() {
		e := runGates(nil, syscall.SIGTERM)
		Expect(e.ws.Signaled()).To(BeTrue(), "exit status %d, output:\n%s", e.ws.ExitStatus(), e.output)
		Expect(e.ws.Signal()).To(Equal(syscall.SIGTERM))
		stoppedAll(e, "TERM", "143\n")
	})

	It("ignores SIGQUIT: the run goes on, completes, exits 0 and writes 0 to the status file", func() {
		release = true
		DeferCleanup(func() { release = false })
		e := runGates(nil, syscall.SIGQUIT)
		Expect(e.ws.Exited()).To(BeTrue(), "signal %v, output:\n%s", e.ws.Signal(), e.output)
		Expect(e.ws.ExitStatus()).To(Equal(0), "output: %q", e.output)
		Expect(e.rc).To(Equal("0\n"), "output:\n%s", e.output)
		Expect(e.mark).To(BeEmpty(), "the part got no signal")
		Expect(e.pgDirs).To(BeEmpty())
		Expect(e.slot).To(BeEmpty())
	})

	It("completes a run when the stop signals and SIGQUIT were ignored when it started", func() {
		dir := GinkgoT().TempDir()
		Expect(os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module "+project.ModulePath+"\n"), 0o644)).To(Succeed())
		bin, stub := stubDir()
		stub("go", `case "$1 $2" in "list -f") echo "$FAKE_ROOT/internal/money" ;; esac`)
		rcf := filepath.Join(dir, "rc")
		c := exec.CommandContext(context.Background(), "sh", "-c", `trap '' HUP INT TERM QUIT; exec "$@"`, "sh", os.Args[0], "go-test")
		c.Dir = dir
		c.Env = append(os.Environ(), "KOINON_GATES_MAIN=1", "PATH="+bin+":"+os.Getenv("PATH"), "PWD="+dir, "FAKE_ROOT="+dir,
			"KOINON_UNAME="+stub("uname", "echo Linux"), "KOINON_RC_FILE="+rcf, "TMPDIR="+GinkgoT().TempDir())
		out, err := c.CombinedOutput()
		Expect(err).NotTo(HaveOccurred(), "output:\n%s", out)
		Expect(os.ReadFile(rcf)).To(Equal([]byte("0\n")))
	})

	It("keeps a SIGHUP and a SIGINT ignored that were ignored when it started", func() {
		e := runGates([]string{"sh", "-c", `trap '' HUP INT; exec "$@"`, "sh"}, syscall.SIGHUP, syscall.SIGINT, syscall.SIGTERM)
		Expect(e.ws.Signaled()).To(BeTrue(), "exit status %d, output:\n%s", e.ws.ExitStatus(), e.output)
		Expect(e.ws.Signal()).To(Equal(syscall.SIGTERM))
		stoppedAll(e, "TERM", "143\n")
	})
})
