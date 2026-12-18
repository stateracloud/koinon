#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
#
# The merge queue (#225) builds a commit that belongs to no pull request and waits for every
# required check on it. A workflow that produces a required context but does not listen to
# `merge_group` leaves that check absent, and the queue entry waits until it times out. This test
# keeps the workflows that produce a required context (hack/ci-required.txt) subscribed, and keeps
# the jobs that read pull request data from running on a queue build.

# The check commands are single-quoted on purpose: bash -c expands $1 and $2 itself.
# shellcheck disable=SC2016

# Needs bash 5 (ADR 0090); keep this line above any bash 4+ syntax.
[ "${BASH_VERSINFO:-0}" -ge 5 ] || { echo "Koinon's scripts need bash 5 or newer (this is $BASH_VERSION); on macOS: brew install bash" >&2; exit 2; }
set -uo pipefail
repo=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
wfdir=${1:-$repo/.github/workflows}

pass=0 fail=0
check() { local d=$1; shift; if "$@" >/dev/null 2>&1; then echo "ok: $d"; pass=$((pass + 1)); else echo "FAIL: $d" >&2; fail=$((fail + 1)); fi; }
# The workflows that produce a required context: ci.yml (the jobs), and the external ones named in the
# header of hack/ci-required.txt. That they listen to merge_group at all is checked by hack/ci-required-test.sh;
# here the trigger must also ask for checks_requested only.
while IFS= read -r wf; do
	# shellcheck disable=SC2016
	check "$wf asks for checks_requested only" awk '/^  merge_group:/ { getline; if ($0 ~ /types: \[checks_requested\]/) ok = 1 } END { exit !ok }' "$wfdir/$wf"
done < <({ echo ci.yml; sed -n -E 's@^#[[:space:]]+[^[:space:]].*[[:space:]]\.github/workflows/([A-Za-z0-9_.-]+\.yml)[[:space:]]*$@\1@p' "$repo/hack/ci-required.txt"; } | sort -u)
# The jobs that are not part of a queue build stay off it: they read a pull request or push to main.
# shellcheck disable=SC2016
check "claims.yml: release does not run on merge_group" bash -c '
	! awk "/^  release:/ { j = 1 } /^  claim:/ { j = 0 } j && /merge_group/ { bad = 1 } END { exit !bad }" "$1"' _ "$wfdir/claims.yml"
check "claims.yml: the claim job reports on merge_group" grep -Eq "if: github.event_name == 'merge_group' \|\|" "$wfdir/claims.yml"
# shellcheck disable=SC2016
check "claims.yml: on merge_group the claim job runs check-pr for the queued PR from the base sha" bash -c '
	grep -q "ref: \${{ github.event.merge_group.base_sha }}" "$1" && grep -q "gh-readonly-queue/\*/pr-" "$1" &&
	awk "/event_name == .merge_group.$/ { g = 1 } g && /claim.sh check-pr/ { ok = 1 } END { exit !ok }" "$1"' _ "$wfdir/claims.yml"
# On pull_request the claim job runs the base branch tip (base.ref), never the base sha recorded at the
# PR's last push, which can be many commits behind main.
# shellcheck disable=SC2016
check "claims.yml: on pull_request the claim job checks out the base branch tip" bash -c '
	grep -q "ref: \${{ github.event.pull_request.base.ref }}" "$1" && ! grep -q "pull_request.base.sha }}" "$1"' _ "$wfdir/claims.yml"
# #444, ADR 0105: the queue commit runs the quickstart itself (decide answers needed), and `e2e result` looks nothing
# up: no PR head, no queue ref, no `e2e-lab` status, no dispatched run, no bootstrap shim (#452).
# shellcheck disable=SC2016
check "e2e-kind.yml: e2e result does not look up the queued PR head or any other run" bash -c '
	! grep -Eq "headRefOid|e2e-queue-head|e2e-gate|e2e-rerun|BOOTSTRAP SHIM" "$1"' _ "$wfdir/e2e-kind.yml"
check "e2e-kind.yml: result keeps no write or status permission" bash -c '
	! awk "/^  result:/ { j = 1; next } j && /^  [a-z]/ { j = 0 } j && /(actions: write|statuses: read|pull-requests: )/ { bad = 1 } END { exit !bad }" "$1"' _ "$wfdir/e2e-kind.yml"
check "e2e-kind.yml: decide has no required output" bash -c '! grep -q "outputs.required" "$1"' _ "$wfdir/e2e-kind.yml"
check "e2e-kind.yml: decide reads the queue ref and the head repo (label and fork cases)" bash -c '
	grep -q "QUEUE_REF:" "$1" && grep -q "HEAD_REPO:" "$1" && grep -q "pull-requests: read" "$1"' _ "$wfdir/e2e-kind.yml"
check "the deleted e2e evidence helpers are gone" bash -c '
	cd "$1"; for f in hack/e2e-gate.sh hack/e2e-rerun-result.sh hack/e2e-label.sh hack/e2e-queue-head.sh .github/workflows/e2e-label.yml; do [ ! -e "$f" ] || exit 1; done' _ "$repo"
# The route guard (ADR 0105) looks at pushes to main only; it must never become a required or queue-time job.
check "route-guard.yml: push to main only" bash -c '
	f="$1/route-guard.yml"; grep -q "^  push:" "$f" && ! grep -Eq "^  (pull_request|pull_request_target|merge_group|workflow_dispatch|schedule):" "$f"' _ "$wfdir"
# shellcheck disable=SC2016
check "e2e-kind.yml: the quickstart job is not limited to pull requests and pushes" bash -c '
	! awk "/^  quickstart:/ { j = 1 } /^  result:/ { j = 0 } j && /^    if:.*event_name/ { bad = 1 } END { exit !bad }" "$1"' _ "$wfdir/e2e-kind.yml"
# shellcheck disable=SC2016
check "e2e-kind.yml: a queue build is never cancelled" bash -c '
	grep -q "cancel-in-progress: \${{ github.event_name == .pull_request. && (github.event.action != .labeled. || github.event.label.name == .e2e.) }}" "$1"' _ "$wfdir/e2e-kind.yml"

# Every required name reports on a queue build. Only a workflow without a `merge_group` trigger makes the entry wait
# for the 60-minute timeout; a job skipped by its `if:` reports a skipped (green) check that tests nothing, which is
# also wrong for a required name, so (b) and (c) catch that. For every name in hack/ci-required.txt (not the advisory ones):
# find the job that produces it (its `name:`), then check (a) the workflow listens to
# `merge_group`, (b) the job's `if:` is not false on merge_group, (c) every job it `needs:` passes (b) too, unless
# the job runs under always()/!cancelled(). The `if:` forms are a small table (event_name compares, the draft flag,
# always(), !cancelled(), outputs and results of other jobs); an unknown form fails the test, so teach it the new form.
mg_eval() { # mg_eval <workflow dir> <name> -> prints "ok <workflow>/<job>", "FAIL <reason>" or "MISSING <reason>"
	python3 -I - "$1" "$2" <<'PY'
import os, re, sys
wfdir, want = sys.argv[1], sys.argv[2]
# The event the `if:` is evaluated for (default: a queue build) and the value of the `changes` output github_pr.
EV = os.environ.get("MG_EVENT", "merge_group")
GHPR = os.environ.get("MG_GITHUB_PR", "")

def parse(path):
    """-> (listens_merge_group, {job_id: {"name","if","needs"}}) from the workflow text, line based."""
    lines = open(path).read().split("\n")
    mg, jobs, cur, in_jobs, in_on = False, {}, None, False, False
    i = 0
    while i < len(lines):
        l = lines[i]
        if re.match(r"^on:", l):
            in_on = True
        elif re.match(r"^[A-Za-z_-]+:", l):
            in_on = False
            in_jobs = l.startswith("jobs:")
        if in_on and re.match(r"^  merge_group:", l):
            mg = True
        if in_jobs:
            m = re.match(r"^  ([A-Za-z0-9_-]+):\s*$", l)
            if m:
                cur = {"name": m.group(1), "if": "", "needs": []}
                jobs[m.group(1)] = cur
            elif cur is not None:
                m = re.match(r"^    name:\s*(.*?)\s*$", l)
                if m:
                    cur["name"] = m.group(1).strip("\"'")
                m = re.match(r"^    if:\s*(.*?)\s*$", l)
                if m:
                    v = m.group(1)
                    if v in (">-", ">", "|", "|-"):
                        parts = []
                        while i + 1 < len(lines) and re.match(r"^      \S", lines[i + 1]):
                            i += 1
                            parts.append(lines[i].strip())
                        v = " ".join(parts)
                    cur["if"] = v
                m = re.match(r"^    needs:\s*(.*?)\s*$", l)
                if m:
                    v = m.group(1)
                    if v:
                        cur["needs"] = [x.strip() for x in v.strip("[]").split(",") if x.strip()]
                    else:
                        while i + 1 < len(lines) and re.match(r"^      - ", lines[i + 1]):
                            i += 1
                            cur["needs"].append(lines[i].strip()[2:].strip())
        i += 1
    return mg, jobs

ATOMS = [
    (r"github\.event_name\s*==\s*'([a-z_]+)'", lambda g: g == EV),
    (r"github\.event_name\s*!=\s*'([a-z_]+)'", lambda g: g != EV),
    (r"github\.event\.pull_request\.draft", lambda: False),
    # a queue ref is gh-readonly-queue/..., never a tag; a queue build has no dispatch inputs
    (r"startsWith\(github\.ref,\s*'refs/tags/'\)", lambda: False),
    (r"inputs\.suite\s*==\s*'[a-z]+'", lambda: False),
    (r"inputs\.suite\s*!=\s*'[a-z]+'", lambda: True),
    # the literal on/off switch of a job (contributor-gate.yml, docs/maintainers/contributor-gate.md)
    (r"true\b", lambda: True),
    (r"false\b", lambda: False),
    (r"always\(\)", lambda: True),
    (r"!cancelled\(\)", lambda: True),
    (r"needs\.changes\.outputs\.github_pr\s*==\s*'true'", lambda: GHPR == "true"),
    # conditional on an upstream output or result: a skip still reports, so it counts as running
    (r"needs\.[A-Za-z0-9_-]+\.(?:outputs\.[A-Za-z0-9_-]+|result)\s*(?:==|!=)\s*'[^']*'", lambda: True),
]

def runs_on_mg(cond):
    """Evaluate an `if:` for event_name == merge_group. Unknown forms raise ValueError."""
    c = cond.strip()
    if c == "":
        return True
    m = re.fullmatch(r"\$\{\{(.*)\}\}", c, re.S)
    if m:
        c = m.group(1).strip()
    tok = re.compile(r"\s*(&&|\|\||\(|\)|!(?!=|cancelled)|" + "|".join("(?:%s)" % a for a, _ in ATOMS) + ")")
    out, pos = [], 0
    while pos < len(c):
        t = tok.match(c, pos)
        if not t:
            raise ValueError("unknown if: form near %r in %r" % (c[pos:pos + 40], cond))
        text, pos = t.group(1), t.end()
        if text == "&&":
            out.append(" and ")
        elif text == "||":
            out.append(" or ")
        elif text in ("(", ")"):
            out.append(text)
        elif text == "!":
            out.append(" not ")
        else:
            for a, fn in ATOMS:
                mm = re.fullmatch(a, text)
                if mm:
                    out.append(str(fn(*mm.groups())))
                    break
    return bool(eval("".join(out), {"__builtins__": {}}))

def keeps_reporting(jobs, jid, seen=()):
    j = jobs[jid]
    if not runs_on_mg(j["if"]):
        return "job %s: if: is false on merge_group (%s)" % (jid, j["if"])
    if re.search(r"always\(\)|!cancelled\(\)", j["if"]):
        return None
    for n in j["needs"]:
        if n not in jobs:
            return "job %s needs unknown job %s" % (jid, n)
        if n in seen:
            continue
        r = keeps_reporting(jobs, n, seen + (jid,))
        if r:
            return "job %s needs %s, which does not run on merge_group: %s" % (jid, n, r)
    return None

if os.environ.get("MG_IF_JOB"):
    # Evaluate one job's `if:` of ci.yml for MG_EVENT and MG_GITHUB_PR; other `needs.*` outputs count as true.
    _, jobs = parse(os.path.join(wfdir, "ci.yml"))
    print(runs_on_mg(jobs[os.environ["MG_IF_JOB"]]["if"]))
    sys.exit(0)
found = []
for f in sorted(os.listdir(wfdir)):
    if not f.endswith(".yml"):
        continue
    mg, jobs = parse(os.path.join(wfdir, f))
    for jid, j in jobs.items():
        if j["name"] == want:
            found.append((f, mg, jobs, jid))
if not found:
    print("MISSING no workflow job is named %r" % want)
    sys.exit(0)
for f, mg, jobs, jid in found:
    if not mg:
        print("FAIL %s does not listen to merge_group" % f)
        sys.exit(0)
    try:
        r = keeps_reporting(jobs, jid)
    except ValueError as e:
        print("FAIL %s: %s" % (f, e))
        sys.exit(0)
    if r:
        print("FAIL %s: %s" % (f, r))
        sys.exit(0)
print("ok %s/%s" % (found[0][0], found[0][3]))
PY
}
required_names=$(sed -E 's/#.*//; s/[[:space:]]+$//' "$repo/hack/ci-required.txt" | awk 'NF { if ($1 == "advisory") next; sub(/^(aggregator|external) /, ""); print }')
mg_seen=""
while IFS= read -r name; do
	[[ -n $name ]] || continue
	mg_seen+="|$name|"
	res=$(mg_eval "$wfdir" "$name" 2>&1)
	case $res in
	ok*)
		echo "ok: required '$name' reports on merge_group ($res)"
		pass=$((pass + 1))
		;;
	MISSING*)
		echo "FAIL: required '$name': $res" >&2
		fail=$((fail + 1))
		;;
	*)
		echo "FAIL: required '$name': $res" >&2
		fail=$((fail + 1))
		;;
	esac
done <<<"$required_names"
for name in gitleaks 'e2e result'; do
	if [[ $mg_seen == *"|$name|"* ]]; then
		echo "ok: '$name' is among the names checked"
		pass=$((pass + 1))
	else
		echo "FAIL: '$name' is not among the names checked" >&2
		fail=$((fail + 1))
	fi
done
# #572, #128: `harnesses` is required and does not run on a pull request; a job-level skip reports success there, and the
# queue (merge_group) and main (push) builds run it when the harness inputs changed.
harnesses_if=$(awk '/^  harnesses:/ { j = 1; next } j && /^  [a-z]/ { j = 0 } j && /^    if:/ { sub(/^    if: */, ""); print; exit }' "$wfdir/ci.yml")
check "ci.yml: harnesses is skipped on pull_request and gated on its path output otherwise" test "$harnesses_if" = "github.event_name != 'pull_request' && needs.changes.outputs.harnesses == 'true'"
check "hack/ci-required.txt: harnesses is required, not advisory" bash -c 'grep -qx "harnesses" "$1" && ! grep -q "^advisory harnesses" "$1"' _ "$repo/hack/ci-required.txt"
# `chart smoke` is required; its shards run in the queue and on main, and on a pull request only when the pull request
# changes `.github/**` (the `github_pr` output: such a pull request may merge with --break-glass and skip the queue, ADR 0135
# decision 5). A job-level skip reports success on a pull request; the queue (merge_group) runs the shards when the chart inputs changed.
shard_runs() { # shard_runs <event> <github_pr> -> True|False: does the shard job's if: run (chart inputs changed)?
	MG_IF_JOB=chart-smoke-shard MG_EVENT=$1 MG_GITHUB_PR=$2 mg_eval "$wfdir" x 2>&1
}
shard_is() { # shard_is <event> <github_pr> <want>
	local got
	got=$(shard_runs "$1" "$2")
	if [[ $got == "$3" ]]; then echo "ok: chart smoke shards on $1 (github_pr='$2') run: $3"; pass=$((pass + 1)); else echo "FAIL: chart smoke shards on $1 (github_pr='$2'): want $3, got: $got" >&2; fail=$((fail + 1)); fi
}
shard_is pull_request false False
shard_is pull_request true True
shard_is merge_group "" True
shard_is push "" True
# The route step and the aggregate, run for real: extract each `run:` block of ci.yml and execute it.
run_block() { # run_block <regex of a line before the step's run:> -> the script text of the first run: | after it
	awk -v pat="$1" '$0 ~ pat { s = 1 } s && /^        run: \|/ { r = 1; next } r { if ($0 ~ /^          / || $0 == "") print; else exit }' "$wfdir/ci.yml" | sed 's/^          //'
}
route_script=$(run_block '^      - id: route$')
agg_script=$(run_block '^  chart-smoke:$')
check "ci.yml: the route and aggregate blocks were extracted" test -n "$route_script" -a -n "$agg_script"
rt=$(mktemp -d "${TMPDIR:-/tmp}/ci-route.XXXXXX") || exit 1
g() { git -C "$rt/r" -c user.name=t -c user.email=t@t -c commit.gpgsign=false "$@"; }
mkdir "$rt/r" && g init -q -b main && : >"$rt/r/a" && g add a && g commit -qm base
g branch -q nohost # a clone with no origin/main: `git diff` fails
g update-ref refs/remotes/origin/main HEAD
g checkout -q -b plain && : >"$rt/r/b" && g add b && g commit -qm plain
g checkout -q -b gh main && mkdir "$rt/r/.github" && : >"$rt/r/.github/x" && g add .github && g commit -qm gh
route() { # route <event> <branch> -> the github_pr output
	g checkout -q "$2"
	: >"$rt/out"
	(cd "$rt/r" && EVENT_NAME=$1 BASE_REF=main GITHUB_OUTPUT="$rt/out" bash -e -c "$route_script") >/dev/null 2>&1
	sed -n 's/^github_pr=//p' "$rt/out"
}
route_is() { # route_is <description> <event> <branch> <want>
	local got
	got=$(route "$2" "$3")
	if [[ $got == "$4" ]]; then echo "ok: route: $1 -> github_pr=$4"; pass=$((pass + 1)); else echo "FAIL: route: $1: want github_pr=$4, got '$got'" >&2; fail=$((fail + 1)); fi
}
route_is "a pull request that changes .github/" pull_request gh true
route_is "a pull request that changes nothing under .github/" pull_request plain false
route_is "a merge_group build" merge_group gh false
g update-ref -d refs/remotes/origin/main
route_is "no origin/main (the diff fails): fail closed" pull_request plain true
rm -rf "$rt"
agg_is() { # agg_is <CHANGES> <SHARDS> <WANT> <EVENT_NAME> <GITHUB_PR> <want exit code>
	local rc=0
	CHANGES=$1 SHARDS=$2 WANT=$3 EVENT_NAME=$4 GITHUB_PR=$5 bash -c "$agg_script" >/dev/null 2>&1 || rc=$?
	if [[ $rc == "$6" ]]; then echo "ok: aggregate changes=$1 shards=$2 want=$3 $4 github_pr='$5': exit $6"; pass=$((pass + 1)); else echo "FAIL: aggregate changes=$1 shards=$2 want=$3 $4 github_pr='$5': want exit $6, got $rc" >&2; fail=$((fail + 1)); fi
}
agg_is failure skipped true merge_group "" 1
agg_is success skipped false pull_request false 0
agg_is success success false pull_request false 1
agg_is success skipped true pull_request false 0
agg_is success success true pull_request false 1 # shards must not run on a pull request without github_pr
agg_is success failure true pull_request false 1
agg_is success success true pull_request true 0
agg_is success skipped true pull_request true 1 # a .github/ pull request owes the run
agg_is success failure true pull_request true 1
agg_is success success true merge_group "" 0
agg_is success skipped true merge_group "" 1
agg_is success failure true merge_group "" 1
agg_is success success true push "" 0
agg_is success skipped true push "" 1
check "hack/ci-required.txt: chart smoke is required, not advisory" bash -c 'grep -qx "chart smoke" "$1" && ! grep -q "^advisory chart smoke" "$1"' _ "$repo/hack/ci-required.txt"
# `e2e result` reads `decide`; a skipped decide on a queue build would hand the gate an empty output.
decide_if=$(awk '/^  decide:/ { j = 1; next } j && /^  [a-z]/ { j = 0 } j && /^    if:/ { sub(/^    if: */, ""); print; exit }' "$wfdir/e2e-kind.yml")
check "e2e-kind.yml: decide's if: is true on merge_group" test "$decide_if" = "(github.event_name != 'pull_request' || (!github.event.pull_request.draft && (github.event.action != 'labeled' || github.event.label.name == 'e2e'))) && !(github.event_name == 'push' && startsWith(github.ref, 'refs/tags/')) && inputs.suite != 'drill'"
check "e2e-kind.yml: the advisory drill job is continue-on-error and runs only on schedule, release tags (rc and final) and a drill dispatch" bash -c '
	awk "/^  drill:/ { j = 1; next } j && /^  [a-z]/ { j = 0 } j && /^    continue-on-error: true/ { c = 1 } j && /event_name == .schedule./ { s = 1 } j && /refs\/tags\// { t = 1 } j && /inputs.suite == .drill./ { d = 1 } END { exit !(c && s && t && d) }" "$1"' _ "$wfdir/e2e-kind.yml"
check "e2e-kind.yml: result is skipped on a release tag push (rc or final) and a drill dispatch" bash -c '
	awk "/^  result:/ { j = 1; next } j && /^  [a-z]/ { j = 0 } j && /^    if: always\(\).*refs\/tags\/.*suite != .drill./ { ok = 1 } END { exit !ok }" "$1"' _ "$wfdir/e2e-kind.yml"
check "e2e-kind.yml: result runs under always()" bash -c 'awk "/^  result:/ { j = 1; next } j && /^  [a-z]/ { j = 0 } j && /^    if: always\(\)/ { ok = 1 } END { exit !ok }" "$1"' _ "$wfdir/e2e-kind.yml"
# The checker itself: a workflow without merge_group, an upstream gated on pull_request, and an unknown form are caught.
mgtmp=$(mktemp -d "${TMPDIR:-/tmp}/ci-mg-eval.XXXXXX") || exit 1
mkdir "$mgtmp/one" "$mgtmp/two"
printf 'name: a\non:\n  pull_request:\njobs:\n  x:\n    name: probe\n' >"$mgtmp/one/a.yml"
cat >"$mgtmp/two/b.yml" <<'YML'
name: b
on:
  merge_group:
jobs:
  up:
    name: up
    if: github.event_name == 'pull_request'
  probe:
    name: probe
    needs: up
  safe:
    name: safe
    needs: up
    if: always()
  weird:
    name: weird
    if: contains(github.ref, 'x')
YML
eval_is() { # eval_is <description> <dir> <job> <expected prefix>
	local got
	got=$(mg_eval "$2" "$3")
	if [[ $got == "$4"* ]]; then echo "ok: $1"; pass=$((pass + 1)); else echo "FAIL: $1 (got: $got)" >&2; fail=$((fail + 1)); fi
}
eval_is "eval: a workflow without merge_group is caught" "$mgtmp/one" probe "FAIL a.yml does not listen"
eval_is "eval: an upstream job gated on pull_request is caught" "$mgtmp/two" probe "FAIL b.yml: job probe needs up"
eval_is "eval: always() keeps a job reporting" "$mgtmp/two" safe "ok b.yml/safe"
eval_is "eval: an unknown if: form fails closed" "$mgtmp/two" weird "FAIL b.yml: unknown if: form"
rm -rf "$mgtmp"

echo "$pass passed, $fail failed"
exit $((fail > 0))
