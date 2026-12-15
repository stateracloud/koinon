// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/stateracloud/koinon/hack/internal/pathrules"
)

// lane: the local gate command (koinon#321), it replaced the bash form (ADR 0118 group port,
// #1689; deleted in #1690). It runs the CI gates a change touches and blocks until it has a verdict. Same arguments,
// environment, test hooks, log directory, verdict lines, --start/--wait files and exit codes; the usage
// text below holds the contract. hack/lane-gates-test.sh runs the cases against this form.
//
// The heavy CI jobs come from `changes ci` (hack/cmd/changes over hack/internal/pathrules, built once
// into the run's directory), not from the bash change detection (deleted in #1690); the gates of preflight from this binary's own
// `preflight` subcommand (a copy of the binary in the run's directory, so a cleaned Go build cache does
// not break a long run). The `lane` lines of the rules (HACK_PATHS_RULES, else hack/paths.rules of the
// repository root) say which local gate stands for a CI job.
//
// Signals (SIGINT, SIGTERM, SIGHUP; not one that was ignored at start) stop the run, as in `gates
// preflight`: one goroutine owns the run, the signal only cancels its context. Each gate command runs in
// a process group of its own and gets the signal; no later gate starts, no gate line or summary is
// printed for the stopped run, and the process ends by the same signal. SIGQUIT is ignored.
//
// Deliberate differences from the deleted bash form: a run is stopped as above (the bash form's workers
// printed fail lines for the gates a signal ended); --wait reads a run whose pid answers kill -0 with EPERM as
// alive (a run in another sandbox), not as gone; the --start run writes its exit code also when a signal
// ends it (128+n, which --wait reports as "exited N before it had a verdict"); preflight is this binary
// and is not built; the CI jobs come from `changes ci`, built.

const laneUsage = `The local gate command (koinon#321): runs the CI gates a change touches and blocks until it has a
verdict. Needs only Docker (and kind for the e2e, which is not run here).

  go tool gates lane [<base>]          base defaults to origin/main
  go tool gates lane --start [<base>]  detach the same run, print the verdict file path and return at once
  go tool gates lane --wait <file> [--max N]
                                       print the verdict file's gate lines and exit with the run's code;
                                       75 when the run is still going after N seconds (default 600, 0 = look once)

Which gates: the gates of ` + "`gates preflight`" + ` (` + "`--list`" + ` picks them from the diff) plus the heavy CI jobs
` + "`changes ci`" + ` turns on, each run by its ` + "`lane`" + ` line of hack/paths.rules: chartsmoke (make test-chart-smoke),
harnesses (make test-harnesses), escape (make test-admission) and opencodeplugin. Gates run in parallel,
LANE_GATES_JOBS at a time (default 4); tidy and generate, which rewrite files of the tree, run alone at
the end. A gate whose inputs are unchanged since its last green run is reported pass with
reason="reused ..." (KOINON_GATE_REUSE=0 runs everything; CI never reuses). The e2e gate of preflight is
informational and is left out.

One line per gate on stdout:
  gate=<name> rc=<n> seconds=<n> verdict=pass|fail|notrun [reason=<why>] log=<path>
verdict=notrun means this machine cannot run the gate (no Docker, a missing tool, a sandbox denial); the
reason says which. It is never reported as fail, and never as pass.
Exit: 1 when any gate failed, 3 when none failed but some did not run (do not read that as verified), 0
when every selected gate passed, 2 on a usage error.

"ok" is printed only when every selected gate passed and at least one gate ran. A crash of preflight
--list or of the change detection, an empty gate list (gitleaks is always selected) and a CI job with no
local gate are never "ok": the first two exit 1, the last is notrun (exit 3).

--start / --wait (#654): --start runs the same command in a new session, with its output in <dir>/verdict,
its pid in <dir>/pid and, when it ends, its exit code in <dir>/rc. --wait polls that rc file, so it can be
called again after 75. A run whose process vanished without an rc is exit 1 with that said.

Test hooks: LANE_GATES_PREFLIGHT, LANE_GATES_CHANGES, LANE_GATES_MAKE replace preflight, the change
detection (called with the base ref; prints name=true lines) and make; LANE_GATES_MISSING_TOOLS="helm go"
hides tools; LANE_GATES_ENVTEST_LOCKDIR replaces the envtest port lock directory. Setting any of them
prints a warning on stderr, and the run neither reuses nor records a verdict.

Tool state (#1296): the gates write buildx, docker and pnpm state under the worktree's gate directory or
$TMPDIR, and find the envtest binaries once, so a run in the Claude Code sandbox gets real verdicts
(hack/cmd/gates/state.go says which path and why).
`

// laneHooks are the test hooks; any of them makes the run a stub.
var laneHooks = []string{"LANE_GATES_PREFLIGHT", "LANE_GATES_CHANGES", "LANE_GATES_MAKE", "LANE_GATES_MISSING_TOOLS", "LANE_GATES_ENVTEST_LOCKDIR"}

// laneExclusive are the gates that rewrite the tree while they run: they run alone, at the end.
var laneExclusive = map[string]bool{"tidy": true, "generate": true}

// detachedArg is the hidden first argument of the detached --start run (its supervisor).
const detachedArg = "--detached-run"

type lane struct {
	env            map[string]string
	stdout, stderr io.Writer
	self           string

	base         string
	top, root    string // top: the root as git prints it; root: its physical path
	logdir       string // this run's directory
	gateDir      string // the worktree's gate directory (gateLogdir)
	rules        *pathrules.Rules
	reuse        *reuse
	pre          []string // the preflight command
	makeCmd      string
	envtestWhy   string
	ran          int
	failed, skip bool
}

func (l *lane) getenv(k string) string { return l.env[k] }

func (l *lane) errf(format string, a ...any) { _, _ = fmt.Fprintf(l.stderr, format+"\n", a...) }
func (l *lane) outf(format string, a ...any) { _, _ = fmt.Fprintf(l.stdout, format+"\n", a...) }

func (l *lane) environ() []string {
	out := make([]string, 0, len(l.env))
	for k, v := range l.env {
		out = append(out, k+"="+v)
	}
	return out
}

// laneMain is `gates lane`.
func laneMain(args []string, stdout, stderr io.Writer) int {
	self, _ := os.Executable()
	l := &lane{env: environ(), stdout: stdout, stderr: stderr, self: self, base: "origin/main"}
	if len(args) > 0 {
		switch a := args[0]; {
		case a == "-h" || a == "--help":
			_, _ = io.WriteString(stdout, laneUsage)
			return 0
		case a == "--wait":
			return l.wait(args[1:], probePid, 2*time.Second)
		case a == "--start":
			return l.start(args[1:])
		case a == detachedArg:
			return l.supervise(args[1:])
		case strings.HasPrefix(a, "-"):
			l.errf("lane-gates: unknown argument %s (see --help)", a)
			return 2
		}
	}
	if len(args) > 1 {
		l.errf("lane-gates: at most one argument, the base ref")
		return 2
	}
	if len(args) == 1 {
		l.base = args[0]
	}
	return withStopSignals(l.run)
}

// --- --wait and --start ---------------------------------------------------------------------------

// wait is --wait <file> [--max N]: the run's lines and exit code once its rc file exists; 75 when it is
// still running after N seconds; 1 when its process is gone without an rc. A pid that answers kill -0
// with EPERM is a live run (another sandbox may own it).
func (l *lane) wait(args []string, probe func(int) error, tick time.Duration) int {
	file, maxWait := "", 600
	for i := 0; i < len(args); i++ {
		switch a := args[i]; {
		case a == "--max":
			if i+1 >= len(args) || !regexp.MustCompile(`^[0-9]+$`).MatchString(args[i+1]) {
				l.errf("lane-gates: --max needs a number of seconds")
				return 2
			}
			i++
			maxWait, _ = strconv.Atoi(args[i])
		case strings.HasPrefix(a, "-"):
			l.errf("lane-gates: unknown argument %s (see --help)", a)
			return 2
		default:
			if file != "" {
				l.errf("lane-gates: --wait takes one verdict file")
				return 2
			}
			file = a
		}
	}
	if file == "" {
		l.errf("lane-gates: --wait needs the verdict file that --start printed")
		return 2
	}
	if !isFile(file) {
		l.errf("lane-gates: no verdict file %s", file)
		return 2
	}
	dir := filepath.Dir(file)
	for waited := 0; !isFile(dir + "/rc"); waited += int(tick / time.Second) {
		pid := readPidFile(dir + "/pid")
		if pid == "" || !pidAlive(pid, probe) {
			if isFile(dir + "/rc") {
				break // finished between the two checks
			}
			if pid == "" {
				pid = "unknown"
			}
			l.errf("lane-gates FAIL: the run (pid %s) is gone and left no exit code; nothing was verified (log %s)", pid, file)
			return 1
		}
		if waited >= maxWait {
			l.errf("lane-gates: still running after %ds (pid %s); call --wait %s again", maxWait, pid, file)
			return 75
		}
		time.Sleep(tick)
	}
	rcText := strings.TrimSpace(readPidFile(dir + "/rc"))
	out, _ := os.ReadFile(file) //nolint:gosec // the verdict file --start printed
	switch rcText {
	case "0", "1", "3":
		for _, line := range strings.Split(string(out), "\n") {
			if strings.HasPrefix(line, "gate=") || strings.HasPrefix(line, "lane-gates ") {
				l.outf("%s", line)
			}
		}
		rc, _ := strconv.Atoi(rcText)
		return rc
	}
	// 2, 126, 127...: the run itself broke (usage error, missing file); never pass that code on as a verdict.
	l.outf("lane-gates FAIL: the run exited %s before it had a verdict; nothing was verified", rcText)
	lines := strings.Split(strings.TrimSuffix(string(out), "\n"), "\n")
	if len(out) == 0 {
		lines = nil
	}
	for _, line := range lines[max(0, len(lines)-5):] {
		l.outf("  | %s", line)
	}
	return 1
}

// start is --start [<base>]: the same run in a new session (it does not end with the caller's process
// group), with its output in <dir>/verdict; prints that path.
func (l *lane) start(args []string) int {
	if len(args) > 1 {
		l.errf("lane-gates: --start takes at most the base ref")
		return 2
	}
	base := "origin/main"
	if len(args) == 1 {
		base = args[0]
	}
	ctx := context.Background()
	if !l.toTop(ctx) {
		return 2
	}
	if !l.knownBase(ctx, base) {
		return 2
	}
	dir, err := os.MkdirTemp(l.tmpdir(), "lane-gates-run.")
	if err != nil {
		l.errf("lane-gates: %v", err)
		return 2
	}
	if err := os.WriteFile(dir+"/verdict", nil, 0o644); err != nil { //nolint:gosec // the verdict file, read by --wait
		l.errf("lane-gates: %v", err)
		return 2
	}
	c := exec.CommandContext(ctx, l.self, "lane", detachedArg, dir, base) //nolint:gosec // this binary
	c.Env = l.environ()
	c.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := c.Start(); err != nil {
		l.errf("lane-gates: the detached run did not start: %v", err)
		return 2
	}
	_ = c.Process.Release()
	// The pid is the supervisor's own; wait for it so --wait never races it.
	for i := 0; i < 50 && readPidFile(dir+"/pid") == ""; i++ {
		time.Sleep(100 * time.Millisecond)
	}
	if readPidFile(dir+"/pid") == "" {
		l.errf("lane-gates: the detached run did not start")
		return 2
	}
	l.outf("%s", dir+"/verdict")
	return 0
}

// supervise is the detached process of --start: it writes its pid, runs `gates lane <base>` with its
// output in the verdict file, and writes the exit code last and atomically, so --wait never reads a
// half-written code. A stop signal it gets goes to the run, whose code (128+n) it then writes.
func (l *lane) supervise(args []string) int {
	if len(args) != 2 {
		return 2
	}
	dir, base := args[0], args[1]
	signal.Ignore(syscall.SIGQUIT)
	if err := os.WriteFile(dir+"/pid", []byte(strconv.Itoa(os.Getpid())+"\n"), 0o644); err != nil { //nolint:gosec // the pid file --wait reads
		return 2
	}
	out, err := os.OpenFile(dir+"/verdict", os.O_WRONLY|os.O_APPEND, 0) //nolint:gosec // the verdict file --start made
	rc := 2
	if err == nil {
		c := exec.CommandContext(context.Background(), l.self, "lane", base) //nolint:gosec // this binary
		c.Env = l.environ()
		c.Stdout, c.Stderr = out, out
		// A stop signal that was ignored when the supervisor started (nohup) stays ignored, as in
		// withStopSignals: Notify would install a handler for it, and the run would not inherit SIG_IGN.
		var want []os.Signal
		for _, s := range stopSignals {
			if !signal.Ignored(s) {
				want = append(want, s)
			}
		}
		sigs := make(chan os.Signal, 1)
		if len(want) > 0 { // Notify with no signals relays every signal
			signal.Notify(sigs, want...)
		}
		if err := c.Start(); err == nil {
			go func() {
				for s := range sigs {
					_ = c.Process.Signal(s)
				}
			}()
			rc = exitCode(c.Wait())
		} else {
			_, _ = fmt.Fprintf(out, "lane-gates: %v\n", err)
			rc = 127
		}
		signal.Stop(sigs)
		_ = out.Close()
	}
	if os.WriteFile(dir+"/rc.tmp", []byte(strconv.Itoa(rc)+"\n"), 0o644) == nil { //nolint:gosec // the exit code --wait reads
		_ = os.Rename(dir+"/rc.tmp", dir+"/rc") //nolint:gosec // the run directory --start made
	}
	return rc
}

// --- the run ------------------------------------------------------------------------------------

func (l *lane) tmpdir() string {
	if t := l.getenv("TMPDIR"); t != "" {
		return t
	}
	return "/tmp"
}

// git runs git in the working directory; stdout without its trailing newlines.
func (l *lane) git(ctx context.Context, args ...string) (string, error) {
	c := exec.CommandContext(ctx, "git", args...) //nolint:gosec // git with the arguments of this tool
	c.Env = l.environ()
	var out bytes.Buffer
	c.Stdout = &out
	err := c.Run()
	return strings.TrimRight(out.String(), "\n"), err
}

// toTop changes to the repository's top level.
func (l *lane) toTop(ctx context.Context) bool {
	top, err := l.git(ctx, "rev-parse", "--show-toplevel")
	if err != nil || top == "" {
		l.errf("lane-gates: not inside a git repository")
		return false
	}
	if err := os.Chdir(top); err != nil {
		l.errf("lane-gates: %v", err)
		return false
	}
	l.top = top
	l.env["PWD"] = top
	return true
}

func (l *lane) knownBase(ctx context.Context, base string) bool {
	if _, err := l.git(ctx, "rev-parse", "--verify", "--quiet", base+"^{commit}"); err != nil {
		l.errf("lane-gates: unknown base %s (git fetch origin?)", base)
		return false
	}
	return true
}

// laneLine is the `lane` rule of a CI job ("<needs> <command>", "- preflight", or empty).
func (l *lane) laneLine(job string) string { return strings.Join(l.rules.Raw("lane", job), "\n") }

// laneItem is one entry of the plan: a heavy CI job or a preflight gate.
type laneItem struct {
	job  bool
	name string
}

// laneResult is the line of one finished item.
type laneResult struct {
	i       int
	line    string
	verdict string
}

func (l *lane) run(ctx context.Context) int {
	rc := l.runGates(ctx)
	if sig, ok := stopSignal(ctx); ok {
		return 128 + int(sig)
	}
	return rc
}

func (l *lane) runGates(ctx context.Context) int {
	if !l.toTop(ctx) || !l.knownBase(ctx, l.base) {
		return 2
	}
	var err error
	if l.root, err = filepath.EvalSymlinks(l.top); err != nil {
		l.errf("lane-gates: %v", err)
		return 2
	}
	if l.rules, err = loadRules(l.getenv, l.top); err != nil {
		l.errf("%v", err)
		return 2
	}
	l.makeCmd = l.getenv("LANE_GATES_MAKE")
	if l.makeCmd == "" {
		l.makeCmd = "make"
	}
	l.env["KUBECONFIG"] = "/dev/null"
	for _, v := range laneHooks {
		if l.getenv(v) != "" {
			l.errf("lane-gates: warning: test hook %s is set; this run is not a real verdict", v)
			l.env["KOINON_GATE_REUSE"] = "0" // a stubbed run proves nothing: it neither reuses nor records a verdict
		}
	}
	l.gateDir = gateLogdir(l.root, l.getenv("TMPDIR"))
	l.reuse = &reuse{dir: l.top, rules: l.rules, getenv: l.getenv}
	if l.logdir, err = os.MkdirTemp(l.tmpdir(), "lane-gates."); err != nil {
		l.errf("lane-gates: %v", err)
		return 2
	}
	// Preflight is this binary. A copy in the run's directory: the run calls it once per gate, in parallel,
	// for many minutes, and `go tool` runs the binary from the Go build cache, which a clean may empty.
	if h := l.getenv("LANE_GATES_PREFLIGHT"); h != "" {
		l.pre = []string{h}
	} else {
		bin := l.logdir + "/gates"
		if err := copyExec(l.self, bin); err != nil {
			bin = l.self
		}
		l.pre = []string{bin, "preflight"}
	}
	// The tools under the gates write their state where the sandbox allows it (#1296; state.go).
	if err := gateStateEnv(l.env, l.gateDir+"/state", l.stderr); err != nil {
		l.errf("lane-gates: cannot prepare the gate state under %s/state", l.gateDir)
		return 2
	}

	// 1. The preflight gates the diff selects, plus the gate of every CI job `changes ci` turns on (the CI
	//    rule is wider than the preflight selection: go runs for a migration or pricing change). One
	//    preflight call per gate, so each has a time and a verdict of its own. No committed change (a
	//    lane with no commits yet, or only uncommitted edits): the change detection would read the empty
	//    list as "everything" and start the 35-minute heavy gates, so it is not asked; the path gates are
	//    notrun with that reason, and the preflight gates still run.
	var jobs []string
	mb, _ := l.git(ctx, "merge-base", l.base, "HEAD")
	diff := ""
	if mb != "" {
		diff, _ = l.git(ctx, "diff", "--name-only", "--no-renames", mb, "HEAD")
	}
	if diff == "" {
		l.print(ctx, l.report("paths", 0, 0, "notrun", "no committed change", l.logdir+"/ci-changes.err"))
	} else {
		out, ok := l.changes(ctx)
		if !ok {
			return 1
		}
		for _, line := range strings.Split(out, "\n") {
			if j, ok := strings.CutSuffix(line, "=true"); ok {
				jobs = append(jobs, strings.Fields(j)...)
			}
		}
	}
	var jobGates []string
	for _, j := range jobs {
		if l.laneLine(j) == "- preflight" {
			jobGates = append(jobGates, j)
		}
	}
	preGates, ok := l.list(ctx)
	if !ok {
		return 1
	}
	var gates []string
	seen := map[string]bool{}
	for _, g := range append(preGates, jobGates...) {
		if !seen[g] {
			seen[g] = true
			gates = append(gates, g)
		}
	}

	l.findEnvtest(ctx, jobs)

	// 2. Run them in parallel (#990), LANE_GATES_JOBS at a time, each line printed in plan order as soon
	//    as it and every earlier one have finished (as `go test` prints its packages). tidy and generate
	//    change the tree while they run: they run alone, one after the other, when the others are done.
	jobsMax := 4
	if v := l.getenv("LANE_GATES_JOBS"); v != "" {
		if !regexp.MustCompile(`^[1-9][0-9]*$`).MatchString(v) {
			l.errf("lane-gates: LANE_GATES_JOBS must be a positive number")
			return 2
		}
		jobsMax, _ = strconv.Atoi(v)
	}
	var plan, excl []laneItem
	for _, j := range jobs {
		if l.laneLine(j) != "- preflight" {
			plan = append(plan, laneItem{job: true, name: j})
		}
	}
	for _, g := range gates {
		if laneExclusive[g] {
			excl = append(excl, laneItem{name: g})
		} else {
			plan = append(plan, laneItem{name: g})
		}
	}
	all := slices.Concat(plan, excl)
	done := make([]*laneResult, len(all))
	printed := 0
	flush := func() {
		for printed < len(all) && done[printed] != nil {
			l.print(ctx, *done[printed])
			printed++
		}
	}
	results := make(chan laneResult)
	running := 0
	collect := func() {
		r := <-results
		done[r.i] = &r
		running--
		flush()
	}
	for i, it := range plan {
		for running >= jobsMax {
			collect()
		}
		if ctx.Err() != nil {
			break
		}
		running++
		go func() {
			r := l.runItem(ctx, it)
			r.i = i
			results <- r
		}()
	}
	for running > 0 {
		collect()
	}
	for i, it := range excl {
		if ctx.Err() != nil {
			break
		}
		r := l.runItem(ctx, it)
		r.i = len(plan) + i
		done[r.i] = &r
		flush()
	}
	if ctx.Err() != nil {
		return 0 // stopped: no summary
	}
	switch {
	case l.ran == 0:
		l.errf("lane-gates FAIL: no gate ran; nothing was verified")
		return 1
	case l.failed:
		l.outf("lane-gates FAIL (logs in %s)", l.logdir)
		return 1
	case l.skip:
		l.outf("lane-gates INCOMPLETE: some gates did not run on this machine (logs in %s)", l.logdir)
		return 3
	}
	l.outf("lane-gates ok (logs in %s)", l.logdir)
	return 0
}

// print prints and counts one gate line; a stopped run prints nothing.
func (l *lane) print(ctx context.Context, r laneResult) {
	if ctx.Err() != nil {
		return
	}
	l.outf("%s", r.line)
	l.ran++
	switch r.verdict {
	case "fail":
		l.failed = true
	case "notrun":
		l.skip = true
	}
}

// report is one gate line.
func (l *lane) report(g string, rc, secs int, verdict, reason, log string) laneResult {
	line := fmt.Sprintf("gate=%s rc=%d seconds=%d verdict=%s", g, rc, secs, verdict)
	if reason != "" {
		line += ` reason="` + reason + `"`
	}
	return laneResult{line: line + " log=" + log, verdict: verdict}
}

// changes is the stdout of the change detection: `changes ci <base>` of hack/cmd/changes, built into the
// run's directory (ADR 0118, amendment of 2026-12-04, rule 1: exit 2 is its failure), or the
// LANE_GATES_CHANGES hook. A failed build or a failed call verifies nothing.
func (l *lane) changes(ctx context.Context) (string, bool) {
	errPath := l.logdir + "/ci-changes.err"
	argv := []string{l.getenv("LANE_GATES_CHANGES"), l.base}
	name := argv[0]
	if name == "" {
		bin := l.logdir + "/changes"
		blog, err := os.Create(l.logdir + "/changes-build.log")
		if err != nil {
			l.errf("lane-gates: %v", err)
			return "", false
		}
		rc := startCmd(ctx, l.environ(), "", blog, blog, []string{"go", "build", "-o", bin, "./hack/cmd/changes"})
		_ = blog.Close()
		if rc != 0 {
			l.errf("lane-gates FAIL: cannot build hack/cmd/changes (go build), so the heavy gates cannot be chosen; nothing was verified")
			l.excerpt(l.logdir+"/changes-build.log", 5)
			return "", false
		}
		argv, name = []string{bin, "ci", l.base}, "changes ci"
	}
	out, rc := l.capture(ctx, errPath, argv)
	if rc != 0 {
		l.errf("lane-gates FAIL: %s failed (exit %d), so the heavy gates cannot be chosen; nothing was verified", name, rc)
		l.excerpt(errPath, 5)
		return "", false
	}
	return out, true
}

// list is the preflight gates the diff selects (--list), without the informational e2e.
func (l *lane) list(ctx context.Context) ([]string, bool) {
	errPath := l.logdir + "/list.err"
	out, rc := l.capture(ctx, errPath, append(append([]string(nil), l.pre...), "--base", l.base, "--list"))
	if rc != 0 {
		l.errf("lane-gates FAIL: %s --list failed (exit %d), so the gates cannot be chosen; nothing was verified", strings.Join(l.pre, " "), rc)
		l.excerpt(errPath, 5)
		return nil, false
	}
	var gates []string
	for _, line := range strings.Split(out, "\n") {
		if m := listLineRe.FindStringSubmatch(line); m != nil && m[1] != "e2e" {
			gates = append(gates, m[1])
		}
	}
	if len(gates) == 0 {
		l.errf("lane-gates FAIL: %s --list selected no gate (gitleaks is always selected); nothing was verified", strings.Join(l.pre, " "))
		return nil, false
	}
	return gates, true
}

var listLineRe = regexp.MustCompile(`^([a-z0-9]*):`)

// capture runs argv with its stderr in errPath and returns its stdout without trailing newlines.
func (l *lane) capture(ctx context.Context, errPath string, argv []string) (string, int) {
	ef, err := os.Create(errPath) //nolint:gosec // a log of this run
	if err != nil {
		l.errf("lane-gates: %v", err)
		return "", 2
	}
	defer func() { _ = ef.Close() }()
	var out bytes.Buffer
	rc := startCmd(ctx, l.environ(), "", &out, ef, argv)
	return strings.TrimRight(out.String(), "\n"), rc
}

// excerpt prints the first n lines of a log on stderr, each behind "  | ".
func (l *lane) excerpt(path string, n int) {
	b, _ := os.ReadFile(path) //nolint:gosec // a log of this run
	if len(b) == 0 {
		return
	}
	lines := strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
	for _, line := range lines[:min(n, len(lines))] {
		l.errf("  | %s", line)
	}
}

// findEnvtest finds the envtest binaries once before the gates run in parallel (#1296), when a job needs
// them (`envtest` in the needs of its lane line): the envtest gates then share one directory, and
// setup-envtest does not run once per gate. A machine problem (sandbox denial, no network) or a port
// lock directory the sandbox does not allow makes those gates notrun with that reason. Any other
// failure is left to the gate itself, which then fails.
func (l *lane) findEnvtest(ctx context.Context, jobs []string) {
	needs := false
	for _, j := range jobs {
		w, _, _ := strings.Cut(l.laneLine(j), " ")
		for _, t := range strings.Split(w, ",") {
			needs = needs || t == "envtest"
		}
	}
	if !needs {
		return
	}
	logPath := l.logdir + "/envtest-assets.log"
	if l.envtestWhy = envtestLockProblem(l.getenv); l.envtestWhy != "" {
		_ = os.WriteFile(logPath, []byte(l.envtestWhy+"\n"), 0o644) //nolint:gosec // a log of this run
		return
	}
	if l.getenv("KOINON_ENVTEST_ASSETS") != "" {
		return
	}
	out, _ := l.capture(ctx, logPath, []string{l.makeCmd, "-s", "--no-print-directory", "envtest-assets"})
	assets := out[strings.LastIndexByte(out, '\n')+1:]
	if st, err := os.Stat(assets); assets != "" && err == nil && st.IsDir() {
		l.env["KOINON_ENVTEST_ASSETS"] = assets
		return
	}
	shown := assets
	if shown == "" {
		shown = "nothing"
	}
	if f, err := os.OpenFile(logPath, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o644); err == nil { //nolint:gosec // a log of this run
		_, _ = fmt.Fprintf(f, "envtest-assets printed: %s\n", shown)
		_ = f.Close()
	}
	if why := envProblem(readLines(logPath), true); why != "" {
		l.envtestWhy = "envtest assets not found (" + why + "); run make envtest-assets once outside the sandbox"
	}
}

func (l *lane) runItem(ctx context.Context, it laneItem) laneResult {
	if it.job {
		return l.runJob(ctx, it.name)
	}
	return l.runPreGate(ctx, it.name)
}

// runJob runs a heavy CI job's local gate, from its `lane` line.
func (l *lane) runJob(ctx context.Context, j string) laneResult {
	line := l.laneLine(j)
	if line == "" {
		return l.report(j, 0, 0, "notrun", "no local gate for CI job "+j, l.logdir+"/"+j+".log")
	}
	needs, target, ok := strings.Cut(line, " ")
	if !ok {
		target = line
	}
	return l.runCmd(ctx, j, strings.Split(needs, ","), []string{l.makeCmd, target})
}

// runCmd runs a job's command when its needs are there: a missing tool is notrun with its name.
func (l *lane) runCmd(ctx context.Context, g string, needs, argv []string) laneResult {
	logPath := l.logdir + "/" + g + ".log"
	for _, t := range needs {
		switch {
		case t == "-" || t == "":
		case t == "envtest": // found once before the gates start (findEnvtest); not a tool on the PATH
			if l.envtestWhy != "" {
				return l.report(g, 0, 0, "notrun", l.envtestWhy, l.logdir+"/envtest-assets.log")
			}
		case !l.haveTool(ctx, t):
			why := t + " not installed"
			if t == "docker" {
				why = "docker unavailable"
			}
			return l.report(g, 0, 0, "notrun", why, logPath)
		}
	}
	fp := ""
	if reuseEnabled(l.getenv) {
		mb, _ := l.git(ctx, "merge-base", l.base, "HEAD")
		var err error
		if fp, err = l.reuse.fingerprint("job", g, mb); err != nil {
			l.errf("%v", err)
			fp = ""
		}
		if reusable(l.getenv, l.gateDir, "lane."+g, fp) {
			return l.report(g, 0, 0, "pass", "reused: inputs unchanged since the last green run", logPath)
		}
	}
	start := time.Now()
	rc := l.toLog(ctx, g, logPath, argv)
	secs := int(time.Since(start) / time.Second)
	if rc == 0 {
		if fp != "" {
			record(l.getenv, l.gateDir, "lane."+g, fp)
		}
		return l.report(g, 0, secs, "pass", "", logPath)
	}
	if why := envProblem(readLines(logPath), false); why != "" {
		return l.report(g, rc, secs, "notrun", why, logPath)
	}
	return l.report(g, rc, secs, "fail", "", logPath)
}

// toLog runs gate g's argv with stdout and stderr in the log and returns its exit code.
func (l *lane) toLog(ctx context.Context, g, logPath string, argv []string) int {
	f, err := os.Create(logPath) //nolint:gosec // a gate log of this run
	if err != nil {
		return 1
	}
	defer func() { _ = f.Close() }()
	return startCmd(ctx, l.gateEnviron(g), "", f, f, argv)
}

// gateEnviron is the environment of gate g. The envtest specs are the envtest gates' alone (#1834). In
// CI only the jobs with `envtest` in the needs of their lane line (escape, chartsmoke) get the envtest
// binaries; the go job runs test/escape and test/chartsmoke with no KUBEBUILDER_ASSETS and no `envtest`
// in KOINON_REQUIRE, so their envtest specs skip there. Every other gate runs without the envtest
// binaries, as the CI go job does, whatever the caller's shell set: else a caller's KOINON_REQUIRE=envtest
// fails the go gate ("KUBEBUILDER_ASSETS is not set"), and a caller's KUBEBUILDER_ASSETS runs the chart
// smoke suite in the go gate a second time.
// KOINON_REQUIRE=all is kept as it is: it makes the go gate fail (its envtest and Substrate specs).
// Empty tokens are dropped, so docker,envtest, gives docker.
func (l *lane) gateEnviron(g string) []string {
	needs, _, _ := strings.Cut(l.laneLine(g), " ")
	if slices.Contains(strings.Split(needs, ","), "envtest") {
		return l.environ()
	}
	out := make([]string, 0, len(l.env))
	for k, v := range l.env {
		switch k {
		case "KUBEBUILDER_ASSETS":
			continue
		case "KOINON_REQUIRE":
			v = strings.Join(slices.DeleteFunc(strings.Split(v, ","), func(t string) bool {
				t = strings.ReplaceAll(t, " ", "")
				return t == "" || t == "envtest"
			}), ",")
		}
		out = append(out, k+"="+v)
	}
	return out
}

// haveTool: docker means a reachable daemon. LANE_GATES_MISSING_TOOLS (test hook) hides tools.
func (l *lane) haveTool(ctx context.Context, t string) bool {
	for _, m := range strings.Fields(l.getenv("LANE_GATES_MISSING_TOOLS")) {
		if m == t {
			return false
		}
	}
	if t == "docker" {
		return startCmd(ctx, l.environ(), "", io.Discard, io.Discard, []string{"docker", "info"}) == 0
	}
	_, err := exec.LookPath(t)
	return err == nil
}

// runPreGate is one preflight call, one line. The wrapper log holds preflight's output: a `<g>
// FAIL|INCOMPLETE Ns log=<inner>` line and a 5-line tail. The full inner log it names classifies the
// gate, and is the path reported.
func (l *lane) runPreGate(ctx context.Context, g string) laneResult {
	logPath := l.logdir + "/" + g + ".log"
	start := time.Now()
	rc := l.toLog(ctx, g, logPath, append(append([]string(nil), l.pre...), "--base", l.base, "--only", g))
	secs := int(time.Since(start) / time.Second)
	wrapper := readLines(logPath)
	skipWhy, inner := "", ""
	for _, line := range wrapper {
		if why, ok := strings.CutPrefix(line, g+" skip ("); ok && skipWhy == "" && strings.HasSuffix(why, ")") {
			skipWhy = strings.TrimSuffix(why, ")")
		}
		// The first such line with a log= field names it (a line without one does not end the search).
		if f := strings.Fields(line); inner == "" && len(f) > 1 && f[0] == g && (f[1] == "FAIL" || f[1] == "INCOMPLETE") {
			for _, x := range f[2:] {
				if p, ok := strings.CutPrefix(x, "log="); ok {
					inner = p
					break
				}
			}
		}
	}
	lines := wrapper
	if inner != "" {
		if f, err := os.Open(inner); err == nil {
			_ = f.Close()
			logPath, lines = inner, readLines(inner)
		}
	}
	switch rc {
	case 0:
		switch {
		case skipWhy != "":
			return l.report(g, 0, secs, "notrun", skipWhy, logPath)
		case anyLine(lines, regexp.MustCompile(`^`+regexp.QuoteMeta(g)+` ok .*\(reused`)):
			return l.report(g, 0, secs, "pass", "reused: inputs unchanged since the last green run", logPath)
		}
		return l.report(g, 0, secs, "pass", "", logPath)
	case 3: // the missing-requirement code of go-test and preflight: notrun by exit code
		why := envProblem(lines, true)
		if why == "" {
			why = "missing requirement"
		}
		return l.report(g, 3, secs, "notrun", why, logPath)
	case 2:
		// preflight exits 2 when the pid file of this gate is held (a second run of the same gate, or a
		// stuck one). Say so on the gate line.
		if anyLine(lines, regexp.MustCompile(`already in progress`)) {
			return l.report(g, 2, secs, "fail", "preflight already running this gate in this worktree", logPath)
		}
	}
	if why := envProblem(lines, false); why != "" {
		return l.report(g, rc, secs, "notrun", why, logPath)
	}
	return l.report(g, rc, secs, "fail", "", logPath)
}

// --- log classification -------------------------------------------------------------------------

var (
	// failureRe is a real failure marker in a log line: a gate with one failed, whatever else the log
	// says (go-test logs "docker is not available" skips right next to real failures). Includes helm
	// (`Error:`), chart-check (`FAIL:` / `assertion(s) failed`) and gitleaks (`leaks found:`), so those
	// stay fail when the log also mentions EPERM or Docker (#349).
	failureRe = regexp.MustCompile(`--- FAIL|\[FAIL\]|^FAIL|Summarizing [0-9]+ Failure|verdict: FAILED|^ FAIL |Test Files .*failed|error TS[0-9]+|^ *[0-9]+:[0-9]+ +error |\bSC[0-9]{4}\b|^[^ :]+\.go:[0-9]+:[0-9]+: |^Error:|assertion\(s\) failed|leaks found:`)
	notPermRe = regexp.MustCompile(`(?i)operation not permitted`)
	problems  = []struct {
		re  *regexp.Regexp
		why string
	}{
		{regexp.MustCompile(`reason="host slept"`), "host slept"},
		{regexp.MustCompile(`Docker did not answer within|Docker answers but gave no clock|the Docker clock differs from this host`), "docker unhealthy"},
		{regexp.MustCompile(`(?i)cannot connect to the docker daemon|docker: command not found|docker\.sock.*(permission denied|no such file)|permission denied while trying to connect to the docker|is the docker daemon running|docker is not available`), "docker unavailable"},
		{regexp.MustCompile(`(?i)CONNECT tunnel failed, response 403|proxyconnect tcp|dial tcp: lookup [^ ]+: (no such host|server misbehaving)|not in this command.s allowed_domains|agent proxy: no rule|server hosted at that remote is unavailable|the server hosted at that remote`), "network denied"},
		// A proxy that intercepts TLS, with a CA that a build container does not trust (#1296).
		{regexp.MustCompile(`SSL certificate problem: self-signed certificate in certificate chain`), "network denied (TLS interception)"},
		{regexp.MustCompile(`unexpected status from [A-Z]+ request to https://[^ ]+: 429 Too Many Requests|toomanyrequests: `), "registry rate limit"},
		{regexp.MustCompile(`deny\([0-9]+\)|Sandbox: .* deny`), "sandbox denial"},
		{notPermRe, "sandbox denial"},
	}
	missingRe = regexp.MustCompile(`.*INCOMPLETE \(missing ([^)]*)\)`)
)

const pnpmLock = "ERR_PNPM_STORE_DIR_OPEN_OPERATION_LOCK"

// readLines is a log as lines (as grep sees them); a log that cannot be read has none.
func readLines(path string) []string {
	b, err := os.ReadFile(path) //nolint:gosec // a log of this run
	if err != nil || len(b) == 0 {
		return nil
	}
	return strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
}

func anyLine(lines []string, re *regexp.Regexp) bool {
	for _, l := range lines {
		if re.MatchString(l) {
			return true
		}
	}
	return false
}

func hasFailure(lines []string) bool { return anyLine(lines, failureRe) }

// envProblem is the reason when the log says the machine, not the change, was the problem; else empty.
// Failure markers win, unless ignoreFailures (the exit code already says "missing requirement").
func envProblem(lines []string, ignoreFailures bool) string {
	// pnpm cannot open its store lock under a sandbox that blocks the store directory. Its own "Error:"
	// line would read as a failure, but the machine is the problem (#1242). A real failure marker on any
	// other line still wins, so the lock check drops pnpm's own line first.
	lock := false
	var rest []string
	for _, line := range lines {
		if strings.Contains(line, pnpmLock) {
			lock = true
		} else {
			rest = append(rest, line)
		}
	}
	if lock && anyLine(lines, notPermRe) && (ignoreFailures || !hasFailure(rest)) {
		return "sandbox denial (pnpm store lock)"
	}
	if !ignoreFailures && hasFailure(lines) {
		return ""
	}
	for _, p := range problems {
		if anyLine(lines, p.re) {
			return p.why
		}
	}
	why := ""
	for _, line := range lines {
		if m := missingRe.FindStringSubmatch(line); m != nil {
			why = "missing " + m[1]
		}
	}
	return why
}

// copyExec copies the executable from to the path to (mode 0755).
func copyExec(from, to string) error {
	if from == "" {
		return errors.New("no executable")
	}
	src, err := os.Open(from) //nolint:gosec // this binary
	if err != nil {
		return err
	}
	defer func() { _ = src.Close() }()
	dst, err := os.OpenFile(to, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o755) //nolint:gosec // a copy of this binary in the run's own directory
	if err != nil {
		return err
	}
	if _, err := io.Copy(dst, src); err != nil {
		_ = dst.Close()
		return err
	}
	return dst.Close()
}
