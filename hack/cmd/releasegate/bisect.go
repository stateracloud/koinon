// SPDX-License-Identifier: Apache-2.0

package main

// The bisect, the Go form of hack/e2e-bisect.sh (#1694). The kind e2e failed on main: find which merge broke
// it and record it in one issue. The bisect job of e2e-kind.yml runs `go tool releasegate bisect`.
//
//	releasegate bisect [--dry-run] [--green SHA] [--head SHA] [--results SHA=pass|fail|unknown,...]
//	                   [--prev success|failure] [--open-issue N]
//
// Only on a green-to-red transition: if the previous completed push/schedule run on main also failed, it
// stops (main is already red, an issue exists or someone is on it). If an open `e2e-regression` issue
// exists it comments there and stops; it never dispatches twice.
//
//  1. The merges (first-parent commits) since the last green run on main (--green; by default asked of
//     GitHub), up to --head. Without a green baseline it reports that and tests HEAD alone.
//  2. Candidates: those whose changed files the e2e rule says need the e2e (`changes e2e --stdin` of
//     hack/cmd/changes, built once from the checkout). At most MAX_CANDIDATES (5), the newest; older ones
//     are listed as untested.
//  3. Opens the issue first, listing the candidates, so a timeout still leaves a record.
//  4. Dispatches the e2e-kind workflow on every candidate with hack/cmd/e2edispatch (`go tool e2edispatch`
//     from the module root, or the command E2E_DISPATCH), which prints each run's id, and polls each run
//     once a minute (never `gh run watch`: its polling spends the 1000 requests/hour token budget). An
//     outcome is pass, fail, or unknown (cancelled, timed out, not found).
//  5. Updates the issue. Only a `fail` can name a culprit; with one candidate that is a confirming re-run
//     of exactly it, and anything but fail leaves it "suspected: re-run before reverting".
//
// --dry-run calls no GitHub API: it prints what it would do and takes outcomes from --results (default
// pass). Environment: GH (the gh command), GH_REPO, GITHUB_RUN_ID, GITHUB_RUN_URL, E2E_DISPATCH,
// DISPATCH_TIMEOUT (default 5m: the dispatches run one after the other, so a candidate whose run does not
// show up costs up to that long), CHANGES (a built hack/cmd/changes; default: built from the checkout, needs
// the Go toolchain), MAX_CANDIDATES, POLL_SECONDS, CANDIDATE_TIMEOUT, and STORIES_RED=1 (the story suite was
// red and the quickstart passed: the baseline is the newest nightly whose stories passed, and the
// candidates run with stories=true). e2e-kind.yml no longer sets it: a red story pass is the `stories issue`
// job's (#1926). A person can still bisect a story regression with it.
//
// Exit codes are those of the bash form (set -e): 0 done, 2 a bad argument, and a failed git, gh or
// dispatch call ends the run with that call's exit code. The answers of the API are read as the jq filters
// of the bash form read them: where jq failed on an item, the run fails too (exit 1).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

type bisect struct {
	ctx    context.Context
	getenv func(string) string
	run    runFunc
	sleep  func(context.Context, time.Duration)
	root   func() (string, error)
	stdout io.Writer
	stderr io.Writer

	dry                                bool
	green, head, results, prev, issueN string
	gh                                 ghReader
	top, runID                         string
	storiesRed                         bool
	maxCand, pollSeconds, candTimeout  int
}

// exitStatus ends the run with a code, as `set -e` ended the bash form with the failed command's status.
type exitStatus int

func (e exitStatus) Error() string { return "exit status " + strconv.Itoa(int(e)) }

// asExit is the exit status of a failed child; an error that is not a child's exit stays as it is.
func asExit(err error) error {
	var ec interface{ ExitCode() int }
	if errors.As(err, &ec) {
		return exitStatus(ec.ExitCode())
	}
	return err
}

var (
	// runSedRe is the `sed -E 's/^run=([0-9]+) .*/\1/'` of the dispatch output.
	runSedRe = regexp.MustCompile(`^run=([0-9]+) .*`)
	digitsRe = regexp.MustCompile(`^[0-9]+$`)
)

func (b *bisect) main(args []string) int {
	err := b.bisect(args)
	var st exitStatus
	switch {
	case err == nil:
		return 0
	case b.ctx.Err() != nil:
		return 1 // a stop signal (main.go ends the process by the signal)
	case errors.As(err, &st):
		return int(st)
	}
	_, _ = fmt.Fprintln(b.stderr, "e2e-bisect:", err)
	return 1
}

// cut is ${s:0:n}.
func cut(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}

func (b *bisect) intEnv(name string, def int) (int, error) {
	v := b.getenv(name)
	if v == "" {
		return def, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		_, _ = fmt.Fprintf(b.stderr, "e2e-bisect: %s '%s' is not an integer\n", name, v)
		return 0, exitStatus(2)
	}
	return n, nil
}

// git runs git in the top directory and returns its output without the trailing newlines (as $(...)).
func (b *bisect) git(args ...string) (string, error) {
	out, err := b.run(b.ctx, cmdSpec{name: "git", args: args, dir: b.top, err: b.stderr})
	return strings.TrimRight(string(out), "\n"), err
}

// gitQuiet is git with the errors ignored (a $(...) inside a string).
func (b *bisect) gitQuiet(args ...string) string {
	out, _ := b.run(b.ctx, cmdSpec{name: "git", args: args, dir: b.top, err: b.stderr})
	return strings.TrimRight(string(out), "\n")
}

func (b *bisect) bisect(args []string) error {
	head := "HEAD"
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--dry-run" {
			b.dry = true
			continue
		}
		dst := map[string]*string{"--green": &b.green, "--head": &head, "--results": &b.results, "--prev": &b.prev, "--open-issue": &b.issueN}[a]
		if dst == nil {
			_, _ = fmt.Fprintf(b.stderr, "e2e-bisect: unknown argument %s\n", a)
			return exitStatus(2)
		}
		if i+1 == len(args) {
			_, _ = fmt.Fprintf(b.stderr, "e2e-bisect: %s needs a value\n", a)
			return exitStatus(2)
		}
		i++
		*dst = args[i]
	}
	var err error
	if b.maxCand, err = b.intEnv("MAX_CANDIDATES", 5); err != nil {
		return err
	}
	if b.pollSeconds, err = b.intEnv("POLL_SECONDS", 60); err != nil {
		return err
	}
	if b.candTimeout, err = b.intEnv("CANDIDATE_TIMEOUT", 5100); err != nil { // 85 min
		return err
	}
	b.storiesRed = b.getenv("STORIES_RED") == "1"
	ghBin := b.getenv("GH")
	if ghBin == "" {
		ghBin = "gh"
	}
	b.gh = ghReader{ctx: b.ctx, run: b.run, bin: ghBin, env: []string{"GH_PAGER=cat", "PAGER=cat"}, stderr: b.stderr}
	b.runID = b.getenv("GITHUB_RUN_ID")
	if b.runID == "" {
		b.runID = "0"
	}
	// The top of the checkout (the bash form changed to it; when git cannot say, the working directory).
	if top, err := b.run(b.ctx, cmdSpec{name: "git", args: []string{"rev-parse", "--show-toplevel"}, err: b.stderr}); err == nil {
		b.top = strings.TrimRight(string(top), "\n")
	}
	if b.head, err = b.git("rev-parse", head); err != nil {
		return asExit(err)
	}

	if !b.dry {
		if err := b.fromGitHub(); err != nil {
			return err
		}
	}

	// What is red. A red story pass is advisory and the quickstart passed (STORIES_RED=1): "main is red"
	// is wrong then, and nothing is blocked (issue 1190).
	redSubject := "main is red"
	if b.storiesRed {
		redSubject = "The advisory story suite is red on main (the quickstart is green)"
	}
	if b.prev == "failure" {
		// A `failure` conclusion means the quickstart was red (an advisory story red concludes success),
		// so the plain text is true in both modes.
		_, _ = fmt.Fprintln(b.stdout, "main was already red at the previous completed run: not a new regression, not bisecting.")
		return nil
	}
	runURL := b.getenv("GITHUB_RUN_URL")
	if b.issueN != "" {
		msg := redSubject + " again at " + cut(b.head, 12)
		if runURL != "" {
			msg += " ([run](" + runURL + "))"
		}
		msg += ". Not bisecting again while this issue is open."
		if b.dry {
			_, _ = fmt.Fprintf(b.stdout, "would comment on #%s: %s\n", b.issueN, msg)
			return nil
		}
		return b.ghOut("issue", "comment", b.issueN, "--body", msg)
	}

	baselineNote := ""
	var candidates, untested []string
	if b.green == "" {
		baselineNote = "There is no green baseline (no earlier green run on main), so only HEAD was re-run."
		candidates = []string{b.head}
	} else {
		relevant, err := b.relevant()
		if err != nil {
			return err
		}
		n := len(relevant)
		switch {
		case n > b.maxCand:
			k := min(n-b.maxCand, n)
			untested, candidates = relevant[:k], relevant[k:]
		case n > 0:
			candidates = relevant
		}
	}
	green := b.green
	if green == "" {
		green = "none"
	}
	_, _ = fmt.Fprintf(b.stdout, "baseline %s; e2e-relevant candidates: %d; untested older: %d\n", green, len(candidates), len(untested))

	policy := "**Policy: fix forward within 2 hours of this issue opening, otherwise revert the merge.** Release candidate tags are only cut from a commit with a green kind e2e run."
	lead := "The kind e2e failed on main"
	if b.storiesRed {
		lead = redSubject
		policy = "**Policy: the story suite is advisory and the quickstart is green, so this issue does not block a release candidate tag. Fix forward.**"
	}
	runLink := ""
	if runURL != "" {
		runLink = " ([failed run](" + runURL + "))"
	}
	render := func(status string) string {
		s := lead + " at " + cut(b.head, 12) + runLink + ".\n\n" + status + "\n\n"
		if len(candidates) > 0 {
			s += "Candidates tested (oldest first):\n" + b.list(candidates) + "\n\n"
		}
		if len(untested) > 0 {
			s += fmt.Sprintf("Older e2e-relevant merges, not tested (more than %d):\n", b.maxCand) + b.list(untested) + "\n\n"
		}
		if baselineNote != "" {
			s += baselineNote + "\n\n"
		}
		return s + policy
	}

	title := "e2e regression on main (" + cut(b.head, 9) + ")"
	if b.storiesRed {
		title = "e2e story suite red on main, advisory (" + cut(b.head, 9) + ")"
	}
	body := render("Bisecting: the e2e is being re-run on each candidate. This issue is updated with the result.")
	issue := ""
	if b.dry {
		_, _ = fmt.Fprintf(b.stdout, "--- issue opened (label e2e-regression) ---\n%s\n%s\n", title, body)
	} else {
		_, _ = b.run(b.ctx, cmdSpec{name: b.gh.bin, args: []string{"label", "create", "e2e-regression", "--color", "B60205", "--description", "The kind e2e is red on main"}, env: b.gh.env, out: io.Discard})
		out, err := b.run(b.ctx, cmdSpec{name: b.gh.bin, args: []string{"issue", "create", "--title", title, "--body", body, "--label", "e2e-regression"}, env: b.gh.env, err: b.stderr})
		if err != nil {
			return asExit(err)
		}
		issue = strings.TrimRight(string(out), "\n")
	}

	status, finalTitle := "", title
	if len(candidates) == 0 {
		status = "No merge since the last green run changed anything the e2e depends on: suspect a flake or the environment (runner, an upstream image or a download). Re-run the e2e on main."
	} else {
		results, err := b.outcomes(candidates)
		if err != nil {
			return err
		}
		culprit, res := "", ""
		var unknowns []string
		for i, c := range candidates {
			res = results[i]
			_, _ = fmt.Fprintf(b.stdout, "candidate %s: %s\n", cut(c, 12), res)
			if res == "fail" && culprit == "" {
				culprit = c
			}
			if res == "unknown" {
				unknowns = append(unknowns, c)
			}
		}
		switch {
		case culprit != "":
			finalTitle = "e2e regression on main: " + b.commitTitle(culprit)
			if b.storiesRed {
				finalTitle = "e2e story suite red on main, advisory: " + b.commitTitle(culprit)
			}
			status = "Culprit: " + b.gitQuiet("log", "-1", "--format=%h", culprit) + " " + b.commitTitle(culprit) + " (" + b.gitQuiet("log", "-1", "--format=%an", culprit) + "). The e2e fails on that commit by itself."
			if len(untested) > 0 {
				status += " Older untested merges are listed below, so it may be an earlier one."
			}
		case len(candidates) == 1:
			status = "Suspected: " + b.gitQuiet("log", "-1", "--format=%h", candidates[0]) + " " + b.commitTitle(candidates[0]) + ". Its confirming re-run did not fail (" + res + "), so this may be a flake or the environment. Re-run before reverting."
		default:
			status = "No candidate failed on its own: a flake, or an interaction between merges. Re-run the e2e on main before reverting anything."
		}
		if len(unknowns) > 0 {
			status += " Outcome unknown (cancelled, timed out or not found) for: "
			for _, u := range unknowns {
				status += cut(u, 9) + " "
			}
			status += "."
		}
	}

	body = render(status)
	if b.dry {
		_, _ = fmt.Fprintf(b.stdout, "--- issue updated ---\n%s\n%s\n", finalTitle, body)
		return nil
	}
	return b.ghOut("issue", "edit", issue, "--title", finalTitle, "--body", body)
}

// ghOut runs gh with its output passed through; a failure ends the run with gh's status.
func (b *bisect) ghOut(args ...string) error {
	_, err := b.run(b.ctx, cmdSpec{name: b.gh.bin, args: args, env: b.gh.env, out: b.stdout, err: b.stderr})
	return asExit(err)
}

// fromGitHub reads the previous runs (prev), the green baseline and the open issue, unless given.
func (b *bisect) fromGitHub() error {
	if !digitsRe.MatchString(b.runID) {
		return fmt.Errorf("GITHUB_RUN_ID '%s' is not a number", b.runID)
	}
	runs, err := b.completedRuns()
	if err != nil {
		return err
	}
	if b.prev == "" && len(runs) > 0 {
		c, _ := field(runs[0], "conclusion")
		b.prev = raw(c)
	}
	switch {
	case b.green != "":
	case b.storiesRed:
		if err := b.storiesBaseline(runs); err != nil {
			return err
		}
	default:
		for _, r := range runs {
			if c, _ := field(r, "conclusion"); c == "success" {
				if h, _ := field(r, "headSha"); truthy(h) {
					b.green = raw(h)
				}
				break
			}
		}
	}
	if b.issueN == "" {
		docs, err := b.gh.docs("issue", "list", "--label", "e2e-regression", "--state", "open", "--limit", "1", "--json", "number")
		if err != nil {
			return asExit(err)
		}
		var ns []string
		for _, d := range docs {
			n, err := firstNumber(d)
			if err != nil {
				return fmt.Errorf("cannot read the open e2e-regression issues: %w", err)
			}
			if n != "" {
				ns = append(ns, n)
			}
		}
		b.issueN = strings.Join(ns, "\n")
	}
	return nil
}

// storiesBaseline: only a nightly runs the stories (a push never does) and an advisory red stories pass
// still concludes success, so the baseline is the newest schedule run that left the artifact
// `stories-green` (run.sh writes the marker when the stories passed; the workflow uploads it).
func (b *bisect) storiesBaseline(runs []any) error {
	repo := b.getenv("GH_REPO")
	if repo == "" {
		return errors.New("GH_REPO is not set")
	}
	var ids []string
	for _, r := range runs {
		ev, _ := field(r, "event")
		c, _ := field(r, "conclusion")
		if ev == "schedule" && c == "success" {
			id, _ := field(r, "databaseId")
			ids = append(ids, strings.Fields(raw(id))...)
		}
	}
	for _, id := range ids {
		// An API error counts as "no stories-green artifact": the search moves to an older run.
		n, err := b.storiesGreen(repo, id)
		if err != nil {
			if b.ctx.Err() != nil {
				return b.ctx.Err()
			}
			_, _ = fmt.Fprintf(b.stderr, "e2e-bisect: warning: cannot list the artifacts of run %s; no stories-green artifact for this run\n", id)
			continue
		}
		if n > 0 {
			var heads []string
			for _, r := range runs {
				if d, _ := field(r, "databaseId"); raw(d) == id {
					h, _ := field(r, "headSha")
					heads = append(heads, raw(h))
				}
			}
			b.green = strings.Join(heads, "\n")
			return nil
		}
	}
	return nil
}

// completedRuns are the newest completed (success or failure) push/schedule runs of e2e-kind on main,
// newest first, without this one.
func (b *bisect) completedRuns() ([]any, error) {
	docs, err := b.gh.docs("run", "list", "--workflow", "e2e-kind.yml", "--branch", "main", "--limit", "50", "--json", "databaseId,headSha,event,conclusion")
	if err != nil {
		return nil, asExit(err)
	}
	if len(docs) > 1 {
		return nil, fmt.Errorf("gh run list: %d JSON documents, want 1", len(docs))
	}
	self, _ := strconv.ParseFloat(b.runID, 64)
	var out []any
	for _, d := range docs {
		items, err := each(d, "", false)
		if err != nil {
			return nil, fmt.Errorf("cannot read the e2e-kind runs: %w", err)
		}
		for _, it := range items {
			ev, err := field(it, "event")
			if err != nil {
				return nil, fmt.Errorf("cannot read the e2e-kind runs: %w", err)
			}
			if ev != "push" && ev != "schedule" {
				continue
			}
			if c, _ := field(it, "conclusion"); c != "success" && c != "failure" {
				continue
			}
			if id, _ := field(it, "databaseId"); isNumber(id, self) {
				continue
			}
			out = append(out, it)
		}
	}
	return out, nil
}

// isNumber is jq's `v == n` for a number n.
func isNumber(v any, n float64) bool {
	num, ok := v.(json.Number)
	if !ok {
		return false
	}
	f, err := num.Float64()
	return err == nil && f == n
}

// storiesGreen is how many unexpired `stories-green` artifacts the run left.
func (b *bisect) storiesGreen(repo, id string) (int, error) {
	doc, err := b.gh.one("repos/" + repo + "/actions/runs/" + id + "/artifacts")
	if err != nil {
		return 0, err
	}
	arts, err := each(doc, "artifacts", false)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, a := range arts {
		name, err := field(a, "name")
		if err != nil {
			return 0, err
		}
		if name != "stories-green" {
			continue
		}
		exp, err := field(a, "expired")
		if err != nil {
			return 0, err
		}
		if !truthy(exp) {
			n++
		}
	}
	return n, nil
}

// relevant are the merges green..head that the e2e rule says need the e2e, oldest first.
func (b *bisect) relevant() ([]string, error) {
	merges, err := b.git("log", "--first-parent", "--reverse", "--format=%H", b.green+".."+b.head)
	if err != nil {
		return nil, asExit(err)
	}
	changes := b.getenv("CHANGES")
	if changes == "" {
		dir, err := os.MkdirTemp("", "e2e-bisect-changes.")
		if err != nil {
			return nil, err
		}
		defer func() { _ = os.RemoveAll(dir) }()
		bin := filepath.Join(dir, "changes")
		if _, err := b.run(b.ctx, cmdSpec{name: "go", args: []string{"build", "-o", bin, "./hack/cmd/changes"}, dir: b.top, out: b.stdout, err: b.stderr}); err == nil {
			changes = bin
		} else {
			_, _ = fmt.Fprintln(b.stderr, "e2e-bisect: cannot build hack/cmd/changes; every merge counts as e2e-relevant")
		}
	}
	var out []string
	for _, c := range strings.Split(merges, "\n") {
		if c == "" {
			continue
		}
		// `git diff ... | changes e2e --stdin` under pipefail: the rule's exit decides unless it is 0,
		// then git's. Exit 1 is "not needed"; 0 is needed and anything else (2: the rule could not be
		// evaluated) is treated as needed too: a broken rule must not drop a candidate.
		diff, gerr := b.run(b.ctx, cmdSpec{name: "git", args: []string{"-c", "core.quotePath=false", "diff", "--name-only", "--no-renames", c + "^1", c}, dir: b.top})
		rc := 2
		if changes != "" {
			_, rerr := b.run(b.ctx, cmdSpec{name: changes, args: []string{"e2e", "--stdin"}, dir: b.top, stdin: string(diff), out: io.Discard, err: b.stderr})
			rc = exitCode(rerr)
		}
		if rc == 0 {
			rc = exitCode(gerr)
		}
		if b.ctx.Err() != nil {
			return nil, b.ctx.Err()
		}
		if rc != 1 {
			out = append(out, c)
		}
	}
	return out, nil
}

// commitTitle is a commit's subject; for a merge commit ("Merge pull request #N from ...") the PR title
// in its body (its first line that is not empty).
func (b *bisect) commitTitle(c string) string {
	s := b.gitQuiet("log", "-1", "--format=%s", c)
	if strings.HasPrefix(s, "Merge pull request") {
		s = ""
		for _, l := range strings.Split(b.gitQuiet("log", "-1", "--format=%b", c), "\n") {
			if l != "" {
				s = l
				break
			}
		}
	}
	return s
}

// list is a bullet per commit.
func (b *bisect) list(cs []string) string {
	lines := make([]string, 0, len(cs))
	for _, c := range cs {
		lines = append(lines, "- "+cut(c, 9)+" "+b.commitTitle(c)+" ("+b.gitQuiet("log", "-1", "--format=%an", c)+")")
	}
	return strings.Join(lines, "\n")
}

// dispatch starts the e2e on one candidate: the command E2E_DISPATCH (run in the top directory), or
// hack/cmd/e2edispatch with `go tool` from the module root.
func (b *bisect) dispatch(args []string, out io.Writer) ([]byte, error) {
	spec := cmdSpec{name: b.getenv("E2E_DISPATCH"), args: args, dir: b.top, env: []string{"GH=" + b.gh.bin}, out: out, err: b.stderr}
	if spec.name == "" {
		root, err := b.root()
		if err != nil {
			return nil, fmt.Errorf("cannot find the module root for go tool e2edispatch: %w", err)
		}
		spec.name, spec.args, spec.dir = "go", append([]string{"tool", "e2edispatch"}, args...), root
	}
	return b.run(b.ctx, spec)
}

// outcomes dispatches every candidate, then waits for each run (in parallel): pass, fail or unknown.
func (b *bisect) outcomes(candidates []string) ([]string, error) {
	// The bisect runs only for push and schedule, so the backup-restore step (#90) is always in scope:
	// without it a nightly that went red there could never reproduce on a candidate. The dispatch finds
	// the run by its name (the commit and this run's id) and prints its id.
	runOf := map[string]string{}
	for _, c := range candidates {
		dargs := []string{"--ref", "main", "--suite", "go", "--backup-restore"}
		if b.storiesRed {
			dargs = append(dargs, "--stories")
		}
		dargs = append(dargs, "--commit", c, "--bisect-id", b.runID)
		if b.dry {
			if _, err := b.dispatch(append([]string{"--dry-run"}, dargs...), b.stdout); err != nil {
				return nil, asExit(err)
			}
			continue
		}
		timeout := b.getenv("DISPATCH_TIMEOUT")
		if timeout == "" {
			timeout = "5m"
		}
		out, err := b.dispatch(append([]string{"--timeout", timeout}, dargs...), nil)
		if b.ctx.Err() != nil {
			return nil, b.ctx.Err()
		}
		if err != nil {
			_, _ = fmt.Fprintf(b.stderr, "e2e-bisect: no run found for %s; its outcome is unknown\n", cut(c, 12))
			continue
		}
		lines := strings.Split(strings.TrimRight(string(out), "\n"), "\n")
		for i, l := range lines {
			lines[i] = runSedRe.ReplaceAllString(l, "$1")
		}
		runOf[c] = strings.Join(lines, "\n")
	}
	res := make([]string, len(candidates))
	var wg sync.WaitGroup
	for i, c := range candidates {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res[i] = b.outcome(c, runOf[c])
		}()
	}
	wg.Wait()
	if b.ctx.Err() != nil {
		return nil, b.ctx.Err()
	}
	return res, nil
}

// outcome is pass|fail|unknown for the run dispatched on sha (no id: the dispatch found no run); "" when
// a read of the run failed (the bash form's subshell ended there and left no result).
func (b *bisect) outcome(sha, id string) string {
	if b.dry {
		for _, r := range strings.Fields(strings.ReplaceAll(b.results, ",", " ")) {
			if rest, ok := strings.CutPrefix(r, cut(sha, 7)); ok && strings.Contains(rest, "=") {
				_, v, _ := strings.Cut(r, "=")
				return v
			}
		}
		return "pass"
	}
	if id == "" {
		return "unknown"
	}
	for waited := 0; waited < b.candTimeout; waited += b.pollSeconds {
		docs, err := b.gh.docs("run", "view", id, "--json", "status,conclusion")
		if err != nil || len(docs) != 1 {
			return ""
		}
		st, err := statusLine(docs[0])
		if err != nil {
			return ""
		}
		switch {
		case st == "completed success":
			return "pass"
		case st == "completed failure":
			return "fail"
		case strings.HasPrefix(st, "completed "):
			return "unknown"
		}
		b.sleep(b.ctx, time.Duration(b.pollSeconds)*time.Second)
		if b.ctx.Err() != nil {
			return ""
		}
	}
	return "unknown"
}

// statusLine is jq's `.status + " " + .conclusion`: null adds nothing; a number, a boolean, an array or an
// object is an error, as jq cannot add it to a string.
func statusLine(doc any) (string, error) {
	parts := make([]string, 2)
	for i, k := range []string{"status", "conclusion"} {
		v, err := field(doc, k)
		if err != nil {
			return "", err
		}
		switch x := v.(type) {
		case nil:
		case string:
			parts[i] = x
		default:
			return "", fmt.Errorf("cannot add a %s and a string", jqType(v))
		}
	}
	return parts[0] + " " + parts[1], nil
}
