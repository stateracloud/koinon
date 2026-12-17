# SPDX-License-Identifier: Apache-2.0
#
# shellcheck shell=bash disable=SC2154
# Chart assertions: the known-host list of a platform admin (ADR 0139 decision 7, issue #2004).
# Sourced in order by hack/chart-check.sh; it uses that script's helpers (render, has, lacks, ...).

lacks "no known-host variable by default" 'KOINON_KNOWN_HOSTS_' --show-only templates/deployments.yaml
kh=(--set 'agentEnvironment.knownHosts.add={registry.example.org,docs.example.net}' --set 'agentEnvironment.knownHosts.replace={mirror.example.org}')
has "koinon-api gets the added hosts" 'KOINON_KNOWN_HOSTS_ADD' --show-only templates/deployments.yaml "${kh[@]}"
has "koinon-api gets the added host names" '"registry.example.org,docs.example.net"' --show-only templates/deployments.yaml "${kh[@]}"
has "koinon-api gets the replacing hosts" 'KOINON_KNOWN_HOSTS_REPLACE' --show-only templates/deployments.yaml "${kh[@]}"
# The schema refuses a wildcard, a path, an IP literal and an upper case name.
for bad in '*' '*.example.org' 'example.org/x' '10.0.0.1' 'Example.org'; do
  if render --set "agentEnvironment.knownHosts.add={$bad}" >/dev/null 2>&1; then fail "agentEnvironment.knownHosts.add must refuse '$bad'"; fi
done
