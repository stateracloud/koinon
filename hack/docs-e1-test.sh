#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
#
# Tests hack/docs-e1.sh against throwaway command files, and that the checked-in command
# files (test/e2e/commands/*.e1) parse and run through it (ADR 0108). Offline; no cluster.

# Needs bash 5 (ADR 0090); keep this line above any bash 4+ syntax.
[ "${BASH_VERSINFO:-0}" -ge 5 ] || { echo "Koinon's scripts need bash 5 or newer (this is $BASH_VERSION); on macOS: brew install bash" >&2; exit 2; }

set -euo pipefail

# An E1_* variable from the caller's shell must not change what these tests read.
unset E1_DOC E1_FILE E1_WORKDIR
here=$(cd "$(dirname "$0")" && pwd)
e1=$here/docs-e1.sh
work=$(mktemp -d "${TMPDIR:-/tmp}/docs-e1-test.XXXXXX")
trap 'rm -rf "$work"' EXIT
fail=0
ok() { echo "ok: $1"; }
bad() { echo "FAIL: $1" >&2; fail=1; }
# is <description> <want> <got>
is() { if [[ $2 == "$3" ]]; then ok "$1"; else bad "$1 (want '$2', got '$3')"; fi; }

cat >"$work/cmds.e1" <<'X'
# SPDX-License-Identifier: Apache-2.0
#
# header, mentions '# e1=<name>' in a sentence
# e1=first
echo one

echo two
# e1=second
# a comment that belongs to the block
echo three
X

is "names, in file order" "first second" "$(E1_FILE=$work/cmds.e1 "$e1" names | tr '\n' ' ' | sed 's/ $//')"
is "show drops blank lines" $'echo one\necho two' "$(E1_FILE=$work/cmds.e1 "$e1" show first)"
is "a comment line inside a block stays" $'# a comment that belongs to the block\necho three' "$(E1_FILE=$work/cmds.e1 "$e1" show second)"
mkdir "$work/w"
printf '# e1=pwd\npwd -P\n' >"$work/pwd.e1"
is "run in E1_WORKDIR" "$(cd "$work/w" && pwd -P)" "$(E1_FILE=$work/pwd.e1 E1_WORKDIR=$work/w "$e1" run pwd)"
printf '# e1=fails\nfalse\necho not-reached\n' >"$work/fails.e1"
if E1_FILE=$work/fails.e1 "$e1" run fails >/dev/null 2>&1; then bad "run stops at the first failing command"; else ok "run stops at the first failing command"; fi
if E1_FILE=$work/cmds.e1 "$e1" show nope >/dev/null 2>&1; then bad "an unknown block is an error"; else ok "an unknown block is an error"; fi
printf '# e1=a\necho 1\n# e1=a\necho 2\n' >"$work/dup.e1"
if E1_FILE=$work/dup.e1 "$e1" names >/dev/null 2>&1; then bad "a duplicate block name is an error"; else ok "a duplicate block name is an error"; fi

# A command line that starts with a tab (a <<-EOF body) is kept byte for byte, in a file.
printf '# e1=tabs\ncat <<-EOF\n\tindented\n\t\ttwice\nEOF\n' >"$work/tabs.e1"
want=$'cat <<-EOF\n\tindented\n\t\ttwice\nEOF'
is "a tab-leading line survives show" "$want" "$(E1_FILE=$work/tabs.e1 "$e1" show tabs)"
is "a tab-leading line survives script" $'# e1=tabs\n'"$want" "$(E1_FILE=$work/tabs.e1 "$e1" script)"
# Command content above the first marker is an error that names the file and the line.
printf '# header\n\necho stray\n# e1=a\necho 1\n' >"$work/stray.e1"
if E1_FILE=$work/stray.e1 "$e1" names >/dev/null 2>"$work/stray.err"; then bad "a command before the first marker is an error"; elif grep -q 'stray.e1:3:' "$work/stray.err"; then ok "a command before the first marker is an error"; else bad "the error names the file and line"; fi

# script exits non-zero when reading the names fails (a duplicate marker, a command before the first one),
# and prints nothing on stdout then.
if E1_FILE=$work/dup.e1 "$e1" script >"$work/dup.out" 2>/dev/null; then bad "script fails on a duplicate block name"; elif [[ ! -s $work/dup.out ]]; then ok "script fails on a duplicate block name"; else bad "script prints nothing when names fails"; fi
if E1_FILE=$work/stray.e1 "$e1" script >/dev/null 2>&1; then bad "script fails on a command before the first marker"; else ok "script fails on a command before the first marker"; fi
is "script prints every block under its marker" $'# e1=first\necho one\necho two\n# e1=second\n# a comment that belongs to the block\necho three' "$(E1_FILE=$work/cmds.e1 "$e1" script)"
# Empty lines are dropped; a line that holds only a tab or only spaces is kept.
printf '# e1=ws\necho a\n\n\t\n  \necho b\n' >"$work/ws.e1"
is "an empty line is dropped, a tab-only and a space-only line are kept" $'echo a\n\t\n  \necho b' "$(E1_FILE=$work/ws.e1 "$e1" show ws)"
# A marker-shaped line inside a heredoc body starts a block (a documented limit of the format).
printf '# e1=h\ncat <<EOF\n# e1=inner\nEOF\n' >"$work/heredoc.e1"
is "a marker line inside a heredoc starts a block (documented limit)" "h inner" "$(E1_FILE=$work/heredoc.e1 "$e1" names | tr '\n' ' ' | sed 's/ $//')"
if grep -q 'also inside a heredoc body' "$e1"; then ok "the limit is written in the script header"; else bad "the limit is not written in the script header"; fi
# A line that starts with '# e1=' but is not a valid marker is an error.
for bad_marker in '# e1=Bad' '# e1=' '# e1=a b' '#e1=nospace'; do
  printf '# e1=a\necho 1\n%s\necho 2\n' "$bad_marker" >"$work/badmark.e1"
  rc=0; err=$(E1_FILE=$work/badmark.e1 "$e1" names 2>&1 >/dev/null) || rc=$?
  if [ "$rc" = 2 ] && [[ $err == *"badmark.e1:3: invalid e1 marker"* ]]; then ok "invalid marker '$bad_marker' exits 2 with file:line"; else bad "invalid marker '$bad_marker': rc=$rc err=$err"; fi
done
# The page mode is gone: E1_DOC changes nothing.
# shellcheck disable=SC2016 # the backticks are literal Markdown
printf '```sh e1=page\necho page\n```\n' >"$work/page.md"
is "E1_DOC is ignored" "first second" "$(E1_DOC=$work/page.md E1_FILE=$work/cmds.e1 "$e1" names | tr '\n' ' ' | sed 's/ $//')"

# The release block of the backup guide (issue #1559): a chart-held install (restoreHold=true) is released by
# `helm upgrade --set restoreHold=false`, never by `set env`; a hold set with `set env` is released by `set env`.
mkdir "$work/bin"
cat >"$work/bin/helm" <<'X'
#!/bin/sh
if [ "$1 $2 $3" = "-n koinon get" ]; then [ -z "$FAKE_HELM_FAIL" ] || exit 1; printf 'COMPUTED VALUES:\nrestoreHold: %s\n' "$FAKE_HOLD"; exit 0; fi
echo "helm $*" >>"$FAKE_LOG"
X
cat >"$work/bin/kubectl" <<'X'
#!/bin/sh
echo "kubectl $*" >>"$FAKE_LOG"
X
chmod +x "$work/bin/helm" "$work/bin/kubectl"
release() { # release <restoreHold value> [CHART]
  : >"$work/fake.log"
  PATH="$work/bin:$PATH" FAKE_LOG=$work/fake.log FAKE_HOLD=$1 CHART=${2:-} \
    E1_FILE=$here/../test/e2e/commands/backup-restore.e1 "$e1" run release >/dev/null 2>&1 || return 1
}
release true charts/koinon || bad "release of a chart-held install fails"
if grep -q 'helm upgrade koinon charts/koinon .*--set restoreHold=false' "$work/fake.log" && grep -q 'set env .*KOINON_RESTORE_HOLD-' "$work/fake.log"; then
  ok "release upgrades a chart-held install with restoreHold=false and also clears set env"
else bad "release upgrades a chart-held install with restoreHold=false"; fi
if FAKE_HELM_FAIL=1 release false; then bad "release stops when helm get values fails"; else ok "release stops when helm get values fails"; fi
if grep -q 'set env' "$work/fake.log"; then bad "failed helm get values runs no set env"; else ok "failed helm get values runs no set env"; fi
if release true ""; then bad "release of a chart-held install without CHART fails"; else ok "release of a chart-held install without CHART fails"; fi
release false || bad "release of a set-env hold fails"
if grep -q 'set env .*KOINON_RESTORE_HOLD-' "$work/fake.log" && ! grep -q 'helm upgrade' "$work/fake.log"; then
  ok "release clears a set-env hold with set env"
else bad "release clears a set-env hold with set env"; fi

# The checked-in command files: names, and every block is valid shell.
for f in "$here"/../test/e2e/commands/*.e1; do
  n=$(E1_FILE=$f "$e1" names | wc -l | tr -d ' ')
  [[ $n -gt 0 ]] || bad "$f has no e1 blocks"
  grep -q '^# SPDX-License-Identifier: Apache-2.0$' "$f" || bad "$f has no SPDX header"
  for b in $(E1_FILE=$f "$e1" names); do
    E1_FILE=$f "$e1" show "$b" >"$work/b.sh"
    bash -n "$work/b.sh" || bad "block $b of $f is not valid shell"
  done
  ok "$(basename "$f"): $n blocks parse"
done

exit "$fail"
