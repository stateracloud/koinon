#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
#
# E1 prerequisites (ADR 0049: not on the quickstart clock): a single-node kind cluster with
# kube-network-policies and the CloudNativePG operator. Taken from spike S1 (docs/spikes/kind.md), plus CNPG.
# test/e2e/run.sh installs Agent Substrate after this script, with the quickstart's substrate-install block.
# Every kubectl/helm call names --context kind-$CLUSTER; nothing else is touched.

# Needs bash 5 (ADR 0090); keep this line above any bash 4+ syntax.
[ "${BASH_VERSINFO:-0}" -ge 5 ] || { echo "Koinon's scripts need bash 5 or newer (this is $BASH_VERSION); on macOS: brew install bash" >&2; exit 2; }

set -euo pipefail

CLUSTER=${CLUSTER:-koinon-e1}
CTX="kind-${CLUSTER}"
# kind v0.33.0 default node image (Kubernetes 1.37.0).
NODE_IMAGE=kindest/node:v1.37.0@sha256:a1ed56cfb0e7b93589bdf97c8cd566405a265939e3620fc4f5de89adff580ae5

# kind v0.33's kindnet already enforces NetworkPolicy (proof: test/e2e/kind/apiserver-egress.sh). This add-on stays as the
# explicit engine (spike S1 found the older kindnet did not), so the chart's policies never depend on the node image's CNI.
KNP_VERSION=v1.1.2
KNP_SHA256=a8345bd40f74e812c7f2e13c40a841d4d6c7b1fc22e245750116072807a0f4ba
KNP_URL="https://raw.githubusercontent.com/kubernetes-sigs/kube-network-policies/${KNP_VERSION}/install.yaml"

# CloudNativePG operator: release manifest pinned by SHA-256, operator image pinned by digest.
CNPG_VERSION=1.30.1
CNPG_SHA256=37237f145d8138256ea25ae830f87759255665ff08f8d552fdd8224a5ec032fb
CNPG_IMAGE_DIGEST=sha256:923c267ec29636db3bee20f993d0ec4973fa22998e1adad37da79e4d32b5bc07
CNPG_URL="https://github.com/cloudnative-pg/cloudnative-pg/releases/download/v${CNPG_VERSION}/cnpg-${CNPG_VERSION}.yaml"

here="$(cd "$(dirname "$0")" && pwd)"
# shellcheck source=test/e2e/kind/parts.sh
source "$here/parts.sh"
K=(kubectl --context "$CTX")
tmp=$(mktemp -d "${TMPDIR:-/tmp}/up.XXXXXX")
trap 'kill_parts; rm -rf "$tmp"' EXIT

t0=$(date +%s)
step() { echo "== $(date -u +%H:%M:%SZ) $*"; ts=$(date +%s); }
done_step() { echo "-- $1: $(( $(date +%s) - ts ))s"; }

# The push registry and the pull-through caches (#45) outlive the cluster; they start before it so a
# cache is warm for the first pull, and join the kind network at start (registry.sh creates it as kind
# would, #956), before any push; attach writes the nodes' hosts.toml and the ConfigMap.
step "local registry and pull-through caches"
"$here/registry.sh" start
done_step registry-start

# The add-ons do not depend on each other once the cluster is up (#572): fetch the two manifests together,
# apply them, then wait for the rollouts together. `bg` starts a part in its own process group, `wait_all` fails when any part
# failed and then ends every other part's whole process tree (parts.sh).
step "kind create cluster $CLUSTER"
if kind get clusters 2>/dev/null | grep -qx "$CLUSTER"; then
  echo "cluster $CLUSTER exists; reusing it"
else
  kind create cluster --name "$CLUSTER" --image "$NODE_IMAGE" --config "$here/kind-config.yaml" --wait 120s
fi
done_step kind

step "registry attach"
"$here/registry.sh" attach "$CLUSTER"
done_step registry-attach

step "fetch the add-on manifests (kube-network-policies $KNP_VERSION, CloudNativePG $CNPG_VERSION)"
bg "$here/../../../hack/fetch-pinned.sh" "$KNP_URL" "$KNP_SHA256" "$tmp/knp.yaml"
bg "$here/../../../hack/fetch-pinned.sh" "$CNPG_URL" "$CNPG_SHA256" "$tmp/cnpg.yaml"
wait_all
done_step fetch

step "apply the add-ons"
sed -i.bak "s#image: ghcr.io/cloudnative-pg/cloudnative-pg:${CNPG_VERSION}\$#image: ghcr.io/cloudnative-pg/cloudnative-pg:${CNPG_VERSION}@${CNPG_IMAGE_DIGEST}#" "$tmp/cnpg.yaml"
grep -q "@${CNPG_IMAGE_DIGEST}" "$tmp/cnpg.yaml" || { echo "CNPG image pin not applied" >&2; exit 1; }
"${K[@]}" apply -f "$tmp/knp.yaml"
"${K[@]}" apply --server-side -f "$tmp/cnpg.yaml"
done_step apply

step "wait for kube-network-policies and CloudNativePG, together"
bg "${K[@]}" -n kube-system rollout status ds/kube-network-policies --timeout=120s
bg "${K[@]}" -n cnpg-system rollout status deploy/cnpg-controller-manager --timeout=180s
wait_all
done_step rollouts

echo "-- total up: $(( $(date +%s) - t0 ))s"
