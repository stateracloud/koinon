// SPDX-License-Identifier: Apache-2.0

package main

import (
	"strings"

	"github.com/stateracloud/koinon/hack/internal/pathrules"
)

// scripts prints `scripts_steps=,<key>,<key>,`: the script steps of the `scripts` job of ci.yml that a change
// selects (pathrules.ScriptSteps; a key is the script, or `go tool <name> <command>`). The commas at both ends
// let a step test one key with `contains(list, ',key,')`, whatever the key holds. ci.yml `changes` runs it,
// the scripts job reads the list, and a step whose key is missing is skipped.
//
//	changes scripts [base | --stdin]
//
// With no base, or an empty one (a merge group, a push to main), every step is selected. A change to the CI plumbing
// (`everything ci`) selects every step too. CI_CHANGES_IGNORE_PLUMBING=1 drops that rule, as for `ci`.
// A failure (no rules, no merge base) is exit 2, and the scripts job then runs every step.
func (a *app) scripts(args []string) int {
	rules, err := a.rules()
	if err != nil {
		a.eprintln(err)
		return 2
	}
	var changed []string                // nil: every step
	if len(args) > 0 && args[0] != "" { // an empty base, as for `ci`: a merge group or a push to main
		files, err := a.changedFiles(a.ciWorkdir(), args[0], args[0] == "--stdin")
		if err != nil {
			a.eprintln("scripts:", err)
			return 2
		}
		changed = lines(files)
	}
	steps := rules.ScriptSteps(changed, pathrules.ScriptStepOptions{IgnorePlumbing: a.env("CI_CHANGES_IGNORE_PLUMBING") == "1"})
	a.printf("scripts_steps=,%s,\n", strings.Join(steps, ","))
	return 0
}
