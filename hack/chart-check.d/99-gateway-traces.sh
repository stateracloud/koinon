# SPDX-License-Identifier: Apache-2.0
#
# shellcheck shell=bash disable=SC2154
# Chart assertions: the opt-in trace export of koinon-gateway (issue #1838, ADR 0132 amendment of 2026-12-14).
# Sourced in order by hack/chart-check.sh; it uses that script's helpers (render, has, lacks, ...).

tr_on=(--set gateway.traces.enabled=true --set gateway.traces.endpoint=http://opentelemetry-collector.otel-system.svc:4318)

# Off by default: no flag and no route to the collector.
lacks "no trace export by default" '--trace-endpoint'
lacks "no route to the collector by default" 'platform collector for the gateway'

# On: both gateways get the endpoint and the ratio, and their policies the collector's OTLP/HTTP port.
for tr_t in templates/gateway-koinon-mcp.yaml templates/gateway-koinon-model.yaml; do
	tr_out=$(render --show-only "$tr_t" "${tr_on[@]}" --set gateway.traces.sampleRatio=0.25) || true
	hit -F -- '"--trace-endpoint=http://opentelemetry-collector.otel-system.svc:4318"' <<<"$tr_out" || fail "$tr_t has no --trace-endpoint with traces on"
	hit -F -- '"--trace-sample-ratio=0.25"' <<<"$tr_out" || fail "$tr_t has no --trace-sample-ratio with traces on"
done
tr_np=$(render --show-only templates/networkpolicy.yaml "${tr_on[@]}") || true
tr_n=$(grep -c 'platform collector for the gateway' <<<"$tr_np" || true)
[[ $tr_n -eq 2 ]] || fail "both gateway policies need the collector route with traces on (got $tr_n)"
hit -F -- 'kubernetes.io/metadata.name: "otel-system"' <<<"$tr_np" || fail "the collector route names the otel-system namespace"

# Refused: on without an endpoint, an endpoint that is not http(s), a ratio of 0 or above 1, an empty selector.
for tr_bad in \
	"--set gateway.traces.enabled=true" \
	"--set gateway.traces.endpoint=grpc://collector:4317" \
	"--set gateway.traces.endpoint=http://u:p@collector:4318" \
	"--set gateway.traces.sampleRatio=0" \
	"--set gateway.traces.sampleRatio=1.5"; do
	# shellcheck disable=SC2086
	if render $tr_bad >/dev/null 2>&1; then fail "the chart accepts $tr_bad"; fi
done
if render "${tr_on[@]}" --set-json 'gateway.traces.collector.podSelector={"matchLabels":null}' >/dev/null 2>&1; then
	fail "the chart accepts an empty collector selector with traces on"
fi
