# SPDX-License-Identifier: Apache-2.0
#
# shellcheck shell=bash disable=SC2154,SC2046,SC2206,SC2015
# Chart assertions: the egress probe route of koinon-gateway (issue #1787). koinon-api's connection test asks the
# gateway to test a code host as agents reach it. The route takes the platform probe key: the ensure-secrets hook Job
# makes it, koinon-api mounts only the key, and koinon-gateway mounts only its hash. No NetworkPolicy changes: the main
# listener already admits koinon-api, and also atenet-egress, which carries an actor JWT and never the key, so the key is
# the fence. Sourced in order by hack/chart-check.sh.

pr_gw=(--show-only templates/gateway-koinon-mcp.yaml)
pr_api=(--show-only templates/deployments.yaml)
pr_es=(--show-only templates/ensure-secrets.yaml)
pr_off=(--set gateway.mcp.koinon.egress.enabled=false)

# With the egress listener (the default): the flag, the Secret and the two mounts.
has "the gateway serves the egress probe route with the hash file" \
  '--egress-probe-key-hash-file=/etc/koinon/egress-probe/token\.sha256$' "${pr_gw[@]}"
has "the gateway mounts the hash of the probe key" '^              - key: token\.sha256$' "${pr_gw[@]}"
lacks "the gateway never mounts the probe key itself" '^              - key: token$' "${pr_gw[@]}"
env_is KOINON_GATEWAY_EGRESS_PROBE_URL '"http://koinon-mcp-gateway.koinon.svc.cluster.local:8080/internal/egress-probe"'
env_is KOINON_GATEWAY_EGRESS_PROBE_KEY_FILE '"/etc/koinon/egress-probe/token"'
has "koinon-api mounts the probe key Secret" 'secretName: koinon-egress-probe-key$' "${pr_api[@]}"
lacks "koinon-api never mounts the hash file" 'token\.sha256' "${pr_api[@]}"
has "the hook Job makes the probe key as a hashed token" \
  'hashed-token\\",.*\\"name\\":\\"koinon-egress-probe-key\\"' "${pr_es[@]}"
env_is KOINON_GATEWAY_EGRESS_PROBE_URL '"http://koinon-mcp-gateway.koinon.svc.cluster.local:9090/internal/egress-probe"' \
  --set gateway.mcp.koinon.port=9090

# A Secret that the operator names: no generated Secret, both mounts use it.
pr_own=(--set gateway.mcp.koinon.egress.probeKey.existingSecret=my-probe-key)
lacks "no generated probe key with an existing Secret" 'koinon-egress-probe-key' "${pr_own[@]}" "${pr_es[@]}"
has "the gateway mounts the named Secret" 'secretName: my-probe-key$' "${pr_own[@]}" "${pr_gw[@]}"
has "koinon-api mounts the named Secret" 'secretName: my-probe-key$' "${pr_own[@]}" "${pr_api[@]}"

# Without the egress listener: no route, no flag, no Secret, no mount.
lacks "no probe route with the listener off" 'egress-probe' "${pr_off[@]}" "${pr_gw[@]}"
lacks "koinon-api has no probe URL with the listener off" 'EGRESS_PROBE|egress-probe' "${pr_off[@]}" "${pr_api[@]}"
lacks "no probe key Secret with the listener off" 'egress-probe-key' "${pr_off[@]}" "${pr_es[@]}"

# The NetworkPolicy does not change for the route.
lacks "the NetworkPolicy has no rule of the probe route" 'egress-probe|egressProbe' --show-only templates/networkpolicy.yaml
