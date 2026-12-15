// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/stateracloud/koinon/hack/internal/pathrules"
)

// preflight: the repo gates that a change can affect, run before a push; it replaced the
// bash form (ADR 0118 group port, #1688; deleted in #1690). Same arguments, environment, log and pid files,
// --stop, verdict-reuse files (reuse.go) and exit codes, except as listed below; the usage text below holds the contract.
// hack/preflight-test.sh and hack/preflight-stop-test.sh test it.
//
// The gate rules come from hack/internal/pathrules over HACK_PATHS_RULES, else hack/paths.rules of the
// repository root; the pinned versions from hack/versions.env of the root (the bash form reads both
// from the directory of the script, which is the same file in a checkout).
//
// Signals (SIGINT, SIGTERM, SIGHUP; not one that was ignored at start) stop the run, as in `gates
// go-test`: one goroutine owns the run, the signal only cancels its context. Each gate command runs in
// a process group of its own and gets the signal; no later gate starts, no gate line or summary is
// printed for the stopped run, the run frees its pid files and the process ends by the same signal.
// SIGQUIT is ignored. --stop finds the run through its pid files and sends SIGTERM to its process
// tree (children by parent pid, never by name).
//
// Deliberate differences from the bash form: a run is stopped as above (the bash form prints a FAIL
// line for the gate a signal ended and may start the next gate); a pid file whose process answers
// kill -0 with EPERM (alive, in another sandbox) is held, not taken over; the changed files and the
// script-check inputs are sorted by bytes, not by the locale; a path with a space is one argument; the
// go gate runs `gates go-test` (this binary), as the bash form did not; --stop exits 1 and names the pid
// file when a run refuses it (EPERM), and removes orphan pid.tmp files (#1690).
//
// Test hook (env): KOINON_GO_TEST names the command the go gate runs in place of `gates go-test`.

const preflightUsage = `Runs the repo gates that your change can affect, before you push. The gates are the ones CI and
AGENTS.md name; this picks them from the changed files so nobody runs them by hand one by one.

  go tool gates preflight [--base origin/main] [--only g1,g2] [--list] [--no-reuse] [-v]
  go tool gates preflight --stop

  --base REF    compare against REF (default origin/main); the changed files are
                ` + "`git diff --name-only REF...HEAD`" + ` plus uncommitted and untracked files
  --only LIST   run exactly these gates (comma list), whether or not the change triggers them
  --list        print which gates would run and why, then exit
  -v            print each gate's full output
  --no-reuse    run every selected gate even when a green verdict for the same inputs is stored
                (CI=true or KOINON_GATE_REUSE=0 do the same)
  --stop        stop every run of this worktree (one pid file per gate in its log directory) and
                exit; never touches another worktree's run. Do not pkill/pgrep by name instead.
                Exits 1 when a run of this worktree cannot be stopped (EPERM).
One pid file per gate (` + "`preflight.<gate>.pid`" + `): two runs of different gates in one worktree do not
block each other (go tool gates lane runs its gates in parallel); two runs of one gate do.

Gates: go tidy vuln fuzz deps generate proto migrate adr chart web shell actionlint zizmor runnerlint dockerfile mktemp pinned bash5 audit versions scripts e2e gitleaks.
Which paths turn a gate on: hack/paths.rules (the same file CI reads). The ` + "`scripts`" + ` gate runs the
static checks and script tests of the CI jobs quick checks, lint-shell and scripts: only the lines
whose ` + "`inputs=`" + ` a changed file hits (and the ` + "`guard`" + ` lines), four at a time (KOINON_SCRIPTS_JOBS).
A gate whose inputs are unchanged since its last green run is reported ` + "`ok 0s (reused)`" + `.
One line per gate: ` + "`go ok 12s`, `go FAIL 3s log=<path>`" + ` followed by at most 5 lines of the
error, or ` + "`go INCOMPLETE 3s (skipped: docker) log=<path>`" + ` when the go test run exited 3 (an
expected requirement was missing, so some suites or specs skipped). Full logs are under
${TMPDIR:-/tmp}/koinon-preflight/<hash of the repo root>/, one directory per worktree, so
parallel lanes never mix logs. The e2e gate only reports the verdict
of the e2e rule (` + "`changes e2e`" + ` of hack/cmd/changes, built first) and never fails. Gates never touch a cluster (KUBECONFIG=/dev/null).
Exit 0 when every gate that ran passed, 1 when one failed, 3 when a gate was incomplete and none
failed, 2 on a usage error.
`

// allGates, in run order.
var allGates = strings.Fields("go tidy vuln fuzz deps generate proto migrate adr chart web shell actionlint zizmor runnerlint dockerfile mktemp pinned bash5 audit versions scripts e2e gitleaks")

// jobGates are CI jobs: the job's rule (hack/paths.rules) selects them, so preflight and CI cannot
// disagree. The other gates have a `gate` rule.
var jobGates = map[string]bool{"generate": true, "chart": true, "web": true, "tidy": true, "vuln": true, "fuzz": true, "scripts": true}

// gateWhy is the reason a triggered gate prints; go, shell and bash5 count their files.
var gateWhy = map[string]string{
	"tidy":       "Go files or go.mod/go.sum changed",
	"vuln":       "go.mod or go.sum changed",
	"fuzz":       "a fuzzed package or the fuzz script changed",
	"deps":       "dependency manifests, lockfiles or Dockerfiles changed",
	"proto":      "proto files changed",
	"generate":   "a generator input or output changed",
	"migrate":    "migrations changed",
	"adr":        "docs/adr or the ADR scripts changed",
	"chart":      "charts changed",
	"web":        "web/ changed",
	"actionlint": "workflows or the actionlint config changed",
	"zizmor":     "workflows, composite actions or the zizmor config changed",
	"runnerlint": "workflows, the actionlint config or the runner lint changed",
	"dockerfile": "a Dockerfile or the Dockerfile lint changed",
	"pinned":     "shell scripts, workflows or composite actions changed",
	"mktemp":     "shell scripts, the Makefile, workflows or Go files under internal/ changed",
	"audit":      "Go code, sqlc queries or the audit batch lint changed",
	"versions":   "the versions file or a copy of one changed",
	"scripts":    "tooling the CI script checks cover changed",
}

// noReuse: gates whose verdict depends on more than the files (time, the network, commit history).
var noReuse = map[string]bool{"e2e": true, "gitleaks": true, "vuln": true, "deps": true, "fuzz": true}

// jobFingerprint: gates fingerprinted with their CI job rule (the others with the whole tree: the `gate`
// rule only selects them; their checker scripts, configs and fixtures are outside it).
var jobFingerprint = map[string]bool{"generate": true, "chart": true, "web": true, "tidy": true, "scripts": true, "go": true, "shell": true}

// toolMods: tool modules with their own modfile (hack/tools/*): `go mod tidy` must leave them as they
// are too (#1198).
var toolMods = []string{"hack/tools/buf"}

const stopHint = "go tool gates preflight --stop"

type preflight struct {
	env            map[string]string
	stdout, stderr io.Writer
	self           string // this binary, for the go gate's `gates go-test`

	base                 string
	only                 string
	list, verbose, stop  bool
	top, root, logdir    string // top: the root as git prints it (the children's PWD); root: its physical path
	rules                *pathrules.Rules
	reuse                *reuse
	files                []string
	versions             map[string]string
	mbAll                string
	claimed              []string
	failed, incomplete   []string
	ran                  int
	probe                func(pid int) error // kill -0; specs replace it
	plan                 []string
	onlyList, onlyFields []string
}

func (p *preflight) getenv(k string) string { return p.env[k] }

func (p *preflight) errf(format string, a ...any) {
	_, _ = fmt.Fprintf(p.stderr, format+"\n", a...)
}

func (p *preflight) outf(format string, a ...any) {
	_, _ = fmt.Fprintf(p.stdout, format+"\n", a...)
}

// preflightMain parses the arguments and runs preflight under the stop signals.
func preflightMain(args []string, stdout, stderr io.Writer) int {
	self, _ := os.Executable()
	p := &preflight{env: environ(), stdout: stdout, stderr: stderr, self: self, base: "origin/main"}
	if rc, done := p.parse(args); done {
		return rc
	}
	return withStopSignals(p.run)
}

// parse reads the arguments; done when the process ends here (help or a usage error).
func (p *preflight) parse(args []string) (int, bool) {
	for i := 0; i < len(args); i++ {
		switch a := args[i]; a {
		case "--base", "--only":
			if i+1 >= len(args) {
				what := "a ref"
				if a == "--only" {
					what = "a list"
				}
				p.errf("preflight: %s needs %s", a, what)
				return 2, true
			}
			i++
			if a == "--base" {
				p.base = args[i]
			} else {
				p.only = args[i]
			}
		case "--list":
			p.list = true
		case "-v":
			p.verbose = true
		case "--no-reuse":
			p.env["KOINON_GATE_REUSE"] = "0"
		case "--stop":
			p.stop = true
		case "-h", "--help":
			_, _ = io.WriteString(p.stdout, preflightUsage)
			return 0, true
		default:
			p.errf("preflight: unknown argument %s (see --help)", a)
			return 2, true
		}
	}
	return 0, false
}

// run is the whole run after the arguments; it frees its pid files on every return.
func (p *preflight) run(ctx context.Context) int {
	defer p.release()
	rc := p.runGates(ctx)
	if sig, ok := stopSignal(ctx); ok {
		return 128 + int(sig)
	}
	return rc
}

func (p *preflight) runGates(ctx context.Context) int {
	top, err := p.git(ctx, "rev-parse", "--show-toplevel")
	if err != nil || top == "" {
		p.errf("preflight: not inside a git repository")
		return 2
	}
	if err := os.Chdir(top); err != nil {
		p.errf("preflight: %v", err)
		return 2
	}
	p.top = top
	p.env["PWD"] = top
	if p.root, err = filepath.EvalSymlinks(top); err != nil {
		p.errf("preflight: %v", err)
		return 2
	}
	p.logdir = gateLogdir(p.root, p.getenv("TMPDIR"))
	if p.probe == nil {
		p.probe = probePid
	}
	if p.stop {
		return p.stopRuns()
	}
	if p.rules, err = loadRules(p.getenv, top); err != nil {
		p.errf("%v", err)
		return 2
	}
	p.reuse = &reuse{dir: top, rules: p.rules, getenv: p.getenv}
	p.versions = readVersions(filepath.Join(top, "hack", "versions.env"))
	if _, err := p.git(ctx, "rev-parse", "--verify", "--quiet", p.base+"^{commit}"); err != nil {
		p.errf("preflight: unknown base %s (git fetch origin?)", p.base)
		return 2
	}
	if p.only != "" {
		p.onlyList = strings.Split(p.only, ",")
		p.onlyFields = strings.FieldsFunc(p.only, func(r rune) bool { return r == ',' || r == ' ' || r == '\t' || r == '\n' })
		for _, g := range p.onlyFields {
			if !contains(allGates, g) {
				p.errf("preflight: unknown gate %s (gates: %s)", g, strings.Join(allGates, " "))
				return 2
			}
		}
	}
	p.env["KUBECONFIG"] = "/dev/null"
	p.files = p.changedFiles(ctx)

	if p.list {
		for _, g := range allGates {
			if r := p.selected(g); r != "" {
				p.outf("%s: %s", g, r)
			}
		}
		return 0
	}

	if err := os.MkdirAll(p.logdir, 0o750); err != nil {
		p.errf("preflight: %v", err)
		return 2
	}
	for _, g := range allGates {
		if p.selected(g) != "" {
			p.plan = append(p.plan, g)
		}
	}
	// One pid file per gate (#990): the gates this run will run, each claimed up front, so a parallel
	// preflight of other gates (`gates lane` runs one per gate) does not block it and --stop finds
	// every run. A live holder of the same gate is the only conflict.
	for _, g := range p.plan {
		holder, ok := claimGate(p.logdir, g, os.Getpid(), p.probe)
		if !ok {
			if holder == "" {
				holder = "unknown"
			}
			p.errf("preflight: the %s gate is already in progress for %s (run %s); stop it with %s (one pid file per gate: runs of other gates do not conflict)", g, p.root, holder, stopHint)
			return 2
		}
		p.claimed = append(p.claimed, g)
	}
	if mb, err := p.git(ctx, "merge-base", p.base, "HEAD"); err == nil {
		p.mbAll = mb
	} else {
		p.mbAll = p.base
	}
	for _, g := range p.plan {
		if ctx.Err() != nil {
			return 0
		}
		p.runGate(ctx, g)
	}
	if ctx.Err() != nil {
		return 0
	}
	if len(p.failed) > 0 {
		p.outf("preflight FAIL (%s)", strings.Join(p.failed, ","))
		return 1
	}
	if len(p.incomplete) > 0 {
		p.outf("preflight incomplete (%s: requirements missing, see above)", strings.Join(p.incomplete, ","))
		return 3
	}
	p.outf("preflight ok (%d gates)", p.ran)
	return 0
}

// git runs git in the working directory; stdout without its trailing newlines.
func (p *preflight) git(ctx context.Context, args ...string) (string, error) {
	c := exec.CommandContext(ctx, "git", args...) //nolint:gosec // git with the arguments of this tool
	c.Env = p.environ()
	var out bytes.Buffer
	c.Stdout = &out
	err := c.Run()
	return strings.TrimRight(out.String(), "\n"), err
}

// changedFiles: `git diff --name-only REF...HEAD`, the uncommitted and the untracked files, sorted and
// unique (errors count as no output, as in the bash form).
func (p *preflight) changedFiles(ctx context.Context) []string {
	seen := map[string]bool{}
	for _, args := range [][]string{
		{"diff", "--name-only", "--no-renames", p.base + "...HEAD"},
		{"diff", "--name-only", "--no-renames", "HEAD"},
		{"ls-files", "--others", "--exclude-standard"},
	} {
		out, _ := p.git(ctx, args...)
		for _, f := range strings.Split(out, "\n") {
			if f != "" {
				seen[f] = true
			}
		}
	}
	files := make([]string, 0, len(seen))
	for f := range seen {
		files = append(files, f)
	}
	sort.Strings(files)
	return files
}

// existing: the changed files that match re and still exist.
func (p *preflight) existing(re string) []string {
	rx := regexp.MustCompile(re)
	var out []string
	for _, f := range p.files {
		if rx.MatchString(f) {
			if _, err := os.Stat(f); err == nil {
				out = append(out, f)
			}
		}
	}
	return out
}

// triggering: the changed files that turn the gate on.
func (p *preflight) triggering(g string) int {
	n := 0
	for _, f := range p.files {
		if jobGates[g] && p.rules.Triggers(g, f) || !jobGates[g] && p.rules.Match("gate", g, f) {
			n++
		}
	}
	return n
}

// reason: why the change triggers the gate; empty when it does not.
func (p *preflight) reason(g string) string {
	switch g {
	case "e2e":
		return "informational, always"
	case "gitleaks":
		return "always"
	}
	n := p.triggering(g)
	if n == 0 {
		return ""
	}
	switch g {
	case "go":
		return strconv.Itoa(n) + " Go files changed"
	case "shell", "bash5":
		return strconv.Itoa(n) + " shell scripts changed"
	}
	return gateWhy[g]
}

// selected: the reason when the gate runs, empty when it does not.
func (p *preflight) selected(g string) string {
	if p.only == "" {
		return p.reason(g)
	}
	if !contains(p.onlyList, g) {
		return ""
	}
	if r := p.reason(g); r != "" {
		return r
	}
	return "forced by --only"
}

// readVersions reads the KEY=VALUE lines of hack/versions.env; a missing file gives no values.
func readVersions(path string) map[string]string {
	m := map[string]string{}
	b, err := os.ReadFile(path) //nolint:gosec // the versions file of the checkout
	if err != nil {
		return m
	}
	for line := range strings.SplitSeq(string(b), "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(line), "=")
		if ok && k != "" && !strings.HasPrefix(k, "#") && !strings.ContainsAny(k, " \t") {
			m[k] = strings.Trim(v, `"'`)
		}
	}
	return m
}

// --- pid files ----------------------------------------------------------------------------------

// claimGate: true when the process pid now holds the gate's pid file; else the holder's pid, when one
// is known. The pid is written to a temporary file of its own, which is then hard-linked to the pid
// file: the link fails when the file exists (of two runs that start at once, one wins), and a reader
// never sees the file empty or with half a pid, so it never reads a claim in progress as stale. (The
// bash form creates the file with noclobber and then writes the pid; it keeps that small window.) A
// file of a run that died is taken over under a mkdir lock (atomic); a run that loses the lock reports
// a conflict (fail closed) instead of deleting a file the winner just wrote.
func claimGate(logdir, g string, pid int, probe func(int) error) (string, bool) {
	pf := logdir + "/preflight." + g + ".pid"
	me := strconv.Itoa(pid)
	create := func() bool {
		tmp := pf + ".tmp." + me
		if err := os.WriteFile(tmp, []byte(me+"\n"), 0o644); err != nil { //nolint:gosec // the pid file of this worktree
			return false
		}
		defer func() { _ = os.Remove(tmp) }()
		return os.Link(tmp, pf) == nil
	}
	if create() {
		return "", true
	}
	live := func() string {
		old := readPidFile(pf)
		if old != "" && old != me && pidAlive(old, probe) {
			return old
		}
		return ""
	}
	if old := live(); old != "" {
		return old, false
	}
	if os.Mkdir(pf+".lock", 0o750) != nil {
		return "", false
	}
	defer func() { _ = os.Remove(pf + ".lock") }()
	if old := live(); old != "" {
		return old, false
	}
	_ = os.Remove(pf)
	return "", create()
}

// pidAlive: kill -0 succeeds, or fails with EPERM (a live process this one may not signal). Not a pid:
// dead.
func pidAlive(s string, probe func(int) error) bool {
	pid, err := strconv.Atoi(s)
	if err != nil || pid <= 0 {
		return false
	}
	err = probe(pid)
	return err == nil || errors.Is(err, syscall.EPERM)
}

func readPidFile(pf string) string {
	b, _ := os.ReadFile(pf) //nolint:gosec // a pid file of this worktree
	return strings.TrimRight(string(b), "\n")
}

// release frees the pid files this run still holds.
func (p *preflight) release() {
	me := strconv.Itoa(os.Getpid())
	for _, g := range p.claimed {
		pf := p.logdir + "/preflight." + g + ".pid"
		if readPidFile(pf) == me {
			_ = os.Remove(pf)
		}
	}
	p.claimed = nil
}

// stopRuns is --stop: SIGTERM to the process tree of every run of this worktree, then the pid files and
// the takeover locks go. The pid file of a run that answers kill -0 with EPERM (alive, but this process
// may not signal it, as from another sandbox) stays: the run still holds its gate, and --stop exits 1 and
// names the file. The temporary pid files (preflight.<gate>.pid.tmp.<pid>) of a run that died mid-write go too.
func (p *preflight) stopRuns() int {
	pfs, _ := filepath.Glob(p.logdir + "/preflight.*.pid")
	pfs = append(pfs, p.logdir+"/preflight.pid") // the pid file of an older preflight
	var stopped, refused []string
	for _, pf := range pfs {
		st, err := os.Stat(pf)
		if err != nil || !st.Mode().IsRegular() {
			continue
		}
		s := readPidFile(pf)
		if pid, err := strconv.Atoi(s); err == nil && pid > 0 {
			switch perr := p.probe(pid); {
			case perr == nil:
				if !contains(stopped, s) {
					killTree(pid)
					stopped = append(stopped, s)
				}
			case errors.Is(perr, syscall.EPERM):
				if !contains(refused, s) {
					p.outf("preflight: cannot stop run %s (not permitted); its pid file is %s", s, pf)
					refused = append(refused, s)
				}
				continue // keep the file
			}
		}
		_ = os.Remove(pf)
	}
	locks, _ := filepath.Glob(p.logdir + "/preflight.*.pid.lock")
	orphans, _ := filepath.Glob(p.logdir + "/preflight.*.pid.tmp.*")
	for _, l := range append(locks, orphans...) {
		_ = os.Remove(l)
	}
	switch {
	case len(stopped) > 0:
		p.outf("preflight: stopped run %s of %s", strings.Join(stopped, " "), p.root)
	case len(refused) == 0:
		p.outf("preflight: no run in progress for %s", p.root)
	}
	if len(refused) > 0 {
		return 1
	}
	return 0
}

// killTree sends SIGTERM to the process and its descendants, found by parent pid (never by name),
// children first.
func killTree(pid int) {
	kids := map[int][]int{}
	out, _ := exec.CommandContext(context.Background(), "ps", "-A", "-o", "pid=", "-o", "ppid=").Output()
	for line := range strings.SplitSeq(string(out), "\n") {
		f := strings.Fields(line)
		if len(f) != 2 {
			continue
		}
		c, err1 := strconv.Atoi(f[0])
		pp, err2 := strconv.Atoi(f[1])
		if err1 == nil && err2 == nil {
			kids[pp] = append(kids[pp], c)
		}
	}
	seen := map[int]bool{}
	var walk func(int)
	walk = func(p int) {
		if seen[p] {
			return
		}
		seen[p] = true
		for _, c := range kids[p] {
			walk(c)
		}
		_ = syscall.Kill(p, syscall.SIGTERM)
	}
	walk(pid)
}

// --- running gates ------------------------------------------------------------------------------

func (p *preflight) environ() []string {
	out := make([]string, 0, len(p.env))
	for k, v := range p.env {
		out = append(out, k+"="+v)
	}
	sort.Strings(out)
	return out
}

// step is one command of a gate.
type step struct {
	argv  []string
	dir   string
	env   []string
	quiet bool // stdout to /dev/null (stderr still to the log)
}

func cmd(argv ...string) step { return step{argv: argv} }

// exec runs one step with its output in out and returns its exit code.
func (p *preflight) exec(ctx context.Context, out io.Writer, s step) int {
	stdout := out
	if s.quiet {
		stdout = io.Discard
	}
	return p.start(ctx, stdout, out, s)
}

// start runs one step with startCmd, in the step's directory.
func (p *preflight) start(ctx context.Context, stdout, stderr io.Writer, s step) int {
	env := append(p.environ(), s.env...)
	if s.dir != "" {
		env = append(env, "PWD="+p.top+"/"+s.dir) // the last value of a key counts
	}
	return startCmd(ctx, env, s.dir, stdout, stderr, s.argv)
}

// startCmd runs argv in dir with env: 127 when the command is not found, 126 when it cannot run, 128+n
// when a signal ended it. The command runs in a process group of its own; a stopped run (ctx) sends the
// group the signal that stopped the run and then kills what is left of the group. `gates preflight` and
// `gates lane` run their gate commands with it.
func startCmd(ctx context.Context, env []string, dir string, stdout, stderr io.Writer, argv []string) int {
	c := exec.CommandContext(ctx, argv[0], argv[1:]...) //nolint:gosec // the gate commands of this tool
	c.Dir = dir
	c.Env = env
	c.Stdout, c.Stderr = stdout, stderr
	ownGroup(c, func() syscall.Signal {
		if sig, ok := stopSignal(ctx); ok {
			return sig
		}
		return syscall.SIGTERM
	})
	if err := c.Start(); err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: %v\n", argv[0], err)
		if errors.Is(err, exec.ErrNotFound) || errors.Is(err, os.ErrNotExist) {
			return 127
		}
		return 126
	}
	err := c.Wait()
	if ctx.Err() != nil {
		_ = killGroup(c.Process.Pid, syscall.SIGKILL)
	}
	return exitCode(err)
}

// seq runs the steps in order and returns the code of the first that fails, as a gate function under
// `set -e` does.
func (p *preflight) seq(ctx context.Context, out io.Writer, steps ...step) int {
	for _, s := range steps {
		if rc := p.exec(ctx, out, s); rc != 0 {
			return rc
		}
	}
	return 0
}

// output runs one step and returns its stdout without trailing newlines, as $(...) does (stderr goes to
// out).
func (p *preflight) output(ctx context.Context, out io.Writer, s step) (string, int) {
	var b bytes.Buffer
	rc := p.start(ctx, &b, out, s)
	return strings.TrimRight(b.String(), "\n"), rc
}

func have(name string) bool {
	_, err := exec.LookPath(name)
	return err == nil
}

// webDeps: web/node_modules, which `make generate` (buf runs protoc-gen-es from it) and the web gate
// need. A worktree without them gets one offline attempt from the pnpm store (no network). Still
// missing: the caller reports a skip, which lane-gates turns into notrun, never fail (#541).
func (p *preflight) webDeps(ctx context.Context) bool {
	const plugin = "web/node_modules/@bufbuild/protoc-gen-es/bin/protoc-gen-es"
	if _, err := os.Stat(plugin); err == nil {
		return true
	}
	if !have("pnpm") {
		return false
	}
	if st, err := os.Stat("web/pnpm-lock.yaml"); err == nil && st.Mode().IsRegular() {
		_ = p.exec(ctx, io.Discard, cmd("pnpm", "--dir", "web", "install", "--offline", "--frozen-lockfile"))
	}
	_, err := os.Stat(plugin)
	return err == nil
}

// skip is the line of a gate the machine cannot run, or empty. It may print a warning.
func (p *preflight) skip(ctx context.Context, g string) string {
	switch g {
	case "web":
		if !have("pnpm") {
			return "web skip (pnpm not installed)"
		}
		if !p.webDeps(ctx) {
			return "web skip (web dependencies missing; offline pnpm install failed)"
		}
	case "generate":
		if !have("node") {
			return "generate skip (node not installed)"
		}
		if !p.webDeps(ctx) {
			return "generate skip (web dependencies missing; offline pnpm install failed)"
		}
	case "proto":
		if !have("go") {
			return "proto skip (go not installed; buf is the pinned tool of hack/tools/buf)"
		}
	case "shell", "actionlint":
		tool := map[string]string{"shell": "shellcheck", "actionlint": "actionlint"}[g]
		if !have(tool) {
			return g + " skip (" + tool + " not installed)"
		}
	case "fuzz":
		if !have("go") {
			return "fuzz skip (go not installed; CI runs hack/go-fuzz.sh)"
		}
	case "vuln":
		if !have("go") {
			return "vuln skip (go not installed; CI runs govulncheck " + p.versions["GOVULNCHECK_VERSION"] + ", hack/versions.env)"
		}
	case "zizmor":
		pin := p.versions["ZIZMOR_VERSION"]
		if !have("zizmor") {
			return "zizmor skip (zizmor not installed; CI pins " + pin + ": brew install zizmor, or the release binary, see hack/versions.env)"
		}
		out, _ := p.output(ctx, io.Discard, cmd("zizmor", "--version"))
		var fields []string
		for line := range strings.SplitSeq(out, "\n") {
			if f := strings.Fields(line); len(f) > 1 {
				fields = append(fields, f[1])
			}
		}
		if have := strings.Join(fields, "\n"); have != pin {
			if have == "" {
				have = "unknown"
			}
			p.outf("zizmor warn: CI pins %s (hack/versions.env), this is %s; findings can differ", pin, have)
		}
	}
	return ""
}

// reuseFP is the inputs fingerprint when the gate may reuse a verdict, else empty.
func (p *preflight) reuseFP(g string) string {
	if noReuse[g] || !reuseEnabled(p.getenv) {
		return ""
	}
	kind := "tree"
	if jobFingerprint[g] {
		kind = "job"
	}
	fp, err := p.reuse.fingerprint(kind, g, p.mbAll)
	if err != nil {
		p.errf("%v", err)
		return ""
	}
	return fp
}

var (
	incompleteRe = regexp.MustCompile(`INCOMPLETE \(missing ([^)]*)\)`)
	helmRe       = regexp.MustCompile(`(?i)cannot run .*helm|helm: .*not found|operation not permitted`)
)

// runGate runs one gate and prints its line.
func (p *preflight) runGate(ctx context.Context, g string) {
	if line := p.skip(ctx, g); line != "" {
		p.outf("%s", line)
		return
	}
	if ctx.Err() != nil {
		return
	}
	p.ran++
	start := time.Now()
	secs := func() int { return int(time.Since(start) / time.Second) }
	fp := p.reuseFP(g)
	if fp != "" && reusable(p.getenv, p.logdir, g, fp) {
		p.outf("%s ok 0s (reused: inputs unchanged since the last green run; --no-reuse to run it)", g)
		return
	}
	logPath := p.logdir + "/" + g + ".log"
	log, err := os.Create(logPath) //nolint:gosec // the gate's log in this worktree's log directory
	if err != nil {
		p.outf("%s FAIL %ds log=%s", g, secs(), logPath)
		p.failed = append(p.failed, g)
		return
	}
	if g == "e2e" {
		p.e2e(ctx, log)
		_ = log.Close()
		return
	}
	rc := p.gate(ctx, g, log)
	_ = log.Close()
	if ctx.Err() != nil {
		return // stopped: no line for this gate
	}
	text, _ := os.ReadFile(logPath) //nolint:gosec // the gate's log
	switch rc {
	case 0:
		p.outf("%s ok %ds", g, secs())
		if fp != "" {
			record(p.getenv, p.logdir, g, fp)
		}
		if p.verbose {
			p.excerpt(text, -1)
		}
	case 3:
		// Exit 3 is the missing-requirement code (go-test, chart-check when helm cannot run, …).
		names := ""
		for _, m := range incompleteRe.FindAllSubmatch(text, -1) {
			names = string(m[1])
		}
		if names == "" && helmRe.Match(text) {
			names = "helm"
		}
		if names == "" {
			names = "see log"
		}
		p.outf("%s INCOMPLETE %ds (skipped: %s) log=%s", g, secs(), names, logPath)
		p.excerptOf(text)
		p.incomplete = append(p.incomplete, g)
	default:
		p.outf("%s FAIL %ds log=%s", g, secs(), logPath)
		p.excerptOf(text)
		p.failed = append(p.failed, g)
	}
}

func (p *preflight) excerptOf(text []byte) {
	if p.verbose {
		p.excerpt(text, -1)
	} else {
		p.excerpt(text, 5)
	}
}

// excerpt prints the last n lines of text (all when n < 0), each behind "  | ".
func (p *preflight) excerpt(text []byte, n int) {
	if len(text) == 0 {
		return
	}
	lines := strings.Split(strings.TrimSuffix(string(text), "\n"), "\n")
	if n >= 0 && len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	for _, l := range lines {
		p.outf("  | %s", l)
	}
}

// e2e: the verdict of the e2e rule, informational. Build, then run the binary: `go run` turns every
// non-zero exit into 1 ("not needed"), and the rule's exit 2 (cannot say) must stay 2. A failed build is
// "cannot say" too.
func (p *preflight) e2e(ctx context.Context, log io.Writer) {
	bin := p.logdir + "/changes"
	rc := 2
	if p.exec(ctx, log, cmd("go", "build", "-o", bin, "./hack/cmd/changes")) == 0 {
		rc = p.exec(ctx, log, cmd(bin, "e2e", p.base))
	}
	if ctx.Err() != nil {
		return
	}
	switch rc {
	case 0:
		p.outf("e2e info needed (hack/e2e-docker.sh on your Docker; or the e2e label)")
	case 1:
		p.outf("e2e info not needed")
	default:
		p.outf("e2e info unknown, treat as needed (see %s)", p.logdir+"/e2e.log")
	}
}

// gate runs the gate's commands with their output in log and returns the gate's exit code.
func (p *preflight) gate(ctx context.Context, g string, log io.Writer) int {
	pair := func(test, lint string) int { return p.seq(ctx, log, cmd(test), cmd(lint)) }
	switch g {
	case "go":
		return p.gateGo(ctx, log)
	case "tidy":
		return p.gateTidy(ctx, log)
	case "deps":
		return p.exec(ctx, log, cmd("go", "tool", "depcheck", "age", p.base)) // the Go form of hack/dep-age-check.sh (#1696)
	case "proto":
		if rc := p.exec(ctx, log, cmd("hack/buf.sh", "lint")); rc != 0 {
			return rc
		}
		// Same against-ref as CI (#542): the merge base of HEAD and the base, not the base tip.
		against, rc := p.output(ctx, log, cmd("hack/buf-breaking-against.sh", p.base))
		if rc != 0 {
			return rc
		}
		return p.exec(ctx, log, cmd("hack/buf.sh", "breaking", "--against", ".git#ref="+against))
	case "generate":
		return p.gateGenerate(ctx, log)
	case "migrate":
		return p.exec(ctx, log, cmd("hack/migrate-lint.sh", p.base))
	case "adr":
		return p.seq(ctx, log, step{argv: []string{"hack/adr-lint-test.sh"}, quiet: true}, cmd("hack/adr-lint.sh"),
			step{argv: []string{"hack/doc-meta-lint-test.sh"}, quiet: true}, cmd("hack/doc-meta-lint.sh"))
	case "chart":
		return p.exec(ctx, log, cmd("hack/chart-check.sh"))
	case "web":
		if st, err := os.Stat("web"); err != nil || !st.IsDir() {
			_, _ = fmt.Fprintln(log, "preflight: no web directory")
			return 1
		}
		w := func(a string) step { return step{argv: []string{"pnpm", a}, dir: "web"} }
		return p.seq(ctx, log, w("lint"), w("typecheck"), w("test"))
	case "shell":
		files := p.existing(`\.sh$`)
		if len(files) == 0 {
			_, _ = fmt.Fprintln(log, "no existing shell files")
			return 0
		}
		// -x: CI runs the whole tree, where a sourced file (hack/repo-lib.sh) is itself an input, so SC1091
		// never fires there; on the changed files alone it would, unless shellcheck follows the `source=`
		// directive (#968).
		return p.exec(ctx, log, cmd(append([]string{"shellcheck", "-x"}, files...)...))
	case "actionlint": // the whole tree, as CI does: a workflow's lint can depend on its siblings
		return p.exec(ctx, log, cmd("actionlint"))
	case "vuln": // govulncheck at the pinned version, as the go-vuln job does (needs the network)
		return pair("hack/govulncheck-test.sh", "hack/govulncheck.sh")
	case "fuzz": // the time-boxed fuzz targets, as the fuzz job of ci.yml does
		return p.exec(ctx, log, cmd("hack/go-fuzz.sh"))
	case "zizmor": // workflow security lint, offline and default persona as in CI (.github/zizmor.yml)
		return p.exec(ctx, log, cmd("zizmor", "--offline", "--no-progress", ".github"))
	case "runnerlint": // GitHub-hosted runners only (#58)
		return p.seq(ctx, log, cmd("hack/runner-lint-test.sh"), cmd("go", "tool", "cirules", "runner-lint")) // the Go form of hack/runner-lint.sh (#1691)
	case "dockerfile": // hadolint and the digest and secret rules; exit 3 when hadolint is missing (#175)
		return p.seq(ctx, log, cmd("hack/dockerfile-lint-test.sh"), cmd("go", "tool", "cirules", "dockerfile-lint")) // the Go form of hack/dockerfile-lint.sh (#1691)
	case "mktemp":
		return pair("hack/mktemp-lint-test.sh", "hack/mktemp-lint.sh")
	case "pinned": // pinned release downloads retry and check sha256 (#431)
		return pair("hack/fetch-pinned-test.sh", "hack/pinned-download-lint.sh")
	case "bash5": // every bash script starts with the bash 5 guard (ADR 0090)
		return pair("hack/bash5-lint-test.sh", "hack/bash5-lint.sh")
	case "audit": // only internal/audit writes the audit tables (#371)
		return pair("hack/audit-batch-lint-test.sh", "hack/audit-batch-lint.sh")
	case "versions": // hack/versions.env against its literal copies
		return p.seq(ctx, log, cmd("hack/versions-check-test.sh"), cmd("go", "tool", "depcheck", "versions")) // the Go form of hack/versions-check.sh (#1696)
	case "scripts":
		return p.gateScripts(ctx, log)
	case "gitleaks":
		return p.exec(ctx, log, cmd("gitleaks", "git", "--redact", "--no-banner", "--log-opts="+p.base+"..HEAD", "."))
	}
	_, _ = fmt.Fprintf(log, "preflight: no gate %s\n", g)
	return 1
}

// inNestedModule: a directory below a nested go.mod (hack/spike/*) is not a package of the root module;
// golangci-lint on ./hack/spike/x fails with "main module does not contain package". d is "." or "./x".
func inNestedModule(d string) bool {
	for d != "." && d != "" {
		if st, err := os.Stat(d + "/go.mod"); err == nil && st.Mode().IsRegular() {
			return true
		}
		i := strings.LastIndexByte(d, '/')
		if i < 0 {
			break
		}
		d = d[:i]
	}
	return false
}

// goPkgs: the changed Go packages as ./dir arguments; every package (minus test/harnesses) when no Go
// file changed; nothing when every changed Go file sits in a nested module. A failing `go list` is the
// gate's exit code.
func (p *preflight) goPkgs(ctx context.Context, log io.Writer) ([]string, int) {
	var out []string
	seen := false
	for _, f := range p.existing(`\.go$`) {
		seen = true
		d := "."
		if i := strings.LastIndexByte(f, '/'); i >= 0 {
			d = "./" + f[:i]
		}
		if inNestedModule(d) {
			continue
		}
		if !contains(out, d) {
			out = append(out, d)
		}
	}
	if len(out) > 0 || seen {
		return out, 0
	}
	// Directories, not import paths: golangci-lint reads each argument as a path under the cwd. `./...`
	// skips nested modules; {{.Dir}} is absolute, so strip the repo root.
	list, rc := p.output(ctx, log, cmd("go", "list", "-f", "{{.Dir}}", "./..."))
	if rc != 0 {
		return nil, rc
	}
	for d := range strings.SplitSeq(list, "\n") {
		if d == "" {
			continue
		}
		d = "." + strings.TrimPrefix(d, p.top)
		if d != "./test/harnesses" {
			out = append(out, d)
		}
	}
	return out, 0
}

func (p *preflight) gateGo(ctx context.Context, log io.Writer) int {
	pkgs, rc := p.goPkgs(ctx, log)
	if rc != 0 {
		return rc
	}
	if len(pkgs) == 0 {
		_, _ = fmt.Fprintln(log, "only nested-module Go files changed; nothing to lint in the root module")
		return 0
	}
	if have("golangci-lint") {
		// Any failure is 1: golangci-lint exits 3 on findings, which would read as INCOMPLETE; only the go
		// test run may report 3. The wrapper gives this worktree its own lock and cache (#236).
		if p.exec(ctx, log, cmd(append([]string{"hack/golangci-lint.sh", "run"}, pkgs...)...)) != 0 {
			return 1
		}
	} else {
		if files := p.existing(`\.go$`); len(files) > 0 {
			out, rc := p.output(ctx, log, cmd(append([]string{"go", "run", "mvdan.cc/gofumpt@" + p.versions["GOFUMPT_VERSION"], "-l"}, files...)...))
			if rc != 0 {
				return rc
			}
			if out != "" {
				_, _ = fmt.Fprintf(log, "gofumpt would change:\n%s\n", out)
				return 1
			}
		}
		if p.exec(ctx, log, cmd(append([]string{"go", "vet"}, pkgs...)...)) != 0 {
			return 1
		}
	}
	if ctx.Err() != nil {
		return 1
	}
	// The go test run of CI, not bare go test: its verdict reports a suite that skipped for a missing
	// requirement (no Docker in a sandbox) as SKIPPED and one that did not run as a failure (old issue 507).
	reports, err := os.MkdirTemp(p.tmpdir(), "preflight-go.")
	if err != nil {
		_, _ = fmt.Fprintln(log, err)
		return 1
	}
	defer func() { _ = os.RemoveAll(reports) }()
	argv := []string{p.self, "go-test"}
	if h := p.getenv("KOINON_GO_TEST"); h != "" {
		argv = []string{h}
	}
	return p.exec(ctx, log, step{argv: append(argv, pkgs...), env: []string{"REPORT_DIR=" + reports}})
}

func (p *preflight) tmpdir() string {
	if t := p.getenv("TMPDIR"); t != "" {
		return t
	}
	return "/tmp"
}

func sameContent(a, b string) bool {
	x, err1 := os.ReadFile(a) //nolint:gosec // module files of the checkout and their copies
	y, err2 := os.ReadFile(b) //nolint:gosec // as above
	return err1 == nil && err2 == nil && bytes.Equal(x, y)
}

func copyFile(from, to string) error {
	b, err := os.ReadFile(from) //nolint:gosec // module files of the checkout and their copies
	if err != nil {
		return err
	}
	return os.WriteFile(to, b, 0o644) //nolint:gosec // go.mod and go.sum keep their mode when they exist
}

func isFile(p string) bool {
	st, err := os.Stat(p) //nolint:gosec // only tests whether a file of the checkout or the caller's verdict file exists
	return err == nil && st.Mode().IsRegular()
}

// gateTidy: `go mod tidy` must leave go.mod and go.sum (and the tool modules') unchanged; the files are
// restored afterwards.
func (p *preflight) gateTidy(ctx context.Context, log io.Writer) int {
	tmp, err := os.MkdirTemp(p.tmpdir(), "preflight-tidy.")
	if err != nil {
		_, _ = fmt.Fprintln(log, err)
		return 1
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	if err := copyFile("go.mod", tmp+"/go.mod"); err != nil {
		_, _ = fmt.Fprintln(log, err)
		return 1
	}
	if isFile("go.sum") {
		if err := copyFile("go.sum", tmp+"/go.sum"); err != nil {
			_, _ = fmt.Fprintln(log, err)
			return 1
		}
	}
	rc := p.exec(ctx, log, cmd("go", "mod", "tidy"))
	changed := func(f, saved string) {
		if !sameContent(f, saved) {
			_, _ = fmt.Fprintf(log, "go mod tidy changed %s\n", f)
			rc = 1
		}
	}
	changed("go.mod", tmp+"/go.mod")
	if isFile(tmp + "/go.sum") {
		changed("go.sum", tmp+"/go.sum")
	}
	_ = copyFile(tmp+"/go.mod", "go.mod")
	if isFile(tmp + "/go.sum") {
		_ = copyFile(tmp+"/go.sum", "go.sum")
	}
	for _, d := range toolMods {
		if !isFile(d+"/go.mod") || !isFile(d+"/go.sum") {
			continue
		}
		if err := os.MkdirAll(tmp+"/"+d, 0o750); err != nil {
			return 1
		}
		for _, f := range []string{"go.mod", "go.sum"} {
			if err := copyFile(d+"/"+f, tmp+"/"+d+"/"+f); err != nil {
				return 1
			}
		}
		if p.exec(ctx, log, step{argv: []string{"go", "mod", "tidy"}, dir: d}) != 0 {
			rc = 1
		}
		for _, f := range []string{"go.mod", "go.sum"} {
			changed(d+"/"+f, tmp+"/"+d+"/"+f)
			_ = copyFile(tmp+"/"+d+"/"+f, d+"/"+f)
		}
	}
	return rc
}

// gateGenerate: `make generate` must leave the tree as it was.
func (p *preflight) gateGenerate(ctx context.Context, log io.Writer) int {
	state := func() string {
		st, _ := p.git(ctx, "status", "--porcelain")
		diff, _ := p.git(ctx, "diff")
		return st + "\x00" + diff
	}
	before := state()
	if rc := p.exec(ctx, log, cmd("make", "generate")); rc != 0 {
		return rc
	}
	if state() != before {
		st, _ := p.git(ctx, "status", "--porcelain")
		_, _ = fmt.Fprintf(log, "make generate changed the tree; commit the generated output:\n%s\n", st)
		return 1
	}
	return 0
}

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// scriptLineFP is the fingerprint of one script-check line: its command, its inputs' content, and HEAD
// for a line that reads the commit range (its command holds the merge base mb). A guard line has the
// fingerprint of the whole `scripts` job, so it reruns when anything the job reads changed.
func (p *preflight) scriptLineFP(ctx context.Context, inputs, command, mb, jobFP string) string {
	if inputs == "guard" || inputs == "-" {
		return "guard " + jobFP
	}
	set := map[string]bool{}
	for _, f := range strings.FieldsFunc(inputs, func(r rune) bool { return r == ',' || r == ' ' || r == '\t' }) {
		if strings.HasSuffix(f, "/") {
			out, _ := p.git(ctx, "ls-files", "--cached", "--others", "--exclude-standard", "--", f)
			for l := range strings.SplitSeq(out, "\n") {
				if l != "" {
					set[l] = true
				}
			}
		} else {
			set[f] = true
		}
	}
	all := make([]string, 0, len(set))
	for f := range set {
		all = append(all, f)
	}
	sort.Strings(all)
	var names strings.Builder
	for _, f := range all {
		if isFile(f) {
			names.WriteString(f + "\n")
		}
	}
	h := sha256.New()
	_, _ = fmt.Fprintf(h, "cmd=%s inputs=%s\n", command, inputs)
	if strings.Contains(command, mb) {
		head, _ := p.reuse.git(nil, nil, "rev-parse", "HEAD")
		_, _ = io.WriteString(h, head)
	}
	_, _ = io.WriteString(h, names.String())
	if names.Len() > 0 {
		objs, _ := p.reuse.git(nil, strings.NewReader(names.String()), "hash-object", "--stdin-paths")
		_, _ = io.WriteString(h, objs)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// scriptLabel names a script-check line in the output: its command, or `go tool <name> <subcommand>` for a
// ported check (the first 4 words), so two lines that run one tool are told apart.
func scriptLabel(c string) string {
	if f := strings.Fields(c); len(f) >= 3 && f[0] == "go" && f[1] == "tool" {
		return strings.Join(f[:min(len(f), 4)], " ")
	}
	first, _, _ := strings.Cut(c, " ")
	return first
}

// gateScripts: the CI script checks of hack/paths.rules, selected by their `inputs=` and run
// KOINON_SCRIPTS_JOBS (4) at a time. Each line's output goes to a file of its own, so parallel lines do
// not interleave in the gate's log.
func (p *preflight) gateScripts(ctx context.Context, log io.Writer) int {
	mb, err := p.git(ctx, "merge-base", p.base, "HEAD")
	if err != nil {
		return 1
	}
	jobFP, err := p.reuse.fingerprint("job", "scripts", mb)
	if err != nil {
		_, _ = fmt.Fprintln(log, err)
		return 1
	}
	res, err := os.MkdirTemp(p.tmpdir(), "preflight-scripts.")
	if err != nil {
		_, _ = fmt.Fprintln(log, err)
		return 1
	}
	defer func() { _ = os.RemoveAll(res) }()
	type line struct{ cmd, fp, key string }
	var run []line
	n, skipped, reused := 0, 0, 0
	for _, sc := range p.rules.ScriptChecks() {
		if sc.Command == "" {
			continue
		}
		n++
		c := strings.ReplaceAll(strings.ReplaceAll(sc.Command, "@BASE@", mb), "@HEAD@", "HEAD")
		// Selected when a changed file is one of the line's inputs; a guard line (and, failing closed, a
		// line with no annotation, which hack/internal/pathrules/repo_test.go rejects) always runs.
		hit := sc.Inputs == "guard" || sc.Inputs == "-" || sc.Inputs == ""
		for _, f := range p.files {
			if hit {
				break
			}
			hit = pathrules.InputsHit(sc.Inputs, f)
		}
		if !hit {
			skipped++
			continue
		}
		fp := p.scriptLineFP(ctx, sc.Inputs, c, mb, jobFP)
		key := "scripts." + sha256Hex(c)[:16]
		if reusable(p.getenv, p.logdir, key, fp) {
			first := scriptLabel(c)
			_, _ = fmt.Fprintf(log, "ok   %s (reused)\n", first)
			reused++
			continue
		}
		run = append(run, line{c, fp, key})
	}
	jobs, err := strconv.Atoi(p.getenv("KOINON_SCRIPTS_JOBS"))
	if err != nil {
		jobs = 4
	}
	if jobs <= 0 {
		jobs = len(run) + 1
	}
	rcs := make([]int, len(run))
	sem := make(chan struct{}, jobs)
	var wg sync.WaitGroup
	for i, l := range run {
		if ctx.Err() != nil {
			rcs[i] = 1
			continue
		}
		sem <- struct{}{}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			out, err := os.Create(filepath.Join(res, strconv.Itoa(i)+".out")) //nolint:gosec // in this run's own directory
			if err != nil {
				rcs[i] = 1
				return
			}
			defer func() { _ = out.Close() }()
			rcs[i] = p.exec(ctx, out, step{argv: strings.Fields(l.cmd)})
		}()
	}
	wg.Wait()
	if ctx.Err() != nil {
		return 1
	}
	failed := 0
	for i, l := range run {
		if rcs[i] != 0 {
			_, _ = fmt.Fprintf(log, "FAIL %s\n", l.cmd)
			text, _ := os.ReadFile(filepath.Join(res, strconv.Itoa(i)+".out")) //nolint:gosec // in this run's own directory
			if len(text) > 0 {
				lines := strings.Split(strings.TrimSuffix(string(text), "\n"), "\n")
				if len(lines) > 5 {
					lines = lines[len(lines)-5:]
				}
				for _, t := range lines {
					_, _ = fmt.Fprintf(log, "  | %s\n", t)
				}
			}
			failed = 1
		} else {
			first := scriptLabel(l.cmd)
			_, _ = fmt.Fprintf(log, "ok   %s\n", first)
			record(p.getenv, p.logdir, l.key, l.fp)
		}
	}
	_, _ = fmt.Fprintf(log, "scripts: %d run, %d reused, %d of %d not selected (inputs unchanged)\n", len(run), reused, skipped, n)
	return failed
}
