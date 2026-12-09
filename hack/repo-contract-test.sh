#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
#
# Offline contract test: the entry points that CI, hack/preflight.sh and contributors on kind call by name
# stay in place. Fails when a make target goes away, or when hack/go-test.sh (or its Go form, `go tool
# gates go-test`) stops honouring the environment variables its callers set. Nothing here needs a
# cluster, Docker or the network.

# Needs bash 5 (ADR 0090); keep this line above any bash 4+ syntax.
[ "${BASH_VERSINFO:-0}" -ge 5 ] || { echo "Koinon's scripts need bash 5 or newer (this is $BASH_VERSION); on macOS: brew install bash" >&2; exit 2; }

set -euo pipefail
root="$(cd "$(dirname "$0")/.." && pwd)"
cd "$root"

fail=0
ok() { echo "ok: $1"; }
bad() { echo "FAIL: $1" >&2; fail=1; }

# 1. make targets, as `make -n` sees them (a target without a recipe or a rule is an error).
for t in test-go test-go-suite test-admission test-chart-smoke chart-check e2e-commands-check; do
	if grep -qE "^${t}:" Makefile; then ok "make target $t"; else bad "Makefile has no target $t"; fi
	if make -n -s "$t" SUITE=./internal/x >/dev/null 2>&1; then ok "make -n $t"; else bad "make -n $t fails"; fi
done

# 2. hack/go-test.sh reads these variables.
for v in KOINON_RC_FILE REPORT_DIR PROCS; do
	if grep -qE "\\$\{$v(:-|\})" hack/go-test.sh; then ok "hack/go-test.sh honours $v"; else bad "hack/go-test.sh no longer reads $v"; fi
done

# 3. KOINON_RC_FILE is written on exit even when the run does no work. --list cannot be used for this:
# it exits before the EXIT trap is set, so it never writes the file. A package that does not exist makes
# `go list` fail before any test starts, and that exit still goes through the trap.
tmp=$(mktemp -d "${TMPDIR:-/tmp}/rc.XXXXXX")
trap 'rm -rf "$tmp"' EXIT
export KOINON_GO_SLOTS_DIR=$tmp/slots KOINON_DOCKER=koinon-no-such-docker
REPORT_DIR=$tmp/reports KOINON_RC_FILE=$tmp/rc bash hack/go-test.sh ./internal/contract-missing-package >/dev/null 2>&1 || true
if [[ -s $tmp/rc && $(<"$tmp/rc") =~ ^[0-9]+$ ]]; then ok "hack/go-test.sh writes the status file on exit"; else bad "hack/go-test.sh does not write KOINON_RC_FILE on exit"; fi
# The Go form that make and CI run (go tool gates go-test, #1687) writes it too.
rm -f "$tmp/rc"
REPORT_DIR=$tmp/reports KOINON_RC_FILE=$tmp/rc go tool gates go-test ./internal/contract-missing-package >/dev/null 2>&1 || true
if [[ -s $tmp/rc && $(<"$tmp/rc") =~ ^[0-9]+$ ]]; then ok "go tool gates go-test writes the status file on exit"; else bad "go tool gates go-test does not write KOINON_RC_FILE on exit"; fi

# (#846) The maintainer scripts are labelled and name no org: hack/README.md lists them, each carries the
# label in its header, and the repository and board come from hack/repo-lib.sh alone.
# shellcheck disable=SC2016 # backticks are Markdown, not a command
listed=$(sed -n 's/^| `\([^`]*\.sh\)` |.*/\1/p' hack/README.md | sort)
labelled=$(cd hack && grep -rl --include='*.sh' -m1 '^# Maintainer script (hack/README.md): ' . | sed 's|^\./||' | sort)
[[ -n $listed ]] || bad "hack/README.md lists no maintainer scripts"
if [[ $listed == "$labelled" ]]; then ok "hack/README.md lists exactly the labelled maintainer scripts"; else
	bad "hack/README.md and the 'Maintainer script' headers disagree: $(diff <(echo "$listed") <(echo "$labelled") | grep '^[<>]' | tr '\n' ' ')"
fi
org_ok=1
for s in $listed; do
	sed -n '1,8p' "hack/$s" | grep -q '^# Maintainer script (hack/README.md): ' || { bad "hack/$s: the label is not in its header"; org_ok=0; }
	# Comment lines (indented ones too) may name the org; code may not.
	if grep -n 'stateracloud' "hack/$s" | grep -vE '^[0-9]+:[[:space:]]*#' >/dev/null; then bad "hack/$s names the org in code; use hack/repo-lib.sh"; org_ok=0; fi
done
[[ $org_ok == 0 ]] || ok "maintainer scripts carry the label and name no org outside comments"

# shellcheck source=hack/repo-lib.sh
(
	source hack/repo-lib.sh
	unset KOINON_REPO GH_REPO KOINON_UPSTREAM KOINON_BOARD KOINON_BOARD_OWNER
	up=$(sed -n 's|^module github\.com/||p' go.mod)
	chk() { if [[ $2 == "$3" ]]; then ok "repo-lib: $1"; else bad "repo-lib: $1 (got '$2', want '$3')"; fi; }
	chk "upstream from go.mod" "$(koinon_upstream)" "$up"
	chk "https remote" "$(koinon_github_slug https://github.com/someone/koinon.git)" someone/koinon
	chk "scp remote" "$(koinon_github_slug git@github.com:someone/koinon.git)" someone/koinon
	chk "ssh remote" "$(koinon_github_slug ssh://git@github.com/someone/koinon)" someone/koinon
	chk "proxy remote is not GitHub" "$(koinon_github_slug http://127.0.0.1:1234/git/someone/koinon)" ""
	chk "fork repo" "$(KOINON_REPO=someone/koinon koinon_repo)" someone/koinon
	chk "GH_REPO" "$(GH_REPO=other/koinon koinon_repo)" other/koinon
	chk "fork has no board" "$(KOINON_REPO=someone/koinon koinon_board)" ""
	chk "upstream board" "$(KOINON_REPO=$up koinon_board)" "${up%%/*} 1"
	chk "fork board override" "$(KOINON_REPO=someone/koinon KOINON_BOARD=3 koinon_board)" "someone 3"
	chk "board owner override" "$(KOINON_REPO=$up KOINON_BOARD_OWNER=acme koinon_board)" "acme 1"
	chk "board none" "$(KOINON_REPO=$up KOINON_BOARD=none koinon_board)" ""
	g=$(mktemp -d "${TMPDIR:-/tmp}/rc-remote.XXXXXX")
	trap 'rm -rf "$g"' EXIT
	# The caller's git config (url.*.insteadOf in a proxied sandbox) must not rewrite the test remotes.
	export GIT_CONFIG_GLOBAL=/dev/null GIT_CONFIG_NOSYSTEM=1
	git -C "$g" init -q
	git -C "$g" remote add origin http://proxy.invalid/git/acme/koinon
	git -C "$g" remote add fork https://github.com/forker/koinon.git
	chk "any other GitHub remote after a non-GitHub origin" "$(cd "$g" && koinon_repo)" forker/koinon
	git -C "$g" remote remove fork
	git -C "$g" remote set-url origin https://github.com/someone/koinon.git
	chk "origin remote" "$(cd "$g" && koinon_repo)" someone/koinon
	git -C "$g" remote add upstream git@github.com:acme/koinon.git
	chk "upstream remote before origin" "$(cd "$g" && koinon_repo)" acme/koinon
	git -C "$g" config remote.origin.gh-resolved base
	chk "gh repo set-default wins" "$(cd "$g" && koinon_repo)" someone/koinon
	git -C "$g" config remote.origin.gh-resolved other/koinon
	chk "gh repo set-default to another repository" "$(cd "$g" && koinon_repo)" other/koinon
	chk "KOINON_REPO sets GH_REPO" "$(KOINON_REPO=someone/koinon GH_REPO=x/y; koinon_use_repo; echo "$GH_REPO")" someone/koinon
	chk "no KOINON_REPO keeps GH_REPO" "$(GH_REPO=x/y; koinon_use_repo; echo "$GH_REPO")" x/y
	if (KOINON_BOARD=x koinon_board 2>/dev/null); then bad "repo-lib: a bad KOINON_BOARD is refused"; else ok "repo-lib: a bad KOINON_BOARD is refused"; fi
	exit "$fail"
) || fail=1

# 5. `make hooks` (CONTRIBUTING.md) sets core.hooksPath=hack/githooks when it is not set, and keeps a value
# that is already there (a personal or a maintainer's hooks path), with exit 0 and a message that names it.
(
	hk=$(mktemp -d "${TMPDIR:-/tmp}/repo-contract-hooks.XXXXXX") || exit 1
	trap 'rm -rf "$hk"' EXIT
	# no_user_git <cmd...>: runs a command without the caller's global and system git config.
	no_user_git() { GIT_CONFIG_GLOBAL=/dev/null GIT_CONFIG_SYSTEM=/dev/null "$@"; }
	no_user_git git init -q "$hk/r" || exit 1
	cp Makefile "$hk/r/"
	out=$(no_user_git make -s -C "$hk/r" hooks 2>&1) || { bad "make hooks fails in a fresh clone: $out"; exit 1; }
	if [[ $(no_user_git git -C "$hk/r" config --get core.hooksPath) == hack/githooks ]]; then ok "make hooks sets core.hooksPath"; else bad "make hooks does not set core.hooksPath=hack/githooks"; fi
	no_user_git git -C "$hk/r" config core.hooksPath /some/personal/hooks
	if out=$(no_user_git make -s -C "$hk/r" hooks 2>&1); then ok "make hooks exits 0 when core.hooksPath is set"; else bad "make hooks fails when core.hooksPath is set: $out"; fi
	if [[ $(no_user_git git -C "$hk/r" config --get core.hooksPath) == /some/personal/hooks ]]; then ok "make hooks keeps another core.hooksPath"; else bad "make hooks overwrote another core.hooksPath"; fi
	if [[ $out == *"/some/personal/hooks"* ]]; then ok "make hooks names the value it keeps"; else bad "make hooks does not name the value it keeps: $out"; fi
	if [[ $out == *"does not run the repository's gitleaks hook"* && $out == *"calls only .git/hooks/pre-push"* ]]; then ok "make hooks says what keeping the value costs"; else bad "make hooks does not say that gitleaks does not run, or that the repository's hook calls only .git/hooks/pre-push: $out"; fi
	exit "$fail"
) || fail=1

if [[ $fail -ne 0 ]]; then exit 1; fi
echo "repo contract ok"
