# SPDX-License-Identifier: Apache-2.0
#
# shellcheck shell=bash disable=SC2154,SC2046,SC2206,SC2015
# Chart assertions: each koinon-gateway pod authenticates to koinon-api with its own projected ServiceAccount token
# (issue 1623, ADR 0132 amendment of 2026-12-02). Sourced in order by hack/chart-check.sh; it uses that script's
# helpers (render, has, lacks, env_is, fail, ...).

gwfiles=(templates/gateway-koinon-mcp.yaml templates/gateway-koinon-model.yaml)
for f in "${gwfiles[@]}"; do
	doc=$(render --show-only "$f")
	# The token is a projected ServiceAccount token with the koinon-api audience and a short expiry (the provisioner's).
	grep -Fq 'name: api-token' <<<"$doc" || fail "$f: the pod does not mount the api-token volume"
	grep -Eq 'audience: "koinon-api"$' <<<"$doc" || fail "$f: the projected token has no koinon-api audience"
	grep -Eq 'expirationSeconds: 3600$' <<<"$doc" || fail "$f: the projected token has no 3600 s expiry"
	grep -Fq -- '--state-token-file=/var/run/koinon/api/token' <<<"$doc" || fail "$f: the gateway does not read the projected token"
	# The copy id is based on the pod UID, which the downward API gives.
	grep -A4 -E -- '- name: POD_UID$' <<<"$doc" | grep -Fq 'fieldPath: metadata.uid' || fail "$f: POD_UID is not the pod UID (downward API metadata.uid)"
	# The shared token is gone from the pod.
	if grep -Eq 'otlp-token|/secrets/otlp$|koinon-otlp-token' <<<"$doc"; then fail "$f: the pod still mounts the shared OTLP token"; fi
done
# The audience follows the value, in the pod and in koinon-api's check.
has "a changed audience reaches the gateway pod" 'audience: "mine-aud"$' --set api.gatewayTokenAudience=mine-aud --show-only templates/gateway-koinon-model.yaml
has "a changed audience reaches the gateway pod (MCP)" 'audience: "mine-aud"$' --set api.gatewayTokenAudience=mine-aud --show-only templates/gateway-koinon-mcp.yaml
env_is KOINON_GATEWAY_TOKEN_AUDIENCE '"mine-aud"' --set api.gatewayTokenAudience=mine-aud
# koinon-api accepts exactly the two gateway ServiceAccounts.
env_is KOINON_GATEWAY_SERVICE_ACCOUNTS '"system:serviceaccount:koinon:koinon-mcp-gateway,system:serviceaccount:koinon:koinon-model-gateway"'
# koinon-api may create TokenReviews, and only that cluster-wide.
rbac=$(render --show-only templates/rbac.yaml)
rules=$(awk '/^kind: ClusterRole$/{f=1} f&&/^---$/{f=0} f' <<<"$rbac")
grep -Fq 'tokenreviews' <<<"$rules" || fail "the API ClusterRole must create tokenreviews"
if grep -Eq 'secrets|pods|\*' <<<"$rules"; then fail "the API ClusterRole must hold nothing but tokenreviews"; fi
grep -Fq 'name: koinon-api' <<<"$(awk '/^kind: ClusterRoleBinding$/{f=1} f' <<<"$rbac")" || fail "the API ServiceAccount is not bound to the TokenReview ClusterRole"
# No Secret value or flag of the shared token is left.
lacks "no shared gateway token flag in koinon-api" 'KOINON_OTLP_TOKEN_DIR' --show-only templates/deployments.yaml
