// SPDX-License-Identifier: Apache-2.0

package main

import (
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"sort"
	"strings"

	"github.com/stateracloud/koinon/hack/internal/pathrules"
)

const goListDirs = "{{if not .Standard}}{{.Dir}}{{end}}"

// stripModDirs turns the .Dir lines of `go list` into repository-relative directories, sorted and
// unique. go reports .Dir under the logical or the physical path of dir, so both are stripped; a line
// under neither (another module) is dropped.
func stripModDirs(out, dir string) []string {
	logical, err := filepath.Abs(dir)
	if err != nil {
		logical = dir
	}
	physical, err := filepath.EvalSymlinks(logical)
	if err != nil {
		physical = logical
	}
	set := map[string]bool{}
	for _, l := range lines(out) {
		for _, p := range []string{physical + "/", logical + "/"} {
			if strings.HasPrefix(l, p) {
				set[l[len(p):]] = true
			}
		}
	}
	dirs := make([]string, 0, len(set))
	for d := range set {
		dirs = append(dirs, d)
	}
	sort.Strings(dirs)
	return dirs
}

var errGraph = errors.New("the build graph does not contain its own suite")

// suiteDirs is the build graph of a CI suite: the env variable replaces the `go list` calls (each a
// list of packages, built for linux). The suite's own directory must be in it, or the strip failed
// (a path outside the checkout, a symlink): fail closed instead of "no dependency changed".
func (a *app) suiteDirs(workdir, envVar, suite string, lists ...[]string) ([]string, error) {
	var dirs []string
	if v, ok := a.getenv(envVar); ok {
		dirs = lines(v)
	} else {
		var out []string
		for _, args := range lists {
			b, err := a.r.run(cmd{dir: workdir, env: []string{"GOOS=linux"}, name: "go", args: append([]string{"list", "-deps"}, args...)})
			if err != nil {
				return nil, err
			}
			out = append(out, string(b))
		}
		dirs = stripModDirs(strings.Join(out, "\n"), workdir)
	}
	for _, d := range dirs {
		if d == suite {
			return dirs, nil
		}
	}
	return nil, errGraph
}

func (a *app) harnessesDirs(workdir string) ([]string, error) {
	return a.suiteDirs(workdir, "CI_CHANGES_HARNESSES_DIRS", "test/harnesses",
		[]string{"-test", "-f", goListDirs, "./test/harnesses/..."})
}

// chartsmokeDirs: the packages the chart smoke suite builds (tests included) plus the cmd binaries
// images_test.go compiles. Non-Go inputs (charts/, hack/versions.env) stay in hack/paths.rules.
func (a *app) chartsmokeDirs(workdir string) ([]string, error) {
	return a.suiteDirs(workdir, "CI_CHANGES_CHARTSMOKE_DIRS", "test/chartsmoke",
		[]string{"-test", "-f", goListDirs, "./test/chartsmoke/..."},
		[]string{"-f", goListDirs, "./cmd/koinon-api", "./cmd/koinon-agentd", "./cmd/koinon-reconciler", "./cmd/koinon-gateway"})
}

func printDirs(w io.Writer, dirs []string, err error) int {
	if err != nil {
		return 1
	}
	_, _ = fmt.Fprintln(w, strings.Join(dirs, "\n"))
	return 0
}

// ciWorkdir is the checkout to read: CI_CHANGES_ROOT (non-empty), else the root.
func (a *app) ciWorkdir() string {
	if w := a.env("CI_CHANGES_ROOT"); w != "" {
		return w
	}
	return a.root
}

// changedFiles is the change list: stdin, or `git -c core.quotePath=false diff --name-only --no-renames` from the merge base
// of base and HEAD in dir (a rename lists the old path too).
func (a *app) changedFiles(dir, base string, stdin bool) (string, error) {
	if stdin {
		b, err := io.ReadAll(a.stdin)
		return chomp(b), err
	}
	mb, err := a.r.run(cmd{dir: dir, name: "git", args: []string{"merge-base", base, "HEAD"}})
	if err != nil {
		return "", fmt.Errorf("no merge base with %s (fetch it?)", base)
	}
	// core.quotePath=false: a non-ASCII path is listed as it is, not quoted with octal escapes, so the
	// rules match it.
	out, err := a.r.run(cmd{dir: dir, name: "git", args: []string{"-c", "core.quotePath=false", "diff", "--name-only", "--no-renames", chomp(mb), "HEAD"}})
	if err != nil {
		return "", fmt.Errorf("git diff failed: %w", err)
	}
	return chomp(out), nil
}

// ci prints name=true|false per CI job of ci.yml (the jobs and the `job` rules of hack/paths.rules).
// With no base ref (a push to main) every job runs. A failure (no rules, no merge base) is exit 2.
// The bash form hack/ci-changes.sh gives the same answers (hack/ci-changes-test.sh).
func (a *app) ci(args []string) int {
	workdir := a.ciWorkdir()
	arg := ""
	if len(args) > 0 {
		arg = args[0]
	}
	switch arg {
	case "--harnesses-dirs":
		d, err := a.harnessesDirs(workdir)
		return printDirs(a.stdout, d, err)
	case "--chartsmoke-dirs":
		d, err := a.chartsmokeDirs(workdir)
		return printDirs(a.stdout, d, err)
	}
	rules, err := a.rules()
	if err != nil {
		a.eprintln(err)
		return 2
	}
	if arg == "" { // a push to main: every job runs
		for _, j := range rules.Jobs() {
			a.printf("%s=true\n", j)
		}
		return 0
	}
	files, err := a.changedFiles(workdir, arg, arg == "--stdin")
	if err != nil {
		a.eprintln("ci-changes:", err)
		return 2
	}
	opt := pathrules.CIOptions{
		IgnorePlumbing: a.env("CI_CHANGES_IGNORE_PLUMBING") == "1",
		Graphs: map[string]pathrules.Graph{
			"harnesses":  func() ([]string, error) { return a.harnessesDirs(workdir) },
			"chartsmoke": func() ([]string, error) { return a.chartsmokeDirs(workdir) },
		},
	}
	for _, d := range rules.CIJobs(lines(files), opt) {
		a.printf("%s=%t\n", d.Job, d.Run)
	}
	return 0
}
