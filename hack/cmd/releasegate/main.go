// SPDX-License-Identifier: Apache-2.0

// Command releasegate holds the release checks of Koinon (ADR 0118, group port). One subcommand each:
//
//	releasegate gate
//	releasegate route-guard
//	releasegate bisect [--dry-run] [--green SHA] [--head SHA] [--results SHA=pass|fail|unknown,...]
//	                   [--prev success|failure] [--open-issue N]
//	releasegate stories-issue [--dry-run]
//
// gate: the release gate, the Go form of hack/release-gate.sh (#1693). Same environment, output and exit
// codes: 0 the release may go on, 1 it may not (or an answer could not be read). The comment of gate.go
// holds the rules. The release workflow runs `go tool releasegate gate` from the checkout's root; the
// change tool (hack/cmd/changes) is built from the module of the working directory.
//
// route-guard: the route guard (ADR 0105), the Go form of hack/route-guard.sh (#1694). Same environment and
// output; exit 0 always. route-guard.yml runs `go tool releasegate route-guard`. The comment of
// routeguard.go holds the rules.
//
// bisect: finds the merge that turned main's kind e2e red, the Go form of hack/e2e-bisect.sh (#1694). Same
// arguments, environment, output, issue text and exit codes. The bisect job of e2e-kind.yml runs `go tool
// releasegate bisect`. The comment of bisect.go holds the rules.
//
// stories-issue: keeps one `stories-red` issue for a red nightly story pass, and closes it on the first green
// pass (#1926). The `stories issue` job of e2e-kind.yml runs it. The comment of storiesissue.go holds the rules.
//
// The four share the gh reader (github.go).
//
// Signals (SIGINT, SIGTERM, SIGHUP; not one that was ignored at start): one goroutine owns the run, the
// signal only cancels its context. The running child (gh, git, go) is killed, no later step starts, the
// temporary directories are removed, and the process ends by the same signal, so a calling shell sees it
// (https://www.cons.org/cracauer/sigint.html). SIGQUIT is ignored, as in `gates` (#1707, #1772): an
// unhandled SIGQUIT makes the Go runtime exit without the cleanup.
//
// Usage errors and a missing environment variable exit 2.
package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/stateracloud/koinon/internal/project"
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func usage(w io.Writer) int {
	_, _ = fmt.Fprintln(w, "usage: releasegate gate | route-guard | bisect [--dry-run] [--green SHA] [--head SHA] [--results SHA=pass|fail|unknown,...] [--prev success|failure] [--open-issue N] | stories-issue [--dry-run]")
	return 2
}

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		return usage(stderr)
	}
	switch args[0] {
	case "gate":
		if len(args) != 1 {
			return usage(stderr) // the bash form takes no argument; its settings come from the environment
		}
		return withStopSignals(func(ctx context.Context) int {
			g := &gate{ctx: ctx, getenv: os.Getenv, run: execRun, stdout: stdout, stderr: stderr, root: findRoot}
			return g.main()
		})
	case "route-guard":
		if len(args) != 1 {
			return usage(stderr) // its settings come from the environment
		}
		return withStopSignals(func(ctx context.Context) int {
			r := &routeGuard{
				ctx: ctx, getenv: os.Getenv, run: execRun, sleep: sleepCtx, readFile: os.ReadFile, root: findRoot,
				stdout: stdout, stderr: stderr,
			}
			return r.main()
		})
	case "bisect":
		return withStopSignals(func(ctx context.Context) int {
			b := &bisect{ctx: ctx, getenv: os.Getenv, run: execRun, sleep: sleepCtx, root: findRoot, stdout: stdout, stderr: stderr}
			return b.main(args[1:])
		})
	case "stories-issue":
		return withStopSignals(func(ctx context.Context) int {
			return newStoriesIssue(ctx, stdout, stderr).main(args[1:])
		})
	}
	return usage(stderr)
}

// stopSignals stop a run. A SIGHUP or SIGINT that was ignored when the process started (nohup, a
// background job of a shell) stays ignored.
var stopSignals = []os.Signal{syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP}

// reraiseWait bounds the wait for the default action of a signal the run sends to itself.
const reraiseWait = time.Second

type sigCause struct{ sig syscall.Signal }

func (c sigCause) Error() string { return "stopped by " + c.sig.String() }

// withStopSignals is a copy of withStopSignals in hack/cmd/gates/gotest.go (a main package cannot be
// imported). Keep the two in step until a shared package takes them (#1690 or #1694).
//
// withStopSignals runs run as the one owner of a run: the first stop signal only cancels run's context;
// run stops, cleans up and returns; then the process ends by that signal. SIGQUIT is ignored.
func withStopSignals(run func(context.Context) int) int {
	signal.Ignore(syscall.SIGQUIT)
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	var want []os.Signal
	for _, s := range stopSignals {
		if !signal.Ignored(s) {
			want = append(want, s)
		}
	}
	sigs := make(chan os.Signal, 1)
	if len(want) > 0 { // Notify with no signals relays every signal
		signal.Notify(sigs, want...)
	}
	go func() {
		for s := range sigs {
			cancel(sigCause{s.(syscall.Signal)}) // the first cause stays; a later signal changes nothing
		}
	}()
	rc := run(ctx)
	var c sigCause
	if errors.As(context.Cause(ctx), &c) {
		signal.Reset(c.sig)
		_ = syscall.Kill(os.Getpid(), c.sig)
		time.Sleep(reraiseWait)
	}
	return rc
}

// findRoot and moduleOf are copies of those in hack/cmd/gates/main.go, without the $PWD spelling of a
// symlinked directory (the gate prints no path under the root). Keep them in step until a shared package
// takes them (#1690 or #1694).
//
// findRoot is the nearest directory at or above the working directory whose go.mod declares the Koinon
// module (the bash form used the directory above its own script).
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
