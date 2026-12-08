#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# The gateway load suite (issue 280): drives the fake MCP server and the fake model server directly
# and through koinon-gateway (MCP path and model path, with the budget overshoot run) with the same
# calls, and writes the numbers to a directory.
#
# It runs in the cloud only (ADR 0097 step 2): never as a required CI job, never from `make test`,
# never on a developer Mac. The Go files of the suite have the build tag "load" and the Ginkgo label
# "load", so no other test command compiles or runs them. Needs Docker and a Linux machine.
#
# Usage: hack/load-gateway.sh [--quick] [--out DIR]
#   --quick    3 seconds per level and levels 1 and 16, to check that the suite runs (not a baseline)
#   --out DIR  the output directory (default load-results/<UTC time>)
# Settings (environment): KOINON_LOAD_DURATION (default 15s), KOINON_LOAD_CONCURRENCY (default
# 1,16,64,256). Output: environment.txt (the machine), results.jsonl and report.md.
# No cluster: every command here runs with KUBECONFIG=/dev/null.
[ "${BASH_VERSINFO:-0}" -ge 5 ] || { echo "Koinon's scripts need bash 5 or newer (this is $BASH_VERSION); on macOS: brew install bash" >&2; exit 2; }
set -euo pipefail

repo=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
out=
while [[ $# -gt 0 ]]; do
	case $1 in
	--quick)
		export KOINON_LOAD_DURATION=3s KOINON_LOAD_CONCURRENCY=1,16
		shift
		;;
	--out)
		out=${2:?--out needs a directory}
		shift 2
		;;
	-h | --help)
		sed -n '2,/^set -e/p' "$0" | sed '$d' | sed 's/^# \{0,1\}//'
		exit 0
		;;
	*)
		echo "load-gateway: unknown argument $1" >&2
		exit 2
		;;
	esac
done

if [[ $(uname -s) != Linux ]]; then
	echo "load-gateway: the load suite runs in the cloud on Linux, never on a developer machine ($(uname -s))" >&2
	exit 2
fi
if ! command -v docker >/dev/null || ! docker info >/dev/null 2>&1; then
	echo "load-gateway: Docker is needed (the suite starts containers)" >&2
	exit 2
fi

out=${out:-$repo/load-results/$(date -u +%Y%m%dT%H%M%SZ)}
mkdir -p "$out"
out=$(cd "$out" && pwd)
rm -f "$out/failed"
export KOINON_LOAD_OUT=$out KUBECONFIG=/dev/null
: "${KOINON_LOAD_DURATION:=15s}" "${KOINON_LOAD_CONCURRENCY:=1,16,64,256}"
export KOINON_LOAD_DURATION KOINON_LOAD_CONCURRENCY

{
	echo "date:        $(date -u +%FT%TZ)"
	echo "commit:      $(git -C "$repo" rev-parse HEAD)"
	echo "kernel:      $(uname -sr)"
	echo "cpu:         $(grep -m1 'model name' /proc/cpuinfo | sed 's/.*: //') x $(nproc)"
	echo "memory:      $(awk '/MemTotal/ {printf "%.1f GiB", $2/1048576}' /proc/meminfo)"
	echo "go:          $(go version)"
	echo "docker:      $(docker version --format '{{.Server.Version}}')"
	echo "duration:    $KOINON_LOAD_DURATION per level"
	echo "levels:      $KOINON_LOAD_CONCURRENCY"
	# Other work on the machine changes every number: the load average before the run (and after it, below).
	echo "load start:  $(cut -d" " -f1-3 /proc/loadavg) (1, 5, 15 min)"
} >"$out/environment.txt"

# One package per driver: the direct runs, then koinon-gateway. The same fake MCP server
# (cmd/koinon-fakemcp) and fake model server (cmd/koinon-fakemodel) behind each. -p 1: one run
# at a time, so the load of one driver never competes with another's.
cd "$repo"
# The load average during the run, every 30 s, to environment.txt: the suite itself loads the cores, and
# other work on the machine in the same minutes shows here as a load well above the core count.
(
	while :; do
		sleep 30
		echo "load $(date -u +%TZ): $(cut -d" " -f1-3 /proc/loadavg)"
	done
) >>"$out/environment.txt" &
sampler=$!
trap 'kill "$sampler" 2>/dev/null || true' EXIT
{
	for pkg in ./internal/gateway/loadtest ./internal/cmd/koinongateway; do
		echo "## $pkg"
		echo "load before $pkg: $(cut -d" " -f1-3 /proc/loadavg)" >>"$out/environment.txt"
		# A failed spec, a build error or a timeout is a failed run: the exit status counts, not only the log.
		if ! go test -v -p 1 -count=1 -timeout 60m -tags load "$pkg" -ginkgo.label-filter=load -ginkgo.no-color 2>&1 |
			grep -v ' INFO '; then
			echo "$pkg" >>"$out/failed"
		fi
		echo
	done
} | tee "$out/run.log" | sed "s/^[^|]*| driver |/| driver |/" | sed -n '/^| driver/,/^[^|]/{/^|/p};/^## /p;/^--- FAIL/p;/^FAIL/p' | tee "$out/report.md"
kill "$sampler" 2>/dev/null || true
wait "$sampler" 2>/dev/null || true
echo "load end:    $(cut -d" " -f1-3 /proc/loadavg) (1, 5, 15 min)" >>"$out/environment.txt"
# A run with a failed suite is never a baseline: environment.txt and report.md say so.
if [[ -s $out/failed ]] || grep -q '^FAIL\|^--- FAIL' "$out/run.log"; then
	echo "result:      FAILED (not a baseline; see run.log)" >>"$out/environment.txt"
	printf '\n**FAILED: a suite failed; these numbers are not a baseline (see run.log).**\n' >>"$out/report.md"
	echo "load-gateway: a suite failed; see $out/run.log" >&2
	exit 1
fi
echo "result:      pass" >>"$out/environment.txt"
echo "load-gateway: results in $out"
