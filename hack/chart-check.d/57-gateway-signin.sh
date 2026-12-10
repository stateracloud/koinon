# SPDX-License-Identifier: Apache-2.0
#
# shellcheck shell=bash disable=SC2154,SC2046,SC2206,SC2015
# Chart assertions: the sign-in listener of koinon-gateway (ADR 0096, amendment of 2026-12-10, issue #1798). koinon-api
# sends its MCP sign-in calls there. Two fences: a NetworkPolicy rule admits only koinon-api pods to the port, and each
# call carries the sign-in key. The ensure-secrets hook Job makes the key; koinon-api mounts only the key, and
# koinon-gateway mounts only its hash. Sourced in order by hack/chart-check.sh; it uses that script's helpers and
# wsub and docof of 44-substrate-worker.sh.

si_gw=(--show-only templates/gateway-koinon-mcp.yaml)
si_api=(--show-only templates/deployments.yaml)
si_es=(--show-only templates/ensure-secrets.yaml)
si_np=(--show-only templates/networkpolicy.yaml)

# The listener: its flags, its own container port and Service port.
has "the gateway serves the sign-in listener on its own port" '^            - --signin-addr=:8082$' "${si_gw[@]}"
has "the gateway reads the hash of the sign-in key" \
  '^            - --signin-key-hash-file=/etc/koinon/signin-key/token\.sha256$' "${si_gw[@]}"
has "the gateway pod names the sign-in port" '^            - name: signin$' "${si_gw[@]}"
has "the gateway Service has the sign-in port" '^      targetPort: signin$' "${si_gw[@]}"
has "a set sign-in port is used" '^            - --signin-addr=:9092$' --set gateway.mcp.koinon.signIn.port=9092 "${si_gw[@]}"
# Each refusal must come from its own guard: a render that fails for another reason (a typo in a --set path, a
# broken template) must fail this check, not pass it.
si_err="$out/57-gateway-signin.err"
for p in 8080 8081; do
  if render --set gateway.mcp.koinon.signIn.port=$p "${si_gw[@]}" >/dev/null 2>"$si_err"; then
    fail "the sign-in port $p must not render: it is the port of another listener"
  elif ! grep -Fq 'gateway.mcp.koinon.signIn.port must differ' "$si_err"; then
    fail "the sign-in port $p is refused by the port guard: $(head -c 300 "$si_err")"
  fi
done

# The key: koinon-gateway mounts only the hash, koinon-api only the key.
gw=$(render "${si_gw[@]}")
vol=$(awk '/^        - name: signin-key-hash$/{p=1; print; next} p && /^        - name: /{p=0} p' <<<"$gw")
grep -Fq 'secretName: koinon-signin-key' <<<"$vol" || fail "the gateway mounts the sign-in key Secret"
grep -Eq '^              - key: token\.sha256$' <<<"$vol" || fail "the gateway mounts the hash of the sign-in key"
if grep -Eq '^              - key: token$' <<<"$vol"; then fail "the gateway never mounts the sign-in key itself"; fi
api=$(render "${si_api[@]}")
vol=$(awk '/^        - name: signin-key$/{p=1; print; next} p && /^        - name: /{p=0} p' <<<"$api")
grep -Fq 'secretName: koinon-signin-key' <<<"$vol" || fail "koinon-api mounts the sign-in key Secret"
grep -Eq '^              - key: token$' <<<"$vol" || fail "koinon-api mounts the sign-in key"
if grep -Fq 'token.sha256' <<<"$vol"; then fail "koinon-api never mounts the hash of the sign-in key"; fi
env_is KOINON_GATEWAY_SIGNIN_URL '"http://koinon-mcp-gateway.koinon.svc.cluster.local:8082"'
env_is KOINON_GATEWAY_SIGNIN_KEY_FILE '"/etc/koinon/signin-key/token"'
env_is KOINON_GATEWAY_SIGNIN_URL '"http://koinon-mcp-gateway.koinon.svc.cluster.local:9092"' --set gateway.mcp.koinon.signIn.port=9092
has "the hook Job makes the sign-in key as a hashed token" \
  'hashed-token\\",.*\\"name\\":\\"koinon-signin-key\\"' "${si_es[@]}"

# A Secret that the operator names: no generated Secret, both mounts use it.
si_own=(--set gateway.mcp.koinon.signIn.key.existingSecret=my-signin-key)
lacks "no generated sign-in key with an existing Secret" 'koinon-signin-key' "${si_own[@]}" "${si_es[@]}"
has "the gateway mounts the named Secret" 'secretName: my-signin-key$' "${si_own[@]}" "${si_gw[@]}"
has "koinon-api mounts the named Secret" 'secretName: my-signin-key$' "${si_own[@]}" "${si_api[@]}"
# One Secret for the sign-in key and the egress probe key would let one key open both routes: the render fails.
si_probe=gateway.mcp.koinon.egress.probeKey.existingSecret
si_key=gateway.mcp.koinon.signIn.key.existingSecret
for same in "$si_probe=shared-key,$si_key=shared-key" "$si_key=koinon-egress-probe-key" "$si_probe=koinon-signin-key"; do
  if render --set "$same" "${si_gw[@]}" >/dev/null 2>"$si_err"; then
    fail "the sign-in key and the egress probe key must not share a Secret ($same)"
  elif ! grep -Fq 'signIn.key.existingSecret must name another Secret' "$si_err"; then
    fail "a shared Secret ($same) is refused by the Secret guard: $(head -c 300 "$si_err")"
  fi
done
has "the sign-in key may share nothing with the probe key when the egress listener is off" '^            - --signin-addr=:8082$' \
  --set gateway.mcp.koinon.egress.enabled=false --set gateway.mcp.koinon.signIn.key.existingSecret=koinon-egress-probe-key "${si_gw[@]}"

# The NetworkPolicy of koinon-gateway: one ingress rule opens the sign-in port, and its one peer is the koinon-api pods
# of this release. No sandbox, no atenet-egress, no other namespace and no address block. Every ingress rule names its
# ports, so no rule opens the sign-in port by leaving its ports out. The same on Substrate, where atenet-egress
# reaches the MCP and egress ports.
for mode in default substrate; do
  args=()
  [ "$mode" = substrate ] && args=("${wsub[@]}")
  pol=$(render "${args[@]}" "${si_np[@]}" | docof 'name: koinon-mcp-gateway\n')
  ing=$(awk '/^  ingress:$/{p=1; next} p' <<<"$pol")
  rules=$(awk 'BEGIN{RS="\n    - "} /port: signin/' <<<"$ing")
  n=$(awk 'BEGIN{RS="\n    - "} /port: signin/{n++} END{print n+0}' <<<"$ing")
  [ "$n" = 1 ] || fail "$mode: $n ingress rules of koinon-mcp-gateway open the sign-in port, not 1"
  grep -Fq 'app.kubernetes.io/component: api' <<<"$rules" || fail "$mode: the sign-in rule must admit the koinon-api pods"
  peers=$(grep -c 'podSelector:' <<<"$rules" || true)
  [ "$peers" = 1 ] || fail "$mode: the sign-in rule has $peers pod peers, not 1 (koinon-api)"
  if grep -Eq 'namespaceSelector|ipBlock|atenet-egress' <<<"$rules"; then
    fail "$mode: the sign-in rule must admit no other namespace, address block or atenet-egress"
  fi
  if grep -Fq 'port: signin' <<<"$(awk 'BEGIN{RS="\n    - "} !/port: signin/' <<<"$ing")"; then
    fail "$mode: another ingress rule names the sign-in port"
  fi
  open=$(awk 'BEGIN{RS="\n    - "} NF && !/ports:/{n++} END{print n+0}' <<<"$ing")
  [ "$open" = 0 ] || fail "$mode: $open ingress rules of koinon-mcp-gateway name no port, so they open every port"
done
