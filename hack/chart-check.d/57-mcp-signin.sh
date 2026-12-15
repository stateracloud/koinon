# SPDX-License-Identifier: Apache-2.0
#
# shellcheck shell=bash disable=SC2154,SC2046,SC2206,SC2015
# Chart assertions: the switch of MCP sign-in and the CA bundle of its calls to authorization servers (ADR 0096,
# issue #1805). Off by default; on, it needs an https public URL. The CA bundle is a ConfigMap that koinon-api and
# koinon-gateway mount. Sourced in order by hack/chart-check.sh; it uses that script's helpers.

ms_api=(--show-only templates/deployments.yaml)
ms_gw=(--show-only templates/gateway-koinon-mcp.yaml)
ms_cm=(--show-only templates/mcp-signin.yaml)
ms_on=(--set api.mcpSignIn.enabled=true --set publicUrl=https://koinon.example.test)
# An obviously fake bundle in PEM form (the body is base64 of "koinon-test-not-a-real-ca"): the chart checks the form
# only, the binaries parse the certificate.
ms_ca="$out/mcp-signin-ca.pem"
printf -- '-----BEGIN CERTIFICATE-----\na29pbm9uLXRlc3Qtbm90LWEtcmVhbC1jYQ==\n-----END CERTIFICATE-----\n' >"$ms_ca"
ms_err="$out/57-mcp-signin.err"

# Off by default: koinon-api gets no switch, nothing mounts a bundle.
lacks "MCP sign-in is off by default" 'KOINON_MCP_SIGNIN' "${ms_api[@]}"
lacks "no sign-in CA file by default" '--signin-ca-file' "${ms_gw[@]}"
# On: the switch reaches koinon-api; without a bundle, no CA file and no ConfigMap.
env_is KOINON_MCP_SIGNIN '"true"' "${ms_on[@]}"
lacks "no sign-in CA file without a bundle" 'KOINON_MCP_SIGNIN_CA_FILE' "${ms_on[@]}" "${ms_api[@]}"
lacks "no sign-in CA flag without a bundle" '--signin-ca-file' "${ms_on[@]}" "${ms_gw[@]}"
# A bundle: a ConfigMap, mounted by koinon-api (env) and koinon-gateway (flag).
ms_b=(--set-file api.mcpSignIn.caBundle="$ms_ca")
has "the sign-in CA bundle is a ConfigMap" 'name: koinon-mcp-signin-ca$' "${ms_on[@]}" "${ms_b[@]}" "${ms_cm[@]}"
env_is KOINON_MCP_SIGNIN_CA_FILE '/etc/koinon/mcp-signin-ca/ca.crt' "${ms_on[@]}" "${ms_b[@]}"
has "koinon-api mounts the sign-in CA bundle" '^            name: koinon-mcp-signin-ca$' "${ms_on[@]}" "${ms_b[@]}" "${ms_api[@]}"
has "koinon-gateway reads the sign-in CA bundle" '^            - --signin-ca-file=/etc/koinon/mcp-signin-ca/ca\.crt$' \
  "${ms_on[@]}" "${ms_b[@]}" "${ms_gw[@]}"
has "koinon-gateway mounts the sign-in CA bundle" '^            name: koinon-mcp-signin-ca$' "${ms_on[@]}" "${ms_b[@]}" "${ms_gw[@]}"

# Refusals, each from its own guard.
ms_refuses() {
  local what=$1 want=$2
  shift 2
  if render "$@" "${ms_cm[@]}" >/dev/null 2>"$ms_err"; then
    fail "$what must not render"
  elif ! grep -Fq -- "$want" "$ms_err"; then
    fail "$what is refused by its guard: $(head -c 300 "$ms_err")"
  fi
}
ms_refuses "a sign-in CA bundle while sign-in is off" 'api.mcpSignIn.caBundle needs api.mcpSignIn.enabled' "${ms_b[@]}"
ms_refuses "MCP sign-in with an http public URL on another host than loopback" 'api.mcpSignIn.enabled needs a publicUrl that is https' \
  --set api.mcpSignIn.enabled=true --set publicUrl=http://koinon.example.test
# An empty publicUrl means https (a kubectl port-forward install, values.yaml), and http on loopback is a callback
# that koinon-api takes (mcpsignin.CallbackURL): both render.
ms_renders() {
  local what=$1
  shift
  render "$@" "${ms_api[@]}" >/dev/null 2>"$ms_err" || fail "$what must render: $(head -c 300 "$ms_err")"
}
ms_renders "MCP sign-in with no publicUrl" --set api.mcpSignIn.enabled=true
ms_renders "MCP sign-in with an http publicUrl on localhost" --set api.mcpSignIn.enabled=true --set publicUrl=http://localhost:8080
ms_renders "MCP sign-in with an http publicUrl on 127.0.0.1" --set api.mcpSignIn.enabled=true --set publicUrl=http://127.0.0.1:8080
ms_refuses "a sign-in CA bundle without a PEM certificate" 'api.mcpSignIn.caBundle holds no PEM certificate' \
  "${ms_on[@]}" --set-string api.mcpSignIn.caBundle=koinon-test-not-a-real-ca
