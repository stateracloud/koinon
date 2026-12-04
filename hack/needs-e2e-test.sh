#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
#
# Tests hack/needs-e2e.sh with fixture path lists, and checks that every hack/ script
# test/e2e/run.sh calls is covered by the rule.

# Needs bash 5 (ADR 0090); keep this line above any bash 4+ syntax.
[ "${BASH_VERSINFO:-0}" -ge 5 ] || { echo "Koinon's scripts need bash 5 or newer (this is $BASH_VERSION); on macOS: brew install bash" >&2; exit 2; }

set -euo pipefail
cd "$(dirname "$0")/.."

# First, and on its own line so set -e stops the script when mktemp fails (old issue 476).
tmp=$(mktemp -d "${TMPDIR:-/tmp}/needs-e2e-test.XXXXXX")
trap 'rm -rf "$tmp"' EXIT

fail=0
# expect <0|1> <paths, space separated>
expect() {
  local want=$1 got=0
  shift
  printf '%s\n' "$@" | hack/needs-e2e.sh --stdin >/dev/null || got=$?
  if [[ $got -ne $want ]]; then
    echo "FAIL: want exit $want, got $got for: $*" >&2
    fail=1
  fi
}

# --forced-only: just the e2e's own files.
forced() { local want=$1 got=0; shift; printf '%s\n' "$@" | hack/needs-e2e.sh --stdin --forced-only >/dev/null || got=$?; [[ $got -eq $want ]] || { echo "FAIL: --forced-only want $want got $got for: $*" >&2; fail=1; }; }
forced 0 test/e2e/run.sh
forced 0 test/e2e/kind/up.sh
forced 0 .github/workflows/e2e-kind.yml
forced 0 hack/docs-e1.sh
forced 0 test/e2e/commands/quickstart.e1
forced 0 test/e2e/commands/backup-restore.e1
forced 0 harnesses/opencode/prompt.md
forced 0 hack/versions.env
forced 0 hack/versions-env.sh
forced 0 hack/e2e-toolchain/web.Dockerfile
forced 0 hack/e2e-toolchain/Dockerfile
# The base images of the ko builds are under the ignored hack/: a change of that file alone still selects the e2e (#1579).
forced 0 hack/base-images/Dockerfile
forced 0 hack/ko-config.sh
forced 1 internal/api/server.go
forced 1 charts/koinon/values.yaml
forced 1 go.mod

# Needed.
expect 0 cmd/koinon-api/main.go
expect 0 cmd/koinon-fakemcp/main.go
expect 0 cmd/koinon-cli/main.go                   # not built by the e2e, but cmd/ is a backstop
expect 0 internal/auth/token.go                   # derived: imported by a binary
expect 0 internal/tracing/scrub/always.go          # derived: a nested package the api imports
expect 0 charts/koinon/templates/migrate-job.yaml
expect 0 internal/db/migrations/00042_x.sql
expect 0 internal/agentd/run.go
expect 0 internal/reconciler/reconcile.go
expect 0 internal/services/agents/service.go
expect 0 internal/api/server.go
expect 0 internal/execution/run.go
expect 0 internal/gateway/policy.go
# The leak guard's canary control runs in the kind e2e (leakGuardCanaryInTask, #1051): a change to the
# guard, the gateway that runs it, or the control's fixtures must start that e2e.
expect 0 internal/mcpguard/decide.go
expect 0 internal/leakguard/taint.go
expect 0 internal/mcpgateway/guard.go
expect 0 internal/sinkclass/sinkclass.go
expect 0 test/scenarios/scenarios.go
expect 0 test/fakemodel/scripts/repo-helper.yaml
expect 0 internal/ledger/ledger.go
expect 0 internal/githubtools/branch.go
expect 0 internal/tracing/export/export.go
expect 0 harnesses/opencode/Dockerfile
expect 0 test/e2e/run.sh
expect 0 test/e2e/quickstart_test.go
expect 0 test/e2e/kind/up.sh
expect 0 test/fakemodel/server.go
expect 0 .github/workflows/e2e-kind.yml
expect 0 go.mod
expect 0 go.sum
expect 0 release/versions.yaml
expect 0 hack/docs-e1.sh
expect 0 docs/guide.md internal/api/server.go    # one relevant path among others is enough

# Not needed.
expect 1 README.md
expect 1 internal/db/queries/agents.sql        # sqlc input: the generated Go is what a binary builds
expect 1 docs/design.md
expect 1 docs/adr/0075-x.md
expect 1 charts/koinon/README.md                  # Markdown inside a needed tree
expect 1 web/src/App.tsx
expect 1 web/e2e/login.spec.ts
expect 1 internal/agentd/run_test.go              # tests outside test/e2e
expect 1 internal/services/agents/service_test.go
expect 1 test/fakemodel/server_test.go
expect 0 harnesses/opencode/prompts/system.md   # harnesses' Markdown can be prompts
expect 0 Makefile
expect 0 go.work
expect 1 hack/chart-check.sh
expect 1 hack/needs-e2e.sh
expect 1 hack/paths.rules                          # the rules themselves are not an e2e input (ci-changes runs everything for them)
expect 1 .github/workflows/ci.yml
expect 1 internal/zzz-new-package/x.go            # a package no binary imports
expect 1 internal/auth/testdata/fixture.json
expect 1 web/package.json docs/x.md
expect 1 # empty change

# The binaries listed in the rule are the ones run.sh builds.
want=$(grep -hoE '\./cmd/koinon-[a-z]+' test/e2e/run.sh test/e2e/kind/images.sh | sort -u | tr '\n' ' ')
have=$(grep -E '^e2e-binary ' hack/paths.rules | grep -oE '\./cmd/koinon-[a-z]+' | sort -u | tr '\n' ' ')
[[ $want == "$have" ]] || { echo "FAIL: BINARIES in hack/paths.rules ($have) differ from images.sh ko build ($want)" >&2; fail=1; }

# Every hack/ path run.sh calls must be matched.
while IFS= read -r p; do
  [[ -f $p ]] || continue
  expect 0 "$p"
done < <(grep -hv '^ *#' test/e2e/run.sh test/e2e/kind/images.sh | grep -oE 'hack/[A-Za-z0-9_.-]+\.sh' | sort -u)

# old issue 565: every file the jobs that run the e2e (the `quickstart` job of e2e-kind.yml, not decide, result
# or bisect, which are about whether to run) read, and every file under hack/e2e-toolchain/, is an
# input: a kind, ko or helm bump must run the e2e.
while IFS= read -r p; do
  [[ -f $p ]] || continue
  expect 0 "$p"
done < <(awk '/^  quickstart:/ {on=1; next} /^  [a-z][a-z-]*:/ {on=0} on' .github/workflows/e2e-kind.yml |
  grep -v '^ *#' | grep -oE 'hack/[A-Za-z0-9_.-]+\.(sh|env)' | sort -u)
for p in hack/versions.env hack/e2e-toolchain/*; do expect 0 "$p"; done

# Against git, in a scratch module shaped like the repository: the six binaries and the driver.
g() { git -C "$tmp" -c user.name=t -c user.email=t@example.invalid "$@"; }
git -C "$tmp" init -q -b main
printf 'module example.invalid/m\n\ngo 1.21\n' >"$tmp/go.mod"
while read -r b; do
  mkdir -p "$tmp/cmd/$b"
  printf 'package main\n\nfunc main() {}\n' >"$tmp/cmd/$b/main.go"
done < <(grep -E '^e2e-binary ' hack/paths.rules | grep -oE 'koinon-[a-z]+')
mkdir -p "$tmp/test/e2e" "$tmp/charts/k/templates" "$tmp/docs"
printf 'package e2e\n' >"$tmp/test/e2e/e2e.go"
echo a >"$tmp/charts/k/templates/job.yaml"
g add -A && g commit -q -m base
needs() { (cd "$tmp" && "$OLDPWD/hack/needs-e2e.sh" "$1" >/dev/null 2>&1); }

echo x >"$tmp/docs/a.md"
g add -A && g commit -q -m doc
if needs HEAD~1; then echo "FAIL: doc-only diff needs e2e" >&2; fail=1; fi
echo x >"$tmp/charts/m.yaml"
g add -A && g commit -q -m chart
needs HEAD~2 || { echo "FAIL: chart diff does not need e2e" >&2; fail=1; }

# A rename out of a needed tree counts: the old path is a change too.
g mv charts/k/templates/job.yaml docs/job.yaml && g commit -q -m rename
needs HEAD~1 || { echo "FAIL: moving a chart template to docs/ does not need e2e" >&2; fail=1; }

# A path with a non-ASCII name is matched as it is (git quotes it by default, which no rule or package dir matches).
printf 'package main\n' >"$tmp/cmd/koinon-api/é.go"
g add -A && g commit -q -m non-ascii
needs HEAD~1 || { echo "FAIL: a new cmd/koinon-api/é.go does not need e2e" >&2; fail=1; }

# Fail closed: a broken build graph (a renamed binary directory) exits 2, not 1.
g mv cmd/koinon-api cmd/koinon-apiserver && g commit -q -m rename-binary
rc=0
(cd "$tmp" && "$OLDPWD/hack/needs-e2e.sh" HEAD~1 >/dev/null 2>&1) || rc=$?
[[ $rc -eq 2 ]] || { echo "FAIL: broken go list exited $rc, want 2" >&2; fail=1; }

# Run as e2e-kind.yml's decide job does: the scripts copied alone into a temp dir. With paths-lib.sh and
# paths.rules the answers are right; without them the exit code must be one e2e-decide.sh turns into "run
# the e2e" (>= 2), never 1 ("not needed").
cp_dir="$tmp/copy"
mkdir "$cp_dir"
cp hack/needs-e2e.sh hack/paths-lib.sh hack/paths.rules "$cp_dir/"
got=0
printf '%s\n' cmd/koinon-api/main.go | "$cp_dir/needs-e2e.sh" --stdin >/dev/null || got=$?
[[ $got -eq 0 ]] || { echo "FAIL: copied script with its files: want 0 for a binary change, got $got" >&2; fail=1; }
got=0
printf '%s\n' docs/dev/ci.md | "$cp_dir/needs-e2e.sh" --stdin >/dev/null 2>&1 || got=$?
[[ $got -eq 1 ]] || { echo "FAIL: copied script with its files: want 1 for a docs change, got $got" >&2; fail=1; }
rm "$cp_dir/paths-lib.sh" "$cp_dir/paths.rules"
got=0
printf '%s\n' cmd/koinon-api/main.go | "$cp_dir/needs-e2e.sh" --stdin >/dev/null 2>&1 || got=$?
[[ $got -ge 2 ]] || { echo "FAIL: copied script without paths-lib.sh exited $got, want >= 2 (e2e-decide.sh runs the e2e)" >&2; fail=1; }

# The decide step of e2e-kind.yml, taken from the workflow text and run as the workflow runs it (bash -eo
# pipefail): a pull request and a merge group build and run the BASE's hack/cmd/changes with --root on the
# base's files, never the PR's; a push runs the checkout's. A base without the tool fails the step (the job turns
# red; it never decides "not needed"). The fixture tool prints which copy it is and the rules it was pointed at.
step=$(awk '/name: Does this run need the e2e\?/ {f = 1} f && /run: \|/ {r = 1; next} r && /^$/ {exit} r {sub(/^          /, ""); print}' .github/workflows/e2e-kind.yml)
[[ $step == *'e2e-decide'* ]] || { echo "FAIL: the decide step's script was not found in e2e-kind.yml" >&2; fail=1; }
tool() { # <dir> <name>: a stand-in hack/cmd/changes and rules file that say which copy they are
  mkdir -p "$1/hack/cmd/changes"
  printf 'module example.invalid/m\n\ngo 1.21\n' >"$1/go.mod"
  : >"$1/go.sum"
  printf '%s\n' "$2 rules" >"$1/hack/paths.rules"
  printf '%s\n' 'package main' 'import ("fmt"; "os"; "path/filepath"; "strings")' \
    'func main() { b, _ := os.ReadFile(filepath.Join(os.Args[2], "hack", "paths.rules")); fmt.Printf("tool=%s rules=%s args=%s\n", '"\"$2\""', strings.TrimSpace(string(b)), strings.Join(os.Args[3:], " ")) }' \
    >"$1/hack/cmd/changes/main.go"
}
d="$tmp/decide"
mkdir -p "$d"
git -C "$d" init -q -b main
tool "$d" base
git -C "$d" add -A
git -C "$d" -c user.name=t -c user.email=t@example.invalid commit -q -m base
base_sha=$(git -C "$d" rev-parse HEAD)
git -C "$d" update-ref refs/remotes/origin/main HEAD
tool "$d" pr
git -C "$d" -c user.name=t -c user.email=t@example.invalid commit -q -am pr
decide_step() { # <event> [VAR=value...]: prints the step's output; the exit code is the step's
  local ev=$1 rt rc=0
  shift
  rt=$(mktemp -d "$tmp/rt.XXXXXX")
  (cd "$d" && env RUNNER_TEMP="$rt" EVENT="$ev" "$@" bash -eo pipefail -c "$step" 2>&1) || rc=$?
  rm -rf "$rt"
  return "$rc"
}
for c in "pull_request BASE=main" "merge_group MG_BASE=$base_sha"; do
  read -ra cv <<<"$c"
  out=$(decide_step "${cv[@]}") || { echo "FAIL: decide step (${cv[0]}) failed: $out" >&2; fail=1; }
  if grep -qx 'tool=base rules=base rules args=e2e-decide' <<<"$out"; then echo "ok: decide (${cv[0]}) runs the base's tool on the base's rules"; else echo "FAIL: decide (${cv[0]}) did not run the base's tool on the base's rules: $out" >&2; fail=1; fi
done
out=$(decide_step push) || { echo "FAIL: decide step (push) failed: $out" >&2; fail=1; }
if grep -qx 'tool=pr rules=pr rules args=e2e-decide' <<<"$out"; then echo "ok: decide (push) runs the checkout's tool"; else echo "FAIL: decide (push) did not run the checkout's tool: $out" >&2; fail=1; fi
git -C "$d" -c user.name=t -c user.email=t@example.invalid rm -rq hack/cmd
git -C "$d" -c user.name=t -c user.email=t@example.invalid commit -q -m "no tool"
git -C "$d" update-ref refs/remotes/origin/main HEAD
tool "$d" pr
got=0
out=$(decide_step pull_request BASE=main) || got=$?
if [[ $got -ne 0 ]]; then echo "ok: a base without the tool fails the decide step"; else echo "FAIL: a base without the tool: the decide step exited 0: $out" >&2; fail=1; fi
if [[ $out != *needed=* ]]; then echo "ok: a base without the tool decides nothing"; else echo "FAIL: a base without the tool printed a decision: $out" >&2; fail=1; fi

[[ $fail -eq 0 ]] && echo "needs-e2e tests passed"
exit "$fail"
