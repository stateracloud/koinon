// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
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
	made     []*exec.Cmd
	asked    map[*exec.Cmd]string // the command line the run asked for
}

func (f *fakeCmds) cmd(name string, args ...string) *exec.Cmd {
	all := name + " " + strings.Join(args, " ")
	sh := func(script string, a ...string) *exec.Cmd {
		c := exec.CommandContext(context.Background(), "sh", append([]string{"-c", script, "sh"}, a...)...)
		if f.asked == nil {
			f.asked = map[*exec.Cmd]string{}
		}
		f.asked[c] = all
		f.made = append(f.made, c)
		return c
	}
	exit := func(rc int) string { return "exit " + strconv.Itoa(rc) }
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
		return g.run()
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
})
