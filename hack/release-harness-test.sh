#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
#
# Tests the three modes of hack/release-harness.sh against a stub docker: the arguments they pass to
# buildx, the digest and ref they print, and that a bad platform or digest is refused.

# Needs bash 5 (ADR 0090); keep this line above any bash 4+ syntax.
[ "${BASH_VERSINFO:-0}" -ge 5 ] || { echo "Koinon's scripts need bash 5 or newer (this is $BASH_VERSION); on macOS: brew install bash" >&2; exit 2; }

set -euo pipefail
cd "$(dirname "$0")/.."

work=$(mktemp -d "${TMPDIR:-/tmp}/release-harness-test.XXXXXX")
trap 'rm -rf "$work"' EXIT
mkdir "$work/bin"
: >"$work/err"
d=sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef
# The stub logs its arguments and writes the digest to the --metadata-file the script passes.
cat >"$work/bin/docker" <<STUB
#!/usr/bin/env bash
echo "\$*" >>"$work/calls"
key='"containerimage.digest":"$d"'
# imagetools create writes the descriptor form, buildx build the plain digest key (buildx 0.37).
[[ \$* == *imagetools* ]] && key='"containerimage.descriptor":{"mediaType":"application/vnd.oci.image.index.v1+json","digest":"$d","size":1}'
while (( \$# )); do
	if [[ \$1 == --metadata-file ]]; then echo "{\$key}" >"\$2"; fi
	shift
done
STUB
# The cosign stub logs to its own file and fails when COSIGN_FAIL is set (hack/harness-apt-base.sh verify).
cat >"$work/bin/cosign" <<STUB
#!/usr/bin/env bash
echo "\$*" >>"$work/cosign-calls"
[[ -z \${COSIGN_FAIL:-} ]]
STUB
chmod +x "$work/bin/docker" "$work/bin/cosign"
export PATH="$work/bin:$PATH"

R=localhost:5000
commit=$(git rev-parse HEAD)
# A failure prints its reason: the stderr of the last script call (the script's own message, e.g. a stale base pin)
# and the docker calls. Never send the script's stderr to /dev/null: a silent exit 1 is undiagnosable in CI.
fail() { echo "FAIL: $1" >&2; echo "--- stderr of the last script call:" >&2; cat "$work/err" >&2 || true; echo "--- docker calls:" >&2; cat "$work/calls" >&2 || true; exit 1; }
has() { grep -qF -- "$2" "$work/calls" || fail "$1: no '$2' in the docker call"; }
hasnt() { ! grep -qF -- "$2" "$work/calls" || fail "$1: unexpected '$2' in the docker call"; }

: >"$work/calls"
out=$(hack/release-harness.sh --platform linux/arm64 0.1.0-rc.1 $R "$commit" 2>"$work/err") || fail "the script exited non-zero"
[[ $out == "digest=$d" ]] || fail "platform mode printed '$out'"
has platform "--platform linux/arm64"
has platform "push-by-digest=true"
has platform "rewrite-timestamp=true"
has platform "--cache-from type=registry,ref=$R/sandbox:buildcache-arm64"
has platform "--cache-to type=registry,ref=$R/sandbox:buildcache-arm64,mode=max,ignore-error=true"
has platform "SOURCE_DATE_EPOCH="
has platform "--sbom=true --provenance=mode=min"
hasnt platform "--tag"
echo "ok: --platform pushes by digest with a per-platform cache"

# The pinned harness base is verified before the build: both refs, against the harness-base workflow (#1578).
[[ $(grep -c '^verify --certificate-identity-regexp .*harness-base\\.yml.* ghcr\.io/stateracloud/koinon/harness-base\(-fetch\)\{0,1\}@sha256:' "$work/cosign-calls") -eq 2 ]] ||
	fail "the build did not verify both base refs: $(cat "$work/cosign-calls")"
: >"$work/calls"
if COSIGN_FAIL=1 hack/release-harness.sh --platform linux/arm64 0.1.0-rc.1 $R "$commit" >/dev/null 2>"$work/err"; then fail "an unsigned base was accepted"; fi
grep -qF "not signed by the harness-base workflow" "$work/err" || fail "an unsigned base stopped the release for another reason"
hasnt unsigned "buildx build"
: >"$work/calls"
if COSIGN_FAIL=1 hack/release-harness.sh 0.1.0-rc.1 $R "$commit" >/dev/null 2>"$work/err"; then fail "an unsigned base was accepted (one-call form)"; fi
grep -qF "not signed by the harness-base workflow" "$work/err" || fail "an unsigned base stopped the release for another reason"
hasnt unsigned-all "buildx build"
echo "ok: a base that does not verify stops the release before the build"

: >"$work/calls"
out=$(hack/release-harness.sh --merge 0.1.0 $R "$commit" "$d" "$d" 2>"$work/err") || fail "the script exited non-zero"
[[ $out == "ref=$R/sandbox@$d" ]] || fail "merge mode printed '$out'"
has merge "imagetools create --tag $R/sandbox:0.1.0 --tag $R/sandbox:latest"
has merge "$R/sandbox@$d $R/sandbox@$d"
echo "ok: --merge joins the digests and tags a final release latest"

: >"$work/calls"
hack/release-harness.sh --merge 0.1.0-rc.2 $R "$commit" "$d" "$d" >/dev/null 2>"$work/err" || fail "merge of an rc exited non-zero"
hasnt merge-rc ":latest"
echo "ok: --merge does not move latest for an rc"

: >"$work/calls"
out=$(hack/release-harness.sh 0.1.0-rc.1 $R "$commit" 2>"$work/err") || fail "the script exited non-zero"
[[ $out == "ref=$R/sandbox@$d" ]] || fail "default mode printed '$out'"
has default "--platform linux/amd64,linux/arm64"
has default "--tag $R/sandbox:0.1.0-rc.1"
hasnt default "cache-from"
echo "ok: the one-call form is unchanged"

if hack/release-harness.sh --platform linux/s390x 0.1.0 $R "$commit" >/dev/null 2>&1; then fail "bad platform accepted"; fi
if hack/release-harness.sh --merge 0.1.0 $R "$commit" nonsense nonsense >/dev/null 2>&1; then fail "bad digest accepted"; fi
echo "ok: bad platform and bad digest are refused"
