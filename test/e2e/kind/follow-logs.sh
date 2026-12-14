#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
#
# Follows the logs of every pod that matches a label selector, for the whole e2e run (#1792). `kubectl logs -l` at
# the end of a run reads only the pods that exist then, so the log of a pod that a later step replaced is gone. This
# script lists the pods again every FOLLOW_INTERVAL seconds and follows each new pod into a file of its own, so the
# log of a replaced pod stays. test/e2e/run.sh starts it in the background after the Helm install and stops it at the
# end of the run. hack/e2e-follow-logs-test.sh tests it offline.
#
#   follow-logs.sh <dir> <namespace> <selector> <name>
#
# Each pod's log goes to <dir>/<name>-<pod>.log, each line with its container and a timestamp. Only a Running pod
# is followed: a pod that has not started has no log yet. A pod that is being deleted is not followed again. When a
# follow ends while its pod still runs (a container restart, a dropped stream), it starts again from the last
# timestamp it wrote. The API server keeps that time to the second, so the lines of that second can show twice.
# kubectl's own error lines go to the file too; they have no timestamp, and the next follow skips them to find the
# time. KUBECTL is the kubectl command (default: kubectl), for example
# "kubectl --context kind-koinon-e1".

# Needs bash 5 (ADR 0090); keep this line above any bash 4+ syntax.
[ "${BASH_VERSINFO:-0}" -ge 5 ] || { echo "Koinon's scripts need bash 5 or newer (this is $BASH_VERSION); on macOS: brew install bash" >&2; exit 2; }

set -uo pipefail
[[ $# -eq 4 ]] || { echo "usage: follow-logs.sh <dir> <namespace> <selector> <name>" >&2; exit 2; }
dir=$1 ns=$2 selector=$3 name=$4
read -r -a kubectl <<<"${KUBECTL:-kubectl}"
interval=${FOLLOW_INTERVAL:-5}
mkdir -p "$dir"

declare -A follower=()
sleeper=
stop() {
  for p in ${sleeper:+"$sleeper"} "${follower[@]}"; do kill "$p" 2>/dev/null || true; done
  for p in "${follower[@]}"; do wait "$p" 2>/dev/null || true; done
  exit 0
}
trap stop TERM INT

# follow starts one follow of pod $1, from the last timestamp in its file when the file has one.
follow() {
  local pod=$1 file="$dir/$name-$1.log" since=()
  if [[ -s $file ]]; then
    local last
    last=$(grep -oE '^\[[^]]*\] [0-9]{4}-[0-9]{2}-[0-9]{2}T[^ ]+' "$file" | tail -n 1 | cut -d' ' -f2) || last=""
    [[ -n $last ]] && since=(--since-time="$last")
  fi
  "${kubectl[@]}" -n "$ns" logs -f "pod/$pod" --all-containers --prefix --timestamps ${since[@]+"${since[@]}"} >>"$file" 2>&1 &
  follower[$pod]=$!
}

while :; do
  # Each line: a pod's name, then its deletion time when it is being deleted.
  listed=$("${kubectl[@]}" -n "$ns" get pods -l "$selector" --field-selector=status.phase=Running --request-timeout=10s \
    -o 'jsonpath={range .items[*]}{.metadata.name}{" "}{.metadata.deletionTimestamp}{"\n"}{end}' 2>/dev/null) || listed=""
  pods=$(awk 'NF == 1 { print $1 }' <<<"$listed")
  for pod in $pods; do
    if [[ -z ${follower[$pod]:-} ]] || ! kill -0 "${follower[$pod]}" 2>/dev/null; then
      follow "$pod"
    fi
  done
  sleep "$interval" &
  sleeper=$!
  wait "$sleeper" || true
done
