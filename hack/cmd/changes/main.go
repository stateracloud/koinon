// SPDX-License-Identifier: Apache-2.0

// Command changes decides which CI jobs and whether the kind e2e a change needs, over the rules
// reader hack/internal/pathrules and the rules in hack/paths.rules. One subcommand each:
//
//	changes [--root DIR] ci [base | --stdin | --harnesses-dirs | --chartsmoke-dirs]
//	changes [--root DIR] e2e [--forced-only] [--stdin] [base]
//	changes [--root DIR] scripts [base | --stdin]
//	changes [--root DIR] skip-heavy decide|apply
//	changes [--root DIR] e2e-decide
//
// ci: which CI jobs a change turns on (ci.yml `changes`, hack/pr-merge.sh --break-glass, `releasegate gate`).
// e2e: does the change need the kind e2e (`gates preflight`, hack/pr-merge.sh, `releasegate bisect`).
// scripts: which script steps of the `scripts` job a change selects (ci.yml `changes`). skip-heavy: does a ci
// run switch its heavy jobs off (ci.yml `changes`). e2e-decide: does an e2e-kind.yml run need the e2e (its
// `decide` job). Each function's comment holds its rule.
//
// The bash form of `ci` is gone (#1690, docs/dev/ci.md "Old script names"); `gates lane` runs `ci`. hack/ci-changes-test.sh
// tests it over the real rules; hack/cmd/changes/repo_test.go over the example change sets.
//
// --root is the checkout whose hack/paths.rules is read, default the working directory.
// HACK_PATHS_RULES replaces the rules file.
package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/stateracloud/koinon/hack/internal/pathrules"
)

// cmd is one external command: git, go or gh.
type cmd struct {
	dir      string
	env      []string // added to the process environment
	stdin    []byte
	name     string
	args     []string
	combined bool // stdout and stderr in one stream (`2>&1`)
}

// runner runs external commands; tests replace it.
type runner interface {
	run(c cmd) ([]byte, error)
}

type execRunner struct{}

func (execRunner) run(c cmd) ([]byte, error) {
	x := exec.CommandContext(context.Background(), c.name, c.args...) //nolint:gosec // git, go, gh or the operator's GH and NEEDS_E2E, as in the scripts
	x.Dir = c.dir
	if len(c.env) > 0 || c.dir != "" {
		x.Env = append(os.Environ(), c.env...)
	}
	if c.dir != "" {
		// As `cd dir` in the scripts: the child's PWD names dir, so `go list` reports .Dir under it
		// and not under the caller's (maybe symlinked) working directory.
		if abs, err := filepath.Abs(c.dir); err == nil {
			x.Env = append(x.Env, "PWD="+abs)
		}
	}
	if c.stdin != nil {
		x.Stdin = bytes.NewReader(c.stdin)
	}
	var out bytes.Buffer
	x.Stdout = &out
	if c.combined {
		x.Stderr = &out
	}
	err := x.Run()
	return out.Bytes(), err
}

// exitCode is the exit status of a failed command; 2 when it did not start or a signal killed it
// (ExitCode is -1 then), so callers that read 2 and up as "cannot say" see it.
func exitCode(err error) int {
	if err == nil {
		return 0
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		if c := ee.ExitCode(); c >= 0 {
			return c
		}
	}
	return 2
}

// app is one run of the command.
type app struct {
	root   string
	getenv func(string) (string, bool)
	stdin  io.Reader
	stdout io.Writer
	stderr io.Writer
	r      runner
}

func (a *app) env(k string) string {
	v, _ := a.getenv(k)
	return v
}

// rules loads the rules file: HACK_PATHS_RULES, else <root>/hack/paths.rules.
func (a *app) rules() (*pathrules.Rules, error) {
	f := a.env("HACK_PATHS_RULES")
	if f == "" {
		f = filepath.Join(a.root, "hack", "paths.rules")
	}
	return pathrules.Load(f)
}

// chomp removes trailing newlines, as `$(...)` does.
func chomp(b []byte) string { return strings.TrimRight(string(b), "\n") }

// lines splits command output into lines the way `while read` over `<<<"$x"` sees them.
func lines(s string) []string { return strings.Split(s, "\n") }

func run(args []string, a *app) int {
	if len(args) >= 2 && args[0] == "--root" {
		a.root = args[1]
		args = args[2:]
	}
	if a.root == "" {
		a.root = "."
	}
	if len(args) == 0 {
		a.eprintln("usage: changes [--root DIR] ci|e2e|scripts|skip-heavy|e2e-decide [args]")
		return 2
	}
	switch args[0] {
	case "ci":
		return a.ci(args[1:])
	case "e2e":
		return a.e2e(args[1:])
	case "scripts":
		return a.scripts(args[1:])
	case "skip-heavy":
		return a.skipHeavy(args[1:])
	case "e2e-decide":
		return a.e2eDecide()
	}
	a.eprintf("changes: unknown command %q\n", args[0])
	return 2
}

func main() {
	a := &app{getenv: os.LookupEnv, stdin: os.Stdin, stdout: os.Stdout, stderr: os.Stderr, r: execRunner{}}
	os.Exit(run(os.Args[1:], a))
}

// Output helpers: a failed write to stdout or stderr has nowhere to be reported.
func (a *app) printf(format string, v ...any)  { _, _ = fmt.Fprintf(a.stdout, format, v...) }
func (a *app) println(v ...any)                { _, _ = fmt.Fprintln(a.stdout, v...) }
func (a *app) eprintf(format string, v ...any) { _, _ = fmt.Fprintf(a.stderr, format, v...) }
func (a *app) eprintln(v ...any)               { _, _ = fmt.Fprintln(a.stderr, v...) }
