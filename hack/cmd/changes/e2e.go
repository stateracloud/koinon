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

// e2eRule is hack/needs-e2e.sh: does the change need the kind e2e?
func (a *app) e2eRule(args []string) e2eResult {
	forcedOnly, stdin, base := false, false, "origin/main"
	for _, s := range args {
		switch {
		case s == "--forced-only":
			forcedOnly = true
		case s == "--stdin":
			stdin = true
		case strings.HasPrefix(s, "-"):
			return e2eResult{"needs-e2e: unknown option " + s, 2}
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
		return e2eResult{"needs-e2e: not in a git checkout", 2}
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
				return e2eResult{"needs-e2e: go list failed; cannot derive the build graph", 2}
			}
			deps = append(deps, stripModDirs(string(out), dir)...)
		}
	}
	files, err := a.changedFiles(dir, base, stdin)
	if err != nil {
		return e2eResult{"needs-e2e: " + err.Error(), 2}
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
