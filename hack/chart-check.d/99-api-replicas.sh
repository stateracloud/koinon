# SPDX-License-Identifier: Apache-2.0
#
# shellcheck shell=bash disable=SC2154
# Chart assertions: koinon-api runs two replicas, spread over nodes, with a PodDisruptionBudget (#1837).
# Sourced in order by hack/chart-check.sh; it uses that script's helpers (render, has, lacks, ...).

# Every gateway copy is ready only while koinon-api answers its State Report within the lease (ADR 0132 decision 6),
# so the defaults run two koinon-api replicas and a node drain evicts them one at a time.
api_deploy() { render --show-only templates/deployments.yaml "$@" | awk 'BEGIN{RS="\n---\n"} /kind: Deployment/ && /component: api\n/'; }
api_pdb() { render "$@" | awk 'BEGIN{RS="\n---\n"} /kind: PodDisruptionBudget/ && /component: api\n/'; }

doc=$(api_deploy)
grep -Eq '^  replicas: 2$' <<<"$doc" || fail "koinon-api runs 2 replicas by default"
spread=$(grep -A8 'topologySpreadConstraints:' <<<"$doc" || true)
for want in 'maxSkew: 1' 'topologyKey: kubernetes.io/hostname' 'whenUnsatisfiable: ScheduleAnyway' 'app.kubernetes.io/component: api'; do
  grep -Fq "$want" <<<"$spread" || fail "koinon-api spreads its replicas over nodes ($want)"
done

pdb=$(api_pdb)
[[ -n $pdb ]] || fail "koinon-api has a PodDisruptionBudget by default"
grep -Eq '^  maxUnavailable: 1$' <<<"$pdb" || fail "koinon-api PodDisruptionBudget lets one pod go at a time"
grep -Fq 'app.kubernetes.io/component: api' <<<"$pdb" || fail "koinon-api PodDisruptionBudget selects the koinon-api pods"
grep -Eq '^  maxUnavailable: 2$' <<<"$(api_pdb --set api.replicas=4 --set api.podDisruptionBudget.maxUnavailable=2)" \
  || fail "koinon-api PodDisruptionBudget follows api.podDisruptionBudget.maxUnavailable"

# One replica: no budget, as for koinon-agentd (a budget for one pod blocks every drain or allows everything).
grep -Eq '^  replicas: 1$' <<<"$(api_deploy --set api.replicas=1)" || fail "api.replicas=1 runs one koinon-api replica"
[[ -z $(api_pdb --set api.replicas=1) ]] || fail "no koinon-api PodDisruptionBudget with api.replicas=1"

# The lease alert: it fires when the readiness lease of a gateway copy is 6 s old (the lease is 10 s), now or at a
# renewal in the last 10 minutes, and is silent in restore hold.
pr_only=(--set metrics.prometheusRule.enabled=true --api-versions monitoring.coreos.com/v1/PrometheusRule --show-only templates/prometheusrule.yaml)
has "gateway lease alert" 'alert: KoinonGatewayStateLeaseNearLimit$' "${pr_only[@]}"
has "gateway lease alert reads the age now" 'max\(koinon_gateway_state_lease_age_seconds\) >= 6$' "${pr_only[@]}"
has "gateway lease alert reads the age at each renewal, in both forms of le" \
  'koinon_gateway_state_lease_renewal_age_seconds_bucket\{le=~"6\|6\.0"\}\[10m\]' "${pr_only[@]}"
has "gateway lease alert is silent in restore hold" 'unless on \(\) max\(koinon_restore_hold\) == 1$' "${pr_only[@]}"
