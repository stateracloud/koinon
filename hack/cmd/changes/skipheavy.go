// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bufio"
	"bytes"
	"fmt"
	"strconv"
	"strings"
)

// heavy are the outputs of the `changes` job that skip-heavy switches off.
var heavy = []string{"go", "web", "generate", "chart", "chartsmoke", "escape", "harnesses", "opencodeplugin", "tidy", "vuln", "fuzz", "shell", "scripts"}

// skipHeavy decides whether the `changes` job of ci.yml switches the heavy jobs off, and applies the
// decision to the output of `ci`. The heavy jobs are the ones `changes` gates (the outputs in heavy). A
// job switched off by its `if:` reports success, so every required check still reports. `quick-checks`
// and `changes` always run.
//
//	changes skip-heavy decide   prints skip=true|false and reason=<text> (lines for $GITHUB_OUTPUT)
//	changes skip-heavy apply    reads the name=value lines of `ci` on stdin and prints them back: the
//	                            heavy names become false when SKIP=true. Always adds
//	                            harnesses_publish=<the harnesses value before the switch>, because
//	                            harness-publish (a push to main, it publishes an image) must run whatever
//	                            is skipped.
//
// decide, by event (EVENT_NAME, REPO, GH_TOKEN, and per event):
//
//	pull_request  PR_DRAFT (github.event.pull_request.draft, true|false). skip=true while the event
//	              says draft: a draft runs nothing heavy and its `go` and `web` report success with
//	              "draft: not run" (ci.yml). The payload flag, not the live state. A re-run replays the
//	              original event, so a re-run of a draft run is a draft run again (re-run the
//	              ready_for_review run instead). Marking it ready fires ready_for_review, which runs
//	              everything on the same head, and so does every push to a ready pull request. A draft
//	              cannot be queued or merged, and no gate reads a draft's green. No flag: skip=false.
//	merge_group   (the merge queue, #225) skip=false always: the queue commit is main plus the queued
//	              pull requests, a tree no check has seen. ci.yml passes merge_group.base_sha to `ci`,
//	              which path-filters against it like a ready pull request.
//	push          REF, SHA. skip=true only when all of this holds, else everything runs:
//	                - REF is refs/heads/main and SHA has a parent;
//	                - a `ci` run of event merge_group finished with conclusion success for a commit
//	                  (the queue build) whose tree equals SHA's tree: the merge queue already ran the
//	                  whole suite on exactly these files. A pull request head's green never counts (a
//	                  draft run is green by skipping), and an admin merge has no queue run, so its push
//	                  runs everything (ADR 0094, amendment);
//	                - harnesses (required in the queue) succeeded on that queue commit, or nothing the
//	                  harnesses suite builds from changed between the first parent and SHA (`ci`).
//	              Only read rights are used (contents, checks, actions). Any doubt (an API error, no
//	              queue run, a shallow clone, an unknown event) is skip=false.
func (a *app) skipHeavy(args []string) int {
	sub := ""
	if len(args) > 0 {
		sub = args[0]
	}
	switch sub {
	case "decide":
		skip, reason := a.decideSkip()
		a.printf("skip=%t\nreason=%s\n", skip, reason)
		return 0
	case "apply":
		return a.applySkip()
	}
	a.eprintln("usage: changes skip-heavy decide|apply")
	return 2
}

func (a *app) decideSkip() (bool, string) {
	switch a.env("EVENT_NAME") {
	case "pull_request":
		switch d := a.env("PR_DRAFT"); d {
		case "true":
			return true, "draft pull request: the heavy jobs run when it is marked ready for review"
		case "false":
			return false, "ready pull request: running everything"
		default:
			return false, fmt.Sprintf("no draft flag in the event ('%s'): running everything", d)
		}
	case "push":
		return a.decidePush()
	case "merge_group":
		return false, "merge group build: the merge queue tests main plus the queued pull requests, so the heavy jobs are never skipped here (changes ci still path-filters against merge_group.base_sha)"
	}
	return false, fmt.Sprintf("event '%s': running everything", a.env("EVENT_NAME"))
}

func (a *app) gh(args ...string) ([]byte, error) {
	return a.r.run(cmd{name: "gh", args: args})
}

func (a *app) git(args ...string) ([]byte, error) {
	return a.r.run(cmd{name: "git", args: args})
}

// decidePush skips only when a successful merge_group run (the queue build) tested this very tree,
// and harnesses passed there or nothing it builds from changed. Any doubt runs everything.
func (a *app) decidePush() (bool, string) {
	ref, sha, repo := a.env("REF"), a.env("SHA"), a.env("REPO")
	if ref != "refs/heads/main" || sha == "" || repo == "" {
		return false, "not a push to main: running everything"
	}
	out, err := a.git("rev-list", "--parents", "-n1", sha)
	if err != nil {
		return false, fmt.Sprintf("cannot read %s (shallow clone?): running everything", sha)
	}
	p := strings.Fields(string(out))
	if len(p) < 2 {
		return false, fmt.Sprintf("%s has no parent: running everything", sha)
	}
	tree, err := a.git("rev-parse", sha+"^{tree}")
	if err != nil {
		return false, fmt.Sprintf("cannot read the tree of %s: running everything", sha)
	}
	runs, err := a.gh("api", "repos/"+repo+"/actions/workflows/ci.yml/runs?event=merge_group&status=success&per_page=30",
		"--jq", `.workflow_runs[] | select(.conclusion == "success" and .head_commit.tree_id == "`+chomp(tree)+`") | .head_sha`)
	if err != nil {
		return false, "cannot list the merge_group runs of ci: running everything"
	}
	qhead, _, _ := strings.Cut(string(runs), "\n")
	if qhead == "" {
		return false, fmt.Sprintf("no successful merge_group ci run on the tree of %s (an admin merge, or a run older than the last 30): running everything", sha)
	}
	// harnesses may be skipped on the queue commit when nothing it builds from changed, so a green queue
	// run does not always prove it, and harness-publish ships what it tested.
	checks, err := a.gh("api", "--paginate", "repos/"+repo+"/commits/"+qhead+"/check-runs?per_page=100",
		"--jq", `.check_runs[] | select(.app.slug == "github-actions") | [.name, .id, .status, (.conclusion // "none")] | @tsv`)
	if err != nil {
		return false, fmt.Sprintf("cannot read the check runs of the queue commit %s: running everything", qhead)
	}
	conclusion := lastHarnessesConclusion(string(checks))
	if conclusion != "success" {
		changed, err := a.git("-c", "core.quotePath=false", "diff", "--name-only", p[1], sha)
		if err != nil {
			changed = nil
		}
		if chomp(changed) == "" || a.harnessesLine(chomp(changed)) != "harnesses=false" {
			c := conclusion
			if c == "" {
				c = "no completed run"
			}
			return false, fmt.Sprintf("harnesses did not pass on the queue commit %s (%s) and files it builds from may have changed: running everything", qhead, c)
		}
	}
	return true, fmt.Sprintf("a successful merge_group ci run (commit %s) tested the tree of %s", qhead, sha)
}

// lastHarnessesConclusion: of the check runs (name, id, status, conclusion; tab separated) named
// harnesses, the one with the highest id; its conclusion when it completed, else "".
func lastHarnessesConclusion(tsv string) string {
	var best []string
	bestID := 0
	for _, l := range lines(tsv) {
		f := strings.Split(l, "\t")
		if f[0] != "harnesses" {
			continue
		}
		id := 0
		if len(f) > 1 {
			id = leadingInt(f[1])
		}
		if best == nil || id > bestID || (id == bestID && l > strings.Join(best, "\t")) {
			best, bestID = f, id
		}
	}
	if len(best) > 3 && best[2] == "completed" {
		return best[3]
	}
	return ""
}

// leadingInt is the number at the start of s, as `sort -n` reads it (0 when there is none).
func leadingInt(s string) int {
	i := 0
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		i++
	}
	n, _ := strconv.Atoi(s[:i])
	return n
}

// harnessesLine is the harnesses= line of the ci decision for the changed files; "" on an error.
func (a *app) harnessesLine(changed string) string {
	var out, errb bytes.Buffer
	sub := &app{root: a.root, getenv: a.getenv, stdin: strings.NewReader(changed + "\n"), stdout: &out, stderr: &errb, r: a.r}
	if sub.ci([]string{"--stdin"}) != 0 {
		return ""
	}
	var hit []string
	for _, l := range lines(chomp(out.Bytes())) {
		if strings.HasPrefix(l, "harnesses=") {
			hit = append(hit, l)
		}
	}
	return strings.Join(hit, "\n")
}

// applySkip prints the name=value lines of stdin back, the heavy names false when SKIP=true, then
// harnesses_publish=<harnesses before the switch>. As `while read`, a last line without a newline is
// not read.
func (a *app) applySkip() int {
	skip := a.env("SKIP") == "true"
	harnesses := "true"
	br := bufio.NewReader(a.stdin)
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			break
		}
		line = strings.TrimSuffix(line, "\n")
		if line == "" {
			continue
		}
		name, value, ok := strings.Cut(line, "=")
		if !ok {
			value = line
		}
		if name == "harnesses" {
			harnesses = value
		}
		if skip && contains(heavy, name) {
			value = "false"
		}
		a.printf("%s=%s\n", name, value)
	}
	a.printf("harnesses_publish=%s\n", harnesses)
	return 0
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}
