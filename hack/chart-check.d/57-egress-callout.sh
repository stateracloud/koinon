# SPDX-License-Identifier: Apache-2.0
#
# shellcheck shell=bash disable=SC2154
# Chart assertions: the egress callout of koinon-gateway (ADR 0139 decisions 2 and 5, slice 1, issue #2002).
# Sourced in order by hack/chart-check.sh; it uses that script's helpers (render, render_default, has, lacks, fail)
# and docof and nocomment of 44-substrate-worker.sh.

eco_on=(-f "$CHART/ci/egress-callout-values.yaml")
eco_only=(--show-only templates/gateway-egress-callout.yaml)

# off (the default) renders nothing of the callout, and no rule of the Substrate fence names it.
lacks "egress callout renders nothing by default" 'component: gateway-callout' -f "$CHART/ci/substrate-values.yaml"
lacks "egress callout off adds no fence rule" 'port: callout' -f "$CHART/ci/substrate-values.yaml"

# callout: a Deployment of its own, two copies, spread, a PDB, a headless Service, a NetworkPolicy with no egress.
has "egress callout runs koinon-gateway in its mode" '^            - egress-callout$' "${eco_on[@]}" "${eco_only[@]}"
has "egress callout runs two copies" '^  replicas: 2$' "${eco_on[@]}" "${eco_only[@]}"
has "egress callout rollout keeps every copy until the new one is ready" 'maxUnavailable: 0$' "${eco_on[@]}" "${eco_only[@]}"
has "egress callout copies spread over nodes" 'topologyKey: kubernetes.io/hostname$' "${eco_on[@]}" "${eco_only[@]}"
has "egress callout has a PodDisruptionBudget" '^kind: PodDisruptionBudget$' "${eco_on[@]}" "${eco_only[@]}"
has "egress callout Service is headless" '^  clusterIP: None$' "${eco_on[@]}" "${eco_only[@]}"
has "egress callout permits the model listener" '--gateway-listener=koinon-model-gateway\.koinon\.svc\.cluster\.local:8080$' "${eco_on[@]}" "${eco_only[@]}"
has "egress callout permits the MCP listener" '--gateway-listener=koinon-mcp-gateway\.koinon\.svc\.cluster\.local:8080$' "${eco_on[@]}" "${eco_only[@]}"
has "egress callout permits the egress listener" '--gateway-listener=koinon-mcp-gateway\.koinon\.svc\.cluster\.local:8081$' "${eco_on[@]}" "${eco_only[@]}"
lacks "egress callout without the egress listener does not permit its port" ':8081$' -f "$CHART/ci/substrate-values.yaml" \
	--set gateway.egressCallout.mode=callout --set gateway.mcp.koinon.egress.enabled=false "${eco_only[@]}"
has "egress callout admits atenet-egress only" '--client-id=spiffe://cluster\.local/ns/ate-system/sa/atenet-egress$' "${eco_on[@]}" "${eco_only[@]}"
has "egress callout serves a servicedns pod certificate" 'signerName: servicedns\.podcert\.ate\.dev/identity$' "${eco_on[@]}" "${eco_only[@]}"
has "egress callout verifies clients with the podidentity CA" 'signerName: podidentity\.podcert\.ate\.dev/identity$' "${eco_on[@]}" "${eco_only[@]}"
lacks "egress callout mounts no ServiceAccount token" 'automountServiceAccountToken: true' "${eco_on[@]}" "${eco_only[@]}"
lacks "egress callout follows no State stream" '--state-url' "${eco_on[@]}" "${eco_only[@]}"

eco_np=$(render "${eco_on[@]}" "${eco_only[@]}" | docof 'kind: NetworkPolicy\n' | nocomment)
[[ -n $eco_np ]] || fail "egress callout renders no NetworkPolicy"
grep -Eq '^  egress: \[\]$' <<<"$eco_np" || fail "egress callout NetworkPolicy has egress rules: it must have no route at all"
grep -Eq '^  policyTypes: \[Ingress, Egress\]$' <<<"$eco_np" || fail "egress callout NetworkPolicy does not fence egress"
grep -Eq 'app: atenet-egress$' <<<"$eco_np" || fail "egress callout NetworkPolicy does not admit atenet-egress"
if grep -Eq 'ipBlock|0\.0\.0\.0/0' <<<"$eco_np"; then fail "egress callout NetworkPolicy names an address block"; fi

# The Substrate control-plane fence lets atenet-egress reach the callout port, by name.
eco_fence=$(render "${eco_on[@]}" --show-only templates/substrate-networkpolicy.yaml |
	docof 'NetworkPolicy\nmetadata:\n  name: koinon-substrate-control\n' | nocomment)
[[ -n $eco_fence ]] || fail "the Substrate control-plane NetworkPolicy koinon-substrate-control does not render"
grep -Eq 'component: gateway-callout$' <<<"$eco_fence" || fail "the Substrate fence does not let atenet-egress reach the egress callout"
grep -Eq 'port: callout, protocol: TCP' <<<"$eco_fence" || fail "the Substrate fence does not name the callout port"

# on is not built (slice 2); one copy and an unknown step are refused.
for bad in "gateway.egressCallout.mode=on:slice 2" "gateway.egressCallout.replicas=1:at least 2|minimum" "gateway.egressCallout.mode=open:off|enum"; do
	set_arg=${bad%%:*}
	want=${bad#*:}
	if err=$(render -f "$CHART/ci/substrate-values.yaml" --set gateway.egressCallout.mode=callout --set "$set_arg" 2>&1 >/dev/null); then
		fail "egress callout accepts $set_arg"
	elif ! grep -Eq -- "$want" <<<"$err"; then
		fail "egress callout refuses $set_arg for another reason: $err"
	fi
done
