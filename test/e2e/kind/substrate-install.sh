#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
#
# Installs Agent Substrate on one kind cluster with the quickstart's substrate-install block (`koinon-api substrate
# install --platform kind`, the gVisor class only). test/e2e/run.sh and the restore drill (test/drill/run.sh, which
# installs it on two clusters: one Substrate holds one Koinon install, #1558) call it after kind/up.sh and the image build.
# Every kubectl and helm call of the installer names the kube context of the cluster (substrate.sh tools).
#
#   CLUSTER=koinon-e1     the kind cluster
#   OUT=<dir>             logs (substrate-install-<cluster>.log); the binary and the admin kubeconfig stay outside it
#   IMAGE_REPO=<repo>     the image repository the probe pods pull koinon-api from (default: this cluster's, kind/imagerepo.sh);
#                         a second cluster of one run uses the first one's, where the build pushed
#   KOINON_NAMESPACE, KOINON_RELEASE  the namespace and release of the Koinon install that will use this Substrate, when they
#                         are not the quickstart's (koinon, koinon): the installer puts agentd's identity of that
#                         namespace on the router's allow-list, and the install preflight checks it. The restore drill sets
#                         them: its installs are koinon-drill-src-<run> and koinon-drill-dst-<run>.
# SUBSTRATE_SOURCE, SUBSTRATE_CACHE and GVISOR_MIRROR are described in kind/substrate.sh.

# Needs bash 5 (ADR 0090); keep this line above any bash 4+ syntax.
[ "${BASH_VERSINFO:-0}" -ge 5 ] || { echo "Koinon's scripts need bash 5 or newer (this is $BASH_VERSION); on macOS: brew install bash" >&2; exit 2; }

set -euo pipefail

CLUSTER=${CLUSTER:-koinon-e1}
here="$(cd "$(dirname "$0")" && pwd)"
root="$(cd "$here/../../.." && pwd)"
OUT=${OUT:-$(mktemp -d "${TMPDIR:-/tmp}/substrate-install.XXXXXX")}
mkdir -p "$OUT"
# The koinon-api build, its wrapper (gvisor class only) and the admin kubeconfig stay outside $OUT: CI uploads $OUT as an
# artifact (7 days).
tools=$(mktemp -d "${TMPDIR:-/tmp}/substrate-tools.XXXXXX")
trap 'rm -rf "$tools"' EXIT

# A plain command, so set -e stops the run when it fails.
TOOLS="$tools" OUT="$OUT" CLUSTER="$CLUSTER" "$here/substrate.sh" tools >"$tools/vars"
mapfile -t vars <"$tools/vars"
# The block names the variables it needs; each must come back as NAME=<value>, so the list lives only in quickstart.e1.
for want in $(E1_FILE="$root/test/e2e/commands/quickstart.e1" "$root/hack/docs-e1.sh" show substrate-install | grep -oE '\$[A-Z_]+' | tr -d '$' | sort -u); do
  grep -qE "^$want=.+" "$tools/vars" || { echo "substrate-install.sh: substrate.sh tools gives no value for $want, which the substrate-install block needs" >&2; exit 1; }
done
# The kind values turn the egress callout on (ADR 0139 slice 1, #2002): Substrate then asks it, with --egress-callout.
callout=()
grep -qxF '  egressCallout: {mode: callout}' "$here/koinon-values.yaml" && callout=(--egress-callout callout)
if [[ -n ${KOINON_NAMESPACE:-} || -n ${KOINON_RELEASE:-} || ${#callout[@]} -gt 0 ]]; then
  # The quickstart's block, with the flags that name the other install. The block itself stays the one that the guide shows.
  block=$(E1_FILE="$root/test/e2e/commands/quickstart.e1" "$root/hack/docs-e1.sh" show substrate-install)
  block="$block --koinon-namespace \"${KOINON_NAMESPACE:-koinon}\" --koinon-release \"${KOINON_RELEASE:-koinon}\" ${callout[*]}"
  (cd "$tools" && env "PATH=$tools:$PATH" "${vars[@]}" bash -euo pipefail -c "$block") 2>&1 | tee "$OUT/substrate-install-$CLUSTER.log"
else
  env "PATH=$tools:$PATH" "E1_WORKDIR=$tools" "E1_FILE=$root/test/e2e/commands/quickstart.e1" "${vars[@]}" \
    "$root/hack/docs-e1.sh" run substrate-install 2>&1 | tee "$OUT/substrate-install-$CLUSTER.log"
fi
