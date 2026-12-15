#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
#
# Tests the one source of the path rules (hack/paths.rules, read through hack/paths-lib.sh) and its
# consumers on example change sets, so that the scripts cannot drift apart:
#   1. the reader rejects a bad rules file (unknown kind, bad regular expression, missing field);
#   2. the jobs of the rules are the path outputs of the `changes` job in ci.yml, and each has a lane;
#   3. every `run: hack/...` step of the quick checks and scripts jobs of ci.yml is a script-check
#      (run by the preflight gate `scripts`) or a script-skip (with a reason in the rules file);
#   4. example change sets give the same answer in the Go tool hack/cmd/changes (`ci` and `e2e`) and in
#      hack/ci-changes.sh (the bash form of `ci`, which the local gates run) as the rules say (needs the
#      Go toolchain: the tool is built, and `e2e` runs `go list`).

# Needs bash 5 (ADR 0090); keep this line above any bash 4+ syntax.
[ "${BASH_VERSINFO:-0}" -ge 5 ] || { echo "Koinon's scripts need bash 5 or newer (this is $BASH_VERSION); on macOS: brew install bash" >&2; exit 2; }

set -euo pipefail
cd "$(dirname "$0")/.."

# First, and on its own line so set -e stops the script when mktemp fails (old issue 476).
tmp=$(mktemp -d "${TMPDIR:-/tmp}/paths-test.XXXXXX")
trap 'rm -rf "$tmp"' EXIT

fails=0 total=0
ok() { total=$((total + 1)); }
bad() { total=$((total + 1)); fails=$((fails + 1)); echo "FAIL: $*"; }

# shellcheck source=/dev/null
. hack/paths-lib.sh
paths_load || { echo "FAIL: hack/paths.rules does not load"; exit 1; }

# --- 1. A bad rules file is an error, never "no rule". -----------------------------------------------
loads() { # <name> <want 0|2> <rules file content>
	local f=$tmp/$1.rules rc=0
	printf '%s\n' "$3" >"$f"
	(HACK_PATHS_RULES=$f paths_load) 2>/dev/null || rc=$?
	if [[ $rc -eq $2 ]]; then ok; else bad "$1: paths_load exit $rc, want $2"; fi
}
good=$'everything - ^Makefile$\njob go .'
loads good 0 "$good"
loads unknown-kind 2 "$good"$'\nfrobnicate x y'
loads bad-regex 2 "$good"$'\njob web ^(web/'
loads no-pattern 2 "$good"$'\njob web'
loads no-everything 2 'job go .'
loads no-job 2 'everything - ^Makefile$'
if (HACK_PATHS_RULES=$tmp/missing.rules paths_load) 2>/dev/null; then bad "a missing rules file loads"; else ok; fi

# --- 2. The rules and ci.yml name the same jobs. -------------------------------------------------------
want=$(paths_jobs | sort | tr '\n' ' ')
have=$(sed -n '/^  changes:/,/^    steps:/p' .github/workflows/ci.yml | sed -n 's/^      \([a-z]*\): \${{ steps.paths.outputs.\1 }}$/\1/p' | grep -vx harnesses_publish | sort | tr '\n' ' ')
if [[ $want == "$have" ]]; then ok; else bad "jobs in hack/paths.rules [${want% }] differ from the paths outputs of ci.yml [${have% }]"; fi
for j in $(paths_jobs); do
	if [[ -n $(paths_raw lane "$j") ]]; then ok; else bad "job $j has no lane line (lane-gates would report it as not run)"; fi
done

# --- 3. preflight's `scripts` gate covers the script steps of ci.yml. ---------------------------------
checks=$(paths_script_checks | cut -f2)
listed=$( { echo "$checks"; paths_raw script-skip -; } | awk '{print $1}' | sort -u)
steps=$( { sed -n '/^  quick-checks:/,/^  web-lint:/p' .github/workflows/ci.yml; sed -n '/^  scripts:/,/^  warm-caches:/p' .github/workflows/ci.yml; } |
	sed -n -E -e 's/^ +(- )?run: (hack\/[A-Za-z0-9_.\/-]+)( [^$"]*)?$/\2/p' -e 's/^ {10,}(hack\/[A-Za-z0-9_.\/-]+\.sh)( .*)?$/\1/p' | sort -u) # also the lines of a `run: |` block
[[ $(grep -c . <<<"$steps") -ge 30 ]] || bad "parsed only $(grep -c . <<<"$steps") script steps from ci.yml (the parser is stale)"
while IFS= read -r st; do
	[[ -n $st ]] || continue
	if grep -qxF -- "$st" <<<"$listed"; then ok; else bad "ci.yml runs $st; add it to hack/paths.rules as script-check or script-skip"; fi
done <<<"$steps"
while IFS= read -r c; do
	[[ -n $c ]] || continue
	# `go tool <name>` (a ported check, ADR 0118): `go` is the command, the tool is in go.mod and `go tool` checks it
	if [[ -x ${c%% *} || $c == go ]]; then ok; else bad "script-check/script-skip names ${c%% *}, which is not an executable file"; fi
done < <( { echo "$checks"; paths_raw script-skip -; } | awk '{print $1}' | sort -u)
dups=$( { echo "$checks"; paths_raw script-skip -; } | awk '{print $1}' | sort | uniq -d | while read -r d; do
	# the same script with different arguments is fine in script-check; in both lists it is not
	if echo "$checks" | awk '{print $1}' | grep -qxF "$d" && paths_raw script-skip - | awk '{print $1}' | grep -qxF "$d"; then echo "$d"; fi
done)
if [[ -z $dups ]]; then ok; else bad "in both script-check and script-skip: $dups"; fi

# --- 3b. Every script-check line names its inputs (#990): the local gate runs a line only when one of them
# changed (a `guard` line always runs), so a missing or wrong annotation is a check that silently never runs.
while IFS=$'\t' read -r inp cmd; do
	[[ -n $cmd ]] || continue
	sc=${cmd%% *}
	if [[ $inp == - || -z $inp ]]; then bad "script-check line has no inputs= annotation: $cmd"; continue; fi
	ok
	[[ $inp == guard ]] && continue
	for i in ${inp//,/ }; do
		if [[ -e $i ]]; then ok; else bad "script-check $sc: input $i does not exist"; fi
	done
	if [[ $cmd == "go tool "* ]]; then # no script of its own, none to read for names: the source of the tool is the input
		read -r _ _ tool _ <<<"$cmd"
		if paths_inputs_hit "$inp" "hack/cmd/$tool/x.go"; then ok; else bad "script-check go tool $tool: hack/cmd/$tool/ is not among its inputs"; fi
		continue
	fi
	if paths_inputs_hit "$inp" "$sc"; then ok; else bad "script-check $sc: its own script is not among its inputs"; fi
	# Tripwire: a repository path the script names (a file it sources or reads) must be an input, or a change
	# to it would not select the check. Names built from variables are invisible here: add them by hand.
	while IFS= read -r r; do
		[[ -n $r ]] || continue
		if paths_inputs_hit "$inp" "$r"; then ok; else bad "script-check $sc names $r, which is not in its inputs (add it, or mark the line inputs=guard)"; fi
	done < <(paths_script_refs "$sc")
done < <(paths_script_checks)
# A change that selects nothing is a green gate with no check behind it: the example below must pick lines.
sel=0
while IFS=$'\t' read -r inp cmd; do
	paths_inputs_hit "$inp" hack/preflight.sh && sel=$((sel + 1))
done < <(paths_script_checks)
if [[ $sel -ge 1 ]]; then ok; else bad "no script-check line is selected by a change to hack/preflight.sh (the guard lines should be)"; fi

# The agentsmd lint follows links from every AGENTS.md into docs/ and Markdown, which the `scripts` job skips: it is a
# step of `quick checks` (always runs) and an `inputs=guard` line, so a docs-only change still selects it (issue 1045).
agents_line=$(paths_script_checks | awk -F'\t' '$2 ~ /^hack\/agentsmd-lint\.sh/ {print $1}')
if [[ -n $agents_line ]] && paths_inputs_hit "$agents_line" docs/maintainers/agent-workflow.md; then ok; else bad "a change to docs/maintainers/agent-workflow.md does not select hack/agentsmd-lint.sh in preflight (inputs=${agents_line:-none}; want guard)"; fi
# One awk, no pipe: `sed | grep -q` under pipefail fails at random on Linux (grep exits first, sed gets SIGPIPE).
if awk '/^  quick-checks:/ { in_job = 1; next } in_job && /^  [a-z][a-z-]*:$/ { exit } in_job && index($0, "run: hack/agentsmd-lint.sh") { found = 1; exit } END { exit !found }' .github/workflows/ci.yml; then ok; else bad "ci.yml: hack/agentsmd-lint.sh must be a step of quick-checks, not of a path-gated job"; fi

# --- 3c. One harness timeout (#990, #980): the Makefile target and ci.yml run the same go test flags.
mk_t=$(sed -n '/^harness-suite:/,/^$/p' Makefile | grep -oE -- '-timeout [0-9]+[smh]' | head -1 || true)
ci_make=$(sed -n '/^  harnesses:/,/^  [a-z][a-z-]*:$/p' .github/workflows/ci.yml | grep -cE 'make (harness-suite|test-harnesses)' || true)
if [[ $mk_t == "-timeout 30m" ]]; then ok; else bad "Makefile harness-suite has [${mk_t:-no -timeout}], want -timeout 30m (Go's default is 10m; #980)"; fi
if [[ $ci_make -ge 1 ]]; then ok; else bad "ci.yml harnesses job does not run make harness-suite (or make test-harnesses); it must, so the Makefile's -timeout 30m applies in CI (#990)"; fi

# --- 4. Example change sets through the consumers. ---------------------------------------------------------
go build -o "$tmp/changes" ./hack/cmd/changes
dirs=$("$tmp/changes" ci --harnesses-dirs)
jobs_of() { sed -n 's/^\(.*\)=true$/\1/p' | sort | tr '\n' ' '; }
jobs_for() { # the Go tool's answer; a different answer of the bash form is a failure of its own
	local go sh
	go=$(printf '%s\n' "$@" | CI_CHANGES_HARNESSES_DIRS=$dirs "$tmp/changes" ci --stdin | jobs_of)
	sh=$(printf '%s\n' "$@" | CI_CHANGES_HARNESSES_DIRS=$dirs bash hack/ci-changes.sh --stdin | jobs_of)
	[[ $go == "$sh" ]] || echo "changes ci and hack/ci-changes.sh differ for $*: [${go% }] and [${sh% }]" >>"$tmp/differ"
	echo "$go"
}
e2e_for() { local rc=0; printf '%s\n' "$@" | "$tmp/changes" e2e --stdin >/dev/null || rc=$?; echo "$rc"; }
example() { # <name> <want jobs> <want e2e exit> <paths...>
	local name=$1 wj got ge
	wj=$(tr ' ' '\n' <<<"$2" | sed '/^$/d' | sort | tr '\n' ' ')
	local we=$3
	shift 3
	got=$(jobs_for "$@")
	ge=$(e2e_for "$@")
	if [[ $got == "$wj" && $ge == "$we" ]]; then ok; else bad "$name: jobs [${got% }] want [${wj% }]; e2e exit $ge want $we"; fi
}
example "one hack script" "scripts shell" 1 hack/board.sh
example "a workflow other than ci.yml" "scripts shell" 1 .github/workflows/secrets.yml
example "the Go test wrapper" "go scripts shell" 1 hack/go-test.sh
example "e2e driver script" "go scripts shell" 0 test/e2e/run.sh
example "a chart template" "chart chartsmoke escape go scripts" 0 charts/koinon/templates/api.yaml
example "the cached download runs the chart job, which fetches promtool with it (#1878)" "chart scripts shell" 1 .github/actions/fetch-pinned/action.yml
example "the download helper runs the chart job, which fetches promtool with it (#1878)" "chart scripts shell" 0 hack/fetch-pinned.sh
example "the probe values tool runs the chart check" "chart go scripts tidy" 1 hack/cmd/probevalues/main.go
example "the gateway lease constants run the chart check" "chart chartsmoke go harnesses scripts tidy" 0 internal/gateway/staterev/probes.go
example "the Playwright image pin alone runs web-e2e (#1399)" "go scripts web" 1 hack/playwright-image.env
example "a web source file" "web" 1 web/src/app.ts
example "a Go test file of the reconciler" "go scripts tidy" 1 internal/reconciler/reconcile_test.go
example "the rules themselves" "chart chartsmoke escape harnesses fuzz generate go opencodeplugin scripts shell tidy vuln web" 1 hack/paths.rules
example "go.mod runs govulncheck" "chart chartsmoke escape harnesses fuzz generate go opencodeplugin scripts shell tidy vuln web" 0 go.mod
example "a Go file alone does not run govulncheck" "chartsmoke go scripts tidy" 0 internal/reconciler/reconcile.go
example "documentation" "" 1 docs/design.md
# The change detection: the Go tool and its rules reader are CI plumbing; its tests and other hack Go tools are not.
example "a change detection test" "scripts shell" 1 hack/changes-e2e-test.sh
example "the Go change detection runs everything (CI plumbing)" "chart chartsmoke escape harnesses fuzz generate go opencodeplugin scripts shell tidy vuln web" 1 hack/cmd/changes/e2edecide.go
example "the rules reader runs everything (CI plumbing)" "chart chartsmoke escape harnesses fuzz generate go opencodeplugin scripts shell tidy vuln web" 1 hack/internal/pathrules/pathrules.go
example "another hack Go tool" "go scripts tidy" 1 hack/cmd/dashboardmetrics/main.go
if [[ -s $tmp/differ ]]; then while IFS= read -r l; do bad "$l"; done <"$tmp/differ"; else ok; fi

# The `vuln` rule itself (`everything` turns every job on for go.mod and go.sum, so the changes-level tests
# cannot see a narrowed rule): go.mod and go.sum each trigger it, other files do not.
for f in go.mod go.sum hack/govulncheck.sh .github/workflows/govulncheck.yml hack/versions.env; do
	if paths_job_triggers vuln "$f"; then ok; else bad "the vuln rule must match $f"; fi
done
for f in internal/foo/go.mod docs/go.sum internal/x.go hack/govulncheck-test.sh; do
	if paths_job_triggers vuln "$f"; then bad "the vuln rule must not match $f"; else ok; fi
done
# The `fuzz` rule (#684): the fuzzed packages and the script, not every Go file.
for f in internal/leakguard/taint.go internal/mcpsanitize/mcpsanitize_test.go internal/tracing/scrub/jsonscrub.go hack/go-fuzz.sh; do
	if paths_job_triggers fuzz "$f"; then ok; else bad "the fuzz rule must match $f"; fi
done
for f in internal/mcpguard/result.go internal/tracing/tracing.go internal/leakguardx/a.go hack/go-fuzz-test.sh; do
	if paths_job_triggers fuzz "$f"; then bad "the fuzz rule must not match $f"; else ok; fi
done
example "the CI documentation, an input of script checks" "scripts" 1 docs/dev/ci.md

if [[ $fails -ne 0 ]]; then
	echo "paths-test: $fails of $total checks failed"
	exit 1
fi
echo "paths-test: ok ($total checks)"
