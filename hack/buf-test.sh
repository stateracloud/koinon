#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
#
# Offline test (#1198): every way the repository runs buf uses the one pinned tool of hack/tools/buf (the
# `go tool` of hack/buf.sh), never a buf from the PATH and never bufbuild/buf-action. A stub `go` logs its
# arguments and a poisoned `buf` on the PATH fails the test when it runs.

# shellcheck disable=SC2016 # the stub scripts and grep patterns hold literal $ that must not expand

# Needs bash 5 (ADR 0090); keep this line above any bash 4+ syntax.
[ "${BASH_VERSINFO:-0}" -ge 5 ] || { echo "Koinon's scripts need bash 5 or newer (this is $BASH_VERSION); on macOS: brew install bash" >&2; exit 2; }

set -euo pipefail

root=$(cd "$(dirname "$0")/.." && pwd)
cd "$root"
tmp=$(mktemp -d "${TMPDIR:-/tmp}/buf-test.XXXXXX") || exit 1
trap 'rm -rf "$tmp"' EXIT
fail() { echo "buf-test: $*" >&2; exit 1; }

mkdir -p "$tmp/bin"
printf '#!/usr/bin/env bash\necho "go $*" >>"$FAKE_LOG"\n' >"$tmp/bin/go"
printf '#!/usr/bin/env bash\necho "a global buf ran: $*" >>"$FAKE_LOG"\nexit 97\n' >"$tmp/bin/buf"
printf '#!/usr/bin/env bash\nexit 0\n' >"$tmp/bin/true-tool"
chmod +x "$tmp/bin/go" "$tmp/bin/buf" "$tmp/bin/true-tool"
export FAKE_LOG="$tmp/log"
toolroot=$root # the checkout whose hack/tools/buf/go.mod the log must name (the copy of section 3 changes it)

want_tool() { # <name> <buf args...>: the log has exactly the pinned-tool call and no global buf
	local name=$1
	shift
	grep -qxF -- "go tool -modfile=$toolroot/hack/tools/buf/go.mod buf $*" "$FAKE_LOG" || fail "$name: no pinned-tool call 'buf $*': $(cat "$FAKE_LOG")"
	! grep -q 'a global buf ran' "$FAKE_LOG" || fail "$name: a global buf ran"
	echo "ok: $name"
}

# 1. The script, from another directory (buf reads buf.yaml of the current directory).
: >"$FAKE_LOG"
(cd "$tmp" && PATH="$tmp/bin:$PATH" "$root/hack/buf.sh" lint --path x)
want_tool "hack/buf.sh" lint --path x
: >"$FAKE_LOG"
PATH="$tmp/bin:$PATH" GO=$tmp/bin/go KOINON_TEST_BUF=$tmp/bin/true-tool "$root/hack/buf.sh" lint
[[ ! -s $FAKE_LOG ]] || fail "KOINON_TEST_BUF did not replace the tool"
echo "ok: the test hook replaces the tool"

# 2. The make targets.
command -v make >/dev/null || fail "make is not installed"
: >"$FAKE_LOG"
PATH="$tmp/bin:$PATH" make -s lint-proto
want_tool "make lint-proto" lint
: >"$FAKE_LOG"
PATH="$tmp/bin:$PATH" make -s breaking
want_tool "make breaking" breaking --against '.git#branch=main'

# 3. The callers run the pinned tool. `gates preflight --only proto` and hack/generate.sh run with the stub `go` and the
# poisoned `buf` on the PATH; the log must hold the pinned-tool calls and no global buf. gates is built first, with
# the real go, so the stub only sees what the callers run.
bare='(^|[[:space:];&|])buf (lint|breaking|generate|build|format|dep|export|convert|config|push|curl|registry|--)'
go build -o "$tmp/gates" ./hack/cmd/gates || fail "cannot build hack/cmd/gates"
# preflight runs in a small copy of the repository (the files of the proto gate), so a later change of preflight
# cannot write to the index or the files of the caller's checkout. The copy has a base that is not HEAD and not the
# merge base: A <- B (HEAD) and A <- C (the base). The breaking check must compare with A, as CI does (#542).
cp=$tmp/repo
mkdir "$cp"
git ls-files -z -- buf.yaml hack/buf.sh hack/buf-breaking-against.sh hack/paths.rules hack/tools/buf/go.mod hack/tools/buf/go.sum | tar --null -T - -cf - | tar -xf - -C "$cp"
cg() { git -C "$cp" -c user.name=buf-test -c user.email=buf-test@invalid -c commit.gpgsign=false "$@"; }
cg init -q
cg add -A
cg commit -q -m a
mb=$(cg rev-parse HEAD)
cg commit -q --allow-empty -m b
base=$(cg commit-tree "$mb^{tree}" -p "$mb" -m c)
[[ $base != "$mb" && $base != "$(cg rev-parse HEAD)" ]] || fail "the test base is not distinct from HEAD and the merge base"
: >"$FAKE_LOG"
toolroot=$(cd "$cp" && pwd -P) # preflight resolves symlinks of the toplevel (/var is /private/var on macOS)
(cd "$cp" && PATH="$tmp/bin:$PATH" TMPDIR=$tmp CI='' KOINON_GATE_REUSE=0 "$tmp/gates" preflight --only proto --base "$base" --no-reuse) >"$tmp/proto.out" 2>&1 || fail "gates preflight --only proto failed: $(cat "$tmp/proto.out") log: $(cat "$FAKE_LOG")"
want_tool "gates preflight proto lint" lint
want_tool "gates preflight proto breaking" breaking --against ".git#ref=$mb"
toolroot=$root

# hack/generate.sh in a fixture tree (GENERATE_ROOT); the stub go makes `go build -o X` a no-op program.
printf '#!/usr/bin/env bash\necho "go $*" >>"$FAKE_LOG"\nif [[ ${1:-} == build && ${2:-} == -o ]]; then printf "#!/bin/sh\\nexit 0\\n" >"$3"; chmod +x "$3"; fi\n' >"$tmp/bin/go"
fx=$tmp/fixture
mkdir -p "$fx/third_party/substrate/proto" "$fx/api/admin/v1"
printf 'message X {\n  MethodAnnotation method = 50000;\n}\n' >"$fx/third_party/substrate/proto/ateapi.proto"
: >"$fx/api/admin/v1/openapi.yaml"
: >"$fx/api/admin/v1/oapi-codegen.yaml"
: >"$FAKE_LOG"
PATH="$tmp/bin:$PATH" TMPDIR=$tmp GENERATE_ROOT=$fx "$root/hack/generate.sh" >"$tmp/generate.out" 2>&1 || fail "hack/generate.sh failed: $(cat "$tmp/generate.out") log: $(cat "$FAKE_LOG")"
want_tool "hack/generate.sh buf generate" generate
want_tool "hack/generate.sh buf generate googleapis template" generate --template buf.gen.googleapis.yaml
want_tool "hack/generate.sh buf generate docs template" generate --template buf.gen.docs.yaml
# The substrate call ends in the path of a temp directory: match the line up to that path.
grep -qF -- "go tool -modfile=$root/hack/tools/buf/go.mod buf generate --template buf.gen.substrate.yaml $tmp/" "$FAKE_LOG" || fail "hack/generate.sh: no pinned-tool call for the substrate template: $(cat "$FAKE_LOG")"
echo "ok: hack/generate.sh buf generate substrate template"
echo "ok: preflight and generate use hack/buf.sh"

# 4. No script, Makefile or workflow runs a global buf or installs one with buf-action.
for f in Makefile hack/*.sh .github/workflows/*.y*ml .github/actions/*/action.yml; do
	[[ -f $f && $f != hack/buf-test.sh && $f != hack/buf.sh && $f != hack/generate.sh && $f != hack/versions-check.sh && $f != hack/versions-check-test.sh ]] || continue
	! grep -nE "^[^#]*$bare" "$f" | grep -vE 'echo|printf' || fail "$f calls a global buf"
	! grep -nE 'uses:[[:space:]]*bufbuild/buf-(setup-)?action' "$f" || fail "$f installs buf with bufbuild/buf-action"
done
echo "ok: no global buf, no buf-action"

# 5. The modfile pins BUF_VERSION.
ver=$(sed -n 's/^BUF_VERSION=//p' hack/versions.env)
grep -qE "^[[:space:]]*github.com/bufbuild/buf v$ver( |$)" hack/tools/buf/go.mod || fail "hack/tools/buf/go.mod does not require buf v$ver (BUF_VERSION)"
echo "ok: the modfile pins BUF_VERSION $ver"
echo "buf-test ok"
