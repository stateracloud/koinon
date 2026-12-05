// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// go-test: the Go test run of CI (`make test-go`), the Go form of hack/go-test.sh. The suites listed in
// parallelSuites run with Ginkgo's parallel mode (-p, one OS process per core), every other package
// with plain `go test` (old issue 222).
//
// A suite may be listed only when each parallel process is isolated: pgtest.Start and
// pgtest.StartTemplate run in every process's BeforeSuite, so each process gets databases of its own,
// and the suite binds no fixed port and writes no fixed path. Add a suite after checking that; do not
// serialise a suite to hide shared state, fix the state.
//
// One Postgres per run (old issue 224): the run starts one server (hack/pgserver) and passes its DSN in
// KOINON_PGTEST_DSN, and every test process of the run creates its databases there as copies of one
// template migrated once per run (internal/testing/pgtest). Durable suites keep a container per
// process. Without Docker no server starts and the suites skip as before (testenv); with
// KOINON_PGTEST_DSN already set, that server is used.
//
// Exit codes alone do not show that a suite ran (old issue 507), so every Ginkgo suite also writes a
// JSON report, and hack/testverdict gives each one PASS, FAIL, SKIPPED or NOT RUN. FAIL and NOT RUN
// fail the run; a requirement listed in KOINON_REQUIRE (CI sets it) turns a skip into a failure.
//
// Exit codes: 0 ok, 1 failed (or the exit code of the failing part), 3 incomplete: an expected
// requirement (docker, git, helm by default; KOINON_EXPECT overrides, a comma list) was missing, Docker
// failed its preflight, or the host slept.
//
// Arguments: PKG... (default ./...; the parallel suites among PKG still run with -p); --list prints
// the parallel suites; --goflags prints GOFLAGS with the testing tag. Extra Ginkgo flags come from
// GINKGO_FLAGS, a process count from PROCS, timeouts from GO_TEST_TIMEOUT (default 20m per package)
// and GINKGO_TIMEOUT (default 1h, one budget for the whole `ginkgo -p` run).
//
// Per-spec reports (old issue 221): JUnit XML goes to REPORT_DIR (default reports/go, git-ignored),
// one file per Ginkgo suite, and go-test.xml from `gotestsum --junitfile` for the packages with only
// plain tests. The Ginkgo JSON reports sit next to them (*_report.json), with the go test events
// (*.gotest.jsonl). Nothing reruns a failed spec. No test result reuse (#682): `go test` runs with
// -count=1; `ginkgo -p` never uses Go's test cache.
//
// KOINON_RC_FILE: when set, the final exit status is also written to that file, because `make` turns
// every failing recipe into exit 2.
//
// Host guards (issue 551, host.go): on macOS the run holds `caffeinate -i -s -w <pid>`; Docker must
// answer and its clock agree with the host's (exit 3 otherwise); a run during which `pmset -g log`
// shows a Sleep ends with exit 3 and `go-test verdict: notrun reason="host slept"`; at most
// KOINON_GO_SLOTS (default 2) heavy runs share a Mac, with --procs=4 each unless PROCS is set.

// parallelSuites run under `ginkgo -p`; hack/go-test-test.sh checks each one.
var parallelSuites = []string{
	"./internal/agentd",
	"./internal/runoutcome",
	"./internal/scheduler",
	"./internal/api",
	"./internal/durable",
	"./internal/checkpoint",
	"./internal/sealed",
	"./internal/compat",
	"./internal/properties",
}

// mergeGoflags adds the `testing` tag to GOFLAGS. Tests build with it, as kopia's own unit tests do:
// kopia then makes repositories with an instant key derivation instead of scrypt (#576). Go keeps only
// the last -tags in GOFLAGS, so the tag is merged into the tags already there (-tags=a,b, quoted and
// --tags spellings), once.
func mergeGoflags(goflags string) string {
	tags := []string{"testing"}
	var others []string
	unquote := strings.NewReplacer(`"`, "", `'`, "")
	for _, w := range strings.Fields(goflags) {
		n := unquote.Replace(w)
		if strings.HasPrefix(n, "-tags=") || strings.HasPrefix(n, "--tags=") {
			_, v, _ := strings.Cut(n, "=")
			tags = append(tags, strings.Split(v, ",")...)
			continue
		}
		others = append(others, w)
	}
	var uniq []string
	seen := map[string]bool{}
	for _, t := range tags {
		if t != "" && !seen[t] {
			seen[t] = true
			uniq = append(uniq, t)
		}
	}
	out := strings.Join(others, " ")
	if out != "" {
		out += " "
	}
	return out + "-tags=" + strings.Join(uniq, ",")
}

// finalRC combines the exit code of the test parts with the verdict's: the verdict's 3 (incomplete)
// counts when every part passed, any other non-zero verdict fails the run.
func finalRC(rc, vrc int) int {
	switch {
	case vrc == 3 && rc == 0:
		return 3
	case vrc != 0 && vrc != 3:
		return 1
	}
	return rc
}

// splitDirs sorts the package directories of `go list`: the listed parallel suites go to `ginkgo -p`,
// every other Ginkgo suite to `go test` (packages run concurrently, each with its own timeout), plain
// packages to gotestsum. Without named packages test/harnesses is left out: it needs the harness
// images (make test-harnesses).
func splitDirs(dirs []string, cwd string, named bool, isGinkgo func(string) bool) (parallel, rest, plain []string) {
	for _, dir := range dirs {
		if dir == "" {
			continue
		}
		if strings.HasPrefix(dir, cwd) {
			dir = "." + strings.TrimPrefix(dir, cwd)
		}
		if !named && dir == "./test/harnesses" {
			continue
		}
		switch {
		case contains(parallelSuites, dir):
			parallel = append(parallel, dir)
		case isGinkgo(dir):
			rest = append(rest, dir)
		default:
			plain = append(plain, dir)
		}
	}
	return parallel, rest, plain
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// isGinkgoDir: a *_test.go file of dir calls RunSpecs.
func isGinkgoDir(dir string) bool {
	files, _ := filepath.Glob(filepath.Join(dir, "*_test.go"))
	for _, f := range files {
		if b, err := os.ReadFile(f); err == nil && bytes.Contains(b, []byte("RunSpecs(")) { //nolint:gosec // a test file of the module
			return true
		}
	}
	return false
}

type goTest struct {
	root           string
	args           []string
	env            map[string]string
	stdout, stderr io.Writer
	newCmd         func(name string, args ...string) *exec.Cmd

	host    *host
	mu      sync.Mutex
	current *exec.Cmd // the part running now, for a signal to stop
	pg      *exec.Cmd
	pgDone  chan struct{}
	pgDir   string
	cleaned sync.Once
}

func (g *goTest) getenv(k string) string { return g.env[k] }

func (g *goTest) say(format string, a ...any) {
	_, _ = fmt.Fprintf(g.stderr, msgPrefix+format+"\n", a...)
}

// environ is the environment of every child.
func (g *goTest) environ() []string {
	out := make([]string, 0, len(g.env))
	for k, v := range g.env {
		out = append(out, k+"="+v)
	}
	sort.Strings(out)
	return out
}

func (g *goTest) command(name string, args ...string) *exec.Cmd {
	c := g.newCmd(name, args...)
	c.Env = g.environ()
	c.Stdout = g.stdout
	c.Stderr = g.stderr
	return c
}

// runCmd runs one command in the foreground and returns its exit code (1 when it did not start).
func (g *goTest) runCmd(name string, args ...string) int {
	c := g.command(name, args...)
	if err := c.Start(); err != nil {
		_, _ = fmt.Fprintln(g.stderr, msgPrefix+err.Error())
		return 1
	}
	g.mu.Lock()
	g.current = c
	g.mu.Unlock()
	err := c.Wait()
	g.mu.Lock()
	g.current = nil
	g.mu.Unlock()
	return exitCode(err)
}

func exitCode(err error) int {
	if err == nil {
		return 0
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			return 128 + int(ws.Signal())
		}
		if ee.ExitCode() > 0 {
			return ee.ExitCode()
		}
	}
	return 1
}

// main is the run with the signal handling of the script's EXIT trap: on SIGINT, SIGTERM or SIGHUP the
// running part gets the signal, the guards and the Postgres server are cleaned up and the status is
// written to KOINON_RC_FILE.
func (g *goTest) main() int {
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	go func() {
		s := <-sigs
		n := 128 + int(s.(syscall.Signal))
		g.mu.Lock()
		if g.current != nil && g.current.Process != nil {
			_ = g.current.Process.Signal(s)
		}
		g.mu.Unlock()
		g.cleanup(n)
		os.Exit(n)
	}()
	return g.run()
}

func (g *goTest) writeRC(rc int) {
	if f := g.getenv("KOINON_RC_FILE"); f != "" {
		_ = os.WriteFile(f, []byte(strconv.Itoa(rc)+"\n"), 0o644) //nolint:gosec // the caller's status file
	}
}

// cleanup ends the run once: keep-awake, the slot, the Postgres server, then the status file.
func (g *goTest) cleanup(rc int) {
	g.cleaned.Do(func() {
		// Under mu: a signal can arrive while the run sets these; the run sets each under mu, and starts
		// pgserver under it, so cleanup never misses a server that was started.
		g.mu.Lock()
		h, pg, pgDone, pgDir := g.host, g.pg, g.pgDone, g.pgDir
		g.mu.Unlock()
		if h != nil {
			h.stopKeepAwake()
			h.releaseSlot()
		}
		if pg != nil && pg.Process != nil {
			_ = pg.Process.Signal(syscall.SIGTERM)
			<-pgDone
		}
		if pgDir != "" {
			_ = os.RemoveAll(pgDir)
		}
		g.writeRC(rc)
	})
}

func (g *goTest) run() int {
	g.env["GOFLAGS"] = mergeGoflags(g.getenv("GOFLAGS"))
	if len(g.args) > 0 && g.args[0] == "--goflags" {
		_, _ = fmt.Fprintln(g.stdout, g.env["GOFLAGS"])
		return 0
	}
	if len(g.args) > 0 && g.args[0] == "--list" {
		for _, s := range parallelSuites {
			_, _ = fmt.Fprintln(g.stdout, s)
		}
		return 0
	}
	// From here on every exit is a run: the status goes to KOINON_RC_FILE (a listing is not a run).
	rc := g.runTests()
	g.cleanup(rc)
	return rc
}

func (g *goTest) runTests() int {
	h := &host{getenv: g.getenv, stderr: g.stderr, pid: os.Getpid()}
	g.mu.Lock()
	g.host = h
	g.mu.Unlock()
	h.keepAwake(os.Getpid())

	// Four processes per run on a Mac (two runs at once), Ginkgo's default (one per core) elsewhere.
	procs := "-p"
	if p := g.getenv("PROCS"); p != "" {
		procs = "--procs=" + p
	} else if h.isMac() {
		procs = "--procs=4"
	}
	goTimeout := g.getenvOr("GO_TEST_TIMEOUT", "20m")
	ginkgoTimeout := g.getenvOr("GINKGO_TIMEOUT", "1h")

	reportDir := g.getenvOr("REPORT_DIR", "reports/go")
	if err := os.MkdirAll(reportDir, 0o750); err != nil {
		g.say("%v", err)
		return 1
	}
	// Stale files from an earlier run would read as this run's results.
	for _, pat := range []string{"*.xml", "*.json", "*.jsonl"} {
		old, _ := filepath.Glob(filepath.Join(reportDir, pat))
		for _, f := range old {
			_ = os.Remove(f)
		}
	}

	pkgs := g.args
	if len(pkgs) == 0 {
		pkgs = []string{"./..."}
	}
	// Listed first and on its own: a failing `go list` (a bad package argument) fails the run.
	var listOut bytes.Buffer
	list := g.command("go", append([]string{"list", "-f", "{{.Dir}}"}, pkgs...)...)
	list.Stdout = &listOut
	if err := list.Run(); err != nil {
		g.say("go list %s failed", strings.Join(pkgs, " "))
		return 1
	}
	parallel, rest, plain := splitDirs(strings.Split(listOut.String(), "\n"), g.root, len(g.args) > 0, isGinkgoDir)
	heavy := len(parallel)+len(rest) > 0

	// A heavy run (Ginkgo suites, the shared Postgres) takes one of the machine's slots and checks
	// Docker first; a bad package argument or a plain-only run does neither (issue 551).
	if heavy {
		if err := h.acquireSlot(context.Background()); err != nil {
			g.say("%v", err)
			return 1
		}
		if h.dockerPreflight() != 0 {
			return 3
		}
	}
	// The sleep window starts here, with the suites: waiting for a slot can last as long as another
	// heavy run, and a Sleep in that wait did not touch these results.
	runStart := time.Now().Format(time.DateTime)

	// One testcontainers session for the whole run (#171): a fixed session ID, set before
	// hack/pgserver starts, is inherited by pgserver and by every test process; pgserver holds a reaper
	// connection until the run ends, so Ryuk stays up the whole run. Ryuk stays on.
	if g.getenv("TESTCONTAINERS_SESSION_ID") == "" {
		g.env["TESTCONTAINERS_SESSION_ID"] = fmt.Sprintf("koinon-%d-%d-%d%d", os.Getpid(), time.Now().Unix(), rand.IntN(32768), rand.IntN(32768)) //nolint:gosec // a session name, not a secret
	}

	if g.getenv("KOINON_PGTEST_DSN") == "" && heavy {
		if rc := g.startPostgres(); rc != 0 {
			return rc
		}
	}

	rc := 0
	var failed []string
	part := func(label string, prc int) {
		if prc != 0 {
			rc = prc
			failed = append(failed, fmt.Sprintf("%s (exit %d)", label, prc))
		}
	}
	// Run all parts so one CI run reports every failing package.
	if len(parallel) > 0 {
		args := []string{
			"tool", "ginkgo", procs, "--timeout=" + ginkgoTimeout, "--junit-report=junit.xml", "--json-report=report.json",
			"--keep-separate-reports", "--output-dir=" + reportDir, "--keep-going", "--randomize-all", "--fail-on-empty",
		}
		args = append(args, strings.Fields(g.getenv("GINKGO_FLAGS"))...)
		part("ginkgo -p", g.runCmd("go", append(args, parallel...)...))
	}
	if len(rest) > 0 {
		for _, d := range rest {
			_ = os.Remove(filepath.Join(d, "junit.xml"))
			_ = os.Remove(filepath.Join(d, "report.json"))
		}
		// Through gotestsum for its go test -json events: a plain test in a suite's package that skips
		// through testenv.RequireT is seen only there (the chart contract test without helm).
		args := []string{
			"tool", "gotestsum", "--jsonfile", reportDir + "/ginkgo-rest.gotest.jsonl", "--format", "standard-quiet", "--",
			"-count=1", "-timeout", goTimeout,
		}
		args = append(args, rest...)
		args = append(args, "-args", "-ginkgo.junit-report=junit.xml", "-ginkgo.json-report=report.json", "-ginkgo.fail-on-empty")
		part("serial Ginkgo suites", g.runCmd("go", args...))
		for _, d := range rest {
			n := strings.ReplaceAll(strings.TrimPrefix(d, "./"), "/", "_")
			moveIfThere(filepath.Join(d, "junit.xml"), filepath.Join(reportDir, n+"_junit.xml"))
			moveIfThere(filepath.Join(d, "report.json"), filepath.Join(reportDir, n+"_report.json"))
		}
	}
	if len(plain) > 0 {
		args := []string{
			"tool", "gotestsum", "--junitfile", reportDir + "/go-test.xml", "--jsonfile", reportDir + "/go-test.gotest.jsonl",
			"--format", "pkgname", "--", "-count=1", "-timeout", goTimeout,
		}
		part("plain packages", g.runCmd("go", append(args, plain...)...))
	}

	// The verdict over every Ginkgo suite of this run; it fails the run for a suite that did not run.
	suites := append(append([]string{}, parallel...), rest...)
	var events, pflags []string
	// ginkgo -p emits no go test events: the verdict fails a plain RequireT test in these packages.
	for _, d := range parallel {
		pflags = append(pflags, "-parallel", d)
	}
	jsonl, _ := filepath.Glob(reportDir + "/*.gotest.jsonl")
	for _, f := range jsonl {
		events = append(events, "-gotest-json", f)
	}
	if len(suites)+len(events) > 0 {
		// Built, not `go run`: go run reports any non-zero exit of the program as 1, hiding the 3.
		bin := reportDir + "/testverdict.bin"
		if g.runCmd("go", "build", "-o", bin, "./hack/testverdict") != 0 {
			return 1
		}
		expect := g.getenvOr("KOINON_EXPECT", "docker,git,helm")
		args := append([]string{"-reports", reportDir, "-name", "go-test", "-expect", expect}, events...)
		args = append(append(args, pflags...), suites...)
		name := bin
		if !strings.Contains(name, "/") {
			name = "./" + name
		}
		vrc := g.runCmd(name, args...)
		_ = os.Remove(bin)
		rc = finalRC(rc, vrc)
	}

	// A host that slept makes the run invalid, whatever the suites reported.
	if h.sleptBetween(runStart, time.Now().Format(time.DateTime)) {
		g.say("the host slept during this run (pmset -g log); the results mean nothing")
		_, _ = fmt.Fprintln(g.stdout, `go-test verdict: notrun reason="host slept"`)
		rc = 3
		failed = nil
	}
	// The verdict counts Ginkgo specs only: a plain test that failed shows there as "0 failed". Name the
	// failing part (old issue 512).
	if len(failed) > 0 {
		g.say("failing part(s): %s; the verdict line above counts Ginkgo specs only, see the '=== FAIL' lines of the go test output", strings.Join(failed, " "))
	}
	return rc
}

func (g *goTest) getenvOr(k, def string) string {
	if v := g.getenv(k); v != "" {
		return v
	}
	return def
}

func moveIfThere(from, to string) {
	if _, err := os.Stat(from); err == nil {
		_ = os.Rename(from, to)
	}
}

// startPostgres starts the run's shared Postgres (hack/pgserver). The DSN goes through a private
// temporary directory, not the report directory, which CI uploads. A server that does not start is
// not an error: each test process then starts its own or skips.
func (g *goTest) startPostgres() int {
	dir, err := os.MkdirTemp(g.getenvOr("TMPDIR", "/tmp"), "go-test-pg.")
	if err != nil {
		g.say("%v", err)
		return 1
	}
	g.mu.Lock()
	g.pgDir = dir
	g.mu.Unlock()
	bin := filepath.Join(dir, "pgserver")
	if g.runCmd("go", "build", "-o", bin, "./hack/pgserver") != 0 {
		return 1
	}
	dsnFile := filepath.Join(dir, "dsn")
	c := g.command(bin, "-dsn-file", dsnFile)
	done := make(chan struct{})
	// Start and record the server under mu: a signal's cleanup waits for both, so it never misses a
	// server that started.
	g.mu.Lock()
	if err := c.Start(); err != nil {
		g.mu.Unlock()
		g.say("%v", err)
		return 1
	}
	go func() { _ = c.Wait(); close(done) }()
	g.pgDone = done
	g.pg = c
	g.mu.Unlock()
	for {
		if st, err := os.Stat(dsnFile); err == nil && st.Size() > 0 {
			break
		}
		select {
		case <-done:
		case <-time.After(200 * time.Millisecond):
			continue
		}
		break
	}
	if b, err := os.ReadFile(dsnFile); err == nil && len(b) > 0 { //nolint:gosec // the DSN file in this run's own temporary directory
		g.env["KOINON_PGTEST_DSN"] = strings.TrimRight(string(b), "\n")
		return 0
	}
	<-done
	g.mu.Lock()
	g.pg = nil
	g.mu.Unlock()
	g.say("no shared Postgres for this run (above); each test process starts its own or skips")
	return 0
}
