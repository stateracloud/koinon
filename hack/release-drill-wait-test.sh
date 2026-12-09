#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
#
# Tests hack/release-drill-wait.sh with a stubbed gh: it waits for the tag push's e2e-kind run to finish,
# gives up with exit 0 (the gate decides) when the run outlasts the limit, fails (exit 1) when no run appears,
# finds the run only in the unfiltered list (#1639: the API leaves the tag-push run out of a head_sha= or
# event= filtered list), and waits for a final tag the same way (every tag has its own drill).

# Needs bash 5 (ADR 0090); keep this line above any bash 4+ syntax.
[ "${BASH_VERSINFO:-0}" -ge 5 ] || { echo "Koinon's scripts need bash 5 or newer (this is $BASH_VERSION); on macOS: brew install bash" >&2; exit 2; }

set -euo pipefail

here=$(cd "$(dirname "$0")" && pwd)
wait_script=$here/release-drill-wait.sh
tmp=$(mktemp -d "${TMPDIR:-/tmp}/release-drill-wait-test.XXXXXX") || exit 1
trap 'rm -rf "$tmp"' EXIT
mkdir -p "$tmp/bin"

# gh api <path> --jq <expr>: serves $tmp/runs.json (the API shape) through jq; $tmp/calls counts the looks.
# $tmp/runs-after-N.json replaces it from the N-th look on.
cat >"$tmp/bin/gh" <<'EOF'
#!/usr/bin/env bash
shift # api
path=$1
echo "$path" >>"$TMP/paths"
expr=.
while (($#)); do
	case $1 in
	--jq) expr=$2; shift ;;
	esac
	shift
done
n=$(($(cat "$TMP/calls" 2>/dev/null || echo 0) + 1))
echo "$n" >"$TMP/calls"
f=$TMP/runs.json
for a in "$TMP"/runs-after-*.json; do
	[[ -e $a ]] || continue
	k=${a##*-}; k=${k%.json}
	((n >= k)) && f=$a
done
[[ -e $TMP/api-error ]] && exit 1
if [[ $path == *"/actions/artifacts"* ]]; then
	if [[ -e $TMP/artifacts.json ]]; then jq -r "$expr" "$TMP/artifacts.json"; else echo '{"artifacts":[]}' | jq -r "$expr"; fi
	exit 0
fi
# A server-side filter (head_sha=, event=, branch=) hides the tag-push run, as the real API does (#1639).
if [[ $path == *head_sha=* || $path == *event=* || $path == *branch=* ]]; then f=$TMP/filtered.json; fi
jq -r "$expr" "$f"
EOF
chmod +x "$tmp/bin/gh"

fails=0
check() { # name got want
	if [[ $2 == "$3" ]]; then echo "ok   $1"; else echo "FAIL $1: got '$2', want '$3'"; fails=$((fails + 1)); fi
}
run_json() { # status [tag]
	echo '{"workflow_runs":[{"id":7,"status":"'"$1"'","head_branch":"'"${2:-v1.2.3-rc.1}"'","event":"push","head_sha":"aaaa111","created_at":"2026-11-13T10:00:00Z"}]}'
}
# wait_rc [VAR=value...]: runs the wait script in a clean environment (env -i) with the base inputs below, then the
# given overrides; prints the exit code, output in $tmp/out. The script reads TAG, SHA, GITHUB_REPOSITORY, GH_TOKEN,
# DRILL_WAIT_APPEAR, DRILL_WAIT_MAX, DRILL_WAIT_POLL, DRILL_ARTIFACT_LIMIT and GITHUB_RUN_ATTEMPT. Nothing of the
# outer run reaches it: a CI re-run sets GITHUB_RUN_ATTEMPT=2, and the first run of a fork pull request after its
# approval is attempt 2 too (#1721). Only PATH (for gh, jq and sleep) comes from outside. GITHUB_RUN_ATTEMPT is unset
# here, as in a local run; the cases that need it set it.
wait_rc() {
	local rc=0
	env -i PATH="$tmp/bin:$PATH" TMP="$tmp" TAG=v1.2.3-rc.1 SHA=aaaa111 GITHUB_REPOSITORY=o/r \
		GH_TOKEN=koinon_test_not-a-real-token DRILL_WAIT_POLL=1 "$@" "$BASH" "$wait_script" >"$tmp/out" 2>&1 || rc=$?
	echo "$rc"
}
reset() { rm -f "$tmp"/calls "$tmp"/paths "$tmp"/runs*.json "$tmp"/filtered.json "$tmp/api-error" "$tmp/artifacts.json"; }

reset
run_json completed >"$tmp/runs.json"
check "a finished drill run returns at once" "$(wait_rc)" 0
check "...after one look" "$(cat "$tmp/calls")" 1

reset
run_json in_progress >"$tmp/runs.json"
run_json completed >"$tmp/runs-after-3.json"
check "a running drill is waited for" "$(wait_rc)" 0
check "...until the third look" "$(cat "$tmp/calls")" 3
check "...and says it waited" "$(grep -c 'finished after' "$tmp/out")" 1

reset
run_json in_progress >"$tmp/runs.json"
check "a run that outlasts the limit ends the wait with exit 0 (the gate decides)" "$(wait_rc DRILL_WAIT_MAX=2)" 0
check "...and says it gave up" "$(grep -c 'still going after 2 s' "$tmp/out")" 1

reset
echo '{"workflow_runs":[]}' >"$tmp/runs.json"
check "no run for the tag fails the wait" "$(wait_rc DRILL_WAIT_APPEAR=2)" 1
check "...and says so" "$(grep -c 'no e2e-kind run for v1.2.3-rc.1' "$tmp/out")" 1

reset
run_json completed v1.2.3-rc.2 >"$tmp/runs.json"
check "a run of another tag does not count" "$(wait_rc DRILL_WAIT_APPEAR=2)" 1
check "...it was waited out" "$(grep -c 'no e2e-kind run' "$tmp/out")" 1

reset
: >"$tmp/api-error"
echo '{}' >"$tmp/runs.json"
check "an API error that never clears fails the wait" "$(wait_rc DRILL_WAIT_APPEAR=2)" 1
check "...and says the API call failed" "$(grep -c 'the API call failed' "$tmp/out")" 1
# A variable named warned in the environment does not mute that warning.
check "an inherited warned still lets the API warning out" "$(wait_rc DRILL_WAIT_APPEAR=1 warned=1 >/dev/null; grep -c 'the API call failed' "$tmp/out")" 1

reset
run_json in_progress >"$tmp/runs.json"
echo '{"workflow_runs":[]}' >"$tmp/runs-after-2.json"
run_json completed >"$tmp/runs-after-5.json"
check "a run seen once, then missing from a look, is still waited for (appear < max)" "$(wait_rc DRILL_WAIT_APPEAR=1 DRILL_WAIT_MAX=60)" 0
check "...until it finished" "$(cat "$tmp/calls")" 5

reset
run_json completed v1.2.3 >"$tmp/runs.json"
check "a final tag waits for its own run" "$(wait_rc TAG=v1.2.3)" 0
check "...and looks at the API" "$([[ $(cat "$tmp/calls" 2>/dev/null || echo 0) -ge 1 ]] && echo yes || echo no)" yes
check "...and says it found the run" "$(grep -c 'drill run of v1.2.3 is' "$tmp/out")" 1

# The #1639 case: the filtered list has only the main push run of the commit; the tag run is in the plain list.
reset
run_json completed >"$tmp/runs.json"
run_json completed main >"$tmp/filtered.json"
check "a tag run missing from a server-filtered list is found in the plain list" "$(wait_rc)" 0
check "...the call carries no head_sha, event or branch filter" "$(grep -cE 'head_sha=|event=|branch=' "$tmp/paths" || true)" 0
check "...and says it found the run" "$(grep -c 'drill run of v1.2.3-rc.1 is' "$tmp/out")" 1

reset
echo '{"workflow_runs":[{"id":9,"status":"completed","head_branch":"v1.2.3-rc.1","event":"push","head_sha":"bbbb222","created_at":"2026-11-13T10:00:00Z"}]}' >"$tmp/runs.json"
check "a run of another commit does not count" "$(wait_rc DRILL_WAIT_APPEAR=2)" 1

# #1643: a dispatch on the tag may be any suite, and the API does not say which. Only the tag push run counts.
reset
echo '{"workflow_runs":[{"id":7,"status":"in_progress","head_branch":"v1.2.3-rc.1","event":"push","head_sha":"aaaa111","created_at":"2026-11-13T10:00:00Z"},{"id":8,"status":"completed","head_branch":"v1.2.3-rc.1","event":"workflow_dispatch","head_sha":"aaaa111","created_at":"2026-11-13T11:00:00Z"}]}' >"$tmp/runs.json"
check "a newer dispatch on the tag does not replace the tag push run" "$(wait_rc DRILL_WAIT_MAX=1 DRILL_WAIT_POLL=1)" 0
check "...the tag push run is the one found" "$(grep -c 'drill run of v1.2.3-rc.1 is 7' "$tmp/out")" 1
reset
echo '{"workflow_runs":[{"id":8,"status":"completed","head_branch":"v1.2.3-rc.1","event":"workflow_dispatch","head_sha":"aaaa111","created_at":"2026-11-13T10:00:00Z"}]}' >"$tmp/runs.json"
check "a dispatch alone on the tag does not count" "$(wait_rc DRILL_WAIT_APPEAR=2)" 1

# A re-run with no run in the list leaves the verdict to the gate.
reset
echo '{"workflow_runs":[]}' >"$tmp/runs.json"
check "a re-run (attempt 2) with no run in the list does not fail the step" "$(wait_rc GITHUB_RUN_ATTEMPT=2 DRILL_WAIT_APPEAR=2)" 0
check "...first attempt still fails" "$(wait_rc GITHUB_RUN_ATTEMPT=1 DRILL_WAIT_APPEAR=2)" 1

# A drill-logs artifact of the tag and commit leaves the verdict to the gate.
reset
echo '{"workflow_runs":[]}' >"$tmp/runs.json"
echo '{"artifacts":[{"expired":false,"workflow_run":{"head_sha":"aaaa111","head_branch":"v1.2.3-rc.1","head_repository_id":7,"repository_id":7}}]}' >"$tmp/artifacts.json"
check "no run in the list but a drill-logs artifact of the tag: exit 0" "$(wait_rc DRILL_WAIT_APPEAR=2)" 0
echo '{"artifacts":[{"expired":false,"workflow_run":{"head_sha":"aaaa111","head_branch":"v1.2.3-rc.2","head_repository_id":7,"repository_id":7}}]}' >"$tmp/artifacts.json"
check "an artifact of another tag does not excuse it" "$(wait_rc DRILL_WAIT_APPEAR=2)" 1
echo '{"artifacts":[{"expired":false,"workflow_run":{"head_sha":"aaaa111","head_branch":"v1.2.3-rc.1","head_repository_id":9,"repository_id":7}}]}' >"$tmp/artifacts.json"
check "an artifact of a fork run does not excuse it" "$(wait_rc DRILL_WAIT_APPEAR=2)" 1

reset
check "a limit that is not a number is refused" "$(wait_rc DRILL_WAIT_MAX=soon)" 1

((fails == 0)) || { echo "$fails failed" >&2; exit 1; }
echo "all passed"
