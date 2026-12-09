# SPDX-License-Identifier: Apache-2.0
#
# shellcheck shell=bash disable=SC2154
# Chart assertions: the Substrate control plane reaches the gateway pods (issue #1469). atenet-egress carries the
# actors' model and MCP calls to koinon-gateway and adds an actor JWT that koinon-gateway checks. Sourced in order by
# hack/chart-check.sh; it uses that script's helpers (render, fail, ...) and docof and nocomment of
# 44-substrate-worker.sh.

# sgw_control: the koinon-substrate-control policy of a render with ci/substrate-values.yaml, without
# comment lines (a comment must not count as a peer or a port).
sgw_control() {
	render_default -f "$CHART/ci/substrate-values.yaml" --show-only templates/substrate-networkpolicy.yaml |
		docof 'NetworkPolicy\nmetadata:\n  name: koinon-substrate-control\n' | nocomment
}

# The control plane egress reaches the chart's gateway pods.
sgw_std=$(sgw_control)
[ -n "$(awk '/component: (mcp|model)-gateway$/' <<<"$sgw_std")" ] || fail "the Substrate control plane egress does not reach the gateway"
