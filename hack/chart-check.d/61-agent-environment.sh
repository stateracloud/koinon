# SPDX-License-Identifier: Apache-2.0
#
# shellcheck shell=bash disable=SC2154
# Chart assertions: the platform ceiling of the agent environment requests (ADR 0129, issue #616).
# Sourced in order by hack/chart-check.sh; it uses that script's helpers (render, has, lacks, ...).

# Off by default: no flag, so the presets are the only hosts an agent gets without a human.
lacks "no agent environment flag by default" 'agent-environment-' --show-only templates/deployments.yaml
has "the reconciler config carries the ceiling" 'unrestrictedEnabled: false$' --show-only templates/config.yaml
ae=(--set 'agentEnvironment.allowedHosts={docs.example.org,*.mirror.example.net}' --set 'agentEnvironment.blockedHosts={paste.example.com}' --set agentEnvironment.unrestrictedEnabled=true)
has "koinon-api gets the allowed hosts" '"--agent-environment-allowed-hosts", "docs.example.org,\*.mirror.example.net"' --show-only templates/deployments.yaml "${ae[@]}"
has "koinon-api gets the blocked hosts" '"--agent-environment-blocked-hosts", "paste.example.com"' --show-only templates/deployments.yaml "${ae[@]}"
has "koinon-api gets the unrestricted switch" '"--agent-environment-unrestricted"' --show-only templates/deployments.yaml "${ae[@]}"
has "the reconciler config lists the allowed hosts" 'allowedHosts: \["docs.example.org","\*.mirror.example.net"\]' --show-only templates/config.yaml "${ae[@]}"
has "the reconciler config turns unrestricted on" 'unrestrictedEnabled: true$' --show-only templates/config.yaml "${ae[@]}"
# The schema refuses "*", a path and an IP literal: a typo never widens the ceiling.
for bad in '*' 'example.org/x' '10.0.0.1' 'Example.org'; do
  if render --set "agentEnvironment.allowedHosts={$bad}" >/dev/null 2>&1; then fail "agentEnvironment.allowedHosts must refuse '$bad'"; fi
done
# The egress listener is on by default (issue #1743), so koinon-api gets no flag. With the listener off, koinon-api refuses a
# network or registry environment_request, as it would open nothing.
lacks "koinon-api is not told that the listener is off by default" 'agent-environment-no-egress-listener' --show-only templates/deployments.yaml
has "koinon-api is told that the listener is off" '"--agent-environment-no-egress-listener"' --show-only templates/deployments.yaml --set gateway.mcp.koinon.egress.enabled=false
