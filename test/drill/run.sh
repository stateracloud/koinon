#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
#
# The restore drill (ADR 0109, issue #514): builds the clusters (kind), pushes the images, runs the
# Ginkgo suite in this directory and decides the exit code. The suite seeds a source install, backs
# it up with the guide's commands, declares it lost and restores into a fresh namespace of a second cluster.
# Agent Substrate holds one Koinon install per cluster (#1558), so the kind topology makes two clusters, each with
# its own Substrate: the source's ($CLUSTER) and the restore's ($CLUSTER_DST).
#
# Exit codes: 0 every check passed or failed only on a declared known gap (label known-gap, the
# message "known gap: #N"); 1 a check failed that is not a known gap, or the suite did not finish.
#
#   KEEP=1                   leave the cluster and the namespaces (inspect, then test/drill/sweep.sh <run-id> --context <ctx>)
#   SKIP_UP=1 SKIP_BUILD=1   the clusters, Substrate and the images are there already
#   CLUSTER=koinon-e1        the source's kind cluster (kind topology only)
#   CLUSTER_DST=koinon-e1-dst  the restore's kind cluster (kind topology only)
#   DRILL_TOPOLOGY=<file>    another topology (your own cluster, informing: the file lives outside the repository).
#                            It needs an explicit KUBECONFIG, and run.sh makes no cluster and loads
#                            no images then.
#   DRILL_RUN=<id>           the run ID (default: random); every object carries koinon.dev/drill-run=<id>
#   OUT=<dir>                logs, junit.xml, report.json and drill-result.json
#
# Only the kube context named by the topology (`context:`, read by the suite's Go loader through
# test/drill/topctx) is used: every kubectl, helm and sweep call passes it, never the kubeconfig's current
# context. On kind the copied topology's contexts are kind-$CLUSTER and kind-$CLUSTER_DST. KUBECONFIG is exported
# explicitly, never read from the ambient shell on kind: run.sh writes the two kind clusters' own kubeconfigs, merged,
# into $OUT.
# On exit the run's objects are swept by label on every context of the topology. A failed sweep prints one line and exits
# non-zero (on a cluster run.sh did not make; on kind the clusters are deleted anyway); drill-result.json is never changed.

# Needs bash 5 (ADR 0090); keep this line above any bash 4+ syntax.
[ "${BASH_VERSINFO:-0}" -ge 5 ] || { echo "Koinon's scripts need bash 5 or newer (this is $BASH_VERSION); on macOS: brew install bash" >&2; exit 2; }

set -euo pipefail

root="$(cd "$(dirname "$0")/../.." && pwd)"
here="$root/test/drill"
CLUSTER=${CLUSTER:-koinon-e1}
CLUSTER_DST=${CLUSTER_DST:-$CLUSTER-dst}
KEEP=${KEEP:-0}
RUN=${DRILL_RUN:-$(LC_ALL=C tr -dc 'a-f0-9' </dev/urandom | head -c 6 || true)}
OUT=${OUT:-$(mktemp -d "${TMPDIR:-/tmp}/drill.XXXXXX")}
mkdir -p "$OUT/bin"
status=1

if [[ -n ${DRILL_TOPOLOGY:-} ]]; then
  topology=$DRILL_TOPOLOGY
  SKIP_UP=1
  SKIP_BUILD=1
  [[ -n ${KUBECONFIG:-} && $KUBECONFIG != /dev/null ]] || { echo "DRILL_TOPOLOGY needs an explicit KUBECONFIG" >&2; exit 2; }
  kubeconfig=$KUBECONFIG
  created_cluster=0
else
  # This cluster's path on the shared registry (kind/imagerepo.sh): the topology copy names it for the
  # fake model image and, as `imageRegistry`, for the chart (drill_test.go passes it as image.registry).
  image_repo=$(CLUSTER="$CLUSTER" "$root/test/e2e/kind/imagerepo.sh")
  topology=$OUT/topology.yaml
  # The kind contexts follow CLUSTER and CLUSTER_DST (kind names them kind-<cluster>), so CLUSTER=other works. The base
  # values are the kind e2e's, with the placeholders filled in below (the harness digest exists after the build).
  [[ $CLUSTER != "$CLUSTER_DST" ]] || { echo "CLUSTER and CLUSTER_DST are both $CLUSTER: one Substrate holds one Koinon install (#1558)" >&2; exit 2; }
  base_values=$OUT/base-values.yaml
  sed -e "s#localhost:5001#$image_repo#g" -e "s#^context: .*#context: kind-$CLUSTER#" -e "s#^  context: .*#  context: kind-$CLUSTER_DST#" \
    -e "s#^valuesFile: .*#valuesFile: $base_values#" "$here/topology/kind.yaml" >"$topology"
  echo "imageRegistry: $image_repo" >>"$topology"
  SKIP_UP=${SKIP_UP:-0}
  SKIP_BUILD=${SKIP_BUILD:-0}
  kubeconfig=$OUT/kubeconfig
  created_cluster=1
fi

# The kube contexts the topology names (the source's first), read by the suite's own loader (test/drill/topctx).
# Nothing here may act on the kubeconfig's current context.
ctx_list=$(cd "$root" && go run ./test/drill/topctx "$topology") && [[ -n $ctx_list ]] || { echo "cannot read the kube contexts of the topology $topology" >&2; exit 2; }
mapfile -t ctxs <<<"$ctx_list"

cleanup() {
  local rc=$?
  if [[ -s $kubeconfig ]]; then
    local c n=0
    for c in "${ctxs[@]}"; do
      n=$((n + 1))
      # Diagnostics first: the sweep deletes the objects they describe.
      if [[ $status -ne 0 ]]; then
        {
          kubectl --kubeconfig "$kubeconfig" --context "$c" get pods -A -o wide
          kubectl --kubeconfig "$kubeconfig" --context "$c" get events -A --sort-by=.lastTimestamp
        } >"$OUT/cluster-state-$n.txt" 2>&1 || true
      fi
      if [[ $KEEP != 1 ]]; then
        local sweep_rc=0
        KUBECONFIG=$kubeconfig "$here/sweep.sh" "$RUN" --context "$c" >"$OUT/sweep-$n.log" 2>&1 || sweep_rc=$?
        cat "$OUT/sweep-$n.log" || true
        # A failed sweep is its own non-zero exit and one line; drill-result.json is not touched. On kind the
        # clusters are deleted below anyway, so the sweep stays outside the red signal there.
        if ((sweep_rc != 0)); then
          echo "FAIL: the sweep of run $RUN on context $c exited $sweep_rc (see $OUT/sweep-$n.log); objects may be left" >&2
          if [[ $created_cluster != 1 ]]; then ((rc != 0)) || rc=1; fi
        fi
      fi
    done
  fi
  if [[ $created_cluster == 1 && $KEEP != 1 && ${DRILL_KEEP_CLUSTER:-0} != 1 ]]; then
    CLUSTER="$CLUSTER" "$root/test/e2e/kind/down.sh" || true
    CLUSTER="$CLUSTER_DST" "$root/test/e2e/kind/down.sh" || true
  fi
  echo "logs, reports and drill-result.json in $OUT"
  exit "$rc"
}
trap cleanup EXIT

step() { echo "== $(date -u +%H:%M:%SZ) $*"; }


if [[ $SKIP_UP != 1 ]]; then
  # Two clusters, one Substrate each (#1558): the restored copy cannot share the source's Substrate. The registry is
  # shared (kind/registry.sh): the images are pushed once, under the source cluster's path, and both clusters pull them.
  step "prerequisites of the source's cluster $CLUSTER (kind/up.sh)"
  CLUSTER="$CLUSTER" "$root/test/e2e/kind/up.sh" 2>&1 | tee "$OUT/up.log"
  step "prerequisites of the restore's cluster $CLUSTER_DST (kind/up.sh)"
  CLUSTER="$CLUSTER_DST" "$root/test/e2e/kind/up.sh" 2>&1 | tee "$OUT/up-dst.log"
fi
if [[ $created_cluster == 1 ]]; then
  # One kubeconfig with both contexts. Each cluster's own file stays a temporary: only the merged file is used.
  kind get kubeconfig --name "$CLUSTER" >"$OUT/kubeconfig-src"
  kind get kubeconfig --name "$CLUSTER_DST" >"$OUT/kubeconfig-dst"
  KUBECONFIG="$OUT/kubeconfig-src:$OUT/kubeconfig-dst" kubectl config view --flatten >"$kubeconfig"
  rm -f "$OUT/kubeconfig-src" "$OUT/kubeconfig-dst"
  chmod 600 "$kubeconfig"
fi
if [[ $SKIP_BUILD != 1 ]]; then
  step "images (kind/images.sh)"
  CLUSTER="$CLUSTER" "$root/test/e2e/kind/images.sh" 2>&1 | tee "$OUT/images.log"
fi
if [[ $created_cluster == 1 ]]; then
  # The substrate overlay of the harness image, pinned by digest in the values (#1192), then Substrate on each cluster.
  # The installer allows agentd's identity of the install that will use the Substrate, so it needs that install's names:
  # the kind topology's (koinon-drill-src-{run}, koinon-drill-dst-{run}).
  if ! { grep -q '^  namespace: koinon-drill-src-{run}$' "$topology" && grep -q '^  namespace: koinon-drill-dst-{run}$' "$topology"; }; then
    echo "run.sh: the kind topology does not name koinon-drill-src-{run} and koinon-drill-dst-{run}" >&2
    exit 2
  fi
  # SKIP_UP=1 SKIP_BUILD=1 leaves both to the caller, who had them made already; the digest is read from the registry then.
  if [[ $SKIP_BUILD != 1 ]]; then
    step "Substrate: harness overlay (kind/substrate.sh harness)"
    harness_digest=$(OUT="$OUT" CLUSTER="$CLUSTER" "$root/test/e2e/kind/substrate.sh" harness | tail -n1)
  else
    harness_digest=$(docker buildx imagetools inspect "$image_repo/sandbox-substrate:e2e" --format '{{.Manifest.Digest}}')
  fi
  [[ $harness_digest =~ ^sha256:[0-9a-f]{64}$ ]] || { echo "no digest for the substrate overlay (got '$harness_digest')" >&2; exit 1; }
  # The base values of the kind e2e with the repository, the docker network's range and the harness digest filled in.
  kind_cidr=$(docker network inspect kind --format '{{range .IPAM.Config}}{{println .Subnet}}{{end}}' | grep -E '^[0-9]+\.[0-9]+\.[0-9]+\.[0-9]+/' | head -n1 || true)
  [[ -n $kind_cidr ]] || { echo "run.sh: no IPv4 subnet in docker network inspect kind" >&2; exit 1; }
  "$root/test/e2e/kind/values-rewrite.sh" "$root/test/e2e/kind/koinon-values.yaml" "$image_repo" "$kind_cidr" |
    sed "s#sha256:0\{64\}#$harness_digest#" >"$base_values"
  grep -q "$harness_digest" "$base_values" || { echo "the harness digest was not put into $base_values" >&2; exit 1; }
  if [[ $SKIP_UP != 1 ]]; then
    step "Substrate on the source's cluster (kind/substrate-install.sh)"
    OUT="$OUT" CLUSTER="$CLUSTER" KOINON_NAMESPACE="koinon-drill-src-$RUN" KOINON_RELEASE="koinon-drill-src-$RUN" \
      "$root/test/e2e/kind/substrate-install.sh"
    step "Substrate on the restore's cluster (kind/substrate-install.sh)"
    OUT="$OUT" CLUSTER="$CLUSTER_DST" IMAGE_REPO="$image_repo" KOINON_NAMESPACE="koinon-drill-dst-$RUN" KOINON_RELEASE="koinon-drill-dst-$RUN" \
      "$root/test/e2e/kind/substrate-install.sh"
  fi
fi

step "build the drill suite (go test -c)"
go test -c -o "$OUT/bin/drill.test" "$root/test/drill/"

step "run the drill (run $RUN)"
set +e
(
  cd "$here"
  KOINON_REQUIRE=drill \
  KOINON_DRILL_KUBECONFIG="$kubeconfig" \
  KOINON_DRILL_TOPOLOGY="$topology" \
  KOINON_DRILL_REPO="$root" \
  KOINON_DRILL_OUT="$OUT" \
  KOINON_DRILL_RUN="$RUN" \
  KOINON_DRILL_KEEP="$KEEP" \
  KOINON_DRILL_COMMIT="$(git -C "$root" rev-parse HEAD 2>/dev/null || true)" \
    "$OUT/bin/drill.test" -test.timeout 50m -ginkgo.v -ginkgo.timeout=45m \
      -ginkgo.junit-report="$OUT/junit.xml" -ginkgo.json-report="$OUT/report.json"
) 2>&1 | tee "$OUT/drill.log"
suite_rc=${PIPESTATUS[0]}
set -e

[[ -s $OUT/report.json ]] || { echo "the suite wrote no report.json (exit $suite_rc)" >&2; exit 1; }
[[ -s $OUT/drill-result.json ]] || { echo "the suite wrote no drill-result.json (exit $suite_rc)" >&2; exit 1; }

# The suite exits non-zero when a known-gap spec fails, and that is the point of a known gap: it is red
# in the report and does not make the job red. The exit code follows drill-result.json, whose verdict
# counts a known gap only for a spec with the known-gap label AND a "known gap: #N" message.
unexpected=$(jq '[.[].SpecReports[]
  | select(.LeafNodeType == "It")
  | select(.State == "failed" or .State == "panicked" or .State == "timedout" or .State == "interrupted" or .State == "aborted")
  | select(((.LeafNodeLabels // []) | index("known-gap")) | not)] | length' "$OUT/report.json")
ran=$(jq '[.[].SpecReports[] | select(.LeafNodeType == "It" and .State == "passed")] | length' "$OUT/report.json")
gaps=$(jq -r '[.knownGaps[]? | .issue + " " + .name] | join(", ")' "$OUT/drill-result.json")
echo
echo "drill: $ran spec(s) passed, $unexpected failed outside the known gaps; known gaps failing: ${gaps:-none}"
jq -r '.checks[] | "  \(.verdict)\t\(.name)\t\(.issue // "")"' "$OUT/drill-result.json"
jq -r '"RTO \(.timings.rtoSeconds) s, RPO \(.timings.rpoSeconds) s (recorded, no targets)"' "$OUT/drill-result.json"
verdict=$(jq -r '.verdict' "$OUT/drill-result.json")
echo "verdict: $verdict"
if [[ $verdict != pass ]] || (( unexpected > 0 || ran == 0 )); then exit 1; fi
status=0
