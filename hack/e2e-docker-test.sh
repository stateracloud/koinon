#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
#
# Tests hack/e2e-docker.sh without a real Docker or e2e: `docker` is a shim on PATH that records its
# calls and fakes the e2e run. The lock, the stale-cluster removal, the docker run flags and the
# exit status are exercised. It also checks that the toolchain image pins what the workflows pin.

# Needs bash 5 (ADR 0090); keep this line above any bash 4+ syntax.
[ "${BASH_VERSINFO:-0}" -ge 5 ] || { echo "Koinon's scripts need bash 5 or newer (this is $BASH_VERSION); on macOS: brew install bash" >&2; exit 2; }

set -euo pipefail

repo=$(cd "$(dirname "$0")/.." && pwd)
tmp=$(mktemp -d "${TMPDIR:-/tmp}/e2e-docker-test.XXXXXX")
trap 'kill $(jobs -p) 2>/dev/null || true; [[ -n ${KEEP_TMP:-} ]] || rm -rf "$tmp"' EXIT
mkdir -p "$tmp/bin"
export FAKE_LOG="$tmp/docker.log" PATH="$tmp/bin:$PATH"

# A repository to test from: the files the script reads, in a fresh commit.
mkdir -p "$tmp/repo/hack"
cp "$repo/go.mod" "$tmp/repo/"
cp "$repo/hack/e2e-docker.sh" "$tmp/repo/hack/"
cp -R "$repo/hack/e2e-toolchain" "$tmp/repo/hack/"
git -C "$tmp/repo" init -q -b main
git -C "$tmp/repo" add -A
git -C "$tmp/repo" -c user.name=t -c user.email=t@example.invalid commit -q -m test

# docker: records the call; `run` fakes the e2e (writes a report, exits $FAKE_RC).
cat >"$tmp/bin/docker" <<'SH'
#!/usr/bin/env bash
echo "docker $*" >>"$FAKE_LOG"
case $1 in
image) exit 0 ;;
ps) exit 0 ;;
run)
  case "$*" in *--entrypoint*) exit 0 ;; esac # fix_owner
  for a in "$@"; do case $a in *:/out) out=${a%:/out} ;; *:/work) wsrc=${a%:/work} ;; esac; done
  echo "run src at $(git -C "$wsrc" rev-parse HEAD 2>/dev/null)" >>"$FAKE_LOG"
  echo "fake e2e ran"
  echo "| Phase | s |" >"$out/quickstart-timings.md"
  mkdir -p "$out/diagnostics"; echo x >"$out/diagnostics/pods.txt"
  if [ -n "${FAKE_EXEC_SLEEP:-}" ]; then exec sleep "$FAKE_EXEC_SLEEP"; fi
  sleep "${FAKE_SLEEP:-0}"
  exit "${FAKE_RC:-0}" ;;
*) exit 0 ;;
esac
SH
chmod +x "$tmp/bin/docker"

fail=0
check() { # <description> <command...>: passes when the command succeeds
  local d=$1
  shift
  if "$@" >/dev/null 2>&1; then echo "ok: $d"; else echo "FAIL: $d" >&2; fail=1; fi
}
# shellcheck disable=SC2329 # called through check
has() { grep -q -- "$1" "$2"; } # has <pattern> <file>

cd "$tmp/repo"
export KOINON_E2E_LOCK="$tmp/lock"

# 4. The script removes a stale cluster of its own name (we hold the lock), runs, and cleans up.
sed -i.bak 's|^ps) exit 0 ;;|ps) echo abc123; exit 0 ;;|' "$tmp/bin/docker"
: >"$FAKE_LOG"
rc=0
hack/e2e-docker.sh --out "$tmp/out4" >"$tmp/log4" 2>&1 || rc=$?
check "the run passes" test "$rc" -eq 0
check "the stale cluster was removed" has 'rm -f -v abc123' "$FAKE_LOG"
check "the run mounts /var/run/docker.sock whatever DOCKER_HOST says" has '-v /var/run/docker.sock:/var/run/docker.sock' "$FAKE_LOG"

# 4b. The e2e's exit status is the script's; results are still reported.
sed -i.bak 's|^ps) echo abc123; exit 0 ;;|ps) exit 0 ;;|' "$tmp/bin/docker"
rc=0
FAKE_RC=7 hack/e2e-docker.sh --out "$tmp/out4b" >"$tmp/log4b" 2>&1 || rc=$?
check "exit 7 passes through" test "$rc" -eq 7
check "results copied on failure" test -f "$tmp/out4b/quickstart-timings.md"
check "the run mounts a copy of the code and runs make test-e2e-kind" has 'make test-e2e-kind' "$FAKE_LOG"

# 5. With the directory lock (macOS has no flock): waits for a live owner.
rm -rf "$tmp/lock.d"
mkdir "$tmp/lock.d"
sleep 4 & holder=$!
echo "$holder" >"$tmp/lock.d/pid"
rc=0
KOINON_E2E_FORCE_MKDIR_LOCK=1 hack/e2e-docker.sh --out "$tmp/out5" >"$tmp/log5" 2>&1 || rc=$?
check "the directory lock made the run wait" has 'waiting for the e2e lock' "$tmp/log5"
check "the run ran after the owner went away" test "$rc" -eq 0
check "timings copied on success" test -f "$tmp/out5/quickstart-timings.md"
check "docker run uses host networking" has 'run .*--network host' "$FAKE_LOG"
check "the directory lock is released" test ! -d "$tmp/lock.d"

# 7. No mode flags exist: any other option is refused, exit 2. A plain run is the local e2e.
rc=0
hack/e2e-docker.sh --no-wait >"$tmp/log14" 2>&1 || rc=$?
check "an unknown option exits 2" test "$rc" -eq 2
check "... naming the option" has 'unknown argument --no-wait' "$tmp/log14"
rc=0
hack/e2e-docker.sh --dry-run >"$tmp/log15" 2>&1 || rc=$?
check "--dry-run prints the plan (git archive plus docker run)" sh -c "test $rc -eq 0 && grep -q 'git archive' '$tmp/log15'"

# 6. The toolchain image pins what hack/versions.env pins (kind, ko, helm, kubectl and their checksums).
df="$repo/hack/e2e-toolchain/Dockerfile"
# shellcheck disable=SC2329 # called through check
versions_check() { (cd "$repo" && go tool depcheck versions); } # the real tree, from its root (ADR 0118)
check "toolchain image and workflows match hack/versions.env" versions_check
check "Go matches go.mod" test "$(sed -n 's/^ARG GO_VERSION=//p' "$df")" = "$(awk '/^go /{print $2; exit}' "$repo/go.mod")"
# The web variant (old issue 358) pins what the web suite uses: a mismatch makes the run download a browser.
wdf="$repo/hack/e2e-toolchain/web.Dockerfile" pkg="$repo/web/package.json"
check "web image: Node major matches CI's setup-node" \
  test "$(sed -n 's/^ARG NODE_VERSION=\([0-9]*\)\..*/\1/p' "$wdf")" = "$(sed -n 's/^ *node-version: *//p' "$repo/.github/workflows/ci.yml" | sort -u)"
check "web image: pnpm matches web/package.json" \
  test "pnpm@$(sed -n 's/^ARG PNPM_VERSION=//p' "$wdf")" = "$(jq -r .packageManager "$pkg")"
check "web image: Playwright matches web/package.json" \
  test "$(sed -n 's/^ARG PLAYWRIGHT_VERSION=//p' "$wdf")" = "$(jq -r '.devDependencies["@playwright/test"] // .dependencies["@playwright/test"]' "$pkg")"
# shellcheck disable=SC2016 # the script is single-quoted on purpose
check "web image: Playwright matches the image tag of hack/playwright-image.env" \
  bash -c '[[ $("$1" "$2") == mcr.microsoft.com/playwright:v"$3"-*@sha256:* ]]' _ "$repo/hack/playwright-image.sh" "$repo/hack/playwright-image.env" "$(sed -n 's/^ARG PLAYWRIGHT_VERSION=//p' "$wdf")"

[[ $fail -eq 0 ]] && echo "e2e-docker tests passed"
exit "$fail"
