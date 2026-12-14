// SPDX-License-Identifier: Apache-2.0

package gateway

// ReasonAuthorizationRequired is the fixed reason of an MCP call whose target needs a sign-in that cannot be used:
// the sign-in is not `active`, the server URL changed, the token expired and cannot be refreshed, or the server
// refused the token after a refresh or asked for more scope. A person must sign in again (ADR 0096 decision 2.2,
// check 3). It is the start of the tool error text that the agent gets ("authorization_required: ..."), and the
// verdict of the audit row. koinon-agentd reads the text only as a hint to check the stored sign-ins: the run parks
// on their state, not on the text (ADR 0096 A3.1).
const ReasonAuthorizationRequired = "authorization_required"
