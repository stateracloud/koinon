// SPDX-License-Identifier: Apache-2.0

// Command gates runs the local gates of Koinon (ADR 0118, group port #1687, #1688, #1689). One
// subcommand each:
//
//	gates go-test [--list | --goflags | PKG...]
//	gates go-test-host <guard> [ARG...]
//	gates preflight [--base REF] [--only LIST] [--list] [--no-reuse] [-v] | --stop
//	gates lane [BASE] | --start [BASE] | --wait FILE [--max N]
//	gates gate-reuse logdir | fingerprint <job|gate|tree> <name> <merge-base>
//
// go-test: the Go test run of CI (`make test-go`, the `go-test` job of ci.yml), the Go form of
// hack/go-test.sh with its host guards (hack/go-test-host.sh). Same arguments, environment, report
// files and exit codes: 0 ok, 1 failed, 3 incomplete (an expected requirement was missing, Docker
// did not answer or its clock is off, or the host slept). The comments of gotest.go and host.go hold
// the rules.
//
// go-test-host: one host guard on its own, for hack/go-test-host-test.sh, which runs the same checks
// against the bash functions and this form (keep-awake PID, docker-preflight, iso-epoch TIME,
// slept-between FROM TO, acquire-slot: takes a slot, then frees it). There is no release-slot: a CLI
// call is a new process and owns no slot; the Go spec "does not free a slot it does not own" checks it.
//
// preflight: the gates that a change can affect, before a push; the Go form of hack/preflight.sh and
// hack/gate-reuse-lib.sh (#1688). Same arguments, environment, log and pid files, --stop, verdict-reuse
// files and exit codes: 0 ok, 1 a gate failed, 3 a gate was incomplete, 2 a usage error. preflight.go
// and reuse.go hold the rules. It runs in any git repository, from its top level.
//
// lane: the local gate command, before a hand-over or a push: preflight's gates plus the heavy CI jobs
// the change turns on, one verdict line each; the Go form of hack/lane-gates.sh and hack/gate-state-lib.sh
// (#1689). Same arguments, environment, test hooks, verdict lines, --start/--wait files and exit codes: 0
// every gate passed, 1 a gate failed, 3 a gate did not run on this machine, 2 a usage error, 75 (--wait)
// still running. lane.go and state.go hold the rules. It runs in any git repository, from its top level.
//
// gate-reuse: the reuse functions on their own, for hack/preflight-stop-test.sh, which compares the
// fingerprints of both forms (logdir; fingerprint KIND NAME MERGE-BASE).
//
// go-test and go-test-host run from the repository root, as the script does (`cd "$(dirname "$0")/.."`): a package
// or REPORT_DIR argument is relative to the root, not to the caller's directory.
//
// Usage errors exit 2.
package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/stateracloud/koinon/internal/project"
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func usage(w io.Writer) int {
	_, _ = fmt.Fprintln(w, "usage: gates go-test [--list | --goflags | PKG...]\n       gates go-test-host <guard> [ARG...]\n"+
		"       gates preflight [--base REF] [--only LIST] [--list] [--no-reuse] [-v] | --stop\n"+
		"       gates lane [BASE] | --start [BASE] | --wait FILE [--max N]\n"+
		"       gates gate-reuse logdir | fingerprint <job|gate|tree> <name> <merge-base>")
	return 2
}

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		return usage(stderr)
	}
	// These work in any git repository (the test fixtures are not the Koinon module).
	switch args[0] {
	case "preflight":
		return preflightMain(args[1:], stdout, stderr)
	case "lane":
		return laneMain(args[1:], stdout, stderr)
	case "gate-reuse":
		return gateReuse(args[1:], stdout, stderr)
	}
	root, err := findRoot()
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "gates:", err)
		return 2
	}
	if err := os.Chdir(root); err != nil {
		_, _ = fmt.Fprintln(stderr, "gates:", err)
		return 2
	}
	// As `cd` in the script: the children's PWD names the root, so `go list` reports .Dir under it.
	_ = os.Setenv("PWD", root)
	switch args[0] {
	case "go-test":
		g := &goTest{root: root, args: args[1:], env: environ(), stdout: stdout, stderr: stderr, newCmd: exec.CommandContext}
		return g.main()
	case "go-test-host":
		return hostGuard(args[1:], stdout, stderr)
	}
	return usage(stderr)
}

// findRoot is the nearest directory at or above the working directory whose go.mod declares the
// Koinon module.
func findRoot() (string, error) {
	dir, err := os.Getwd()
	if err != nil {
		return "", err
	}
	if pwd := os.Getenv("PWD"); pwd != "" && sameDir(pwd, dir) {
		dir = pwd // keep the caller's spelling of a symlinked directory, as bash's $PWD does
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

func sameDir(a, b string) bool {
	sa, err1 := os.Stat(a) //nolint:gosec // the working directory and $PWD of this process
	sb, err2 := os.Stat(b)
	return err1 == nil && err2 == nil && os.SameFile(sa, sb)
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

// environ is the process environment as a map; the run changes it and hands it to every child.
func environ() map[string]string {
	m := map[string]string{}
	for _, kv := range os.Environ() {
		if k, v, ok := strings.Cut(kv, "="); ok {
			m[k] = v
		}
	}
	return m
}
