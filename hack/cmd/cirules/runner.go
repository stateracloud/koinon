// SPDX-License-Identifier: Apache-2.0

package main

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// runner-lint is the Go form of hack/runner-lint.sh (#58, #463, #572, #662, ADR 0047): a line scan of
// the workflow files, the same one the awk programs of the bash form made. A scan, not a YAML parse, on
// purpose: the bash form bans the bare words `self-hosted` and `blacksmith` on any non-comment line, and
// a parse would not see a word in a comment-free string, a step name or an env value the same way.
//
// Same output and exit codes: findings on stdout, `file:line: text` each; the reason on stderr and exit 1
// when there is one; one summary line on stdout and exit 0 when there is none. Files are read in this
// order: .github/workflows/*.yml, *.yaml (by name, bytes), then .github/actionlint.yml, .yaml.

var (
	rePullTarget = regexp.MustCompile(`(^|[^a-z0-9_])pull_request_target([^a-z0-9_]|$)`)
	reSelfHosted = regexp.MustCompile(`^[ \t]*self-hosted-runner:|(^|[^a-z0-9_-])self-hosted([^a-z0-9_-]|$)|(^|[^a-z0-9_-])blacksmith(-[a-z0-9.-]*)?([^a-z0-9_-]|$)`)
	reRunsOn     = regexp.MustCompile(`^[ \t-]*runs-on:`)
	reRunsOnOpen = regexp.MustCompile(`^[ \t-]*runs-on:[ \t]*$`)
	reDynamic    = regexp.MustCompile(`\$\{\{[^}]*(vars\.|inputs\.|secrets\.|needs\.|github\.event\.|github\.head_ref|github\.ref_name|github\.actor|github\.triggering_actor)`)
	reTrailing   = regexp.MustCompile(`[ \t]+#.*$`)
	reComment    = regexp.MustCompile(`^[ \t]*#`)
	reBlank      = regexp.MustCompile(`^[ \t]*$`)
	reIndent     = regexp.MustCompile(`^[ \t]*`)
	reDash       = regexp.MustCompile(`^[ \t]*-`)
	reJobLine    = regexp.MustCompile(`^  [A-Za-z0-9_-]+:[ \t]*(#.*)?$`)
)

const runnerFail = "runner-lint: Koinon CI uses GitHub-hosted runners only and no pull_request_target (ADR 0047, ADR 0082, docs/dev/ci.md#workflow-security-review)"

func runnerCommand(args []string, stdout, stderr io.Writer) int {
	root, ok := rootArg(args, stderr)
	if !ok {
		return 2
	}
	return runnerLint(root, stdout, stderr)
}

func runnerLint(root string, stdout, stderr io.Writer) int {
	fail := false
	n := 0
	for _, f := range runnerFiles(root) {
		n++
		rel, _ := filepath.Rel(root, f)
		rel = filepath.ToSlash(rel)
		text, err := os.ReadFile(f) //nolint:gosec // a workflow file under the root
		if err != nil {
			continue
		}
		if hits := runnerHits(rel, string(text)); len(hits) > 0 {
			_, _ = fmt.Fprintln(stdout, strings.Join(hits, "\n"))
			fail = true
		}
	}
	for _, f := range workflowFiles(root) {
		text, err := os.ReadFile(f) //nolint:gosec // a workflow file under the root
		if err != nil {
			continue
		}
		if hits := timeoutHits(".github/workflows/"+filepath.Base(f), string(text)); len(hits) > 0 {
			_, _ = fmt.Fprintln(stdout, strings.Join(hits, "\n"))
			fail = true
		}
	}
	if fail {
		_, _ = fmt.Fprintln(stderr, runnerFail)
		return 1
	}
	_, _ = fmt.Fprintf(stdout, "runner-lint: %d files, no self-hosted or Blacksmith runner, no pull_request_target, a timeout on every workflow job\n", n)
	return 0
}

// workflowFiles: the regular files .github/workflows/*.yml, then *.yaml, each sorted by name in bytes (the
// bash form's glob in the C locale).
func workflowFiles(root string) []string {
	var out []string
	for _, ext := range []string{".yml", ".yaml"} {
		m, _ := filepath.Glob(filepath.Join(globEscape(root), ".github", "workflows", "*"+ext))
		slices.Sort(m)
		for _, f := range m {
			if st, err := os.Stat(f); err == nil && st.Mode().IsRegular() { //nolint:gosec // a path under the root
				out = append(out, f)
			}
		}
	}
	return out
}

func runnerFiles(root string) []string {
	out := workflowFiles(root)
	for _, name := range []string{"actionlint.yml", "actionlint.yaml"} {
		f := filepath.Join(root, ".github", name)
		if st, err := os.Stat(f); err == nil && st.Mode().IsRegular() { //nolint:gosec // a path under the root
			out = append(out, f)
		}
	}
	return out
}

func globEscape(p string) string {
	return strings.NewReplacer(`\`, `\\`, `*`, `\*`, `?`, `\?`, `[`, `\[`).Replace(p)
}

// fileLines splits as awk reads records: the last line needs no newline.
func fileLines(text string) []string {
	if text == "" {
		return nil
	}
	return strings.Split(strings.TrimSuffix(text, "\n"), "\n")
}

func asciiUpper(s string) string {
	b := []byte(s)
	for i, c := range b {
		if c >= 'a' && c <= 'z' {
			b[i] = c - 'a' + 'A'
		}
	}
	return string(b)
}

func asciiLower(s string) string {
	b := []byte(s)
	for i, c := range b {
		if c >= 'A' && c <= 'Z' {
			b[i] = c + 'a' - 'A'
		}
	}
	return string(b)
}

// runnerHits is the first awk program of the bash form: the trigger rule, the runner rule and the run-time
// label rule. A runs-on block is followed until a line with less indentation.
func runnerHits(file, text string) []string {
	var hits []string
	inblock := false
	blockind := 0
	for i, raw := range fileLines(text) {
		nr := i + 1
		if reComment.MatchString(raw) {
			continue
		}
		line := reTrailing.ReplaceAllString(raw, "")
		l := asciiLower(line)
		switch {
		case rePullTarget.MatchString(l):
			hits = append(hits, fmt.Sprintf("%s:%d: pull_request_target trigger (#463): %s", file, nr, raw))
		case reSelfHosted.MatchString(l):
			hits = append(hits, fmt.Sprintf("%s:%d: self-hosted or Blacksmith runner: %s", file, nr, raw))
		case reRunsOn.MatchString(l) && reDynamic.MatchString(l):
			hits = append(hits, fmt.Sprintf("%s:%d: runs-on label chosen at run time: %s", file, nr, raw))
		case inblock && !reBlank.MatchString(l):
			ind := len(reIndent.FindString(line))
			if ind < blockind || (ind == blockind && !reDash.MatchString(line)) {
				inblock = false
			} else if reDynamic.MatchString(l) {
				hits = append(hits, fmt.Sprintf("%s:%d: runs-on label chosen at run time: %s", file, nr, raw))
			}
		}
		if reRunsOnOpen.MatchString(l) {
			inblock = true
			blockind = len(reIndent.FindString(line))
		}
	}
	return hits
}

// timeoutHits is the second awk program: every job under `jobs:` sets timeout-minutes, or is a
// reusable-workflow job (`uses:`), which cannot.
func timeoutHits(file, text string) []string {
	var hits []string
	var job string
	jobline := 0
	tm, reusable, injobs := false, false, false
	flush := func() {
		if job != "" && !tm && !reusable {
			hits = append(hits, fmt.Sprintf("%s:%d: job %s has no timeout-minutes", file, jobline, job))
		}
		job, tm, reusable = "", false, false
	}
	for i, line := range fileLines(text) {
		switch {
		case reComment.MatchString(line):
			continue
		case strings.HasPrefix(line, "jobs:"):
			injobs = true
			continue
		}
		if injobs && line != "" && line[0] != ' ' && line[0] != '\t' {
			flush()
			injobs = false
		}
		if !injobs {
			continue
		}
		if reJobLine.MatchString(line) {
			flush()
			job = strings.TrimSuffix(strings.Fields(line)[0], ":")
			jobline = i + 1
			continue
		}
		if strings.HasPrefix(line, "    timeout-minutes:") {
			tm = true
		}
		if strings.HasPrefix(line, "    uses:") {
			reusable = true
		}
	}
	flush()
	return hits
}
