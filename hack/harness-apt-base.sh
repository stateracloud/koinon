#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
#
# The hermetic apt base of the harness images (ADR 0035 amendment 2026-11-30, ADR 0052, #1578).
# harnesses/base/Dockerfile installs every apt package of the harness image once, from one
# snapshot.ubuntu.com snapshot. This script builds it, signs it, pins it and checks the pin, so a
# harness build, a release build and harness-repro never call an Ubuntu host.
#
#   hack/harness-apt-base.sh check [--strict]       offline: the harness Dockerfile has no apt step and no Ubuntu
#                                                   download, its BASE and FETCH_BASE are digest pins of the two
#                                                   base images, and its BASE_SNAPSHOT is the UBUNTU_SNAPSHOT of
#                                                   harnesses/base/Dockerfile. --strict also refuses the
#                                                   all-zero digests of a base that is not published yet.
#   hack/harness-apt-base.sh build [--push] [--registry REG] [--platform P]
#                                                   build both targets (runtime, fetch) for the snapshot. Without
#                                                   --push the result stays in an OCI layout under $TMPDIR and the
#                                                   digests are printed. The timestamps are the snapshot's own.
#   hack/harness-apt-base.sh publish [--registry REG]
#                                                   build --push, then cosign sign (keyless, in the workflow that
#                                                   has an OIDC token). Prints `BASE=<ref>@<digest>` and
#                                                   `FETCH_BASE=<ref>@<digest>`.
#   hack/harness-apt-base.sh pin BASE_REF FETCH_REF write both pins and BASE_SNAPSHOT into the harness Dockerfile.
#   hack/harness-apt-base.sh verify                 cosign verify both pinned refs against the publishing workflow.
#
# REG is ghcr.io/stateracloud/koinon by default. Needs docker buildx (build, publish), cosign (publish,
# verify) and jq. Env HARNESS_APT_BASE_ROOT names another tree (tests).
# Exit 0 ok, 1 a check or a command failed, 2 usage.

# Needs bash 5 (ADR 0090); keep this line above any bash 4+ syntax.
[ "${BASH_VERSINFO:-0}" -ge 5 ] || { echo "Koinon's scripts need bash 5 or newer (this is $BASH_VERSION); on macOS: brew install bash" >&2; exit 2; }

set -euo pipefail

root=${HARNESS_APT_BASE_ROOT:-$(cd "$(dirname "$0")/.." && pwd)}
base_df=$root/harnesses/base/Dockerfile
harness_df=$root/harnesses/opencode/Dockerfile
default_registry=ghcr.io/stateracloud/koinon
# The workflow that publishes the base: cosign's keyless identity names it.
sign_identity_re='^https://github\.com/stateracloud/koinon/\.github/workflows/harness-base\.yml@refs/heads/main$'
sign_issuer=https://token.actions.githubusercontent.com
zero=$(printf '0%.0s' {1..64})

usage() { sed -n '4,28p' "$0" | sed 's/^# \{0,1\}//' >&2; exit 2; }
die() { echo "harness-apt-base: $*" >&2; exit 1; }

arg_of() { sed -n "s/^ARG $2=//p" "$1" | head -n 1; } # arg_of <file> <name>
snapshot() {
	local s
	s=$(arg_of "$base_df" UBUNTU_SNAPSHOT)
	[[ $s =~ ^[0-9]{8}T[0-9]{6}Z$ ]] || die "$base_df: no ARG UBUNTU_SNAPSHOT=YYYYMMDDTHHMMSSZ"
	echo "$s"
}

base_source() { sha256sum "$base_df" | cut -d' ' -f1; }

check() {
	local strict=0 fails=0
	case ${1:-} in
	'') ;;
	--strict) strict=1 ;;
	*) usage ;;
	esac
	[[ $# -le 1 ]] || usage
	fail() { echo "harness-apt-base: FAIL $*" >&2; fails=$((fails + 1)); }
	[[ -f $base_df ]] || die "$base_df is missing"
	[[ -f $harness_df ]] || die "$harness_df is missing"
	local snap base fetch bsnap bsrc src
	snap=$(snapshot)
	base=$(arg_of "$harness_df" BASE)
	fetch=$(arg_of "$harness_df" FETCH_BASE)
	bsnap=$(arg_of "$harness_df" BASE_SNAPSHOT)
	bsrc=$(arg_of "$harness_df" BASE_SOURCE)
	src=$(base_source)
	[[ $base =~ ^ghcr\.io/stateracloud/koinon/harness-base@sha256:[0-9a-f]{64}$ ]] || fail "$harness_df: ARG BASE is '${base:-<missing>}', want ghcr.io/stateracloud/koinon/harness-base@sha256:<64 hex>"
	[[ $fetch =~ ^ghcr\.io/stateracloud/koinon/harness-base-fetch@sha256:[0-9a-f]{64}$ ]] || fail "$harness_df: ARG FETCH_BASE is '${fetch:-<missing>}', want ghcr.io/stateracloud/koinon/harness-base-fetch@sha256:<64 hex>"
	[[ $bsnap == "$snap" ]] || fail "$harness_df: ARG BASE_SNAPSHOT is '${bsnap:-<missing>}' but $base_df has UBUNTU_SNAPSHOT $snap: build and pin the new base (hack/harness-apt-base.sh publish, then pin)"
	[[ $bsrc == "$src" ]] || fail "$harness_df: ARG BASE_SOURCE is '${bsrc:-<missing>}' but $base_df has the sha256 $src: build and pin the new base (hack/harness-apt-base.sh publish, then pin)"
	if ((strict)); then
		[[ $base != *"@sha256:$zero" && $fetch != *"@sha256:$zero" ]] || fail "$harness_df: the base is not published yet (all-zero digest): run hack/harness-apt-base.sh publish and pin"
	elif [[ $base == *"@sha256:$zero" || $fetch == *"@sha256:$zero" ]]; then
		echo "harness-apt-base: WARN the base digest is all zero: the base is not published yet (check --strict refuses it)" >&2
	fi
	# Hermetic: no apt step and no download from an Ubuntu host in the harness Dockerfile (comments and printf text excluded).
	# Comments are dropped and a line that ends in a backslash is joined to the next one, so a URL on a continuation
	# line is seen with its ADD. The text of a printf (the GPL offer) is excluded from the host rule only.
	local joined code
	joined=$(grep -vE '^[[:space:]]*#' "$harness_df" | sed -e ':a' -e '/\\$/{N;s/\\\n[[:space:]]*/ /;ba' -e '}' || true)
	code=$(grep -vE "printf '" <<<"$joined" || true)
	if grep -qE '(^|[^A-Za-z0-9_/.-])(apt(-get)?|dpkg|aptitude)[[:space:]]' <<<"$joined"; then fail "$harness_df: an apt or dpkg step: every apt package belongs in $base_df"; fi
	if grep -qE '(ADD|curl|wget)[^#]*https?://[^[:space:]]*ubuntu\.com' <<<"$joined"; then fail "$harness_df: a download from an ubuntu.com host: the base image holds it"; fi
	if grep -q 'snapshot\.ubuntu\.com' <<<"$code"; then fail "$harness_df: snapshot.ubuntu.com in a build step"; fi
	((fails == 0)) || exit 1
	echo "harness-apt-base: check ok (snapshot $snap)"
}

pin() {
	[[ $# -eq 2 ]] || usage
	local base=$1 fetch=$2 snap
	[[ $base =~ ^ghcr\.io/stateracloud/koinon/harness-base@sha256:[0-9a-f]{64}$ ]] || die "BASE_REF is not ghcr.io/stateracloud/koinon/harness-base@sha256:<64 hex>: $base"
	[[ $fetch =~ ^ghcr\.io/stateracloud/koinon/harness-base-fetch@sha256:[0-9a-f]{64}$ ]] || die "FETCH_REF is not ghcr.io/stateracloud/koinon/harness-base-fetch@sha256:<64 hex>: $fetch"
	snap=$(snapshot)
	local tmp src
	src=$(base_source)
	tmp=$(mktemp "$harness_df.XXXXXX")
	sed -e "s|^ARG BASE_SOURCE=.*|ARG BASE_SOURCE=$src|" -e "s|^ARG BASE=.*|ARG BASE=$base|" -e "s|^ARG FETCH_BASE=.*|ARG FETCH_BASE=$fetch|" -e "s|^ARG BASE_SNAPSHOT=.*|ARG BASE_SNAPSHOT=$snap|" \
		-e '/^# PENDING: the all-zero digests/d' "$harness_df" >"$tmp"
	cat "$tmp" >"$harness_df"
	rm -f "$tmp"
	check --strict
}

verify() {
	command -v cosign >/dev/null || die "cosign is not installed"
	local ref
	for ref in "$(arg_of "$harness_df" BASE)" "$(arg_of "$harness_df" FETCH_BASE)"; do
		[[ $ref == *@sha256:* ]] || die "no pinned base in $harness_df"
		cosign verify --certificate-identity-regexp "$sign_identity_re" --certificate-oidc-issuer "$sign_issuer" "$ref" >/dev/null ||
			die "the signature of $ref does not verify against the harness-base workflow"
		echo "harness-apt-base: signature ok: $ref"
	done
}

# snapshot_epoch <YYYYMMDDTHHMMSSZ>: the Unix time of a snapshot ID, with GNU date (Linux) or BSD date (macOS).
snapshot_epoch() {
	local s=$1
	date -u -d "${s:0:4}-${s:4:2}-${s:6:2}T${s:9:2}:${s:11:2}:${s:13:2}Z" +%s 2>/dev/null ||
		date -u -j -f '%Y%m%dT%H%M%SZ' "$s" +%s 2>/dev/null
}

# build_one <target> <repo> <push> <platform>: prints the digest.
build_one() {
	local target=$1 repo=$2 push=$3 platform=$4 snap epoch meta out
	snap=$(snapshot)
	# The snapshot's own time is the timestamp of every file (rewrite-timestamp), so a rebuild gives the same bytes.
	epoch=$(snapshot_epoch "$snap")
	[[ $epoch =~ ^[0-9]+$ ]] || die "cannot turn the snapshot ID '$snap' into a time"
	meta=$(mktemp "${TMPDIR:-/tmp}/harness-apt-base.XXXXXX")
	if [[ $push == 1 ]]; then
		out="type=image,name=$repo:snapshot-$snap,push=true,rewrite-timestamp=true"
	else
		out="type=oci,dest=${TMPDIR:-/tmp}/harness-apt-base-$target.tar,rewrite-timestamp=true"
	fi
	docker buildx build --target "$target" --platform "$platform" --build-arg "SOURCE_DATE_EPOCH=$epoch" --build-arg "BASE_SOURCE=$(base_source)" \
		--provenance=false --sbom=false --metadata-file "$meta" --output "$out" "$root/harnesses/base" >&2
	jq -r '.["containerimage.digest"] // empty' "$meta" | grep -E '^sha256:[0-9a-f]{64}$' || die "no digest in the build metadata of target $target"
	rm -f "$meta"
}

build() {
	local push=0 registry=$default_registry platform=linux/amd64,linux/arm64
	while (($#)); do
		case $1 in
		--push) push=1 ;;
		--registry) registry=${2:?--registry needs a value}; shift ;;
		--platform) platform=${2:?--platform needs a value}; shift ;;
		*) usage ;;
		esac
		shift
	done
	local b f
	b=$(build_one runtime "${registry%/}/harness-base" "$push" "$platform")
	f=$(build_one fetch "${registry%/}/harness-base-fetch" "$push" "$platform")
	echo "BASE=${registry%/}/harness-base@$b"
	echo "FETCH_BASE=${registry%/}/harness-base-fetch@$f"
}

publish() {
	local registry=$default_registry
	while (($#)); do
		case $1 in
		--registry) registry=${2:?--registry needs a value}; shift ;;
		*) usage ;;
		esac
		shift
	done
	command -v cosign >/dev/null || die "cosign is not installed"
	local out ref
	out=$(build --push --registry "$registry")
	while IFS='=' read -r _ ref; do
		[[ -n $ref ]] || continue
		cosign sign --yes "$ref" >&2 || die "cosign could not sign $ref"
	done <<<"$out"
	echo "$out"
}

cmd=${1:-}
[[ -n $cmd ]] || usage
shift
case $cmd in
check) check "$@" ;;
build) build "$@" ;;
publish) publish "$@" ;;
pin) pin "$@" ;;
verify) verify ;;
*) usage ;;
esac
