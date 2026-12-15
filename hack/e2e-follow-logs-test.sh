#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
#
# test/e2e/kind/follow-logs.sh (#1792), offline, with a stub kubectl:
#   - the log of a pod that a later step replaced stays in its own file, next to the new pod's;
#   - a follow that ends while its pod still runs starts again from the last timestamp it wrote;
#   - after a drop that ends with a kubectl error line, the next follow still starts from the last timestamp;
#   - only Running pods are listed (a pod that has not started has no log), and a pod being deleted is not
#     followed again;
#   - a stop leaves no follow running;
#   - test/e2e/run.sh follows the components whose code logs the "agent start phase" lines (the phase table of
#     ADR 0132, #1334), and each component it follows is a component name that the chart selects pods by.

# Needs bash 5 (ADR 0090); keep this line above any bash 4+ syntax.
[ "${BASH_VERSINFO:-0}" -ge 5 ] || { echo "Koinon's scripts need bash 5 or newer (this is $BASH_VERSION); on macOS: brew install bash" >&2; exit 2; }

set -euo pipefail
root=$(cd "$(dirname "$0")/.." && pwd)
tmp=$(mktemp -d "${TMPDIR:-/tmp}/e2e-follow-logs-test.XXXXXX")
follower=
# On exit, also end the stub follows, so a failed stop leaves no process behind.
trap '[[ -n $follower ]] && kill "$follower" 2>/dev/null; [[ -f $tmp/pids ]] && { xargs kill <"$tmp/pids" 2>/dev/null || true; }; rm -rf "$tmp"' EXIT
fail() { echo "e2e-follow-logs-test: $*" >&2; exit 1; }

# run.sh follows the pods of each component in followed_components, by the label app.kubernetes.io/component.
line=$(grep -E '^followed_components=\(' "$root/test/e2e/run.sh") || fail "test/e2e/run.sh has no followed_components=(...) line"
read -r -a followed <<<"$(sed -E 's/^followed_components=\((.*)\)$/\1/' <<<"$line")"
[[ ${#followed[@]} -gt 0 ]] || fail "followed_components in test/e2e/run.sh is empty"
# Each package under internal/ whose code logs "agent start phase" runs in the component of the same name.
sources=$({ grep -rlF --include='*.go' --exclude='*_test.go' '"agent start phase"' "$root/internal" || true; } | sed -E "s|^$root/internal/([^/]+)/.*|\1|" | sort -u)
[[ -n $sources ]] || fail "no code under internal/ logs \"agent start phase\""
for s in $sources; do
  [[ " ${followed[*]} " == *" $s "* ]] || fail "internal/$s logs \"agent start phase\", but test/e2e/run.sh does not follow the $s pods: ${followed[*]}"
done
for c in "${followed[@]}"; do
  grep -rqE "koinon\.selectorLabels\" \(list [.\$] \"$c\"\)|range \\\$component := list .*\"$c\"" "$root/charts/koinon/templates" ||
    fail "test/e2e/run.sh follows component $c, but the chart selects no pods by app.kubernetes.io/component=$c"
done

# The stub kubectl. `get pods` prints $tmp/running (the Running pods) and records its arguments. `logs -f pod/<p>`
# records its pid and arguments, prints one timestamped line, then waits; when $tmp/drop-<p> exists it exits after
# the line once, with kubectl's error line for a dropped stream.
mkdir "$tmp/bin"
cat >"$tmp/bin/kubectl" <<STUB
#!/usr/bin/env bash
args="\$*"
case "\$args" in
  *" get pods "*) echo "\$args" >>"$tmp/get-args"; cat "$tmp/running" ;;
  *" logs -f "*)
    pod=\$(sed -E 's|.* pod/([^ ]+) .*|\1|' <<<"\$args")
    echo "\$\$" >>"$tmp/pids"
    echo "\$args" >>"$tmp/logs-args-\$pod"
    n=\$(( \$(wc -l <"$tmp/logs-args-\$pod") ))
    echo "[pod/\$pod/koinon-gateway] 2026-12-14T17:5\$n:00.000000000Z egress line \$n of \$pod"
    if [[ -e "$tmp/drop-\$pod" ]]; then rm -f "$tmp/drop-\$pod"; echo "error: unexpected EOF" >&2; exit 1; fi
    exec sleep 600 ;;
  *) echo "unexpected: \$args" >&2; exit 1 ;;
esac
STUB
chmod +x "$tmp/bin/kubectl"

# wait_for waits up to 10 s for the command in "$@" to pass.
wait_for() {
  for _ in $(seq 100); do "$@" && return 0; sleep 0.1; done
  return 1
}
has() { [[ -f $1 ]] && grep -qF -- "$2" "$1"; }

out="$tmp/logs"
echo mcp-a >"$tmp/running"
touch "$tmp/drop-mcp-a"
PATH="$tmp/bin:$PATH" KUBECTL="kubectl --context kind-test" FOLLOW_INTERVAL=0.2 \
  "$root/test/e2e/kind/follow-logs.sh" "$out" koinon app.kubernetes.io/component=mcp-gateway koinon-mcp-gateway &
follower=$!

# The first follow of mcp-a drops; the next one starts from the timestamp of the last line written.
wait_for has "$out/koinon-mcp-gateway-mcp-a.log" "egress line 2 of mcp-a" || fail "mcp-a was not followed again after its stream dropped"
grep -qF -- "--since-time=2026-12-14T17:51:00.000000000Z" "$tmp/logs-args-mcp-a" || fail "the second follow of mcp-a did not start from the last timestamp: $(cat "$tmp/logs-args-mcp-a")"
has "$out/koinon-mcp-gateway-mcp-a.log" "error: unexpected EOF" || fail "kubectl's error line of the dropped follow is not in the file"
grep -qF -- "--context kind-test -n koinon logs -f pod/mcp-a --all-containers --prefix --timestamps" "$tmp/logs-args-mcp-a" || fail "unexpected logs call: $(head -n1 "$tmp/logs-args-mcp-a")"

grep -qF -- "-l app.kubernetes.io/component=mcp-gateway --field-selector=status.phase=Running --request-timeout=10s" "$tmp/get-args" || fail "the pods are not listed by selector and phase: $(head -n1 "$tmp/get-args")"

# A later step replaces mcp-a with mcp-b: both logs stay, each in its own file. mcp-a is listed as being deleted
# while its stream drops: it is not followed again.
printf 'mcp-a 2026-12-14T17:59:00Z\nmcp-b\n' >"$tmp/running"
# A listing that started before the change can still show mcp-a as running: wait until two more listings have
# started, so at least one whole listing read the new list, before mcp-a's follow ends.
n=$(wc -l <"$tmp/get-args")
listed_since() { [[ $(wc -l <"$tmp/get-args") -ge $((n + 2)) ]]; }
wait_for listed_since || fail "the pods were not listed again"
kill "$(sed -n 2p "$tmp/pids")"
wait_for has "$out/koinon-mcp-gateway-mcp-b.log" "egress line 1 of mcp-b" || fail "the new pod mcp-b was not followed"
has "$out/koinon-mcp-gateway-mcp-a.log" "egress line 1 of mcp-a" || fail "the log of the replaced pod mcp-a is gone"
sleep 1
[[ $(wc -l <"$tmp/logs-args-mcp-a") -eq 2 ]] || fail "mcp-a, being deleted, was followed again: $(cat "$tmp/logs-args-mcp-a")"

# The stop ends the follows, which never end on their own (the stub sleeps 600 s), and returns at once.
kill "$follower"
gone() { ! kill -0 "$follower" 2>/dev/null; }
wait_for gone || fail "the stop waited for the follows instead of ending them"
wait "$follower" 2>/dev/null || true
follower=
while read -r p; do
  kill -0 "$p" 2>/dev/null && fail "a follow (pid $p) still runs after the stop"
done <"$tmp/pids"
echo "e2e-follow-logs-test: ok"
