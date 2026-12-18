// SPDX-License-Identifier: Apache-2.0

package main

import (
	"strings"
)

// e2eResult is the answer of the e2e rule: the text the script prints and its exit code (0 needed,
// 1 not needed, 2 cannot say: callers read 2 as needed).
type e2eResult struct {
	text string
	code int
}

// e2eRule is the kind e2e rule: does the change need the kind e2e (test/e2e/run.sh)? The one source
// of truth for the decide job of e2e-kind.yml (e2e-decide), `gates preflight`, hack/pr-merge.sh and
// `releasegate bisect`.
//
//	changes e2e [base]      base defaults to origin/main; the changed files are
//	                        `git diff --name-only --no-renames $(git merge-base base HEAD) HEAD`
//	changes e2e --stdin     read the changed paths from stdin, one per line (tests)
//	--forced-only           only the e2e-forced rules (the e2e's own files); needs no Go toolchain.
//	                        The full rule (no flag) decides the merge_group and push runs of the kind
//	                        e2e; a pull request runs it only with the `e2e` label (ADR 0105, #572).
//
// The patterns (e2e-needed, e2e-forced, e2e-ignored) and the binaries test/e2e/run.sh builds
// (e2e-binary) are in hack/paths.rules; the comments there say why each exists. A path is relevant
// when it matches e2e-forced, or matches e2e-needed and no e2e-ignored; failing both, when its
// directory (or an ancestor, for embedded files) is a package directory in the build graph of a binary
// or of the driver (`go list -deps`, this module only). hack/changes-e2e-test.sh checks the binaries
// against the `ko build` line of test/e2e/kind/images.sh.
//
// Exit 0 and print the paths that matter when the e2e is needed; exit 1 and print "not needed"
// otherwise. Exit 2 on a usage, rules, git or `go list` error: callers must treat that as "needed".
func (a *app) e2eRule(args []string) e2eResult {
	forcedOnly, stdin, base := false, false, "origin/main"
	for _, s := range args {
		switch {
		case s == "--forced-only":
			forcedOnly = true
		case s == "--stdin":
			stdin = true
		case strings.HasPrefix(s, "-"):
			return e2eResult{"changes e2e: unknown option " + s, 2}
		default:
			base = s
		}
	}
	rules, err := a.rules()
	if err != nil {
		return e2eResult{err.Error(), 2}
	}
	top, err := a.r.run(cmd{name: "git", args: []string{"rev-parse", "--show-toplevel"}})
	if err != nil {
		return e2eResult{"changes e2e: not in a git checkout", 2}
	}
	dir := chomp(top)
	var deps []string
	if !forcedOnly {
		// The packages the binaries build (linux, no cgo, as ko builds them) and the driver uses. A
		// failure (a renamed binary directory, no toolchain) is exit 2: "needed".
		for _, list := range [][]string{rules.Raw("e2e-binary", "-"), {"-test", "./test/e2e"}} {
			out, err := a.r.run(cmd{
				dir: dir, env: []string{"GOOS=linux", "CGO_ENABLED=0"}, name: "go",
				args: append([]string{"list", "-deps", "-f", goListDirs}, list...),
			})
			if err != nil {
				return e2eResult{"changes e2e: go list failed; cannot derive the build graph", 2}
			}
			deps = append(deps, stripModDirs(string(out), dir)...)
		}
	}
	files, err := a.changedFiles(dir, base, stdin)
	if err != nil {
		return e2eResult{"changes e2e: " + err.Error(), 2}
	}
	matched := rules.E2E(lines(files), deps, forcedOnly)
	if len(matched) == 0 {
		return e2eResult{"kind e2e not needed", 1}
	}
	return e2eResult{"kind e2e needed; these changed paths matter:\n  " + strings.Join(matched, "\n  "), 0}
}

func (a *app) e2e(args []string) int {
	res := a.e2eRule(args)
	if res.code == 2 {
		a.eprintln(res.text)
	} else {
		a.println(res.text)
	}
	return res.code
}
