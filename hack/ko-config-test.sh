#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
#
# Tests hack/ko-config.sh and hack/ko-base-lib.sh (#1579): the pin of the Go base images has one source,
# hack/base-images/Dockerfile. A Dependabot-style change of that file alone must reach ko's config.

# Needs bash 5 (ADR 0090); keep this line above any bash 4+ syntax.
[ "${BASH_VERSINFO:-0}" -ge 5 ] || { echo "Koinon's scripts need bash 5 or newer (this is $BASH_VERSION); on macOS: brew install bash" >&2; exit 2; }
set -uo pipefail

here=$(cd "$(dirname "$0")" && pwd)
repo=$(cd "$here/.." && pwd)
tmp=$(mktemp -d "${TMPDIR:-/tmp}/ko-config-test.XXXXXX") || exit 1
trap 'rm -rf "$tmp"' EXIT
fails=0
check() { # name got want
	if [[ $2 == "$3" ]]; then echo "ok   $1"; else echo "FAIL $1: got '$2', want '$3'"; fails=$((fails + 1)); fi
}

d1=$(printf 'a%.0s' {1..64}) d2=$(printf 'b%.0s' {1..64}) d3=$(printf 'c%.0s' {1..64})
write_src() { # write_src <file> <ko-default digest> <ko-git digest> <kos digest>
	cat >"$1" <<EOT
# comment
FROM cgr.dev/chainguard/static:latest@sha256:$2 AS ko-default
FROM cgr.dev/chainguard/git:latest@sha256:$3 AS ko-git
FROM gcr.io/distroless/static:nonroot@sha256:$4 AS goreleaser-kos
EOT
}
write_src "$tmp/src" "$d1" "$d2" "$d3"
export KO_BASE_IMAGES_FILE=$tmp/src

cfg=$("$here/ko-config.sh")
check "default base from the source" "$(grep '^defaultBaseImage:' <<<"$cfg")" "defaultBaseImage: cgr.dev/chainguard/static@sha256:$d1"
check "fakegitea override from the source" "$(grep 'koinon-fakegitea' <<<"$cfg")" "  github.com/stateracloud/koinon/cmd/koinon-fakegitea: cgr.dev/chainguard/git@sha256:$d2"
check "kos base keeps the nonroot tag" "$("$here/ko-config.sh" --kos-base)" "gcr.io/distroless/static:nonroot@sha256:$d3"
check "--default-base" "$("$here/ko-config.sh" --default-base)" "cgr.dev/chainguard/static@sha256:$d1"

# A Dependabot-style change of the source alone reaches every consumer.
write_src "$tmp/src" "$d2" "$d3" "$d1"
cfg=$("$here/ko-config.sh")
check "a new ko-default digest reaches the config" "$(grep -c "static@sha256:$d2" <<<"$cfg")" 1
check "a new ko-git digest reaches the config" "$(grep -c "git@sha256:$d3" <<<"$cfg")" 1
check "a new kos digest reaches --kos-base" "$("$here/ko-config.sh" --kos-base)" "gcr.io/distroless/static:nonroot@sha256:$d1"

# --dir writes .ko.yaml
"$here/ko-config.sh" --dir "$tmp/out/dir" || fails=$((fails + 1))
check "--dir writes DIR/.ko.yaml" "$(cat "$tmp/out/dir/.ko.yaml")" "$cfg"

# The library points KO_CONFIG_PATH at a directory with that file, and keeps a path the caller set.
# The subprocess drops a KO_CONFIG_PATH it inherits from the caller of this test: ko_base_setup would keep it.
got=$(TMPDIR=$tmp/lib bash -c 'unset KO_CONFIG_PATH; mkdir -p "$TMPDIR"; . "$1"; ko_base_setup; cat "$KO_CONFIG_PATH/.ko.yaml"' _ "$here/ko-base-lib.sh")
check "ko_base_setup exports a config of the source" "$got" "$cfg"

# --setup: one directory per set of pins. Two checkouts with other pins never share a directory (one would build
# on the pins the other wrote last); the same pins share one.
dir_a=$(TMPDIR=$tmp/lib "$here/ko-config.sh" --setup)
check "--setup writes the config to the directory it prints" "$(cat "$dir_a/.ko.yaml")" "$cfg"
check "--setup: the same pins give the same directory" "$(TMPDIR=$tmp/lib "$here/ko-config.sh" --setup)" "$dir_a"
write_src "$tmp/src2" "$d3" "$d1" "$d2"
dir_b=$(TMPDIR=$tmp/lib KO_BASE_IMAGES_FILE=$tmp/src2 "$here/ko-config.sh" --setup)
check "--setup: other pins give another directory" "$([[ $dir_b != "$dir_a" ]] && echo yes)" yes
check "...and the first directory keeps its pins" "$(cat "$dir_a/.ko.yaml")" "$cfg"
got=$(KO_CONFIG_PATH=/caller/dir bash -c '. "$1"; ko_base_setup; echo "$KO_CONFIG_PATH"' _ "$here/ko-base-lib.sh")
check "ko_base_setup keeps the caller's KO_CONFIG_PATH" "$got" "/caller/dir"

# Failures: a tag, a missing stage.
printf 'FROM cgr.dev/chainguard/static:latest AS ko-default\nFROM cgr.dev/chainguard/git:latest@sha256:%s AS ko-git\n' "$d1" >"$tmp/src"
"$here/ko-config.sh" >/dev/null 2>"$tmp/err"
check "a tag without digest fails" "$?" 1
check "...and says which stage" "$(grep -c 'stage ko-default' "$tmp/err")" 1
printf 'FROM cgr.dev/chainguard/static:latest@sha256:%s AS ko-default\n' "$d1" >"$tmp/src"
"$here/ko-config.sh" >/dev/null 2>"$tmp/err"
check "a missing stage fails" "$?" 1
"$here/ko-config.sh" --bogus >/dev/null 2>&1
check "bad usage exits 2" "$?" 2

# The real repository: the source has all three stages, and no other file carries their digests.
unset KO_BASE_IMAGES_FILE
for stage in ko-default ko-git goreleaser-kos; do
	pin=$("$here/ko-config.sh" --stage "$stage")
	check "real source: $stage is a digest pin" "$([[ $pin =~ @sha256:[0-9a-f]{64}$ ]] && echo yes)" yes
	digest=${pin#*@sha256:}
	copies=$(cd "$repo" && git grep -l -- "$digest" -- . ':!hack/base-images/Dockerfile' ':!hack/*-test.sh' ':!hack/testdata' | tr '\n' ' ')
	check "real source: no other file holds the $stage digest" "$copies" ""
done

[[ $fails -eq 0 ]] && echo "ko-config tests passed"
exit "$fails"
