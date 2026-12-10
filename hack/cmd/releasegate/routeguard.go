// SPDX-License-Identifier: Apache-2.0

package main

// The route guard (ADR 0105), the Go form of hack/route-guard.sh (#1694): did the commit that reached main
// come out of a merge queue build? route-guard.yml runs `go tool releasegate route-guard` on every push to
// main, as a fast in-repo signal. The real alarm is the overnight report that reads the rule-suites API.
//
// A queue merge puts on main a tree that a `merge_group` run of `ci` built, and the queue merged it because
// every REQUIRED job (hack/ci-required.txt) passed: the run itself can still be in progress or red, so
// this judges the jobs, not the run's conclusion, and polls an in-progress run for up to POLL_MAX seconds
// (default 600). When no such run exists for the pushed tree it opens an issue keyed by the sha, or
// comments on the open one, labelled `break-glass`, unless the commit is the merge of a pull request that
// changes a path under `.github/` and whose required checks were green on its head: that is the expected
// `--admin` route (ADR 0105) and gets no issue. The pull request is the one GitHub lists for the commit;
// when it lists none, the merge commit of a merged pull request still counts as reached through that pull
// request (#1694: GitHub can list none right after the merge, #1641). A push with no pull request at all is
// a real hit. When it cannot tell (an API read failed), it opens the issue anyway and says "could not
// verify". The comparison is by TREE, as `changes skip-heavy` and the release gate do (ADR 0105 probe P3).
//
// It never fails: exit 0 always (a usage error exits 2). Environment: SHA (the pushed commit), REPO
// (owner/name), GH (the gh command, default gh), REQUIRED (the ci-required.txt to read, default
// hack/ci-required.txt of the module root), POLL_MAX and POLL_SLEEP (seconds).
//
// The answers of the API are read as the jq filters of the bash form read them: where jq failed on an
// item, and so the gh call, the read fails here too.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

type routeGuard struct {
	ctx      context.Context
	getenv   func(string) string
	run      runFunc
	sleep    func(context.Context, time.Duration)
	readFile func(string) ([]byte, error)
	root     func() (string, error)
	stdout   io.Writer
	stderr   io.Writer

	sha, repo          string
	gh                 ghReader
	pollMax, pollSleep int
	ciJobs, prChecks   []string
}

// sleepCtx waits d or until ctx ends.
func sleepCtx(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}

// mergeMsgRe is the subject GitHub writes for the merge commit of a pull request (also in a merge queue).
var mergeMsgRe = regexp.MustCompile(`\AMerge pull request #([0-9]+) from `)

func (r *routeGuard) main() int {
	r.sha, r.repo = r.getenv("SHA"), r.getenv("REPO")
	if r.sha == "" || r.repo == "" {
		_, _ = fmt.Fprintln(r.stderr, "route-guard: SHA and REPO are required; nothing checked")
		return 0
	}
	gh := r.getenv("GH")
	if gh == "" {
		gh = "gh"
	}
	r.gh = ghReader{ctx: r.ctx, run: r.run, bin: gh, env: []string{"GH_PAGER=cat", "PAGER=cat"}}
	r.pollMax = r.seconds("POLL_MAX", 600)
	r.pollSleep = r.seconds("POLL_SLEEP", 20)
	r.readRequired()

	verdict, why := "", "" // verdict: unqueued | unknown
	tree, err := r.tree()
	switch {
	case err != nil || tree == "":
		verdict, why = "unknown", "could not read the tree of "+r.sha
	default:
		switch r.queueState(tree) {
		case "queue":
			_, _ = fmt.Fprintf(r.stdout, "route-guard: %s came out of the merge queue (every required job passed on a merge_group build of its tree); nothing to report\n", r.sha)
			return 0
		case "stopped":
			return 0
		case "unknown":
			verdict, why = "unknown", "could not read the merge_group runs of ci or their jobs"
		default:
			verdict, why = "unqueued", "no merge_group ci run on the tree of "+r.sha+" whose required jobs all passed (an admin merge, a break-glass merge or a direct push, or a run older than the last 30)"
		}
	}

	// Which pull request, and is this the expected --admin route (a .github/ PR whose required checks were green)?
	const label = "break-glass"
	nopr := false
	pr, err := r.listedPR()
	if err == nil && pr == "" {
		pr, err = r.mergedPROf()
	}
	switch {
	case err != nil:
		pr = ""
		verdict, why = "unknown", why+"; could not look up the merged pull request"
	case pr == "":
		nopr = true
		if verdict != "unknown" {
			why += "; no pull request is associated with this commit: a direct push"
		}
	default:
		files, err := r.files(pr)
		if err != nil || files == "" {
			verdict, why = "unknown", why+"; could not read the files of PR #"+pr
			break
		}
		if !hasLinePrefix(files, ".github/") {
			break
		}
		checks := r.checks(r.headOf(pr))
		if len(checks) == 0 {
			verdict, why = "unknown", why+"; could not read the checks of the head of PR #"+pr
			break
		}
		allGreen := true
		names := r.prChecks
		if len(names) == 0 {
			names = []string{""} // the bash loop read one empty line
		}
		for _, name := range names {
			row := lastRow(checks, 1, name)
			f := readIFS(row, 4)
			cst, ccon := f[2], f[3]
			if row == "" || cst != "completed" || (ccon != "success" && ccon != "skipped") {
				allGreen = false
				if ccon == "" {
					ccon = "missing"
				}
				why += fmt.Sprintf("; check '%s' was not green on the head of PR #%s (%s)", name, pr, ccon)
			}
		}
		if allGreen {
			_, _ = fmt.Fprintf(r.stdout, "route-guard: %s is the --admin merge of .github PR #%s with every required check green on its head; expected route, nothing to report\n", r.sha, pr)
			return 0
		}
	}
	if r.ctx.Err() != nil {
		return 0 // a stop signal: no issue (main.go ends the process by the signal)
	}

	short := r.sha
	if len(short) > 12 {
		short = short[:12]
	}
	key := "route-guard: " + short
	var title, note string
	switch {
	case verdict == "unknown":
		title = key + " could not verify the route to main"
	case nopr:
		title = key + " reached main by a direct push"
	default:
		title = key + " reached main without a merge queue build"
	}
	switch {
	case nopr && verdict != "unknown":
		note = "A direct push to main (no pull request): a real hit, not a false alarm."
	case verdict == "unknown":
		note = "Could not verify: an API read failed, so this may be a false alarm."
	default:
		note = "The merge queue did not build this tree."
	}
	prRef := "none found"
	if pr != "" {
		prRef = "#" + pr
	}
	body := "Commit `" + r.sha + "` is on main.\n\n" +
		"- Check: " + why + "\n" +
		"- Pull request: " + prRef + "\n" +
		"- " + note + "\n" +
		"- Label: `" + label + "`\n\n" +
		"Why this exists: ADR 0105. The queue is the route to main; the expected exception is `--admin` for a `.github/**` PR with green checks, which gets no issue. The overnight report reads GitHub's rule-suites record of every bypass. Reason and approver of a break-glass merge are in the `break-glass` issue `hack/pr-merge.sh --break-glass` opens. Close this issue with a line saying what happened."

	if existing := r.openIssue(key); existing != "" {
		if r.ghRun("issue", "comment", existing, "--body", "Seen again for the same sha. "+why) != nil {
			_, _ = fmt.Fprintf(r.stderr, "route-guard: could not comment on issue #%s\n", existing)
		}
		_, _ = fmt.Fprintf(r.stdout, "route-guard: commented on issue #%s\n", existing)
		return 0
	}
	if r.ghRun("issue", "create", "--title", title, "--body", body, "--label", label) != nil &&
		r.ghRun("issue", "create", "--title", title, "--body", body) != nil {
		_, _ = fmt.Fprintf(r.stderr, "route-guard: WARNING: could not open the issue for %s (%s)\n", r.sha, title)
	}
	_, _ = fmt.Fprintf(r.stdout, "route-guard: %s (%s)\n", title, label)
	return 0
}

// seconds reads a whole number of seconds; a value that is not one warns and takes the default (the bash
// form's arithmetic read it as a variable name).
func (r *routeGuard) seconds(name string, def int) int {
	v := r.getenv(name)
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 {
		_, _ = fmt.Fprintf(r.stderr, "route-guard: %s '%s' is not a whole number of seconds; using %d\n", name, v, def)
		return def
	}
	return n
}

// readRequired reads the required job names of the ci workflow (aggregators and plain jobs), and all
// required check names of a pull request head (those plus the external ones, sorted, unique). A file that
// cannot be read gives none, as the bash form's sed 2>/dev/null did.
func (r *routeGuard) readRequired() {
	path := r.getenv("REQUIRED")
	if path == "" {
		root, err := r.root()
		if err != nil {
			return
		}
		path = filepath.Join(root, "hack", "ci-required.txt")
	}
	b, err := r.readFile(path)
	if err != nil {
		return
	}
	for _, line := range strings.Split(string(b), "\n") {
		if i := strings.IndexByte(line, '#'); i >= 0 {
			line = line[:i]
		}
		line = strings.Trim(line, " \t\r\v\f")
		fields := strings.FieldsFunc(line, func(c rune) bool { return c == ' ' || c == '\t' })
		if len(fields) == 0 || fields[0] == "advisory" {
			continue
		}
		if fields[0] != "external" {
			r.ciJobs = append(r.ciJobs, strings.TrimPrefix(line, "aggregator "))
		}
		if rest, ok := strings.CutPrefix(line, "aggregator "); ok {
			line = rest
		} else if rest, ok := strings.CutPrefix(line, "external "); ok {
			line = rest
		}
		r.prChecks = append(r.prChecks, line)
	}
	r.prChecks = sortUnique(r.prChecks)
}

// tree is `--jq .tree.sha` of the pushed commit.
func (r *routeGuard) tree() (string, error) {
	doc, err := r.gh.one("repos/" + r.repo + "/git/commits/" + r.sha)
	if err != nil {
		return "", err
	}
	t, err := field(doc, "tree", "sha")
	if err != nil {
		return "", err
	}
	return raw(t), nil
}

// queueState is queue (some run's required jobs all passed) | none | unknown | stopped (a stop signal);
// it polls while a run's required jobs still run.
func (r *routeGuard) queueState(tree string) string {
	waited := 0
	for {
		ids, err := r.queueRuns(tree)
		if err != nil {
			return "unknown"
		}
		best, seenUnknown := "none", false
	runs:
		for _, id := range ids {
			switch r.runState(id) {
			case "ok":
				best = "queue"
				break runs
			case "pending":
				best = "pending"
			case "unknown":
				seenUnknown = true
			}
		}
		if r.ctx.Err() != nil {
			return "stopped"
		}
		switch best {
		case "queue":
			return "queue"
		case "pending":
			if waited >= r.pollMax {
				return "none"
			}
			r.sleep(r.ctx, time.Duration(r.pollSleep)*time.Second)
			if r.ctx.Err() != nil {
				return "stopped"
			}
			waited += r.pollSleep
		default:
			if seenUnknown {
				return "unknown"
			}
			return "none"
		}
	}
}

// queueRuns are the ids of the newest 30 merge_group ci runs on the tree (jq `.workflow_runs[] |
// select(.head_commit.tree_id == "<tree>") | .id`, split into words by the shell). An id that is not a
// scalar is kept as "" (its jobs cannot be read).
func (r *routeGuard) queueRuns(tree string) ([]string, error) {
	if strings.ContainsAny(tree, "\"\\") {
		return nil, fmt.Errorf("tree %q breaks the jq filter of the bash form", tree)
	}
	doc, err := r.gh.one("repos/" + r.repo + "/actions/workflows/ci.yml/runs?event=merge_group&per_page=30")
	if err != nil {
		return nil, err
	}
	runs, err := each(doc, "workflow_runs", false)
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, run := range runs {
		tid, err := field(run, "head_commit", "tree_id")
		if err != nil {
			return nil, err
		}
		if tid != tree {
			continue
		}
		id, err := field(run, "id")
		if err != nil {
			return nil, err
		}
		if !scalar(id) {
			ids = append(ids, "")
			continue
		}
		ids = append(ids, strings.Fields(raw(id))...)
	}
	return ids, nil
}

// runState is ok | bad | pending | unknown, from the jobs of one merge_group run.
func (r *routeGuard) runState(id string) string {
	if id == "" {
		return "unknown"
	}
	pages, err := r.gh.api(true, "repos/"+r.repo+"/actions/runs/"+id+"/jobs?per_page=100")
	if err != nil {
		return "unknown"
	}
	var rows []string
	for _, p := range pages {
		jobs, err := each(p, "jobs", false)
		if err != nil {
			return "unknown"
		}
		for _, j := range jobs {
			row, err := tsvRow(j, []string{"name", "status", "conclusion"}, map[string]any{"conclusion": "none"})
			if err != nil {
				return "unknown"
			}
			rows = append(rows, row)
		}
	}
	if len(r.ciJobs) == 0 || len(rows) == 0 {
		return "unknown"
	}
	st := "ok"
	for _, name := range r.ciJobs {
		row := lastRow(rows, 0, name)
		if row == "" {
			st = "pending"
			continue
		}
		f := readIFS(row, 3)
		switch {
		case f[1] != "completed":
			if st != "bad" {
				st = "pending"
			}
		case f[2] != "success" && f[2] != "skipped":
			st = "bad"
		}
	}
	return st
}

// tsvRow is jq's `[.k1, .k2, ...] | @tsv` of one item, with `// default` for the keys in alt.
func tsvRow(item any, keys []string, alts map[string]any) (string, error) {
	fields := make([]string, 0, len(keys))
	for _, k := range keys {
		v, err := field(item, k)
		if err != nil {
			return "", err
		}
		if d, ok := alts[k]; ok {
			v = alt(v, d)
		}
		if !scalar(v) {
			return "", fmt.Errorf("@tsv cannot print a %s", jqType(v))
		}
		fields = append(fields, tsv(v))
	}
	return strings.Join(fields, "\t"), nil
}

// lastRow is awk -F'\t' '$<col+1> == n { r = $0 } END { print r }': the last row whose field col is n.
func lastRow(rows []string, col int, n string) string {
	found := ""
	for _, row := range rows {
		f := strings.Split(row, "\t")
		if col < len(f) && f[col] == n {
			found = row
		}
	}
	return found
}

// readIFS is bash's `IFS=$'\t' read -r v1 ... vn <<<"$row"`: tab is IFS white space, so empty fields
// fold away; the last variable takes the rest of the line. Always n values.
func readIFS(row string, n int) []string {
	out := make([]string, n)
	s := strings.Trim(row, "\t")
	for i := 0; i < n && s != ""; i++ {
		if i == n-1 {
			out[i] = s
			break
		}
		j := strings.IndexByte(s, '\t')
		if j < 0 {
			out[i] = s
			break
		}
		out[i] = s[:j]
		s = strings.TrimLeft(s[j:], "\t")
	}
	return out
}

// listedPR is `.[0].number // empty` of the pull requests GitHub lists for the commit.
func (r *routeGuard) listedPR() (string, error) {
	doc, err := r.gh.one("repos/" + r.repo + "/commits/" + r.sha + "/pulls")
	if err != nil {
		return "", err
	}
	return firstNumber(doc)
}

// firstNumber is jq's `.[0].number // empty`, printed raw.
func firstNumber(doc any) (string, error) {
	var first any
	switch d := doc.(type) {
	case nil:
	case []any:
		if len(d) > 0 {
			first = d[0]
		}
	default:
		return "", fmt.Errorf("cannot index %s with number", jqType(doc))
	}
	n, err := field(first, "number")
	if err != nil {
		return "", err
	}
	if !truthy(n) {
		return "", nil
	}
	return raw(n), nil
}

// mergedPROf is the pull request whose merge commit the pushed commit is: its message is GitHub's merge
// subject, and that pull request is merged with merge_commit_sha equal to SHA. Empty when it is not one;
// an error when an API read fails.
func (r *routeGuard) mergedPROf() (string, error) {
	doc, err := r.gh.one("repos/" + r.repo + "/git/commits/" + r.sha)
	if err != nil {
		return "", err
	}
	msg, err := field(doc, "message")
	if err != nil {
		return "", err
	}
	m := mergeMsgRe.FindStringSubmatch(raw(msg))
	if m == nil {
		return "", nil
	}
	pull, err := r.gh.one("repos/" + r.repo + "/pulls/" + m[1])
	if err != nil {
		return "", err
	}
	merged, err := field(pull, "merged_at")
	if err != nil {
		return "", err
	}
	mcs, err := field(pull, "merge_commit_sha")
	if err != nil {
		return "", err
	}
	if !scalar(mcs) {
		return "", fmt.Errorf("@tsv cannot print a %s", jqType(mcs))
	}
	if merged != nil && tsv(mcs) == r.sha {
		return m[1], nil
	}
	return "", nil
}

// files are the file names of the pull request, one per line (`.[].filename` of every page), without
// the trailing newlines (as $(...) drops them).
func (r *routeGuard) files(pr string) (string, error) {
	pages, err := r.gh.api(true, "repos/"+r.repo+"/pulls/"+pr+"/files")
	if err != nil {
		return "", err
	}
	var b strings.Builder
	for _, p := range pages {
		items, err := each(p, "", false)
		if err != nil {
			return "", err
		}
		for _, it := range items {
			name, err := field(it, "filename")
			if err != nil {
				return "", err
			}
			b.WriteString(raw(name) + "\n")
		}
	}
	return strings.TrimRight(b.String(), "\n"), nil
}

// hasLinePrefix is `grep -q '^<prefix>'`.
func hasLinePrefix(text, prefix string) bool {
	for _, l := range strings.Split(text, "\n") {
		if strings.HasPrefix(l, prefix) {
			return true
		}
	}
	return false
}

// headOf is `.head.sha` of the pull request, or "" when it cannot be read.
func (r *routeGuard) headOf(pr string) string {
	doc, err := r.gh.one("repos/" + r.repo + "/pulls/" + pr)
	if err != nil {
		return ""
	}
	h, err := field(doc, "head", "sha")
	if err != nil {
		return ""
	}
	return raw(h)
}

// checks are the check runs of the GitHub Actions app (15368, as hack/release-gate.sh) on head, as
// `id<TAB>name<TAB>status<TAB>conclusion` rows sorted as `sort -t$'\t' -k1,1n` (C locale) sorts them; none
// when head is empty or a read fails.
func (r *routeGuard) checks(head string) []string {
	if head == "" {
		return nil
	}
	pages, err := r.gh.api(true, "repos/"+r.repo+"/commits/"+head+"/check-runs?per_page=100")
	if err != nil {
		return nil
	}
	var rows []string
	for _, p := range pages {
		items, err := each(p, "check_runs", false)
		if err != nil {
			return nil
		}
		for _, it := range items {
			app, err := field(it, "app", "id")
			if err != nil {
				return nil
			}
			if n, ok := app.(json.Number); !ok || !isActionsApp(n) {
				continue
			}
			row, err := tsvRow(it, []string{"id", "name", "status", "conclusion"}, map[string]any{"conclusion": "none"})
			if err != nil {
				return nil
			}
			rows = append(rows, row)
		}
	}
	sort.SliceStable(rows, func(i, j int) bool {
		ki, kj := numericKey(rows[i]), numericKey(rows[j])
		if ki != kj {
			return ki < kj
		}
		return rows[i] < rows[j] // sort's last resort: the whole line
	})
	return rows
}

// isActionsApp is jq's `.app.id == 15368`: a number equal to it (15368.0 too).
func isActionsApp(n json.Number) bool {
	f, err := n.Float64()
	return err == nil && f == 15368
}

// numericKey is the key of `sort -k1,1n` in the C locale: the number at the start of the first tab
// field (leading blanks, an optional minus, digits, an optional fraction); 0 when there is none.
func numericKey(row string) float64 {
	f, _, _ := strings.Cut(row, "\t")
	f = strings.TrimLeft(f, " ")
	end := 0
	if end < len(f) && f[end] == '-' {
		end++
	}
	for end < len(f) && f[end] >= '0' && f[end] <= '9' {
		end++
	}
	if end < len(f) && f[end] == '.' {
		end++
		for end < len(f) && f[end] >= '0' && f[end] <= '9' {
			end++
		}
	}
	v, err := strconv.ParseFloat(strings.TrimSuffix(f[:end], "."), 64)
	if err != nil {
		return 0
	}
	return v
}

// openIssue is the number of the open issue whose title has key (`.[0].number // empty`), or "".
func (r *routeGuard) openIssue(key string) string {
	docs, err := r.gh.docs("issue", "list", "--state", "open", "--search", `"`+key+`" in:title`, "--json", "number")
	if err != nil {
		return ""
	}
	var out []string
	for _, d := range docs {
		n, err := firstNumber(d)
		if err != nil {
			return ""
		}
		if n != "" {
			out = append(out, n)
		}
	}
	return strings.Join(out, "\n")
}

// ghRun runs gh with its output dropped (>/dev/null 2>&1).
func (r *routeGuard) ghRun(args ...string) error {
	_, err := r.run(r.ctx, cmdSpec{name: r.gh.bin, args: args, env: r.gh.env, out: io.Discard})
	return err
}
