# SPDX-License-Identifier: Apache-2.0
#
# shellcheck shell=bash disable=SC2154,SC2046,SC2206,SC2015
# Chart assertions: Kubernetes gateway mode and the reconciler's RBAC.
# Sourced in order by hack/chart-check.sh; it uses that script's helpers (render, has, lacks, ...).

# Kubernetes gateway mode (plan item G2): the chart renders no gateway of its own, only the Secret the
# reconciler writes provider keys into; a standard NetworkPolicy selects the controller's proxy pods
# by their gateway-name label; the reconciler may manage the agentgateway objects in the release
# namespace and nothing cluster-wide. Kubernetes mode needs the agentgateway MCP driver (#1239).
k8s=(--set gateway.mode=kubernetes --set gateway.mcp.driver=agentgateway)
lacks "no agentgateway rules in standalone mode" 'agentgatewaymodels' --show-only templates/rbac.yaml
# The reconciler never talks to the agents.x-k8s.io API (sandboxes go through Substrate),
# so no rule in any mode grants it Sandbox permissions, and the chart has no ClusterRole for it.
lacks "no Sandbox permissions in the reconciler's RBAC" 'x-k8s\.io|sandboxes' --show-only templates/rbac.yaml
lacks "no ClusterRole in rbac.yaml" '^kind: ClusterRole' --show-only templates/rbac.yaml
# koinon-api refuses a server CA / insecureSkipVerify save when the gateway cannot render it (#278).
env_is KOINON_GATEWAY_MODE '"standalone"'
# koinon-api reaches the gateway's LLM listener for the provider echo check, on the same host and port.
env_is KOINON_GATEWAY_URL '"http://koinon-gateway.koinon.svc.cluster.local:8080"'

# The tool servers trust the agent header the gateway sets (gateway.AgentHeader, X-Koinon-Agent; #281,
# ADR 0097 decision 5), so the tools port of koinon-api admits the gateway's pods and nothing else, in
# both gateway modes. A request that skips the gateway never reaches the listener, so a client cannot
# forge the header. The header's overwrite is tested in internal/gateway (drivers) and the refusal of a
# call without it in internal/githubtools.
tools_from() { # prints the 'from' selectors of the ingress rule on the tools port
  local np
  np=$(render "$@" --show-only templates/networkpolicy.yaml)
  awk '/^  ingress:/{i=1} i&&/^    - ports:/{blk=""; grab=1} grab{blk=blk $0 "\n"} /^    # /{if(grab&&blk ~ /- port: tools/){printf "%s", blk; exit} grab=0}' <<<"$np"
}
tf=$(tools_from)
printf '%s\n' "$tf" | hit 'component: gateway' || fail "the tools port does not admit the gateway (standalone)"
for c in agentd sandbox api reconciler web; do
  ! printf '%s\n' "$tf" | hit "component: $c" || fail "the tools port admits $c (standalone)"
done
