// SPDX-License-Identifier: Apache-2.0

// Command depcheck holds the dependency checks of Koinon (ADR 0118, #1696). One subcommand each:
//
//	depcheck age [base-ref]
//	depcheck age go MODULE VERSION | action OWNER/REPO SHA [TAG] | github OWNER/REPO TAG | npm PACKAGE VERSION
//	             | image REF | url URL
//	depcheck versions
//
// age: the dependency cooldown of ADR 0079, the Go form of hack/dep-age-check.sh. Every version that the
// change since the merge base with base-ref (default origin/main) adds or changes must be at least
// MIN_AGE_DAYS (3) days old. The other forms date one version. Same arguments, environment, output and exit
// codes: 0 all old enough (or waived), 1 a version is too young or could not be dated. Environment:
// MIN_AGE_DAYS, DEP_AGE_WAIVER (the waiver's author: a failure is reported as WAIVED), GITHUB_TOKEN (only
// raises the GitHub API rate limit). The comment of age.go holds the rules.
//
// versions: drift between hack/versions.env and the copies of each version in the tree, the Go form of
// hack/versions-check.sh. Same environment (VERSIONS_CHECK_ROOT checks another tree), output and exit codes.
// The comment of versions.go holds the rules.
//
// A usage error exits 2. Both run from the root of the checkout: `go tool depcheck`, as the CI steps do.
//
// Deliberate differences from the bash forms: a MIN_AGE_DAYS that is no finite number is a usage error (age.go);
// file names are sorted by bytes, not by locale (versions.go); ko-config.sh is taken from the checkout of the
// working directory, and the bash form uses its own copy (a `go tool` binary lives in the build cache, so the
// tool has no file of its own to look beside).
//
// Test hook (env): DEPCHECK_FETCH_STUB names an executable that answers every HTTP request in place of the
// network (fetch.go); the parity test gives the stub that the bash form finds as `curl`.
package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"syscall"
	"time"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	wd, _ := os.Getwd()
	var f fetcher = newHTTPFetcher()
	if stub := os.Getenv("DEPCHECK_FETCH_STUB"); stub != "" {
		f = stubFetcher{path: stub}
	}
	rc := run(ctx, os.Args[1:], deps{dir: wd, getenv: os.Getenv, stdout: os.Stdout, stderr: os.Stderr, fetch: f, now: time.Now})
	stop()
	os.Exit(rc)
}

// deps is what a run needs from outside: the working directory, the environment, the output and the network.
type deps struct {
	dir            string
	getenv         func(string) string
	stdout, stderr io.Writer
	fetch          fetcher
	now            func() time.Time
}

const usageText = `usage: depcheck age [base-ref]
       depcheck age go MODULE VERSION | action OWNER/REPO SHA [TAG] | github OWNER/REPO TAG | npm PACKAGE VERSION | image REF | url URL
       depcheck versions`

func usage(w io.Writer) int {
	_, _ = fmt.Fprintln(w, usageText)
	return 2
}

func run(ctx context.Context, args []string, d deps) int {
	if len(args) == 0 {
		return usage(d.stderr)
	}
	switch args[0] {
	case "age":
		return runAge(ctx, args[1:], d)
	case "versions":
		if len(args) != 1 {
			return usage(d.stderr) // the bash form takes no argument
		}
		return runVersions(ctx, d)
	}
	return usage(d.stderr)
}

// gitRunner runs git in the directory (the checkout's root).
func gitRunner(dir string) runner {
	return func(ctx context.Context, name string, args ...string) ([]byte, error) {
		cmd := exec.CommandContext(ctx, name, args...) //nolint:gosec // git, with arguments built here
		cmd.Dir = dir
		return cmd.Output()
	}
}

func runAge(ctx context.Context, args []string, d deps) int {
	// The bash form runs from the root of its own checkout; here the root is the one git reports.
	root := d.dir
	if out, err := gitRunner(d.dir)(ctx, "git", "rev-parse", "--show-toplevel"); err == nil {
		root = strings.TrimSpace(string(out))
	}
	if _, err := parseMinAge(orDefault(d.getenv("MIN_AGE_DAYS"), "3")); err != nil {
		_, _ = fmt.Fprintf(d.stderr, "depcheck: MIN_AGE_DAYS must be a number of days, got %q\n", d.getenv("MIN_AGE_DAYS"))
		return 2
	}
	c := newChecker(ctx, options{
		minAge: orDefault(d.getenv("MIN_AGE_DAYS"), "3"),
		waiver: d.getenv("DEP_AGE_WAIVER"),
		token:  d.getenv("GITHUB_TOKEN"),
		out:    d.stdout, errw: d.stderr,
		fetch:   d.fetch,
		now:     d.now,
		git:     gitRunner(root),
		readRel: func(rel string) ([]byte, error) { return os.ReadFile(root + "/" + rel) }, //nolint:gosec // a file of the checkout,
	})
	if len(args) > 0 {
		need := map[string]int{"go": 2, "action": 2, "image": 1, "github": 2, "npm": 2, "url": 1}
		if n, ok := need[args[0]]; ok {
			if len(args)-1 < n {
				return usage(d.stderr)
			}
			a := args[1:]
			switch args[0] {
			case "go":
				c.checkGo(a[0], a[1])
			case "action":
				tag := ""
				if len(a) > 2 {
					tag = a[2]
				}
				c.checkAction(a[0], a[1], tag)
			case "image":
				c.checkImage(a[0])
			case "github":
				c.checkGithub(a[0], a[1])
			case "npm":
				c.checkNPM(a[0], a[1])
			case "url":
				c.checkURL(a[0])
			}
			if c.fails > 0 {
				return 1
			}
			return 0
		}
	}
	base := "origin/main"
	if len(args) > 0 && args[0] != "" {
		base = args[0]
	}
	return (&scanner{checker: c}).scan(base)
}

func orDefault(v, def string) string {
	if v == "" {
		return def
	}
	return v
}
