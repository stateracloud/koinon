// SPDX-License-Identifier: Apache-2.0

package gateway

// MCPAttemptParam is the query parameter of the MCP URL of a run's harness that holds its attempt mark: the run's
// epoch when koinon-agentd started the harness (ADR 0119, issue #1899). koinon-gateway sends a write of a run only
// when the mark is the run's current epoch. The mark is not a credential.
const MCPAttemptParam = "attempt"
