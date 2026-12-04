#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# The required check `go` aggregates the parallel go-* jobs of ci.yml (old issue 217). Fails when a go-*
# job is missing from the gate's needs, or the gate names a job that does not exist.

# Needs bash 5 (ADR 0090); keep this line above any bash 4+ syntax.
[ "${BASH_VERSINFO:-0}" -ge 5 ] || { echo "Koinon's scripts need bash 5 or newer (this is $BASH_VERSION); on macOS: brew install bash" >&2; exit 2; }

set -euo pipefail
wf="$(cd "$(dirname "$0")/.." && pwd)/.github/workflows/ci.yml"

jobs=$(sed -n 's/^  \(go-[a-z0-9-]*\):$/\1/p' "$wf" | sort)
needs=$(sed -n '/^  go:$/,/^  [a-z-]*:$/p' "$wf" | sed -n 's/^    needs: \[\(.*\)\]$/\1/p' | tr ',' '\n' | tr -d ' ' | grep '^go-' | sort || true)

[[ -n $jobs ]] || { echo "FAIL: no go-* jobs in ci.yml"; exit 1; }
if [[ $jobs != "$needs" ]]; then
  echo "FAIL: go-* jobs and the needs of the go gate differ"
  echo "jobs:"; echo "$jobs"; echo "needs:"; echo "$needs"
  exit 1
fi
# shellcheck disable=SC2016 # literal GitHub expression, not a shell expansion
grep -qF '    if: ${{ !cancelled() && !(github.event_name == '"'push'"' && needs.changes.outputs.skip == '"'true'"') }}' <(sed -n '/^  go:$/,/^  [a-z-]*:$/p' "$wf") || { echo "FAIL: go gate must run if: !cancelled() (runs when a part fails, not on a superseded run)"; exit 1; }
# A draft is not tested: the gate must fail on it (old issue 593), or a vacuous green would be the newest run.
# shellcheck disable=SC2016 # literal text of the workflow
# (process substitution, not a pipe: grep -q exits at the first match, and under pipefail sed's SIGPIPE would fail the pipeline)
grep -qF 'SKIP == true && $EVENT == pull_request' <(sed -n '/^  go:$/,/^  [a-z-]*:$/p' "$wf") || { echo "FAIL: go gate must fail on a draft (skip=true on a pull_request)"; exit 1; }
# go-test runs on the hosted runner for every Go change (#682 removed the go-test-lab skip of old issue 610): no
# external status can stand in for it. Then run the gate's own script with each outcome.
grep -qxF "    if: needs.changes.outputs.go == 'true'" <(sed -n '/^  go-test:$/,/^  [a-z-]*:$/p' "$wf") || { echo "FAIL: go-test must run on every Go change, with no other skip condition"; exit 1; }
! grep -q 'go_test_lab' "$wf" || { echo "FAIL: ci.yml still reads go_test_lab (removed by #682)"; exit 1; }
tmp=$(mktemp -d "${TMPDIR:-/tmp}/ci-go-gate-test.XXXXXX") || exit 1
trap 'rm -rf "$tmp"' EXIT
# The gate's script: the run block of its only step.
sed -n '/^  go:$/,/^  [a-z-]*:$/p' "$wf" | awk '/^        run: \|$/ { on = 1; next } on && /^  [a-z-]*:$/ { exit } on { sub(/^          /, ""); print }' >"$tmp/gate.sh"
[[ -s $tmp/gate.sh ]] || { echo "FAIL: cannot extract the go gate's script"; exit 1; }
GATE_ENV=() # extra NAME=value pairs for the next gate calls (TIDY, TIDY_RESULT, LINT_RESULT, VULN, VULN_RESULT)
gate() { # gate NAME WANT_RC RESULTS...: runs the extracted script
  local name=$1 want=$2 rc=0
  shift 2
  env CHANGES=success GO=true SKIP=false REASON=x EVENT=pull_request RESULTS="$*" \
    TIDY=true TIDY_RESULT=success LINT_RESULT=success VULN=true VULN_RESULT=success PARITY=true PARITY_RESULT=success "${GATE_ENV[@]}" bash "$tmp/gate.sh" >"$tmp/out" 2>&1 || rc=$?
  [[ $rc == "$want" ]] || { echo "FAIL: $name (rc $rc, want $want)"; cat "$tmp/out"; exit 1; }
}
gate "all green" 0 success success success success success success
gate "a skipped go-test is a failure" 1 success success success skipped success success
gate "a failed go-test is a failure" 1 success success success failure success success
# go-tidy and go-lint skipped by the `tidy` output (#572: no Go file, go.mod, go.sum or lint config changed).
GATE_ENV=(TIDY=false TIDY_RESULT=skipped LINT_RESULT=skipped)
gate "tidy and lint skipped because tidy=false is a pass" 0 success skipped skipped success success
gate "only go-tidy skipped because tidy=false is a pass" 0 success skipped success success success
gate "tidy=false does not excuse a skipped go-test" 1 success skipped skipped skipped success
gate "tidy=false does not excuse a skipped go-race" 1 success skipped skipped success skipped
gate "tidy=false and a failed go-lint fails" 1 success skipped failure success success
GATE_ENV=(TIDY=true TIDY_RESULT=skipped LINT_RESULT=success)
gate "go-tidy skipped although tidy=true is a failure" 1 success skipped success success success
GATE_ENV=(TIDY=true TIDY_RESULT=success LINT_RESULT=skipped)
gate "go-lint skipped although tidy=true is a failure" 1 success success skipped success success
# go-vuln (govulncheck, #579 part 2) skipped by the `vuln` output: go.mod and go.sum did not change.
GATE_ENV=(VULN=false VULN_RESULT=skipped)
gate "go-vuln skipped because vuln=false is a pass" 0 success success success success success skipped
gate "vuln=false does not excuse a skipped go-test" 1 success success success success skipped skipped
gate "vuln=false does not excuse a failed job" 1 success success failure success success skipped
GATE_ENV=(VULN=true VULN_RESULT=skipped)
gate "go-vuln skipped although vuln=true is a failure" 1 success success success success success skipped
GATE_ENV=(VULN=true VULN_RESULT=failure)
gate "a reachable vulnerability (go-vuln failed) fails the go gate" 1 success success success success success failure
GATE_ENV=(VULN=true VULN_RESULT=success)
gate "go-vuln ran and passed" 0 success success success success success success
# Only govulncheck's own files changed: go=false, vuln=true. A failed go-vuln must still fail the gate.
GATE_ENV=(GO=false VULN=true VULN_RESULT=failure)
gate "go=false does not hide a failed go-vuln" 1 success skipped skipped skipped skipped skipped failure
GATE_ENV=(GO=false VULN=true VULN_RESULT=success)
gate "go=false with go-vuln passed is a pass" 0 success skipped skipped skipped skipped skipped success
# Neither go nor vuln (a run with no Go file and no go.mod/go.sum change): every go-* job is skipped, go-vuln
# among them, and the gate passes at its no-Go exit (RESULTS is not read there). The skipped go-vuln must stay
# accepted for this case. (A push whose heavy outputs ci-skip-heavy turned off skips the whole gate by its `if:`.)
GATE_ENV=(GO=false TIDY=false TIDY_RESULT=skipped LINT_RESULT=skipped VULN=false VULN_RESULT=skipped)
gate "neither go nor vuln is a pass" 0 success skipped skipped skipped skipped skipped skipped
# go-changes-parity (the Go change detection against the bash scripts) runs on the `parity` output, also with no
# Go change (a bash script of the change detection): its failure fails the gate before the no-Go exit.
GATE_ENV=(GO=false PARITY=true PARITY_RESULT=failure)
gate "go=false does not hide a failed go-changes-parity" 1 success skipped skipped skipped skipped skipped skipped failure
GATE_ENV=(GO=false PARITY=true PARITY_RESULT=success)
gate "go=false with go-changes-parity passed is a pass" 0 success skipped skipped skipped skipped skipped skipped success
GATE_ENV=(PARITY=true PARITY_RESULT=skipped)
gate "go-changes-parity skipped although parity=true is a failure" 1 success success success success success success skipped
GATE_ENV=(PARITY=false PARITY_RESULT=skipped)
gate "go-changes-parity skipped because parity=false is a pass" 0 success success success success success success skipped
gate "parity=false does not excuse a skipped go-test" 1 success success success skipped success success skipped
GATE_ENV=(PARITY=false PARITY_RESULT=failure)
gate "a failed go-changes-parity fails the gate even with parity=false" 1 success success success success success success failure
GATE_ENV=()
grep -qF "if: \${{ !cancelled() && needs.changes.outputs.parity != 'false' }}" <(sed -n '/^  go-changes-parity:$/,/^  [a-z-]*:$/p' "$wf") || { echo "FAIL: go-changes-parity must run on the parity output, fail closed"; exit 1; }
grep -qF "if: needs.changes.outputs.vuln == 'true'" <(sed -n '/^  go-vuln:$/,/^  [a-z-]*:$/p' "$wf") || { echo "FAIL: go-vuln must run on the vuln output only"; exit 1; }
grep -qF 'run: hack/govulncheck.sh' <(sed -n '/^  go-vuln:$/,/^  [a-z-]*:$/p' "$wf") || { echo "FAIL: go-vuln must run hack/govulncheck.sh (the pinned version, no retry)"; exit 1; }
grep -qF 'run: hack/govulncheck.sh' "$(dirname "$wf")/govulncheck.yml" || { echo "FAIL: the nightly govulncheck.yml must run the same script"; exit 1; }
! grep -qiE 'retry|attempt|continue-on-error' <(sed -n '/^  go-vuln:$/,/^  [a-z-]*:$/p' "$wf") || { echo "FAIL: go-vuln must not retry or continue on error (rule T1)"; exit 1; }
grep -qF "if: needs.changes.outputs.tidy == 'true'" <(sed -n '/^  go-tidy:$/,/^  [a-z-]*:$/p' "$wf") || { echo "FAIL: go-tidy must run on the tidy output"; exit 1; }
grep -qF "if: needs.changes.outputs.tidy == 'true'" <(sed -n '/^  go-lint:$/,/^  [a-z-]*:$/p' "$wf") || { echo "FAIL: go-lint must run on the tidy output"; exit 1; }
echo "ok: go gate covers $(echo "$jobs" | tr '\n' ' ')"
