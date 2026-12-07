#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
#
# Offline tests of hack/blob-size-check.sh on a scratch repository: a commit of the range that adds a
# blob over the limit fails the check, also when a later commit removes the file again; blobs at the
# limit, and big blobs that are already on the base, pass; a range that git cannot read fails closed.

# Needs bash 5 (ADR 0090); keep this line above any bash 4+ syntax.
[ "${BASH_VERSINFO:-0}" -ge 5 ] || { echo "Koinon's scripts need bash 5 or newer (this is $BASH_VERSION); on macOS: brew install bash" >&2; exit 2; }

set -uo pipefail

repo=$(cd "$(dirname "$0")/.." && pwd)
script=$repo/hack/blob-size-check.sh
tmp=$(mktemp -d "${TMPDIR:-/tmp}/blob-size-check-test.XXXXXX") || exit 1
trap 'rm -rf "$tmp"' EXIT

export GIT_CONFIG_GLOBAL=/dev/null GIT_CONFIG_SYSTEM=/dev/null
export GIT_AUTHOR_NAME=Tester GIT_AUTHOR_EMAIL=tester@example.invalid
export GIT_COMMITTER_NAME=Tester GIT_COMMITTER_EMAIL=tester@example.invalid
unset KOINON_MAX_BLOB_MIB

git init -q -b main "$tmp/r" || exit 1
cd "$tmp/r" || exit 1
git commit -q --allow-empty -m "chore: base"

mib=$((1024 * 1024))
fail=0
# put <path> <bytes>: commit a file of that size (zeros compress well, so the repository stays small)
# A failed fixture stops the whole test: otherwise an "expect 0" case would pass without a commit to check.
put() { { head -c "$2" /dev/zero >"$1" && git add "$1" && git commit -q -m "chore: add $1"; } || { echo "FAIL fixture: put $1 $2"; exit 1; }; }
# expect <name> <exit> <base> [env...]: run the check over <base>..HEAD and compare the exit code
expect() {
	local name=$1 want=$2 base=$3 out rc
	shift 3
	out=$(env "$@" "$script" "$base" HEAD 2>&1)
	rc=$?
	if [[ $rc -eq $want ]]; then echo "ok   $name"; else echo "FAIL $name: exit $rc, want $want"; echo "$out"; fail=1; fi
	last=$out
}

base=$(git rev-parse HEAD)
put at-limit.bin $((5 * mib))
expect "a blob of exactly 5 MiB passes" 0 "$base"

base=$(git rev-parse HEAD)
put over.bin $((5 * mib + 1))
expect "a blob one byte over 5 MiB fails" 1 "$base"
[[ $last == *over.bin* ]] || { echo "FAIL the refusal names the path: $last"; fail=1; }
[[ $last == *"$((5 * mib + 1)) bytes"* ]] || { echo "FAIL the refusal gives the size in bytes: $last"; fail=1; }

# over.bin stays in the tree: a range that starts after it and changes another file passes.
onbase=$(git rev-parse HEAD)
put unrelated.txt 10
expect "a big blob already on the base passes" 0 "$onbase"

git rm -q over.bin && git commit -q -m "chore: remove over.bin"
expect "a big blob that a later commit removes still fails" 1 "$base"

base=$(git rev-parse HEAD)
put small.bin $((2 * mib))
expect "KOINON_MAX_BLOB_MIB lowers the limit" 1 "$base" KOINON_MAX_BLOB_MIB=1
expect "KOINON_MAX_BLOB_MIB that is not a number is misuse" 2 "$base" KOINON_MAX_BLOB_MIB=five

expect "an unknown revision fails closed" 2 no-such-rev
out=$("$script" 2>&1); rc=$?
if [[ $rc -eq 2 ]]; then echo "ok   misuse exits 2"; else echo "FAIL misuse: exit $rc, want 2"; echo "$out"; fail=1; fi

[[ $fail -eq 0 ]] && echo "blob-size-check tests passed"
exit "$fail"
