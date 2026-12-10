#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
#
# Tests hack/e2e-bisect.sh --dry-run on a fixture history, and a run against a stub gh.
#
# Parity (ADR 0118, group port; #1694): the cases run against the bash form (hack/e2e-bisect.sh) and the Go form
# (`releasegate bisect`, hack/cmd/releasegate), one run of this script for each, side by side. Each call logs its
# exit code, its output and the issue and dispatch calls it made (every argument); the two logs must agree.
# E2E_BISECT_FORMS="bash" or "go" runs one form only (no parity check then).

# Needs bash 5 (ADR 0090); keep this line above any bash 4+ syntax.
[ "${BASH_VERSINFO:-0}" -ge 5 ] || { echo "Koinon's scripts need bash 5 or newer (this is $BASH_VERSION); on macOS: brew install bash" >&2; exit 2; }

set -euo pipefail
repo=$(cd "$(dirname "$0")/.." && pwd)

# The parent run: builds the Go form once, runs this script once per form, then compares the logs.
if [[ -z ${E2E_BISECT_FORM:-} ]]; then
  read -ra forms <<<"${E2E_BISECT_FORMS:-bash go}"
  ptmp=$(mktemp -d "${TMPDIR:-/tmp}/e2e-bisect-parity.XXXXXX") || exit 1
  trap 'rm -rf "$ptmp"' EXIT
  go build -C "$repo" -o "$ptmp/releasegate" ./hack/cmd/releasegate
  declare -A pid
  for f in "${forms[@]}"; do
    E2E_BISECT_FORM=$f E2E_BISECT_BIN=$ptmp E2E_BISECT_PARITY=$ptmp/parity.$f "$0" >"$ptmp/log.$f" 2>&1 &
    pid[$f]=$!
  done
  rc=0
  for f in "${forms[@]}"; do
    frc=0
    wait "${pid[$f]}" || frc=$?
    sed "s/^/[$f] /" "$ptmp/log.$f"
    ((frc == 0)) || rc=1
  done
  if ((${#forms[@]} == 2)); then
    if cmp -s "$ptmp/parity.${forms[0]}" "$ptmp/parity.${forms[1]}"; then
      echo "e2e-bisect-test: parity: $(grep -c '^== rc=' "$ptmp/parity.${forms[0]}") bisect calls agree (exit code, output, issue and dispatch calls)"
    else
      echo "FAIL: the bash and the Go form differ (- ${forms[0]}, + ${forms[1]}):"
      diff -u "$ptmp/parity.${forms[0]}" "$ptmp/parity.${forms[1]}" | head -80
      rc=1
    fi
  fi
  exit "$rc"
fi

: "${E2E_BISECT_BIN:?run without E2E_BISECT_FORM}"
tmp=$(mktemp -d "${TMPDIR:-/tmp}/e2e-bisect-test.XXXXXX")
trap 'rm -rf "$tmp" "$tmp-changes"' EXIT
cd "$tmp"
git init -q -b main .
# Fixed dates, so both forms of the parity run build the same commits.
g() { GIT_AUTHOR_DATE=2026-01-01T00:00:00Z GIT_COMMITTER_DATE=2026-01-01T00:00:00Z git -c user.name=t -c user.email=t@example.invalid "$@"; }
printf 'module example.invalid/m\n\ngo 1.21\n' >go.mod
for b in koinon-api koinon-reconciler koinon-agentd koinon-gateway koinon-fakemodel koinon-fakegithub koinon-fakegitea koinon-fakepublic koinon-fakemcp koinon-faketls; do
  mkdir -p "cmd/$b"
  printf 'package main\n\nfunc main() {}\n' >"cmd/$b/main.go"
done
mkdir -p test/e2e charts docs web
printf 'package e2e\n' >test/e2e/e2e.go
mkdir -p hack && cp "$repo/hack/paths.rules" "$repo/hack/e2e-bisect.sh" hack/
# The e2e rule is hack/cmd/changes of the real checkout (the fixture module has no such package); it reads the
# fixture's rules and build graph, as it runs in the fixture's top directory.
go build -C "$repo" -o "$tmp-changes" ./hack/cmd/changes
export CHANGES="$tmp-changes"
g add -A && g commit -q -m "base"
green=$(git rev-parse HEAD)
commit() { mkdir -p "$(dirname "$1")"; echo "$2" >"$1"; g add -A; g commit -q -m "$3"; }
commit docs/a.md one "docs: tweak"
commit charts/values.yaml one "feat(chart): add a value"
commit web/app.ts one "feat(web): a button"
commit charts/values.yaml two "fix(chart): the culprit"
commit docs/b.md two "docs: more"
chart2=$(git rev-parse HEAD~1)
chart1=$(git rev-parse HEAD~3)

fail=0
check() { if grep -q -- "$2" <<<"$1"; then echo "ok: $3"; else echo "FAIL: $3 (missing '$2')" >&2; fail=1; fi; }
nocheck() { if grep -q -- "$2" <<<"$1"; then echo "FAIL: $3 (found '$2')" >&2; fail=1; else echo "ok: $3"; fi; }
# The dispatch tool runs from the real checkout (go tool needs its module).
export E2E_DISPATCH="$repo/hack/e2e-dispatch.sh"
# bis: one run of the form under test (exit code and output logged for the parity check, with the issue and
# dispatch calls of a stub gh); its output is the run's stdout and stderr.
bis() {
  local rc=0 out
  case $E2E_BISECT_FORM in
  bash) out=$(hack/e2e-bisect.sh "$@" 2>&1) || rc=$? ;;
  go) out=$("$E2E_BISECT_BIN/releasegate" bisect "$@" 2>&1) || rc=$? ;;
  *)
    echo "E2E_BISECT_FORM '$E2E_BISECT_FORM' is not bash or go" >&2
    exit 2
    ;;
  esac
  {
    echo "== rc=$rc $*"
    out_log=${out//"$(pwd -P)"/<fixture>}
    echo "${out_log//"$tmp"/<fixture>}"
    echo "-- gh calls"
    if [[ -n ${FX:-} && -f $FX/gh-calls ]]; then cat "$FX/gh-calls"; : >"$FX/gh-calls"; fi
  } >>"$E2E_BISECT_PARITY"
  echo "$out"
  return "$rc"
}
b() { bis --dry-run "$@"; }

# Two relevant merges; the second fails.
out=$(b --green "$green" --head HEAD --results "${chart2:0:7}=fail")
check "$out" "e2e-relevant candidates: 2" "finds the two chart merges among five"
check "$out" "would dispatch: gh workflow run e2e-kind.yml --ref main -f suite=go -f backup_restore=true -f commit=$chart2 -f bisect_id=" "dispatches the second with the bisect id"
nocheck "$out" "feat(web)" "the web-only merge is not a candidate"
check "$out" "Culprit: .* fix(chart): the culprit" "names the culprit"
check "$out" "fix forward within 2 hours" "states the policy"
check "$out" "label e2e-regression" "labels the issue"
first_open=$(grep -n "issue opened" <<<"$out" | head -1 | cut -d: -f1)
first_dispatch=$(grep -n "would dispatch" <<<"$out" | head -1 | cut -d: -f1)
if [[ $first_open -lt $first_dispatch ]]; then echo "ok: the issue is opened before anything is dispatched"; else echo "FAIL: issue opened after dispatch" >&2; fail=1; fi
check "$out" "issue updated" "and updated with the result"

# The rule tool cannot be built (the fixture has no hack/cmd/changes): every merge counts, none is dropped.
out=$(CHANGES="" b --green "$green" --head HEAD)
check "$out" "cannot build hack/cmd/changes; every merge counts as e2e-relevant" "says the rule could not be built"
check "$out" "e2e-relevant candidates: 5" "and keeps all five merges"

# Transition only: main was already red.
out=$(b --green "$green" --head HEAD --prev failure)
check "$out" "already red" "stops when the previous run also failed"
nocheck "$out" "would dispatch" "and dispatches nothing"

# An open issue: comment, never dispatch again.
out=$(b --green "$green" --head HEAD --open-issue 42)
check "$out" "would comment on #42" "comments on the open issue"
nocheck "$out" "would dispatch" "and does not dispatch again"

# Unknown outcome never names a culprit.
out=$(b --green "$green" --head HEAD --results "${chart1:0:7}=unknown,${chart2:0:7}=unknown")
nocheck "$out" "Culprit:" "unknown names nobody"
check "$out" "Outcome unknown" "and is reported as unknown"

# Both pass: no culprit.
out=$(b --green "$green" --head HEAD)
check "$out" "No candidate failed on its own" "a flake is reported as such"

# One relevant merge: a confirming re-run decides.
one=$(git rev-parse HEAD~1)
only=$(git rev-parse HEAD~3)
out=$(b --green "$(git rev-parse "$only~1")" --head "$only" --results "${only:0:7}=fail")
check "$out" "e2e-relevant candidates: 1" "one candidate"
check "$out" "would dispatch" "a single candidate gets a confirming run"
check "$out" "Culprit:" "named when the confirmation fails"
out=$(b --green "$(git rev-parse "$only~1")" --head "$only")
check "$out" "Suspected:" "only suspected when it does not"
check "$out" "Re-run before reverting" "with the advice"
nocheck "$out" "Culprit:" "and not named"
: "$one"

# No green baseline: only HEAD is re-run.
out=$(b --head HEAD --results "$(git rev-parse --short=7 HEAD)=fail")
check "$out" "no green baseline" "says so"
check "$out" "-f commit=$(git rev-parse HEAD)" "dispatches HEAD only"

# More candidates than the cap: the newest are tested, the rest listed.
out=$(MAX_CANDIDATES=1 b --green "$green" --head HEAD)
check "$out" "untested older: 1" "caps the candidates"
check "$out" "not tested (more than 1)" "and lists the untested"

# Nothing relevant.
out=$(b --green "$(git rev-parse HEAD~1)" --head HEAD)
check "$out" "e2e-relevant candidates: 0" "no candidates"
check "$out" "suspect a flake" "says so"
nocheck "$out" "would dispatch" "and runs nothing"

# A merge commit is titled by its PR title, not "Merge pull request ...".
git checkout -q -b feature "$green"
commit charts/feature.yaml f "feat(chart): from a branch"
git checkout -q main
g merge --no-ff -q feature -m "Merge pull request #7 from org/feature" -m "feat(chart): the real PR title"
out=$(b --green "$(git rev-parse HEAD~1)" --head HEAD)
check "$out" "feat(chart): the real PR title" "uses the PR title for a merge commit"
nocheck "$out" "Merge pull request" "never the merge subject"

# Non-dry-run against a stub gh: the dispatched run is matched exactly (commit and bisect id).
export GITHUB_RUN_ID=999 POLL_SECONDS=1 CANDIDATE_TIMEOUT=2 DISPATCH_TIMEOUT=1s
head=$(git rev-parse HEAD)
fx="$tmp-gh"
mkdir -p "$fx"
trap 'rm -rf "$tmp" "$tmp-changes" "$fx"' EXIT
cat >"$fx/runs.json" <<JSON
[{"databaseId":50,"headSha":"$green","event":"push","conclusion":"success"}]
JSON
# The list before the dispatch holds a run of an earlier attempt with the same name (100). After the
# dispatch of a commit, the list also holds the new runs. The fake gh switches per dispatched commit.
cat >"$fx/dispatched-before.json" <<JSON
[{"databaseId":100,"displayTitle":"e2e-kind ($head) bisect 999"}]
JSON
cat >"$fx/dispatched.json" <<JSON
[{"databaseId":100,"displayTitle":"e2e-kind ($head) bisect 999"},
 {"databaseId":111,"displayTitle":"e2e-kind ($head) bisect 555"},
 {"databaseId":222,"displayTitle":"e2e-kind ($head) bisect 999"}]
JSON
echo '{"status":"completed","conclusion":"success"}' >"$fx/view-100.json"
echo '{"status":"completed","conclusion":"success"}' >"$fx/view-111.json"
echo '{"status":"completed","conclusion":"failure"}' >"$fx/view-222.json"
cat >"$fx/gh" <<'SH'
#!/usr/bin/env bash
echo "gh $*" >>"$FX/calls"
# the calls that act (not the reads, which the two forms filter differently), every argument
[[ $1 == api || $1 == run || "$1 $2" == "issue list" ]] || printf -- '-- %s\n' "$@" >>"$FX/gh-calls"
jqexpr="" ; args=("$@")
for i in "${!args[@]}"; do [[ ${args[$i]} == --jq ]] && jqexpr=${args[$((i + 1))]}; done
case "$1 $2" in
"workflow run") [[ $* == *"commit=$HEAD_SHA"* ]] && touch "$FX/dispatched-flag" ;;
"run list") if [[ $* == *workflow_dispatch* ]]; then f=dispatched-before.json; [[ -e $FX/dispatched-flag ]] && f=dispatched.json; else f=${RUNS:-runs.json}; fi; jq -r "${jqexpr:-.}" "$FX/$f" ;;
"run view") jq -r "${jqexpr:-.}" "$FX/view-$3.json" ;;
"api repos/x/y/actions/runs/60/artifacts") echo "HTTP 502" >&2; exit 1 ;; # the artifacts call fails for run 60
# only run 40 left a stories-green artifact
"api repos/x/y/actions/runs/40/artifacts") jq -r "${jqexpr:-.}" <<<'{"artifacts":[{"name":"stories-green","expired":false}]}' ;;
"api "*) jq -r "${jqexpr:-.}" <<<'{"artifacts":[{"name":"stories-green","expired":true}]}' ;;
"issue list") ;;
"issue create") echo "https://example.invalid/issues/1" ;;
esac
SH
chmod +x "$fx/gh"
export FX="$fx" GH="$fx/gh" HEAD_SHA="$head"
out=$(bis --head HEAD)
check "$out" "candidate .*: fail" "the run named for this bisect id decides (222 fail), not the other one (111 pass)"
nocheck "$out" "candidate .*: pass" "the run of another bisect is ignored"
check "$(cat "$fx/calls")" "issue edit https://example.invalid/issues/1" "the issue is updated"
check "$(cat "$fx/calls")" "bisect_id=999" "the dispatch carries the bisect id"
nocheck "$(cat "$fx/calls")" "run watch" "never gh run watch"
nocheck "$(cat "$fx/calls")" "stories=true" "a quickstart-failure bisect does not ask for the stories"

# A cancelled run is unknown, never the culprit.
echo '{"status":"completed","conclusion":"cancelled"}' >"$fx/view-222.json"
rm -f "$fx/dispatched-flag"
: >"$fx/calls"
out=$(bis --head HEAD)
check "$out" "candidate .*: unknown" "a cancelled run is unknown"
nocheck "$out" "candidate .*: fail" "a cancelled run is not a fail"
check "$(cat "$fx/calls")" "Outcome unknown" "a cancelled run: the issue says the outcome is unknown"
nocheck "$(cat "$fx/calls")" "Culprit:" "a cancelled run names no culprit"
echo '{"status":"completed","conclusion":"failure"}' >"$fx/view-222.json"

# A stories-red bisect: the baseline is the newest nightly whose stories passed (run 40), not the newer
# push (50) or the newer nightly that was green without the stories (60).
cat >"$fx/runs2.json" <<JSON
[{"databaseId":60,"headSha":"$head","event":"schedule","conclusion":"success"},
 {"databaseId":50,"headSha":"$head","event":"push","conclusion":"success"},
 {"databaseId":40,"headSha":"$green","event":"schedule","conclusion":"success"}]
JSON
: >"$fx/calls"
rm -f "$fx/dispatched-flag"
out=$(RUNS=runs2.json STORIES_RED=1 GH_REPO=x/y bis --head HEAD)
check "$out" "baseline $green" "stories-red: the baseline is the newest nightly with the stories-green artifact"
check "$out" "cannot list the artifacts of run 60" "stories-red: an artifacts API error warns and the search moves to an older run"
check "$(cat "$fx/calls")" "-f stories=true" "stories-red: the candidates are dispatched with stories=true"
# The issue text (issue 1190): an advisory story red is not "main is red".
check "$(cat "$fx/calls")" "advisory story suite is red on main (the quickstart is green)" "stories-red: the issue names the advisory story suite"
check "$(cat "$fx/calls")" "does not block a release candidate tag" "stories-red: the issue says it blocks no release candidate"
nocheck "$(cat "$fx/calls")" "main is red" "stories-red: the issue never says main is red"
nocheck "$(cat "$fx/calls")" "The kind e2e failed on main" "stories-red: the issue never says the kind e2e failed"
nocheck "$(cat "$fx/calls")" "fix forward within 2 hours" "stories-red: no 2 hour revert policy"
out=$(STORIES_RED=1 b --green "$green" --head HEAD --open-issue 42)
check "$out" "advisory story suite is red on main" "stories-red: the comment on an open issue names the advisory suite"
nocheck "$out" "main is red" "stories-red: the comment never says main is red"
out=$(STORIES_RED=1 b --green "$green" --head HEAD --prev failure)
check "$out" "main was already red at the previous completed run" "stories-red: the already-red line stays plain (a failure conclusion is a quickstart red)"
nocheck "$out" "advisory" "stories-red: the already-red line does not call it advisory"
out=$(STORIES_RED=1 b --green "$green" --head HEAD --results "${chart2:0:7}=fail")
check "$out" "^e2e story suite red on main, advisory: fix(chart): the culprit" "stories-red: the final title names the advisory story suite and the culprit"
nocheck "$out" "^e2e regression on main: " "stories-red: the final title is not the quickstart one"
out=$(b --green "$green" --head HEAD --open-issue 42)
check "$out" "main is red again" "quickstart failure: the comment still says main is red"
: >"$fx/calls"
rm -f "$fx/dispatched-flag"
out=$(RUNS=runs2.json GH_REPO=x/y bis --head HEAD)
check "$out" "baseline $head" "quickstart failure: the baseline is the newest green run"
nocheck "$(cat "$fx/calls")" "stories=true" "quickstart failure: no stories input"

[[ $fail -eq 0 ]] && echo "e2e-bisect tests passed"
exit "$fail"
