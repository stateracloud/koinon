# SPDX-License-Identifier: Apache-2.0
#
# shellcheck shell=bash disable=SC2154,SC2046,SC2206,SC2015
# Chart assertions: koinon-gateway, the model path (ADR 0097, issue #279).
# Sourced in order by hack/chart-check.sh; it uses that script's helpers (render, has, lacks, ...).

model=()
model_only=(--show-only templates/gateway-koinon-model.yaml)

has "model gateway pods render by default" 'component: model-gateway'

has "model gateway runs two replicas" '^  replicas: 2$' "${model[@]}" "${model_only[@]}"
has "model gateway rollout keeps every pod until the new one is ready" 'maxUnavailable: 0$' "${model[@]}" "${model_only[@]}"
has "model gateway pods spread over nodes" 'topologyKey: kubernetes.io/hostname$' "${model[@]}" "${model_only[@]}"
has "model gateway serves the model path only" '--mcp-path=false$' "${model[@]}" "${model_only[@]}"
has "model gateway turns the model path on" '--model-path$' "${model[@]}" "${model_only[@]}"
# #1778: each copy enforces its share of a budget limit, so it is told the replica count.
has "model gateway is told its copy count" '--model-copies=2$' "${model[@]}" "${model_only[@]}"
has "model gateway copy count follows the replicas" '--model-copies=3$' "${model[@]}" "${model_only[@]}" --set gateway.model.koinon.replicas=3
# A copy whose share is spent waits for the next push of the ledger: the reconciler's resync interval.
has "model gateway is told the budget push interval" '--budget-push-interval=30s$' "${model[@]}" "${model_only[@]}"
has "model gateway push interval follows the reconciler" '--budget-push-interval=45s$' "${model[@]}" "${model_only[@]}" --set reconciler.resyncInterval=45s
# The wait must be from 1s to 1m (ADR 0097 amendment of 2026-12-11, rule 5); unset or 0 is the reconciler's 30s default.
has "model gateway push interval of 0 is the 30s default" '--budget-push-interval=30s$' "${model[@]}" "${model_only[@]}" --set reconciler.resyncInterval=0s
has "model gateway push interval unset is the 30s default" '--budget-push-interval=30s$' "${model[@]}" "${model_only[@]}" --set reconciler.resyncInterval=null
has "model gateway push interval of 1m is accepted" '--budget-push-interval=1m$' "${model[@]}" "${model_only[@]}" --set reconciler.resyncInterval=1m
for v in 500ms 2m; do
  if err=$(render "${model[@]}" "${model_only[@]}" --set reconciler.resyncInterval=$v 2>&1 >/dev/null); then
    fail "model gateway accepts the push interval $v, outside 1s to 1m"
  elif ! grep -Eq -- 'resyncInterval is "'"$v"'".* from 1s to 1m' <<<"$err"; then
    fail "model gateway refuses the push interval $v for another reason: $err"
  fi
done
if "$HELM" template koinon "$CHART" --namespace koinon --set execution.substrate.allowUnhardened=true "${model[@]}" --set gateway.model.koinon.replicas=1 >/dev/null 2>&1; then
  fail "model gateway accepts one replica"
fi
for p in 15020 15021; do
  if "$HELM" template koinon "$CHART" --namespace koinon --set execution.substrate.allowUnhardened=true "${model[@]}" --set gateway.model.koinon.port=$p >/dev/null 2>&1; then
    fail "model gateway accepts port $p, the fixed metrics or health port"
  fi
done

has "model gateway grace period is the drain timeout plus 35" 'terminationGracePeriodSeconds: 665$' "${model[@]}" "${model_only[@]}"
has "model gateway is told the drain timeout" '--drain-timeout=630s$' "${model[@]}" "${model_only[@]}"
# A drain shorter than the maximum stream length (600 s, modelgateway.MaxStream) would cut each model call in flight at a rollout (#1835).
if "$HELM" template koinon "$CHART" --namespace koinon --set execution.substrate.allowUnhardened=true "${model[@]}" --set gateway.model.koinon.drainTimeoutSeconds=599 >/dev/null 2>&1; then
  fail "model gateway accepts a drain timeout shorter than the maximum stream length"
fi
has "model gateway accepts a drain timeout equal to the maximum stream length" '--drain-timeout=600s$' "${model[@]}" --set gateway.model.koinon.drainTimeoutSeconds=600 "${model_only[@]}"
# #1836: the caps of each copy. A call over one gets 503 with Retry-After before the provider is called.
has "model gateway is told its call cap" '--model-max-calls=20$' "${model[@]}" "${model_only[@]}"
has "model gateway is told its byte budget" '--model-max-mib=96$' "${model[@]}" "${model_only[@]}"
has "model gateway call cap follows the value" '--model-max-calls=8$' "${model[@]}" "${model_only[@]}" --set gateway.model.koinon.maxCalls=8
has "model gateway byte budget follows the value" '--model-max-mib=81$' "${model[@]}" "${model_only[@]}" --set gateway.model.koinon.maxInFlightMiB=81
# A byte budget below 81 MiB cannot hold one call's largest request body and buffered answer; no cap is no bound.
# The process takes at most 1048576 MiB.
for bad in maxCalls=0 maxInFlightMiB=80 maxInFlightMiB=1048577; do
  if "$HELM" template koinon "$CHART" --namespace koinon --set execution.substrate.allowUnhardened=true "${model[@]}" --set "gateway.model.koinon.$bad" >/dev/null 2>&1; then
    fail "model gateway accepts $bad"
  fi
done
has "model gateway is told the shutdown delay" '--shutdown-delay=5s$' "${model[@]}" "${model_only[@]}"
has "model gateway readiness is /readyz" 'path: /readyz,' "${model[@]}" "${model_only[@]}"
# 62-gateway-probes.sh checks the probe timing against the staterev constants (ADR 0132 decision 6).
has "model gateway liveness is /healthz" 'path: /healthz,' "${model[@]}" "${model_only[@]}"
has "model gateway has a PodDisruptionBudget" '^kind: PodDisruptionBudget$' "${model[@]}" "${model_only[@]}"
has "model gateway image is built from image.registry" 'image: ghcr.io/stateracloud/koinon/gateway:' "${model[@]}" "${model_only[@]}"

# Secret custody: no database login, no key-encryption key, no Kubernetes API token.
lacks "model gateway mounts no KEK" 'kek|KEK' "${model[@]}" "${model_only[@]}"
lacks "model gateway has no database login" 'KOINON_DATABASE|secretKeyRef|postgres' "${model[@]}" "${model_only[@]}"
n=$(render "${model[@]}" "${model_only[@]}" | grep -c 'automountServiceAccountToken: false' || true)
[ "$n" = 2 ] || fail "model gateway mounts a service account token ($n of 2 places say false)"
has "model gateway mounts the provider keys read-only" 'mountPath: /secrets/providers$' "${model[@]}" "${model_only[@]}"
has "model gateway reads the State stream token from its projected pod token" '--state-token-file=/var/run/koinon/api/token$' "${model[@]}" "${model_only[@]}"
has "model gateway runs with a read-only root" 'readOnlyRootFilesystem: true$' "${model[@]}" "${model_only[@]}"

# Network: the State listener admits the pods, and the pods have a NetworkPolicy of their own.
model_api_np=$(netpol_doc koinon-api "${model[@]}")
grep -q 'component: model-gateway$' <<<"$model_api_np" || fail "the State stream port of koinon-api does not admit the model gateway"
model_np=$(netpol_doc koinon-model-gateway "${model[@]}")
[ -n "$model_np" ] || fail "model gateway has no NetworkPolicy of its own"
grep -q '10.0.0.0/8' <<<"$model_np" || fail "model gateway egress does not carve out the private ranges"
