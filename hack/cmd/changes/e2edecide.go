// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"
)

// hasE2E is `jq -e 'index("e2e")'` on a JSON text: an array with the element "e2e", or a string that
// contains it. Anything else, or text that does not parse, is false.
func hasE2E(text string) bool {
	dec := json.NewDecoder(strings.NewReader(text))
	dec.UseNumber()
	var last any
	n := 0
	for {
		var v any
		err := dec.Decode(&v)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return false
		}
		last, n = v, n+1
	}
	if n == 0 {
		return false
	}
	switch v := last.(type) {
	case []any:
		for _, e := range v {
			if s, ok := e.(string); ok && s == "e2e" {
				return true
			}
		}
	case string:
		return strings.Contains(v, "e2e")
	}
	return false
}

var queueRef = regexp.MustCompile(`/pr-([0-9]+)-[0-9a-f]+$`)

// e2eDecide is the decide job of e2e-kind.yml: should the kind e2e run for this event? Prints
// needed=true|false (also to $GITHUB_OUTPUT) and, when it matters, a hint for the step summary
// ($GITHUB_STEP_SUMMARY). The workflow builds and runs the BASE branch's copy of this tool on the base's
// rules, so a pull request cannot change the rule that decides whether it is tested.
//
//	pull_request       advisory (ADR 0105, amended by #572): needed only when the PR carries the `e2e` label, a
//	                   fork PR included. No path rule runs on a pull request; the merge queue applies the full
//	                   e2e rule and is the only e2e proof. The labels are the event's plus the PR's current
//	                   ones: `gh pr create --label` opens the PR and then labels it (two events, old issue 468),
//	                   and the run of `opened` should already see the label. The workflow also runs on the
//	                   `labeled` event of the `e2e` label (#971), so a label added to an open PR starts the run.
//	merge_group        (the merge queue, #225, #444, ADR 0102, ADR 0105) needed when the pull request named by
//	                   the queue ref (QUEUE_REF, gh-readonly-queue/main/pr-<N>-<sha>) carries the `e2e` label,
//	                   or the entry's own diff against MG_BASE (merge_group.base_sha) matches the full rule or
//	                   touches the e2e's own files: the quickstart runs on the queue commit (main plus the PR),
//	                   and that run is the one merge evidence. A label read that fails, a ref that cannot be
//	                   parsed, or a rule failure other than "not needed" reads as needed.
//	push               (main) needed when the full rule matches anything since the last green e2e run on
//	                   main (push or schedule), or when there is no such run. Not needed when a green
//	                   merge_group quickstart ran on a commit with the pushed commit's tree (PUSH_SHA): the
//	                   queue already tested exactly this tree (#444, ADR 0102). A gh call of that check that
//	                   fails reads as needed (#1673).
//	schedule           (nightly) always: drift no commit explains (upstream images, the runner image,
//	                   downloads) is what it is for.
//	workflow_dispatch  always needed.
//
// Environment: EVENT, BASE (pull request base branch), MG_BASE (merge group base sha), QUEUE_REF (the merge
// group ref), LABELS (JSON array of the PR's label names), PR (its number), PUSH_SHA (the pushed commit, push
// events), NEEDS_E2E (a command that replaces the e2e rule, for tests; default the rule in this process),
// GH (the gh command), GH_REPO.
func (a *app) e2eDecide() int {
	event := a.env("EVENT")
	if event == "" {
		a.eprintln("e2e-decide: EVENT: EVENT")
		return 1
	}
	gh := a.env("GH")
	if gh == "" {
		gh = "gh"
	}
	labels := a.env("LABELS")
	if labels == "" {
		labels = "[]"
	}
	repo, pr := a.env("GH_REPO"), a.env("PR")
	ghOut := func(args ...string) (string, error) {
		b, err := a.r.run(cmd{name: gh, args: args})
		return chomp(b), err
	}
	// As under `set -e`, a write to $GITHUB_STEP_SUMMARY or $GITHUB_OUTPUT that fails ends the run
	// with exit 1, and nothing after it is printed.
	var werr error
	emit := func(needed bool) int {
		if werr != nil {
			return 1
		}
		a.printf("needed=%t\n", needed)
		if f := a.env("GITHUB_OUTPUT"); f != "" {
			if err := appendFile(f, fmt.Sprintf("needed=%t\n", needed)); err != nil {
				a.eprintln("e2e-decide:", err)
				return 1
			}
		}
		return 0
	}
	summary := func(s string) {
		if werr != nil {
			return
		}
		if f := a.env("GITHUB_STEP_SUMMARY"); f != "" {
			if werr = appendFile(f, "## Kind e2e\n\n"+s+"\n"); werr != nil {
				a.eprintln("e2e-decide:", werr)
				return
			}
		}
		a.println(s)
	}
	warn := func(s string) { a.println("::warning::" + s) }
	// rule runs the e2e rule: NEEDS_E2E (a replacement command; the tests set a stub) when set, else in this process.
	rule := func(args ...string) (int, string) {
		if s := a.env("NEEDS_E2E"); s != "" {
			b, err := a.r.run(cmd{name: s, args: args, combined: true})
			return exitCode(err), chomp(b)
		}
		res := a.e2eRule(args)
		return res.code, res.text
	}

	switch event {
	case "pull_request":
		// A pull request runs the kind e2e only with the `e2e` label (ADR 0105, #572); the merge queue is
		// the only merge evidence. The labels are the event's plus the PR's current ones (old issue 468).
		labelled := hasE2E(labels)
		if !labelled {
			live := "[]"
			if pr != "" && repo != "" {
				if out, err := ghOut("api", "repos/"+repo+"/issues/"+pr+"/labels", "--jq", "[.[].name]"); err == nil {
					live = out
				}
			}
			labelled = hasE2E(live)
		}
		if labelled {
			summary("Runs (advisory): the pull request has the `e2e` label.")
			return emit(true)
		}
		summary("Does not run: a pull request runs the kind e2e only with the `e2e` label. The merge queue runs it on every e2e-relevant entry and is the merge evidence.")
		return emit(false)
	case "merge_group":
		m := queueRef.FindStringSubmatch(a.env("QUEUE_REF"))
		if m == nil {
			warn(fmt.Sprintf("cannot read a pull request number from the queue ref '%s'; running the e2e to be safe", a.env("QUEUE_REF")))
			return emit(true)
		}
		queued := `["e2e"]` // a read that fails runs the e2e (fail closed)
		if repo != "" {
			if out, err := ghOut("api", "repos/"+repo+"/issues/"+m[1]+"/labels", "--jq", "[.[].name]"); err == nil {
				queued = out
			}
		}
		if hasE2E(queued) {
			summary(fmt.Sprintf("Runs: pull request #%s has the `e2e` label (or its labels could not be read).", m[1]))
			return emit(true)
		}
		mg := a.env("MG_BASE")
		if mg == "" {
			warn("no merge group base sha; running the e2e to be safe")
			return emit(true)
		}
		forced, text := rule("--forced-only", mg)
		switch {
		case forced == 0:
			summary("Runs: this merge queue entry changes the e2e's own files.\n\n" + text)
			return emit(true)
		case forced >= 2:
			warn(fmt.Sprintf("the e2e rule exited %d; running the e2e to be safe", forced))
			return emit(true)
		}
		rc, text := rule(mg)
		switch rc {
		case 1:
			summary("Does not run: nothing in this merge queue entry needs the kind e2e.")
			return emit(false)
		case 0:
			summary("Runs: this merge queue entry is e2e-relevant per the e2e rule (changes e2e):\n\n" + text)
			return emit(true)
		}
		warn(fmt.Sprintf("the e2e rule exited %d; running the e2e to be safe", rc))
		return emit(true)
	case "workflow_dispatch":
		return emit(true)
	case "schedule":
		summary("Runs: the nightly run always runs, to catch drift nothing in the tree explains.")
		return emit(true)
	case "push":
		// A queue merge puts on main the tree the queue's quickstart already tested (#444, ADR 0102).
		// A gh call that fails cannot decide, so the e2e runs (fail closed, #1673): `gh api` writes the
		// error body to stdout, so two failed tree reads (a rate limit) would look equal, and a failed
		// read must not fall through to the comparison with the last green run on main either.
		undecided := func(err error, what string) bool {
			if err != nil {
				a.eprintf("e2e-decide: gh failed (%s): %v\n", what, err)
				warn("cannot read " + what + " (gh failed); running the e2e to be safe")
			}
			return err != nil
		}
		if push := a.env("PUSH_SHA"); push != "" && repo != "" {
			tree, err := ghOut("api", "repos/"+repo+"/git/commits/"+push, "--jq", ".tree.sha")
			if undecided(err, "the tree of the pushed commit") {
				return emit(true)
			}
			if tree != "" {
				list, err := ghOut("run", "list", "--workflow", "e2e-kind.yml", "--event", "merge_group", "--status", "success", "--limit", "20",
					"--json", "databaseId,headSha", "--jq", `.[] | "\(.databaseId) \(.headSha)"`)
				if undecided(err, "the merge queue's e2e runs") {
					return emit(true)
				}
				for _, l := range lines(list) {
					f := strings.Fields(l)
					if len(f) == 0 {
						continue
					}
					id, sha := f[0], strings.Join(f[1:], " ")
					t, err := ghOut("api", "repos/"+repo+"/git/commits/"+sha, "--jq", ".tree.sha")
					if undecided(err, "the tree of "+sha) {
						return emit(true)
					}
					if t != tree {
						continue
					}
					jobs, err := ghOut("api", "repos/"+repo+"/actions/runs/"+id+"/jobs?per_page=100",
						"--jq", `.jobs[] | select(.name == "quickstart" and .conclusion == "success") | .id`)
					if undecided(err, "the jobs of run "+id) {
						return emit(true)
					}
					if jobs != "" {
						summary(fmt.Sprintf("Does not run: the merge queue's e2e run %s passed on a commit with this commit's tree (%s).", id, prefix(tree, 12)))
						return emit(false)
					}
				}
			}
		}
		covered, err := ghOut("run", "list", "--workflow", "e2e-kind.yml", "--branch", "main", "--status", "success", "--limit", "30",
			"--json", "headSha,event", "--jq", `[.[] | select(.event == "push" or .event == "schedule")][0].headSha // empty`)
		if err != nil {
			// No run to compare with: the e2e runs below.
			a.eprintf("e2e-decide: gh failed (green runs on main): %v\n", err)
			covered = ""
		}
		if covered == "" {
			summary("Runs: no green e2e run on main to compare with.")
			return emit(true)
		}
		rc, text := rule(covered)
		switch rc {
		case 0:
			summary(fmt.Sprintf("Runs: changes since the last green e2e on main (%s):\n\n%s", prefix(covered, 12), text))
			return emit(true)
		case 1:
			summary(fmt.Sprintf("Does not run: nothing e2e-relevant changed since the last green e2e on main (%s).", prefix(covered, 12)))
			return emit(false)
		}
		warn(fmt.Sprintf("the e2e rule exited %d; running the e2e to be safe", rc))
		return emit(true)
	}
	a.eprintf("e2e-decide: unexpected event %s; running the e2e\n", event)
	return emit(true)
}

func prefix(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}

// appendFile appends s to the file, as `>>` does.
func appendFile(name, s string) error {
	f, err := os.OpenFile(name, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644) //nolint:gosec // $GITHUB_OUTPUT and the step summary are runner files, as `>>` makes them
	if err != nil {
		return err
	}
	if _, err := f.WriteString(s); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}
