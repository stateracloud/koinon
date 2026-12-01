// SPDX-License-Identifier: Apache-2.0

package gateway

// The MCP leak guard (ADR 0084, ADR 0091) runs in koinon-gateway's process (ADR 0097 decision 5): every
// tools/call goes through it in both phases, and a guard that does not answer refuses the call.

// GuardUnconfiguredReason is the refusal the gateway gives every call to an org's MCP server when
// its guard is not loaded: the guard fails closed even when it is not deployed.
const GuardUnconfiguredReason = "refused: the MCP leak guard is not configured on this installation"
