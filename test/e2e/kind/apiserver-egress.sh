#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
#
# Kind proof (`make test-fence-kind`; the e2e-kind workflow runs it after the quickstart; the chart check in
# hack/chart-check.sh is the render-only part). Proof for issue #1172 (ADR 0120 amendment 10): a pod behind the Substrate fence reaches the Kubernetes API server
# through the chart's ports-only egress rule, with NO address listed, and cannot reach another port.
#
# It makes its own throwaway kind cluster (default CNI, kindnet, which enforces NetworkPolicy on kind v0.33),
# renders the chart's fence policies with `helm template`, applies them, and probes from long-lived pods:
#   1. an unfenced pod reaches a server pod on 6443 and on 8080 (the control, so the closed port below is the policy);
#   2. the fenced pod (the label the podcert policy selects) cannot reach the server on 8080;
#   3. the fenced pod reaches the server on 6443: the rule names ports and no address, so any address works;
#   4. SMOKE only: the fenced pod reaches the `kubernetes` Service (ClusterIP, port 443). It does not prove the rule:
#      the Service forwards to a node address and kindnet does not filter traffic to a node address;
#   5. the rendered policies carry no ipBlock;
#   6. in ate-system (substrate-networkpolicy.yaml): a pod labelled app=atenet-egress (a control-plane pod outside
#      apiServerApps: it has no API server client) cannot reach the server on 6443, and pods labelled app=atelet and
#      app=atenet-router (in apiServerApps: the router watches EndpointSlices) can;
#   7. a pod labelled app=k8s-credential-provider (apiOnlyApps) can reach the server on 6443;
#   8. in the workers namespace (the workers policy applied): a worker pod cannot reach the server on 6443.
# No cluster but its own is touched: every kubectl and helm call takes the kubeconfig file of this cluster.
# Needs docker, kind, kubectl and helm 4. KEEP_CLUSTER=1 keeps the cluster for debugging.

# Needs bash 5 (ADR 0090); keep this line above any bash 4+ syntax.
[ "${BASH_VERSINFO:-0}" -ge 5 ] || { echo "Koinon's scripts need bash 5 or newer (this is $BASH_VERSION); on macOS: brew install bash" >&2; exit 2; }

set -Eeuo pipefail

here=$(cd "$(dirname "$0")" && pwd)
root=$(cd "$here/../../.." && pwd)
CLUSTER=${CLUSTER:-koinon-apiegress}
NODE_IMAGE=$(sed -n 's/^NODE_IMAGE=//p' "$here/up.sh")
PROBE_IMAGE=postgres:18-alpine # busybox nc; already pulled by the test suites
tmp=$(mktemp -d "${TMPDIR:-/tmp}/apiegress.XXXXXX")
export KUBECONFIG="$tmp/kubeconfig"
k() { kubectl --kubeconfig "$KUBECONFIG" "$@"; }
fail() { echo "FAIL: $*" >&2; exit 1; }

cleanup() {
	if [[ ${KEEP_CLUSTER:-0} != 1 ]]; then kind delete cluster --name "$CLUSTER" >/dev/null 2>&1 || true; fi
	rm -rf "$tmp"
}
trap cleanup EXIT

kind delete cluster --name "$CLUSTER" >/dev/null 2>&1 || true
kind create cluster --name "$CLUSTER" --image "$NODE_IMAGE" --kubeconfig "$KUBECONFIG" --wait 180s
docker image inspect "$PROBE_IMAGE" >/dev/null 2>&1 || docker pull "$PROBE_IMAGE"
kind load docker-image "$PROBE_IMAGE" --name "$CLUSTER"

# The chart's own policies (the fence template), with the default ports and no address.
k create namespace ate-system >/dev/null
k create namespace otel-system >/dev/null
k create namespace podcertificate-controller-system >/dev/null
k create namespace unfenced >/dev/null
helm template koinon "$root/charts/koinon" --namespace koinon \
	-f "$root/charts/koinon/ci/substrate-values.yaml" \
	--show-only templates/substrate-fence-networkpolicy.yaml >"$tmp/fence.yaml"
helm template koinon "$root/charts/koinon" --namespace koinon \
	-f "$root/charts/koinon/ci/substrate-values.yaml" \
	--show-only templates/substrate-networkpolicy.yaml >"$tmp/substrate.yaml"
if grep -q 'ipBlock' "$tmp/fence.yaml"; then fail "the fence must not name an address"; fi
grep -q 'port: 6443, protocol: TCP' "$tmp/fence.yaml" || fail "the fence must open the API server ports"
k apply -f "$tmp/fence.yaml" >/dev/null
if grep -q 'ipBlock' "$tmp/substrate.yaml"; then fail "the Substrate policies must not name an address"; fi
grep -q 'name: koinon-substrate-api-server' "$tmp/substrate.yaml" || fail "the Substrate policies must carry the API server policy"
k create namespace ate-workers >/dev/null
k apply -f "$tmp/substrate.yaml" >/dev/null

# kindnet (kube-network-policies) enforces per packet, but a pod joins its pod-IP set a moment after it starts, so a
# short-lived probe pod can finish before the rules apply to it (the packets bypass). Each probe pod is therefore
# long-lived, and a check execs into it after the pod is Ready.
pod() { # pod <namespace> <name> <labels>: a Ready pod that sleeps
	local ns=$1 name=$2 labels=$3
	k run "$name" -n "$ns" --image "$PROBE_IMAGE" --image-pull-policy=Never --restart=Never ${labels:+--labels "$labels"} \
		--command -- sleep 3600 >/dev/null
	k wait -n "$ns" --for=condition=Ready "pod/$name" --timeout=90s >/dev/null
}
nc_rc() { # nc_rc <namespace> <pod> <ip> <port>: exit code of a 3-second TCP connect (0 open)
	k exec -n "$1" "$2" -- sh -c "nc -z -w 3 $3 $4 >/dev/null 2>&1; echo \$?" | tail -1
}

closes() { # closes <namespace> <pod>: 0 when the server's port 8080 closes for the pod within a minute
	local deadline=$((SECONDS + 60))
	while ((SECONDS < deadline)); do
		[[ $(nc_rc "$1" "$2" "$sip" 8080) == 0 ]] || return 0
		sleep 1 # an open port answers at once, so the tries alone do not wait
	done
	return 1
}

# A server pod outside the fence listens on 6443 and on 8080. Traffic to a node address does not pass the forward
# path that kindnet filters, so another pod is the honest target for the "any address, only these ports" claim.
k run server -n unfenced --image "$PROBE_IMAGE" --image-pull-policy=Never --restart=Never \
	--command -- sh -c 'nc -lk -p 6443 -e true & nc -lk -p 8080 -e true & wait' >/dev/null
k wait -n unfenced --for=condition=Ready pod/server --timeout=90s >/dev/null
sip=$(k get pod server -n unfenced -o jsonpath='{.status.podIP}')
fns=podcertificate-controller-system
pod "$fns" fenced "app=podcertificate-controller"
pod unfenced control ""

[[ $(nc_rc unfenced control "$sip" 6443) == 0 ]] || fail "the control: an unfenced pod must reach the server on 6443"
[[ $(nc_rc unfenced control "$sip" 8080) == 0 ]] || fail "the control: an unfenced pod must reach the server on 8080, else the checks below prove nothing"
echo "ok: control, an unfenced pod reaches both ports of the server"

# Wait until the fence applies to the pod: port 8080 closes (up to about a minute). Then the checks must hold at once.
closes "$fns" fenced || fail "the fenced pod can still reach port 8080: the fence does not apply (does the CNI enforce NetworkPolicy?)"
echo "ok: the fenced pod cannot reach another port (8080)"
[[ $(nc_rc "$fns" fenced "$sip" 6443) == 0 ]] || fail "the fenced pod must reach TCP 6443 at any address (the rule names ports, not addresses)"
echo "ok: the fenced pod reaches TCP 6443 at an address that is not the API server"
csip=$(k get service kubernetes -n default -o jsonpath='{.spec.clusterIP}')
[[ $(nc_rc "$fns" fenced "$csip" 443) == 0 ]] || fail "the fenced pod must reach the kubernetes Service on 443"
echo "ok (smoke, not proof of the rule): the fenced pod reaches the kubernetes Service $csip:443"
[[ $(nc_rc "$fns" fenced "$sip" 8080) != 0 ]] || fail "the fenced pod reached port 8080 on a second probe"

# The Substrate policies of ate-system: atenet-egress is fenced by the control policy and not in apiServerApps (wait
# until its fence applies: port 8080 closes); atelet and atenet-router are in apiServerApps.
pod ate-system egress "app=atenet-egress"
pod ate-system atelet "app=atelet"
pod ate-system router "app=atenet-router"
wait_fenced() { # wait_fenced <namespace> <pod>: port 8080 closes once the fence applies to the pod
	closes "$1" "$2" || fail "the $2 pod in $1 can still reach port 8080: the Substrate fence does not apply"
}
wait_fenced ate-system egress
[[ $(nc_rc ate-system egress "$sip" 6443) != 0 ]] || fail "a pod labelled atenet-egress must NOT reach TCP 6443 at an address outside the control plane"
echo "ok: a pod labelled atenet-egress cannot reach the server on 6443"
wait_fenced ate-system atelet
[[ $(nc_rc ate-system atelet "$sip" 6443) == 0 ]] || fail "a pod labelled atelet must reach TCP 6443 (apiServerApps)"
echo "ok: a pod labelled atelet reaches the server on 6443"
wait_fenced ate-system router
[[ $(nc_rc ate-system router "$sip" 6443) == 0 ]] || fail "a pod labelled atenet-router must reach TCP 6443 (apiServerApps: EndpointSlice watch)"
echo "ok: a pod labelled atenet-router reaches the server on 6443"
pod ate-system apionly "app=k8s-credential-provider"
wait_fenced ate-system apionly
[[ $(nc_rc ate-system apionly "$sip" 6443) == 0 ]] || fail "a pod labelled k8s-credential-provider must reach TCP 6443 (apiOnlyApps)"
echo "ok: a pod labelled k8s-credential-provider (apiOnlyApps) reaches the server on 6443"

# A worker pod (the workers policy selects every pod of the namespace): no route to 6443 at any address.
pod ate-workers worker "ate.dev/worker-pool=probe"
wait_fenced ate-workers worker
[[ $(nc_rc ate-workers worker "$sip" 6443) != 0 ]] || fail "a worker pod must NOT reach TCP 6443: workers get no API server route (ADR 0120 section 2.4)"
echo "ok: a worker pod in the workers namespace cannot reach the server on 6443"
echo "PASS"
