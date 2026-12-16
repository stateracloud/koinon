// SPDX-License-Identifier: Apache-2.0

// Command cirules holds the CI and image policy checks of Koinon (ADR 0118, group port of #1691). One
// subcommand for each script it replaces, with the same arguments, output lines and exit codes:
//
//	cirules ci-rules-check [root]       hack/ci-rules-check.sh: the CI rules of ADR 0111 (W1 W2 W5 Q1 Q6 T1 T2 T7 T11)
//	cirules dockerfile-lint [FILE...]   hack/dockerfile-lint.sh: the digest and secret rules, then hadolint
//	cirules runner-lint [root]          hack/runner-lint.sh: runners, triggers and job timeouts of workflows
//
// CI and preflight run `go tool cirules <subcommand>` from the checkout. The default root is the nearest
// directory at or above the working directory that holds the go.mod of this module (the bash forms use
// the directory of the script). The bash forms stay until #1692 deletes them; `hack/*-test.sh` run the
// same cases against both forms and compare what each prints.
//
// Exit codes are those of the bash forms. Each file has a comment that names its deliberate differences.
package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/stateracloud/koinon/internal/project"
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func usage(w io.Writer) int {
	_, _ = fmt.Fprintln(w, "usage: cirules ci-rules-check [root] | dockerfile-lint [FILE...] | runner-lint [root]")
	return 2
}

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		return usage(stderr)
	}
	switch args[0] {
	case "ci-rules-check":
		return ciRulesCommand(args[1:], os.Getenv, stdout, stderr)
	case "dockerfile-lint":
		return dockerfileCommand(args[1:], os.Getenv, stdout, stderr)
	case "runner-lint":
		return runnerCommand(args[1:], stdout, stderr)
	}
	return usage(stderr)
}

// rootArg is the root of a check: the first argument, else the root of the module of the working
// directory.
func rootArg(args []string, stderr io.Writer) (string, bool) {
	if len(args) > 0 && args[0] != "" {
		return args[0], true
	}
	root, err := findRoot()
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "cirules:", err)
		return "", false
	}
	return root, true
}

// findRoot and moduleOf are copies of those in hack/cmd/releasegate/main.go (a main package cannot be
// imported). Keep them in step until a shared package takes them.
func findRoot() (string, error) {
	dir, err := os.Getwd()
	if err != nil {
		return "", err
	}
	for {
		if moduleOf(filepath.Join(dir, "go.mod")) == project.ModulePath {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", errors.New("not inside the " + project.ModulePath + " module")
		}
		dir = parent
	}
}

func moduleOf(gomod string) string {
	f, err := os.Open(gomod) //nolint:gosec // a go.mod at or above the working directory
	if err != nil {
		return ""
	}
	defer func() { _ = f.Close() }()
	s := bufio.NewScanner(f)
	for s.Scan() {
		if m, ok := strings.CutPrefix(strings.TrimSpace(s.Text()), "module "); ok {
			return strings.Trim(strings.TrimSpace(m), `"`)
		}
	}
	return ""
}
