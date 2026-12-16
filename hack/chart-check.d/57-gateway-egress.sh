# SPDX-License-Identifier: Apache-2.0
#
# shellcheck shell=bash disable=SC2154,SC2046,SC2206,SC2015
# Chart assertions: koinon-gateway's egress listener and the actor token (ADR 0097, ADR 0120 sections 1
# and 2, issue #1086 part C2). Sourced in order by hack/chart-check.sh; it uses that script's helpers.

eg=( --set gateway.mcp.koinon.egress.enabled=true)
eg_gw=(--show-only templates/gateway-koinon-mcp.yaml)

# On by default (issue #1743): on Agent Substrate the listener is the only way out of a sandbox. The default render has the
# listener, the egress URL of koinon-agentd and of the reconciler, and no actor token key. The kind values do not set
# egress.enabled, so the e2e runs the default.
has "the egress listener is on by default" '--egress-addr=:8081$' "${eg_gw[@]}"
has "agentd sends git to the gateway by default" 'KOINON_EGRESS_URL'
has "the reconciler adds the egress sandbox rule by default" 'egressUrl' --show-only templates/config.yaml
lacks "no actor token key by default" 'actor-token'
# An operator turns the listener off: no listener, no egress URL for agentd or the reconciler, and koinon-api refuses a
# network or registry request of an agent (it would open nothing).
off=( --set gateway.mcp.koinon.egress.enabled=false)
lacks "no egress listener when it is turned off" '--egress-addr' "${off[@]}" "${eg_gw[@]}"
lacks "agentd sends no git to the gateway when it is turned off" 'KOINON_EGRESS_URL' "${off[@]}"
lacks "the reconciler adds no egress sandbox rule when it is turned off" 'egressUrl' "${off[@]}" --show-only templates/config.yaml

if "$HELM" template koinon "$CHART" --namespace koinon --set execution.substrate.allowUnhardened=true "${eg[@]}" \
  --set gateway.mcp.koinon.egress.port=8080 >/dev/null 2>&1; then
  fail "the egress listener takes the MCP listener's port"
fi
# The gateway: its own listener and Service port, the issuer, the namespace for the dialer, and the public key only.
has "the gateway serves the egress listener" '--egress-addr=:8081$' "${eg[@]}" "${eg_gw[@]}"
has "the gateway is told its namespace" 'fieldPath: metadata.namespace$' "${eg[@]}" "${eg_gw[@]}"
has "the egress Service port" 'targetPort: egress$' "${eg[@]}" "${eg_gw[@]}"
has "the egress dialer allows the platform's internal hosts" '--egress-allowed-hosts=git.example.test:443$' "${eg[@]}" \
  --set 'egress.allowedInternalHosts={git.example.test:443}' "${eg_gw[@]}"
lacks "no CA file without a bundle" '--egress-ca-file' "${eg[@]}" "${eg_gw[@]}"
# An obviously fake bundle in PEM form (the body is base64 of "koinon-test-not-a-real-ca"): the chart checks the
# form only, the gateway parses the certificate.
eg_ca="$out/egress-ca.pem"
printf -- '-----BEGIN CERTIFICATE-----\na29pbm9uLXRlc3Qtbm90LWEtcmVhbC1jYQ==\n-----END CERTIFICATE-----\n' >"$eg_ca"
has "a CA bundle is a file for the egress upstreams" '--egress-ca-file=/etc/koinon/egress-ca/ca.crt$' "${eg[@]}" \
  --set-file gateway.mcp.koinon.egress.caBundle="$eg_ca" "${eg_gw[@]}"
has "the CA bundle is a ConfigMap" 'name: koinon-mcp-gateway-egress-ca$' "${eg[@]}" \
  --set-file gateway.mcp.koinon.egress.caBundle="$eg_ca" "${eg_gw[@]}"
# A bundle without a PEM certificate fails the render (#1487): the gateway would refuse the file and crash-loop.
# The kind e2e values hold such a placeholder until test/e2e/kindvalues fills it; unfilled, they must not render.
for bad in koinon-test-not-a-real-ca '@E2E_EGRESS_CA@' '-----BEGIN CERTIFICATE-----'; do
  msg=$("$HELM" template koinon "$CHART" --namespace koinon --set execution.substrate.allowUnhardened=true "${eg[@]}" \
    --set-string gateway.mcp.koinon.egress.caBundle="$bad" 2>&1 >/dev/null || true)
  [[ $msg == *"egress.caBundle holds no PEM certificate"* ]] ||
    fail "the egress CA bundle '$bad' renders, or fails for another reason, but it holds no PEM certificate: $msg"
done
# The same placeholder is the CA bundle of MCP sign-in (a YAML anchor, issue #1805). Each guard must refuse it on its
# own: with the sign-in bundle cleared, the egress guard; with the egress bundle filled, the sign-in guard.
msg=$("$HELM" template koinon "$CHART" --namespace koinon -f test/e2e/kind/koinon-values.yaml \
  --set-string api.mcpSignIn.caBundle= 2>&1 >/dev/null || true)
[[ $msg == *"egress.caBundle holds no PEM certificate"* ]] ||
  fail "the kind e2e values with an unfilled egress CA placeholder render, or fail for another reason than the egress guard: $msg"
msg=$("$HELM" template koinon "$CHART" --namespace koinon -f test/e2e/kind/koinon-values.yaml \
  --set-file gateway.mcp.koinon.egress.caBundle="$eg_ca" 2>&1 >/dev/null || true)
[[ $msg == *"api.mcpSignIn.caBundle holds no PEM certificate"* ]] ||
  fail "the kind e2e values with an unfilled sign-in CA placeholder render, or fail for another reason than the sign-in guard: $msg"
has "the egress CA guard is off with the listener off" 'kind: Deployment' \
  --set-string gateway.mcp.koinon.egress.caBundle=koinon-test-not-a-real-ca "${off[@]}" "${eg_gw[@]}"

# koinon-agentd: the URL only. atenet-egress adds the actor JWT, so agentd holds no key (issue #1386, #1094).
env_is KOINON_EGRESS_URL '"http://koinon-mcp-gateway.koinon.svc.cluster.local:8081"' "${eg[@]}"
lacks "no actor token key anywhere" 'actor-token-key|ACTOR_TOKEN|ed25519-key.*actor' "${eg[@]}"
es=(--show-only templates/ensure-secrets.yaml)
lacks "ensure-secrets never updates a Secret" 'update' "${eg[@]}" "${es[@]}"

# The reconciler adds the enforced L7 sandbox rule for the listener.
has "the reconciler is told the egress URL" 'egressUrl: http://koinon-mcp-gateway.koinon.svc.cluster.local:8081$' "${eg[@]}" --show-only templates/config.yaml

# Network: sandboxes reach the egress port (as the model port), the MCP port stays koinon-api's only.
has "sandboxes may reach the egress port" '^        - port: egress$' "${eg[@]}" --show-only templates/networkpolicy.yaml
lacks "no egress port in the network policy with the listener off" 'port: egress$' "${off[@]}" --show-only templates/networkpolicy.yaml

# Substrate: the worker namespace reaches koinon-gateway's pods (#1239), the egress port too. This PR adds no rule of its own there.
has "Substrate workers reach koinon-gateway's pods with the listener on" 'component: mcp-gateway$' "${wsub[@]}" "${eg[@]}" \
  --show-only templates/substrate-networkpolicy.yaml
