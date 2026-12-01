#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
#
# Tests hack/harness-apt-base.sh (#1578) with a fake docker and a fake cosign: no network, no daemon.

# Needs bash 5 (ADR 0090); keep this line above any bash 4+ syntax.
[ "${BASH_VERSINFO:-0}" -ge 5 ] || { echo "Koinon's scripts need bash 5 or newer (this is $BASH_VERSION); on macOS: brew install bash" >&2; exit 2; }
set -uo pipefail

here=$(cd "$(dirname "$0")" && pwd)
repo=$(cd "$here/.." && pwd)
script=$here/harness-apt-base.sh
tmp=$(mktemp -d "${TMPDIR:-/tmp}/harness-apt-base-test.XXXXXX") || exit 1
trap 'rm -rf "$tmp"' EXIT
fails=0
check() { # name got want
	if [[ $2 == "$3" ]]; then echo "ok   $1"; else echo "FAIL $1: got '$2', want '$3'"; fails=$((fails + 1)); fi
}
rc() { local r=0; "$@" >"$tmp/out" 2>&1 || r=$?; echo "$r"; }

sedi() { sed "$1" "$2" >"$2.new" && mv "$2.new" "$2"; } # sed -i differs between GNU and BSD
da=$(printf 'a%.0s' {1..64}) db=$(printf 'b%.0s' {1..64})
fresh() { # a tree with the two real Dockerfiles
	local w
	w=$(mktemp -d "$tmp/w.XXXXXX") || exit 1
	mkdir -p "$w/harnesses/base" "$w/harnesses/opencode"
	cp "$repo/harnesses/base/Dockerfile" "$w/harnesses/base/"
	cp "$repo/harnesses/opencode/Dockerfile" "$w/harnesses/opencode/"
	# The real Dockerfile carries the published pins. A case must not depend on them, so every tree starts
	# unpublished: all-zero digests and the PENDING note, as before the first publish.
	local z
	z=$(printf '0%.0s' {1..64})
	awk -v z="$z" '
		/^ARG BASE=/ { print "# PENDING: the all-zero digests are not published yet."; print "ARG BASE=ghcr.io/stateracloud/koinon/harness-base@sha256:" z; next }
		/^ARG FETCH_BASE=/ { print "ARG FETCH_BASE=ghcr.io/stateracloud/koinon/harness-base-fetch@sha256:" z; next }
		{ print }' "$w/harnesses/opencode/Dockerfile" >"$w/oc" && mv "$w/oc" "$w/harnesses/opencode/Dockerfile"
	echo "$w"
}
run() { # run <tree> args...
	local w=$1
	shift
	HARNESS_APT_BASE_ROOT=$w PATH=$tmp/bin:$PATH "$script" "$@"
}
pinned() { # pinned <tree>: pin the tree with the two test digests
	run "$1" pin "ghcr.io/stateracloud/koinon/harness-base@sha256:$da" "ghcr.io/stateracloud/koinon/harness-base-fetch@sha256:$db" >/dev/null 2>&1
}

# Fakes. docker records its arguments and writes a metadata file with a digest per target; cosign records too.
mkdir -p "$tmp/bin"
cat >"$tmp/bin/docker" <<EOT
#!/usr/bin/env bash
echo "docker \$*" >>"$tmp/calls"
target= meta=
while [ \$# -gt 0 ]; do case \$1 in --target) target=\$2; shift ;; --metadata-file) meta=\$2; shift ;; esac; shift; done
case \$target in runtime) d=$da ;; fetch) d=$db ;; esac
printf '{"containerimage.digest":"sha256:%s"}\n' "\$d" >"\$meta"
EOT
cat >"$tmp/bin/cosign" <<EOT
#!/usr/bin/env bash
echo "cosign \$*" >>"$tmp/calls"
[ -z "\${COSIGN_FAIL:-}" ]
EOT
chmod +x "$tmp/bin/docker" "$tmp/bin/cosign"

# --- check on the real tree
check "real tree: check passes" "$(rc env HARNESS_APT_BASE_ROOT="$repo" "$script" check)" 0
check "real tree: harness has no apt step and no Ubuntu download" "$(grep -vE '^[[:space:]]*#' "$repo/harnesses/opencode/Dockerfile" | grep -cE 'apt-get|snapshot\.ubuntu\.com/ubuntu/\$')" 0
check "real tree: base Dockerfile still holds the snapshot ID" "$(grep -c '^ARG UBUNTU_SNAPSHOT=[0-9]\{8\}T[0-9]\{6\}Z$' "$repo/harnesses/base/Dockerfile")" 1

# --- pin, then check --strict
w=$(fresh)
check "unpublished base: --strict fails" "$(rc run "$w" check --strict)" 1
check "...and says why" "$(grep -c 'not published yet' "$tmp/out")" 1
pinned "$w"
check "pin: --strict passes" "$(rc run "$w" check --strict)" 0
check "pin: BASE" "$(sed -n 's/^ARG BASE=//p' "$w/harnesses/opencode/Dockerfile")" "ghcr.io/stateracloud/koinon/harness-base@sha256:$da"
check "pin: FETCH_BASE" "$(sed -n 's/^ARG FETCH_BASE=//p' "$w/harnesses/opencode/Dockerfile")" "ghcr.io/stateracloud/koinon/harness-base-fetch@sha256:$db"
check "pin: the PENDING note is gone" "$(grep -c '^# PENDING' "$w/harnesses/opencode/Dockerfile")" 0
check "pin: refuses another registry" "$(rc run "$w" pin "docker.io/x/y@sha256:$da" "ghcr.io/stateracloud/koinon/harness-base-fetch@sha256:$db")" 1
check "pin: refuses a tag" "$(rc run "$w" pin "ghcr.io/stateracloud/koinon/harness-base:latest" "ghcr.io/stateracloud/koinon/harness-base-fetch@sha256:$db")" 1

# --- a bump of the snapshot without a new pin fails; pin brings BASE_SNAPSHOT along
sedi 's/^ARG UBUNTU_SNAPSHOT=.*/ARG UBUNTU_SNAPSHOT=20261103T000000Z/' "$w/harnesses/base/Dockerfile"
check "snapshot bumped, base not re-pinned: fails" "$(rc run "$w" check)" 1
check "...names BASE_SNAPSHOT" "$(grep -c 'BASE_SNAPSHOT' "$tmp/out")" 1
pinned "$w"
check "re-pinned: passes" "$(rc run "$w" check --strict)" 0
check "re-pinned: BASE_SNAPSHOT follows" "$(sed -n 's/^ARG BASE_SNAPSHOT=//p' "$w/harnesses/opencode/Dockerfile")" 20261103T000000Z

# --- a change of a package pin that keeps the snapshot fails until the base is re-pinned (BASE_SOURCE)
w=$(fresh)
pinned "$w"
printf '# one more line\n' >>"$w/harnesses/base/Dockerfile"
check "base Dockerfile changed, same snapshot: fails" "$(rc run "$w" check)" 1
check "...names BASE_SOURCE" "$(grep -c 'BASE_SOURCE' "$tmp/out")" 1
pinned "$w"
check "re-pinned: passes" "$(rc run "$w" check --strict)" 0

# --- hermetic checks
w=$(fresh)
pinned "$w"
printf 'RUN apt-get update\n' >>"$w/harnesses/opencode/Dockerfile"
check "an apt step in the harness fails" "$(rc run "$w" check)" 1
w=$(fresh)
pinned "$w"
printf 'ADD https://snapshot.ubuntu.com/ubuntu/1/pool/x.deb /tmp/x.deb\n' >>"$w/harnesses/opencode/Dockerfile"
check "an Ubuntu download in the harness fails" "$(rc run "$w" check)" 1
w=$(fresh)
pinned "$w"
printf 'RUN dpkg -i /tmp/x.deb\n' >>"$w/harnesses/opencode/Dockerfile"
check "a dpkg step in the harness fails" "$(rc run "$w" check)" 1
w=$(fresh)
pinned "$w"
printf 'ADD --checksum=sha256:%s \\\n    https://archive.ubuntu.com/pool/x.deb /tmp/x.deb\n' "$da" >>"$w/harnesses/opencode/Dockerfile"
check "an Ubuntu URL on a continuation line fails" "$(rc run "$w" check)" 1
w=$(fresh)
pinned "$w"
printf '# apt-get is only in a comment, and snapshot.ubuntu.com too\n' >>"$w/harnesses/opencode/Dockerfile"
check "a comment about apt passes" "$(rc run "$w" check)" 0
w=$(fresh)
pinned "$w"
sedi 's/^ARG BASE=.*/ARG BASE=docker.io\/library\/ubuntu:noble@sha256:'"$da"'/' "$w/harnesses/opencode/Dockerfile"
check "the Ubuntu image as BASE fails" "$(rc run "$w" check)" 1

# --- build and publish
w=$(fresh)
: >"$tmp/calls"
out=$(run "$w" build --registry ghcr.io/o/r 2>/dev/null)
check "build (no push): BASE line" "$(sed -n 1p <<<"$out")" "BASE=ghcr.io/o/r/harness-base@sha256:$da"
check "build (no push): FETCH_BASE line" "$(sed -n 2p <<<"$out")" "FETCH_BASE=ghcr.io/o/r/harness-base-fetch@sha256:$db"
check "build (no push): two builds, one per target" "$(grep -c -- '--target' "$tmp/calls")" 2
check "build (no push): nothing pushed" "$(grep -c 'push=true' "$tmp/calls")" 0
# The tree's own snapshot, not a fixed date: a snapshot bump of the real base must not fail this test.
snap=$(sed -n 's/^ARG UBUNTU_SNAPSHOT=//p' "$w/harnesses/base/Dockerfile")
want_epoch=$(date -u -d "${snap:0:4}-${snap:4:2}-${snap:6:2}T${snap:9:2}:${snap:11:2}:${snap:13:2}Z" +%s 2>/dev/null ||
	date -u -j -f '%Y%m%dT%H%M%SZ' "$snap" +%s 2>/dev/null)
check "build: the snapshot ID of the tree is a time" "$([[ $want_epoch =~ ^[0-9]+$ ]] && echo yes)" yes
check "build: SOURCE_DATE_EPOCH is the snapshot's time" "$(grep -c "SOURCE_DATE_EPOCH=$want_epoch\$\|SOURCE_DATE_EPOCH=$want_epoch " "$tmp/calls")" 2
check "build: both platforms" "$(grep -c 'linux/amd64,linux/arm64' "$tmp/calls")" 2
# A known snapshot gives a known time (2026-11-03T00:00:00Z), with GNU date and with BSD date.
w2=$(fresh)
sedi 's/^ARG UBUNTU_SNAPSHOT=.*/ARG UBUNTU_SNAPSHOT=20261103T000000Z/' "$w2/harnesses/base/Dockerfile"
: >"$tmp/calls"
run "$w2" build --registry ghcr.io/o/r >/dev/null 2>&1
check "build: a bumped snapshot moves SOURCE_DATE_EPOCH" "$(grep -c 'SOURCE_DATE_EPOCH=1793664000 ' "$tmp/calls")" 2
: >"$tmp/calls"
out=$(run "$w" publish --registry ghcr.io/o/r 2>/dev/null)
check "publish: pushes both targets" "$(grep -c 'push=true' "$tmp/calls")" 2
check "publish: signs both digests" "$(grep -c "^cosign sign --yes ghcr.io/o/r/harness-base.*@sha256:" "$tmp/calls")" 2
check "publish: prints the two refs" "$(wc -l <<<"$out" | tr -d ' ')" 2
check "publish: a failing cosign fails" "$(COSIGN_FAIL=1 rc run "$w" publish --registry ghcr.io/o/r)" 1
check "build: bad option is usage" "$(rc run "$w" build --nope)" 2

# --- verify
w=$(fresh)
pinned "$w"
: >"$tmp/calls"
check "verify: passes when cosign does" "$(rc run "$w" verify)" 0
check "verify: checks both refs against the workflow identity" "$(grep -c 'cosign verify --certificate-identity-regexp .*harness-base\\.yml' "$tmp/calls")" 2
check "verify: a bad signature fails" "$(COSIGN_FAIL=1 rc run "$w" verify)" 1

[[ $fails -eq 0 ]] && echo "harness-apt-base tests passed"
exit "$fails"
