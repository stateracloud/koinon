#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
#
# The Substrate pin check of test/e2e/upgrade.sh: `upgrade.sh check` skips (77) when the N-1 tag pins another
# Substrate release than this build, and names the section of docs/dev/substrate-install.md that moves an install.
# The functions are read from the script itself, so this test runs what upgrade.sh runs.

# Needs bash 5 (ADR 0090); keep this line above any bash 4+ syntax.
[ "${BASH_VERSINFO:-0}" -ge 5 ] || { echo "Koinon's scripts need bash 5 or newer (this is $BASH_VERSION); on macOS: brew install bash" >&2; exit 2; }

set -euo pipefail

here=$(cd "$(dirname "$0")" && pwd)
root=$here/..
script=$root/test/e2e/upgrade.sh
tmp=$(mktemp -d "${TMPDIR:-/tmp}/upgrade-substrate-pin-test.XXXXXX") || exit 1
trap 'rm -rf "$tmp"' EXIT

fail() { echo "upgrade-substrate-pin-test: $*" >&2; exit 1; }

for fn in substrate_pin same_substrate_pin; do
	body=$(sed -n "/^$fn() {/,/^}/p" "$script")
	[[ -n $body ]] || fail "$fn is not defined in $script"
	eval "$body"
done

this=$root/internal/preflight/substratepin.go
pin=$(substrate_pin "$this")
[[ $pin =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ ]] || fail "substrate_pin read '$pin' from $this, want a release version"

# The same pin: no skip.
V=v0.0.0-test
out=$(same_substrate_pin "$pin" "$pin") || fail "the same pin must not skip, got: $out"

# Another pin: skip with 77, the two versions and the section that moves an install.
sed "s/SubstratePinnedVersion = \"$pin\"/SubstratePinnedVersion = \"v1.0.1\"/" "$this" >"$tmp/old.go"
old=$(substrate_pin "$tmp/old.go")
[[ $old == v1.0.1 ]] || fail "substrate_pin read '$old' from the N-1 file, want v1.0.1"
rc=0
out=$(same_substrate_pin "$old" "$pin") || rc=$?
[[ $rc == 77 ]] || fail "another pin must exit 77, got $rc: $out"
for want in "SKIP:" "$V" v1.0.1 "$pin" '"Move to Substrate v1.1.0"' docs/dev/substrate-install.md; do
	[[ $out == *"$want"* ]] || fail "the skip must name $want, got: $out"
done

# A tag that names no pin: skip, not a guess.
rc=0
out=$(same_substrate_pin "" "$pin") || rc=$?
[[ $rc == 77 ]] || fail "a tag without a pin must exit 77, got $rc: $out"
[[ $out == SKIP:* ]] || fail "a tag without a pin must say SKIP, got: $out"

echo "upgrade-substrate-pin-test: ok"
