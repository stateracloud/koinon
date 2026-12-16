# SPDX-License-Identifier: Apache-2.0
#
# shellcheck shell=bash disable=SC2154
# Chart assertions: Koinon's own passport audiences (ADR 0073, amendment of 2026-12-10, P2.3; issue #1847).
# Sourced in order by hack/chart-check.sh; it uses that script's helpers (render, has, lacks, ...).

# koinon-api's token service accepts the URLs that koinon-reconciler gives koinon-gateway for Koinon's own tool
# servers. Both come from one helper each, so the strings are equal.
for pair in 'github-tools-url|githubTools|mcp' 'koinon-tools-url|koinonTools|mcp-koinon' 'mcp-ask-url|mcpAsk|mcp-ask'; do
  IFS='|' read -r flag key path <<<"$pair"
  url="http://koinon-api-tools.koinon.svc:8081/$path"
  re=${url//./\\.}
  has "koinon-api gets --$flag" "\"--$flag\", \"$re\"" --show-only templates/deployments.yaml
  has "the reconciler config has the same $key URL" "url: $re\$" --show-only templates/config.yaml
done
