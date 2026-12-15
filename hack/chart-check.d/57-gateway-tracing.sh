# SPDX-License-Identifier: Apache-2.0
#
# shellcheck shell=bash disable=SC2154
# Chart assertions: the opt-in trace export of koinon-gateway (issue #1838, ADR 0132 note of 2026-12-14). Off by
# default: no trace flag and no egress rule. On: both gateway Deployments get the endpoint and the sample rate, and
# both gateway NetworkPolicies get one egress rule to the receiver's pods on its port. The receiver is the platform's
# own, in the cluster: export on without its namespace, or with an endpoint outside it, does not render. Sourced in order by hack/chart-check.sh; it uses that script's helpers.

tr_dep=(--show-only templates/gateway-koinon-mcp.yaml --show-only templates/gateway-koinon-model.yaml)
tr_np=(--show-only templates/networkpolicy.yaml)
tr_rx=(--set gateway.tracing.receiver.namespace=otel-system --set gateway.tracing.receiver.podSelector.matchLabels.app=opentelemetry-collector)
tr_on=(--set gateway.tracing.enabled=true --set gateway.tracing.endpoint=http://opentelemetry-collector.otel-system.svc:4318 "${tr_rx[@]}")

lacks "no trace flag by default" '--trace-' "${tr_dep[@]}"
lacks "no trace egress rule by default" 'trace receiver' "${tr_np[@]}"
lacks "no trace egress rule by default, also with a receiver set" 'trace receiver' "${tr_rx[@]}" "${tr_np[@]}"

tr_out=$(render "${tr_on[@]}" --set gateway.tracing.sampleRate=0.25 "${tr_dep[@]}")
tr_n=$(grep -cE -- '^            - "--trace-endpoint=http://opentelemetry-collector\.otel-system\.svc:4318"$' <<<"$tr_out" || true)
[[ $tr_n == 2 ]] || fail "both gateway Deployments get the trace endpoint (got $tr_n)"
tr_n=$(grep -cE -- '^            - "--trace-sample-rate=0\.25"$' <<<"$tr_out" || true)
[[ $tr_n == 2 ]] || fail "both gateway Deployments get the sample rate (got $tr_n)"
has "the gateway gets the chart's cluster domain" '^            - "--trace-cluster-domain=k8s\.example"$' "${tr_rx[@]}" --set gateway.tracing.enabled=true --set gateway.tracing.endpoint=http://opentelemetry-collector.otel-system.svc.k8s.example:4318 --set clusterDomain=k8s.example "${tr_dep[@]}"
has "the default sample rate is 0.1" '^            - "--trace-sample-rate=0\.1"$' "${tr_on[@]}" "${tr_dep[@]}"

# The egress rule: the receiver's namespace and pods, on its port only, in both gateway policies.
tr_out=$(render "${tr_on[@]}" "${tr_np[@]}")
tr_n=$(grep -cF -- "# The platform's trace receiver" <<<"$tr_out" || true)
[[ $tr_n == 2 ]] || fail "both gateway NetworkPolicies allow the trace receiver (got $tr_n)"
tr_rule=$(awk "/# The platform's trace receiver/{p=1; n=0} p{print; if (++n==10) p=0}" <<<"$tr_out")
grep -Fq 'kubernetes.io/metadata.name: "otel-system"' <<<"$tr_rule" || fail "the trace rule names the receiver's namespace"
grep -Fq 'app: opentelemetry-collector' <<<"$tr_rule" || fail "the trace rule names the receiver's pods"
grep -Fq -- '- {port: 4318, protocol: TCP}' <<<"$tr_rule" || fail "the trace rule opens the receiver's port only"

# Each refusal must come from its own guard: a render that fails for another reason must fail this check.
tr_err="$out/57-gateway-tracing.err"
tr_refused() {
	local want=$1
	shift
	if render "$@" "${tr_dep[@]}" "${tr_np[@]}" >/dev/null 2>"$tr_err"; then
		fail "must not render: $*"
	elif ! grep -Fq -- "$want" "$tr_err"; then
		fail "refused by its guard ($want): $(head -c 300 "$tr_err")"
	fi
}
# Export on needs an endpoint and the receiver's namespace: the schema refuses each, and so does the template when the
# schema is skipped.
tr_refused "at '/gateway/tracing/endpoint'" --set gateway.tracing.enabled=true "${tr_rx[@]}"
tr_refused 'gateway.tracing.endpoint must be' --skip-schema-validation --set gateway.tracing.enabled=true "${tr_rx[@]}"
tr_refused "at '/gateway/tracing/receiver/namespace'" --set gateway.tracing.enabled=true --set gateway.tracing.endpoint=http://opentelemetry-collector.otel-system.svc:4318
tr_refused 'gateway.tracing.receiver.namespace is required' --skip-schema-validation --set gateway.tracing.enabled=true --set gateway.tracing.endpoint=http://opentelemetry-collector.otel-system.svc:4318
# The receiver is the platform's own, in the cluster: the endpoint names a Service of the receiver's namespace.
tr_refused 'gateway.tracing.endpoint must name a Service in gateway.tracing.receiver.namespace' "${tr_on[@]}" --set gateway.tracing.endpoint=http://traces.example.com:4318
tr_refused 'gateway.tracing.endpoint must name a Service in gateway.tracing.receiver.namespace' "${tr_on[@]}" --set gateway.tracing.endpoint=http://collector.other-ns.svc:4318
has "an endpoint with the cluster domain is the receiver's Service" '^            - "--trace-endpoint=http://c\.otel-system\.svc\.cluster\.local:4318/x"$' "${tr_on[@]}" --set gateway.tracing.endpoint=http://c.otel-system.svc.cluster.local:4318/x "${tr_dep[@]}"
# The egress rule opens gateway.tracing.receiver.port only: the endpoint's port (80 when it names none) must be that
# port, or the policy blocks the export.
tr_refused 'the port of gateway.tracing.endpoint must be gateway.tracing.receiver.port' "${tr_on[@]}" --set gateway.tracing.endpoint=http://opentelemetry-collector.otel-system.svc
tr_refused 'the port of gateway.tracing.endpoint must be gateway.tracing.receiver.port' "${tr_on[@]}" --set gateway.tracing.endpoint=http://opentelemetry-collector.otel-system.svc:4317/x
has "an endpoint without a port is port 80" '^            - "--trace-endpoint=http://opentelemetry-collector\.otel-system\.svc"$' "${tr_on[@]}" --set gateway.tracing.endpoint=http://opentelemetry-collector.otel-system.svc --set gateway.tracing.receiver.port=80 "${tr_dep[@]}"
# The in-cluster receiver takes plain http: the gateway has no CA option, so https is refused (schema and template).
tr_refused "at '/gateway/tracing/endpoint'" "${tr_on[@]}" --set gateway.tracing.endpoint=https://opentelemetry-collector.otel-system.svc:4318
tr_refused 'gateway.tracing.endpoint must be' --skip-schema-validation "${tr_on[@]}" --set gateway.tracing.endpoint=https://opentelemetry-collector.otel-system.svc:4318
# The schema refuses a bad endpoint and a rate out of range before the templates run.
tr_refused "at '/gateway/tracing/endpoint'" --set gateway.tracing.enabled=true --set gateway.tracing.endpoint=grpc://collector:4317
tr_refused "at '/gateway/tracing/sampleRate'" "${tr_on[@]}" --set gateway.tracing.sampleRate=0
tr_refused "at '/gateway/tracing/sampleRate'" "${tr_on[@]}" --set gateway.tracing.sampleRate=1.5
tr_refused 'gateway.tracing.receiver.podSelector needs' --set gateway.tracing.enabled=true --set gateway.tracing.endpoint=http://opentelemetry-collector.otel-system.svc:4318 --set gateway.tracing.receiver.namespace=otel-system
