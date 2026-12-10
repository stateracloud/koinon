// SPDX-License-Identifier: Apache-2.0

package main

// The release gate (plan item REL1), the Go form of hack/release-gate.sh (#1693). It refuses a release
// unless the tag is a SemVer release tag, the tagged commit is on main, and the required CI checks
// concluded success on that commit. It runs no tests. The release workflow runs it as its own job
// (`gate`).
//
// Environment: TAG (v1.2.3 or v1.2.3-rc.1), SHA (the tagged commit), GITHUB_REPOSITORY and GH_TOKEN (gh
// reads it; needs checks:read, contents:read, actions:read and pull-requests:read; the ruleset is read with
// the implicit metadata permission); optional: DRILL_RESULT_OUT (a path where the green kind
// drill-result.json of the tag is copied to), QUEUE_RUN_LIMIT, MERGE_GROUP_LIMIT and DRILL_ARTIFACT_LIMIT
// (each 1..100), CHANGES (a built hack/cmd/changes; the tests) and CI_CHANGES_HARNESSES_DIRS. Needs gh and
// git, a clone with origin/main, and the Go toolchain when main skipped go-test and CHANGES is not set.
//
// The required checks are those of hack/ci-required.txt in the tagged commit (#971; the `main` ruleset only
// when that tree has none). They are judged in this order (docs/dev/releasing.md): the tagged commit itself;
// where it reports `skipped` (the push skipped its heavy jobs because the merge queue had tested the tree)
// or, for the pull-request-only contexts (prOnly below), the successful merge_group `ci` run on a commit
// with the same tree (the queue build); and only when there is no queue run (an admin merge) the head
// commit of the pull request that merged the tagged commit, for the pull-request-only contexts and the
// dependency-age half of `quick checks` (for a merge commit, the PR whose head is its second parent: a
// merge queue group puts one merge commit per PR on main, #1373). A `go`/`web`/other ci job is never read
// from a PR head: a draft's green is vacuous.
//
// Output: an `ok: <check>` line on stdout for each check that passed, a `FAIL: ...` line on stderr for each
// one that did not, then `release gate passed for <tag> at <sha>` (exit 0) or `release gate: required
// checks have not all succeeded on <sha>` (exit 1). A tag, commit or list that is wrong, or an API answer
// that cannot be read, ends the run at once with `release gate: <why>` and exit 1. A missing environment
// variable or a bad argument exits 2.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// prOnly are the required contexts that a push to main does not report. They are read from the queue
// build (the merge_group run on the same tree), else from the head commit of the pull request that merged
// the tagged commit (the newest run that started before the merge; an admin merge has no queue build):
//
//	dco                  its workflow ran on pull_request only; #682 removed it (the sign-off is now in
//	                     `quick checks`). Listed for a tag whose own ci-required.txt still requires it.
//	claim                runs on pull_request; on a push to main it is skipped. Not required since #682;
//	                     listed for a tag whose own ci-required.txt still requires it.
//	e2e result           succeeds on main pushes too, but it is a composite that passes when the batched
//	                     e2e was skipped; the real subject is the quickstart rule, which demands success
//	                     on the very commit.
//	contributor gate     runs on pull_request and merge_group only once it is on (contributor-gate.yml,
//	                     #848); listed before it is required, so turning it on needs no edit here.
//
// This is a list, not "any context with no run on the commit", so a new push-triggered required check
// that is missing or red on the commit fails the gate instead of being excused by a PR run. When a
// workflow gains or loses a push trigger, move its context between the two cases.
var prOnly = map[string]bool{"dco": true, "claim": true, "e2e result": true, "contributor gate": true}

// both must succeed on the tagged commit AND on the merged pull request's head: `quick checks` runs on main
// too, but its dependency age steps run on pull requests only, so main's green says nothing about them.
var both = map[string]bool{"quick checks": true}

// drillRequiredChecks must each be in a drill result exactly once, as `pass` (ADR 0085 decision 15, ADR
// 0109: the browser sign-in), so that a removed or renamed spec cannot pass silently.
var drillRequiredChecks = []string{"signin", "provider-key", "schedule", "workflow-dead-executor", "archive", "browser-signin"}

var (
	tagRe   = regexp.MustCompile(`^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(-rc\.(0|[1-9][0-9]*))?$`)
	limitRe = regexp.MustCompile(`^([1-9][0-9]?|100)$`)
	shaRe   = regexp.MustCompile(`^[0-9a-f]{7,64}$`)
	treeRe  = regexp.MustCompile(`^[0-9A-Za-z]+$`)
	idRe    = regexp.MustCompile(`^[0-9]+$`)
	bisectT = regexp.MustCompile(`^e2e-kind \(.+\) bisect `)
)

// fatal ends the run at once: `release gate: <msg>` on stderr (none when msg is empty), exit 1. It is
// the `fail` of the bash form.
type fatal struct{ msg string }

func (f fatal) Error() string { return f.msg }

func failf(format string, a ...any) error { return fatal{fmt.Sprintf(format, a...)} }

type prHead struct{ head, mergedAt string }

type gate struct {
	ctx    context.Context
	getenv func(string) string
	run    runFunc
	stdout io.Writer
	stderr io.Writer
	root   func() (string, error) // the module root, for the change tool

	tag, sha, repo                 string
	queueRunLimit, mergeGroupLimit int
	failed                         bool
	qciRead                        bool
	qciHead, qciRun                string
	qciRuns                        map[string]bool
	prHeadsRead                    bool
	prHeads                        []prHead
}

// main runs the gate and returns its exit code.
func (g *gate) main() int {
	err := g.check()
	if g.ctx.Err() != nil {
		return 1 // a stop signal: no summary (main.go ends the process by the signal)
	}
	var f fatal
	switch {
	case err == nil:
		_, _ = fmt.Fprintf(g.stdout, "release gate passed for %s at %s\n", g.tag, g.sha)
		return 0
	case errors.As(err, &f):
		if f.msg != "" {
			_, _ = fmt.Fprintln(g.stderr, "release gate:", f.msg)
		}
		return 1
	case errors.Is(err, errUsage):
		return 2
	}
	_, _ = fmt.Fprintln(g.stderr, "release gate:", err)
	return 1
}

var errUsage = errors.New("usage")

func (g *gate) check() error {
	for _, k := range []string{"TAG", "SHA", "GITHUB_REPOSITORY", "GH_TOKEN"} {
		if g.getenv(k) == "" {
			_, _ = fmt.Fprintf(g.stderr, "release gate: %s is not set\n", k)
			return errUsage
		}
	}
	g.tag, g.sha, g.repo = g.getenv("TAG"), g.getenv("SHA"), g.getenv("GITHUB_REPOSITORY")
	if !tagRe.MatchString(g.tag) {
		return failf("tag '%s' is not vX.Y.Z or vX.Y.Z-rc.N", g.tag)
	}
	var err error
	// How many merge queue runs the quickstart fallback reads: the per_page of one call, so 1..100.
	if g.queueRunLimit, err = g.limit("QUEUE_RUN_LIMIT"); err != nil {
		return err
	}
	// How many merge commits a merge queue group may hold before SHA (inMergeGroup).
	if g.mergeGroupLimit, err = g.limit("MERGE_GROUP_LIMIT"); err != nil {
		return err
	}
	if _, err := g.run(g.ctx, cmdSpec{name: "git", args: []string{"fetch", "--no-tags", "--quiet", "origin", "main"}, err: g.stderr}); err != nil {
		return failf("git fetch origin main failed (exit %d)", exitCode(err))
	}
	if _, err := g.run(g.ctx, cmdSpec{name: "git", args: []string{"merge-base", "--is-ancestor", g.sha, "origin/main"}, err: g.stderr}); err != nil {
		return failf("%s is not an ancestor of origin/main; release from a commit that has been merged", g.sha)
	}
	required, src, err := g.requiredChecks()
	if err != nil {
		return err
	}
	_, _ = fmt.Fprintln(g.stdout, "required checks:", src)
	for _, name := range required {
		if err := g.judge(name); err != nil {
			return err
		}
	}
	if err := g.goTest(); err != nil {
		return err
	}
	if err := g.quickstart(); err != nil {
		return err
	}
	if err := g.restoreDrill(); err != nil {
		return err
	}
	if g.failed {
		return failf("required checks have not all succeeded on %s", g.sha)
	}
	return nil
}

// limit reads a 1..100 bound (default 30 or 10, as the bash form).
func (g *gate) limit(name string) (int, error) {
	def := map[string]string{"QUEUE_RUN_LIMIT": "30", "MERGE_GROUP_LIMIT": "10", "DRILL_ARTIFACT_LIMIT": "30"}[name]
	v := g.getenv(name)
	if v == "" {
		v = def
	}
	if !limitRe.MatchString(v) {
		return 0, failf("%s '%s' is not an integer from 1 to 100", name, v)
	}
	n, _ := strconv.Atoi(v)
	return n, nil
}

// okf and failLine print a verdict line; after a stop signal they print nothing, as a step that a
// signal ended has no verdict.
func (g *gate) okf(format string, a ...any) {
	if g.ctx.Err() != nil {
		return
	}
	_, _ = fmt.Fprintf(g.stdout, "ok: "+format+"\n", a...)
}

func (g *gate) failLine(format string, a ...any) {
	g.failed = true
	if g.ctx.Err() != nil {
		return
	}
	_, _ = fmt.Fprintf(g.stderr, "FAIL: "+format+"\n", a...)
}

// requiredChecks is the required list of the release: the tagged commit's own hack/ci-required.txt, read
// from the clone (#971). Today's ruleset says nothing about an older tree; it is the fallback for a tree
// with no usable ci-required.txt, and fails closed.
func (g *gate) requiredChecks() ([]string, string, error) {
	if txt, err := g.run(g.ctx, cmdSpec{name: "git", args: []string{"show", g.sha + ":hack/ci-required.txt"}}); err == nil {
		if ctx := sortUnique(parseCIRequired(string(txt))); len(ctx) > 0 {
			return ctx, "hack/ci-required.txt of " + g.sha, nil
		}
	}
	ctx, err := g.rulesetContexts()
	if err != nil {
		return nil, "", failf("cannot read hack/ci-required.txt of %s nor the rules that apply to the default branch (gh api repos/%s/rules/branches/<default> failed); refusing to release without the required list", g.sha, g.repo)
	}
	if len(ctx) == 0 {
		return nil, "", failf("no required status checks apply to the default branch; refusing to release without the required list")
	}
	return ctx, "the ruleset (no usable hack/ci-required.txt in " + g.sha + ")", nil
}

// parseCIRequired is cir_parse of hack/lib/ci-required.sh: the required contexts of a ci-required.txt
// (comments, `advisory` rows and the `aggregator `/`external ` prefixes dropped), in file order.
func parseCIRequired(txt string) []string {
	var out []string
	for _, line := range strings.Split(txt, "\n") {
		if i := strings.IndexByte(line, '#'); i >= 0 {
			line = line[:i]
		}
		line = strings.Trim(line, " \t\r\v\f")
		fields := strings.FieldsFunc(line, func(r rune) bool { return r == ' ' || r == '\t' })
		if len(fields) == 0 || fields[0] == "advisory" {
			continue
		}
		if rest, ok := strings.CutPrefix(line, "aggregator "); ok {
			line = rest
		} else if rest, ok := strings.CutPrefix(line, "external "); ok {
			line = rest
		}
		out = append(out, line)
	}
	return out
}

// sortUnique sorts by bytes and drops repeats (`LC_ALL=C sort -u`).
func sortUnique(in []string) []string {
	s := append([]string(nil), in...)
	sort.Strings(s)
	out := s[:0]
	for i, v := range s {
		if i == 0 || v != s[i-1] {
			out = append(out, v)
		}
	}
	return out
}

// rulesetContexts are the required status-check contexts of every active rule that applies to the
// default branch (the rules/branches endpoint: repository and organization rulesets, branch patterns
// resolved by GitHub).
func (g *gate) rulesetContexts() ([]string, error) {
	repo, err := g.ghOne("repos/" + g.repo)
	if err != nil {
		return nil, err
	}
	b, err := field(repo, "default_branch")
	if err != nil {
		return nil, err
	}
	branch := str(b)
	if branch == "" {
		return nil, errors.New("no default branch")
	}
	pages, err := g.ghJSON(true, "repos/"+g.repo+"/rules/branches/"+branch)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, p := range pages {
		rules, err := each(p, "", false)
		if err != nil {
			return nil, err
		}
		for _, r := range rules {
			t, err := field(r, "type")
			if err != nil {
				return nil, err
			}
			if t != "required_status_checks" {
				continue
			}
			params, err := field(r, "parameters")
			if err != nil {
				return nil, err
			}
			checks, err := each(params, "required_status_checks", false)
			if err != nil {
				return nil, err
			}
			for _, c := range checks {
				ctx, err := field(c, "context")
				if err != nil {
					return nil, err
				}
				out = append(out, raw(ctx))
			}
		}
	}
	return sortUnique(out), nil
}

// runsOf reads the check runs of sha; a failure ends the run (the bash form exited with gh's status).
func (g *gate) runsOf(sha string) ([]checkRun, error) {
	runs, err := g.checkRuns(sha)
	if err != nil {
		return nil, failf("cannot read the check runs of %s", sha)
	}
	return runs, nil
}

// judge decides one required context.
func (g *gate) judge(name string) error {
	if err := g.queueCIHead(); err != nil {
		return err
	}
	var got, where string
	if prOnly[name] {
		if g.qciHead != "" {
			runs, err := g.runsOf(g.qciHead)
			if err != nil {
				return err
			}
			got = conclusionInRun(runs, name, g.qciRuns)
		}
		where = fmt.Sprintf("in the merge queue run on this tree (%s)", g.qciHead)
		if got == "" {
			if err := g.loadPRHeads(); err != nil {
				return err
			}
			got = g.fromPRHeads(name)
			where = "on the merged pull request's head (no merge queue run reported it: an admin merge)"
		}
	} else {
		runs, err := g.runsOf(g.sha)
		if err != nil {
			return err
		}
		got = conclusionOf(runs, name, "")
		where = "on " + g.sha
		// A push to main skips the heavy jobs when a merge_group ci run already tested the tree (`changes
		// skip-heavy` of hack/cmd/changes); they report `skipped` here. Then that queue build is the
		// evidence, and it must have passed (or skipped) them. A pull request head is never read for them.
		if got == "skipped" {
			got = ""
			if g.qciHead != "" {
				qruns, err := g.runsOf(g.qciHead)
				if err != nil {
					return err
				}
				got = conclusionInRun(qruns, name, g.qciRuns)
			}
			if got == "skipped" {
				got = "success"
			}
			where = fmt.Sprintf("in the merge queue run on this tree (%s; skipped on %s)", g.qciHead, g.sha)
			if g.qciHead == "" {
				where = "skipped on " + g.sha + " and no successful merge_group ci run has this tree"
			}
		}
	}
	if got == "success" && both[name] {
		if err := g.loadPRHeads(); err != nil {
			return err
		}
		got = g.fromPRHeads(name)
		where = "on the merged pull request's head (it also passed on " + g.sha + ")"
	}
	if got == "success" {
		g.okf("%s", name)
	} else {
		g.failLine("%s: %s %s", name, orNone(got), where)
	}
	return nil
}

func orNone(got string) string {
	if got == "" {
		return "no check run found"
	}
	return got
}

// queueCIHead finds, once, the head commit of a successful merge_group `ci` run whose commit has SHA's
// tree (the queue build that tested exactly these files). It reads the newest QUEUE_RUN_LIMIT runs' own
// head_commit.tree_id: one call, no tree lookups. qciRuns holds the ids of every merge_group workflow
// run on that head (ci, dco, claims, e2e-kind: each is its own run); a context is read from those runs,
// which also holds when the queue commit is the tagged commit itself (the push run's later `skipped` is
// another run, so it is never read).
func (g *gate) queueCIHead() error {
	if g.qciRead {
		return nil
	}
	g.qciRead = true
	tree, err := g.treeOf(g.sha)
	if err != nil || !treeRe.MatchString(tree) {
		return failf("cannot read the tree of %s", g.sha)
	}
	doc, err := g.ghOne(fmt.Sprintf("repos/%s/actions/workflows/ci.yml/runs?event=merge_group&status=success&per_page=%d", g.repo, g.queueRunLimit))
	if err != nil {
		return failf("cannot list the merge_group ci runs")
	}
	runs, err := each(doc, "workflow_runs", false)
	if err != nil {
		return failf("cannot list the merge_group ci runs")
	}
	// Every run is read before the first match decides: jq read them all, and a run that breaks the
	// schema failed the call (fail closed).
	found := false
	for _, r := range runs {
		concl, err1 := field(r, "conclusion")
		tid, err2 := field(r, "head_commit", "tree_id")
		if err1 != nil || err2 != nil {
			return failf("cannot list the merge_group ci runs")
		}
		if concl != "success" || tid != tree {
			continue
		}
		// jq formats every matching run with @tsv, the first one decides
		head, err1 := field(r, "head_sha")
		id, err2 := field(r, "id")
		if err1 != nil || err2 != nil || !scalar(head) || !scalar(id) {
			return failf("cannot list the merge_group ci runs") // @tsv fails on an array or object
		}
		if !found {
			g.qciHead, g.qciRun = tsv(head), tsv(id)
			found = true
		}
	}
	if g.qciHead == "" {
		return nil
	}
	pages, err := g.ghJSON(true, fmt.Sprintf("repos/%s/actions/runs?event=merge_group&head_sha=%s&per_page=100", g.repo, g.qciHead))
	if err != nil {
		return failf("cannot list the merge_group runs of %s", g.qciHead)
	}
	g.qciRuns = map[string]bool{}
	if idRe.MatchString(g.qciRun) {
		g.qciRuns[g.qciRun] = true
	}
	for _, p := range pages {
		wr, err := each(p, "workflow_runs", false)
		if err != nil {
			return failf("cannot list the merge_group runs of %s", g.qciHead)
		}
		for _, r := range wr {
			id, err := field(r, "id")
			if err != nil {
				return failf("cannot list the merge_group runs of %s", g.qciHead)
			}
			if s := raw(id); idRe.MatchString(s) {
				g.qciRuns[s] = true
			}
		}
	}
	return nil
}

// treeOf is the tree id of a commit, as `jq -r .tree.sha` prints it.
func (g *gate) treeOf(sha string) (string, error) {
	doc, err := g.ghOne("repos/" + g.repo + "/git/commits/" + sha)
	if err != nil {
		return "", err
	}
	t, err := field(doc, "tree", "sha")
	if err != nil {
		return "", err
	}
	return raw(t), nil
}

// parents are the parent shas of a commit (`.parents[]?.sha`).
func (g *gate) parents(sha string) ([]string, error) {
	doc, err := g.ghOne("repos/" + g.repo + "/git/commits/" + sha)
	if err != nil {
		return nil, err
	}
	ps, err := each(doc, "parents", true)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, p := range ps {
		s, err := field(p, "sha")
		if err != nil {
			return nil, err
		}
		out = append(out, raw(s))
	}
	return out, nil
}

type mergedPR struct{ head, mergedAt, mergeCommit string }

// mergedPRs are the merged pull requests that commits/<sha>/pulls lists.
func (g *gate) mergedPRs(sha string) ([]mergedPR, error) {
	doc, err := g.ghOne("repos/" + g.repo + "/commits/" + sha + "/pulls")
	if err != nil {
		return nil, err
	}
	prs, err := each(doc, "", false)
	if err != nil {
		return nil, err
	}
	var out []mergedPR
	for _, p := range prs {
		merged, err := field(p, "merged_at")
		if err != nil {
			return nil, err
		}
		if merged == nil {
			continue
		}
		head, err := field(p, "head", "sha")
		if err != nil {
			return nil, err
		}
		mcs, _ := field(p, "merge_commit_sha")
		out = append(out, mergedPR{head: tsv(head), mergedAt: tsv(merged), mergeCommit: tsv(alt(mcs, ""))})
	}
	return out, nil
}

// bringsNew is true when the merge brings p2 onto main for the first time (it is not yet an ancestor of
// p1), as every queue or merge-button merge does. A re-merge of a head that is already on main (an admin
// push of `git merge --no-ff <old PR head>`) is false: no PR merged it. Read from the clone; an error ends
// the run.
func (g *gate) bringsNew(p1, p2 string) (bool, error) {
	_, err := g.run(g.ctx, cmdSpec{name: "git", args: []string{"merge-base", "--is-ancestor", p2, p1}, err: g.stderr})
	switch exitCode(err) {
	case 0:
		return false, nil
	case 1:
		return true, nil
	}
	return false, failf("cannot tell whether %s is an ancestor of %s", p2, p1)
}

// inMergeGroup is true when SHA is the merge commit mcs, or a later merge commit of the same merge queue
// group (#1373). GitHub gives every PR of a group the group's first merge commit as merge_commit_sha. So
// SHA's first-parent walk must reach mcs within MERGE_GROUP_LIMIT steps, every commit on the way (mcs
// included) must have two parents, and the second parent of each commit between SHA and mcs must be the
// head of a merged PR whose merge_commit_sha is also mcs, and that commit must bring its second parent onto
// main for the first time (bringsNew). Any other shape (a squash commit, a direct push, another group) is
// false.
func (g *gate) inMergeGroup(mcs string) (bool, error) {
	if mcs == g.sha {
		return true, nil
	}
	cur := g.sha
	for i := 0; i <= g.mergeGroupLimit; i++ {
		ps, err := g.parents(cur)
		if err != nil {
			return false, failf("cannot read the parents of %s", cur)
		}
		if len(ps) != 2 {
			return false, nil
		}
		if cur != g.sha {
			if cur == mcs {
				return true, nil
			}
			if ok, err := g.bringsNew(ps[0], ps[1]); err != nil || !ok {
				return false, err
			}
			prs, err := g.mergedPRs(ps[1])
			if err != nil {
				return false, failf("cannot list the pull requests of %s", ps[1])
			}
			found := false
			for _, pr := range prs {
				if pr.head == ps[1] && pr.mergeCommit == mcs {
					found = true
				}
			}
			if !found {
				return false, nil
			}
		}
		cur = ps[0]
	}
	return false, nil
}

// loadPRHeads finds, once, the pull requests that merged SHA (none for a direct push: then the PR-only
// contexts have no evidence).
//   - SHA is a merge commit (a queue or merge-button merge: first parent main, second parent the PR head):
//     the merged PRs whose head is SHA's second parent, listed from that commit, and whose
//     merge_commit_sha is SHA or the first merge commit of SHA's queue group (inMergeGroup). A merge whose
//     second parent was already on main (bringsNew) has no PR.
//   - Any other commit (a squash or rebase merge): the merged PRs of commits/<SHA>/pulls whose
//     merge_commit_sha is SHA.
func (g *gate) loadPRHeads() error {
	if g.prHeadsRead {
		return nil
	}
	g.prHeadsRead = true
	ps, err := g.parents(g.sha)
	if err != nil {
		return failf("cannot read the parents of %s", g.sha)
	}
	if len(ps) != 2 {
		prs, err := g.mergedPRs(g.sha)
		if err != nil {
			return failf("cannot list the pull requests of %s", g.sha)
		}
		for _, pr := range prs {
			if pr.head != "" && pr.mergeCommit == g.sha {
				g.prHeads = append(g.prHeads, prHead{pr.head, pr.mergedAt})
			}
		}
		return nil
	}
	p2 := ps[1]
	if !shaRe.MatchString(p2) {
		return failf("cannot read the parents of %s", g.sha)
	}
	if ok, err := g.bringsNew(ps[0], p2); err != nil || !ok {
		return err
	}
	prs, err := g.mergedPRs(p2)
	if err != nil {
		return failf("cannot list the pull requests of %s (the second parent of %s)", p2, g.sha)
	}
	for _, pr := range prs {
		if pr.head != p2 || pr.mergeCommit == "" {
			continue
		}
		ok, err := g.inMergeGroup(pr.mergeCommit)
		if err != nil {
			return err
		}
		if ok {
			g.prHeads = append(g.prHeads, prHead{pr.head, pr.mergedAt})
		}
	}
	return nil
}

// fromPRHeads is the conclusion of the check on the head of the pull request that merged SHA, from the
// newest run that started at or before the merge. A head whose check runs cannot be read gives nothing
// (as in the bash form), so the check fails as "no check run found" unless another head has it.
func (g *gate) fromPRHeads(name string) string {
	for _, h := range g.prHeads {
		if h.head == "" {
			continue
		}
		runs, err := g.checkRuns(h.head)
		if err != nil {
			continue
		}
		if got := conclusionOf(runs, name, h.mergedAt); got != "" {
			return got
		}
	}
	return ""
}

// goTest: go-test skipped on the tagged commit means the merge queue ran it (a merge_group run skips it
// only for a change with no Go in it). Then it must have succeeded on the queue build, or the change must
// touch nothing the go-* jobs run for. A go-test with no run at all is the business of `go`.
func (g *gate) goTest() error {
	runs, err := g.runsOf(g.sha)
	if err != nil {
		return err
	}
	if conclusionOf(runs, "go-test", "") != "skipped" {
		return nil
	}
	if err := g.queueCIHead(); err != nil {
		return err
	}
	got := ""
	if g.qciHead != "" {
		qruns, err := g.runsOf(g.qciHead)
		if err != nil {
			return err
		}
		got = conclusionInRun(qruns, "go-test", g.qciRuns)
	}
	switch got {
	case "success":
		g.okf("go-test (in the merge queue run %s)", g.qciHead)
	case "skipped", "":
		if g.touchesGo(g.sha+"^1", g.sha) == 1 {
			g.okf("go-test (skipped: the change touches no Go)")
		} else {
			g.failLine("go-test: %s in the merge queue run on this tree and the change may touch Go (skipped on %s)", orNone(got), g.sha)
		}
	default:
		g.failLine("go-test: %s in the merge queue run on this tree (skipped on %s)", got, g.sha)
	}
	return nil
}

// touchesGo is 0 when base..head is a change the go-* jobs run for (`changes ci` of hack/cmd/changes says
// go=true), 1 when it is not (documentation, web), 2 when that cannot be told. The tool is CHANGES (a built
// hack/cmd/changes; the tests) or built here from this module (needs the Go toolchain). A failed build or
// a failed run of the tool is "cannot be told", and stderr says why.
func (g *gate) touchesGo(base, head string) int {
	out, err := g.run(g.ctx, cmdSpec{name: "git", args: []string{"diff", "--name-only", "--no-renames", base, head}})
	if err != nil {
		return 2
	}
	changed := strings.TrimRight(string(out), "\n")
	if changed == "" {
		return 2
	}
	root, err := g.root()
	if err != nil {
		_, _ = fmt.Fprintln(g.stderr, "release-gate: cannot find the module root:", err)
		return 2
	}
	bin := g.getenv("CHANGES")
	if bin == "" {
		dir, err := os.MkdirTemp("", "release-gate-changes.")
		if err != nil {
			return 2
		}
		defer func() { _ = os.RemoveAll(dir) }()
		bin = filepath.Join(dir, "changes")
		if _, err := g.run(g.ctx, cmdSpec{name: "go", args: []string{"build", "-C", root, "-o", bin, "./hack/cmd/changes"}, out: g.stderr, err: g.stderr}); err != nil {
			_, _ = fmt.Fprintln(g.stderr, "release-gate: cannot build hack/cmd/changes")
			return 2
		}
	}
	harn := g.getenv("CI_CHANGES_HARNESSES_DIRS")
	if harn == "" {
		harn = "none" // only go= is read: the directories of the harnesses suite (a `go list`) are not needed
	}
	out, err = g.run(g.ctx, cmdSpec{
		name: bin, args: []string{"--root", root, "ci", "--stdin"}, env: []string{"CI_CHANGES_HARNESSES_DIRS=" + harn},
		stdin: changed + "\n", err: g.stderr,
	})
	if err != nil {
		_, _ = fmt.Fprintf(g.stderr, "release-gate: changes ci exited %d; cannot tell whether the change touches Go\n", exitCode(err))
		return 2
	}
	var lines []string
	for _, l := range strings.Split(strings.TrimRight(string(out), "\n"), "\n") {
		if strings.HasPrefix(l, "go=") {
			lines = append(lines, l)
		}
	}
	if len(lines) != 1 {
		return 2
	}
	switch lines[0] {
	case "go=true":
		return 0
	case "go=false":
		return 1
	}
	return 2
}

// quickstart: the kind e2e is not a required check (it is batched on main, and `e2e result` passes when
// it is skipped), so a release asks for the `quickstart` job itself to have concluded success on this very
// commit. Two things widen that, both fail-closed (#444, ADR 0102):
//   - A `skipped` quickstart check run is no evidence either way: a queue merge fast-forwards main to the
//     queue commit, whose merge_group run passed, and the push run then adds a skipped quickstart. The
//     newest run that is not skipped decides; a failure or a cancellation there fails the gate.
//   - A dispatch with `inputs.commit` (hack/e2e-bisect.sh) tests another commit than the one its check run
//     attaches to; e2e-kind.yml names that job `quickstart (commit)`, so it never matches (#453). Older
//     bisect dispatches still carry the name `quickstart`: their workflow run is titled
//     `e2e-kind (<commit>) bisect <id>` and their check runs are dropped.
//   - With no such run on the commit, a green merge_group `quickstart` job whose head commit has the same
//     tree as the tagged commit is the evidence (the tree is what the e2e tested).
//
// If neither exists, dispatch e2e-kind on the commit first.
func (g *gate) quickstart() error {
	got, err := g.quickstartConclusion()
	if err != nil {
		return failf("the e2e-kind workflow runs on %s could not be read", g.sha)
	}
	switch got {
	case "success":
		g.okf("kind e2e (quickstart)")
	case "":
		switch id, rc := g.queueQuickstartRun(); rc {
		case 0:
			g.okf("kind e2e (quickstart passed in merge queue run %s on a commit with this commit's tree)", id)
		case 2:
			g.failLine("kind e2e (quickstart job): no run on this commit, and the merge queue runs could not be read (an API error or a rate limit; only the newest %d are looked at)", g.queueRunLimit)
		default:
			g.failLine("kind e2e (quickstart job): no run on this commit and no green merge queue run on its tree among the newest %d; run the e2e-kind workflow on %s", g.queueRunLimit, g.sha)
		}
	default:
		g.failLine("kind e2e (quickstart job): %s; run the e2e-kind workflow on %s", got, g.sha)
	}
	return nil
}

// quickstartConclusion is the newest check run named quickstart on SHA that is not skipped and not of a
// bisect run, or empty. The workflow runs on SHA are read (all pages). GitHub returns at most 1,000 results
// for a filtered workflow-run list: at that size a bisect run could hide beyond the cap, so it fails closed.
func (g *gate) quickstartConclusion() (string, error) {
	pages, err := g.ghJSON(true, "repos/"+g.repo+"/actions/workflows/e2e-kind.yml/runs?head_sha="+g.sha+"&per_page=100")
	if err != nil {
		return "", err
	}
	var total float64
	seen := map[string]bool{} // a run that moved between pages while paging is read twice, not two runs
	bisect := map[string]bool{}
	for _, p := range pages {
		tc, err := field(p, "total_count")
		if err != nil {
			return "", err
		}
		n, ok := alt(tc, json.Number("0")).(json.Number)
		if !ok {
			return "", fmt.Errorf("total_count is a %s, not a number", jqType(tc))
		}
		f, err := n.Float64()
		if err != nil {
			return "", err
		}
		if f > total {
			total = f
		}
		runs, err := each(p, "workflow_runs", false)
		if err != nil {
			return "", err
		}
		for _, r := range runs {
			id, err := field(r, "id")
			if err != nil {
				return "", err
			}
			seen[interp(id)] = true
			title, err := field(r, "display_title")
			if err != nil {
				return "", err
			}
			t, ok := alt(title, "").(string)
			if !ok {
				return "", fmt.Errorf("display_title is a %s, not a string", jqType(title)) // jq's test() fails on it
			}
			if bisectT.MatchString(t) {
				bisect[interp(id)] = true
			}
		}
	}
	n := float64(len(seen))
	if total >= 1000 || n >= 1000 {
		_, _ = fmt.Fprintf(g.stderr, "release gate: %s has 1000 or more e2e-kind runs (GitHub's cap for a filtered run list): cannot rule out a bisect run\n", g.sha)
		return "", errors.New("capped")
	}
	if total > n {
		_, _ = fmt.Fprintf(g.stderr, "release gate: read %d of %s e2e-kind runs on %s: cannot rule out a bisect run\n", len(seen), strconv.FormatFloat(total, 'f', -1, 64), g.sha)
		return "", errors.New("unread runs")
	}
	runs, err := g.checkRuns(g.sha)
	if err != nil {
		return "", err
	}
	return quickstartOf(runs, bisect), nil
}

// queueQuickstartRun finds a green merge_group e2e run whose quickstart job succeeded on a commit with
// SHA's tree: rc 0 found (id is the run), 1 none, 2 an API call failed. It looks at the newest
// QUEUE_RUN_LIMIT green merge_group runs only (one call, no paging), one git/commits call each at most, so
// a queue commit older than that is not found (dispatch e2e-kind on the commit instead).
func (g *gate) queueQuickstartRun() (string, int) {
	tree, err := g.treeOf(g.sha)
	if err != nil || tree == "" {
		return "", 2
	}
	doc, err := g.ghOne(fmt.Sprintf("repos/%s/actions/workflows/e2e-kind.yml/runs?event=merge_group&status=success&per_page=%d", g.repo, g.queueRunLimit))
	if err != nil {
		return "", 2
	}
	runs, err := each(doc, "workflow_runs", false)
	if err != nil {
		return "", 2
	}
	n := 0
	for _, r := range runs {
		idv, err1 := field(r, "id")
		headv, err2 := field(r, "head_sha")
		if err1 != nil || err2 != nil {
			return "", 2
		}
		if _, ok := idv.(json.Number); !ok {
			return "", 2 // a run with no numeric id breaks the schema: fail closed
		}
		if !scalar(headv) {
			return "", 2
		}
		id, head := tsv(idv), tsv(headv)
		n++
		if n > g.queueRunLimit {
			break
		}
		// the tagged commit itself is a queue commit (fast-forward merge): no tree lookup needed
		if head != g.sha {
			htree, err := g.treeOf(head)
			if err != nil {
				return "", 2
			}
			if htree != tree {
				continue
			}
		}
		jdoc, err := g.ghOne("repos/" + g.repo + "/actions/runs/" + id + "/jobs?per_page=100")
		if err != nil {
			return "", 2
		}
		jobs, err := each(jdoc, "jobs", false)
		if err != nil {
			return "", 2
		}
		// every job is read before a green one decides: jq read them all, and one that breaks the schema
		// failed the call
		green := false
		for _, j := range jobs {
			name, err1 := field(j, "name")
			concl, err2 := field(j, "conclusion")
			if err1 != nil || err2 != nil {
				return "", 2
			}
			if name == "quickstart" && concl == "success" {
				green = true
			}
		}
		if green {
			return id, 0
		}
	}
	return "", 1
}
