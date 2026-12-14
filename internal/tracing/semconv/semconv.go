// SPDX-License-Identifier: Apache-2.0

// Package semconv holds the attribute and span names of Koinon's run traces (ADR 0074, decision 3).
//
// The GenAI names follow the OpenTelemetry GenAI conventions at one pinned commit, because they are
// in Development and move without a release. Moving to a newer commit is a reviewed change: change
// Commit and SchemaURL here, update the golden file of emitted spans, and say so in the ADR. The
// names are plain constants so the router, agentd and the tests spell them one way.
package semconv

import (
	"crypto/sha256"
	"strings"
)

// Commit is the pinned commit of open-telemetry/semantic-conventions-genai (2026-10-28).
const Commit = "3fe84604a581b3d50dd5b4bd29383b462d2a5018"

// SchemaURL is set as the schema_url of every resource and scope Koinon exports. The conventions
// repository has no schema file or release yet, so it names the pinned tree.
const SchemaURL = "https://github.com/open-telemetry/semantic-conventions-genai/tree/" + Commit

// ScopeName is the instrumentation scope of the spans Koinon makes.
const ScopeName = "github.com/stateracloud/koinon/tracing"

// ServiceName is the service.name resource attribute of Koinon's traces.
const ServiceName = "koinon"

// GatewayServiceName is the service.name resource attribute of koinon-gateway's own traces, which go
// to the operator's OTLP endpoint and not to the run-trace router (ADR 0132 note of 2026-12-14).
const GatewayServiceName = "koinon-gateway"

// GenAI attributes at the pinned commit. The names say "tokens" and "cache", not credentials.
//
//nolint:gosec // G101 matches "token" in attribute names
const (
	GenAIOperationName          = "gen_ai.operation.name"
	GenAIProviderName           = "gen_ai.provider.name"
	GenAIRequestModel           = "gen_ai.request.model"
	GenAIResponseModel          = "gen_ai.response.model"
	GenAIResponseFinishReasons  = "gen_ai.response.finish_reasons"
	GenAIConversationID         = "gen_ai.conversation.id"
	GenAIAgentID                = "gen_ai.agent.id"
	GenAIAgentName              = "gen_ai.agent.name"
	GenAIAgentVersion           = "gen_ai.agent.version"
	GenAIUsageInputTokens       = "gen_ai.usage.input_tokens"
	GenAIUsageOutputTokens      = "gen_ai.usage.output_tokens"
	GenAIUsageCacheReadTokens   = "gen_ai.usage.cache_read.input_tokens"
	GenAIUsageCacheWriteTokens  = "gen_ai.usage.cache_write.input_tokens"
	GenAIUsageReasoningTokens   = "gen_ai.usage.reasoning.output_tokens"
	GenAIToolName               = "gen_ai.tool.name"
	GenAIToolCallID             = "gen_ai.tool.call.id"
	GenAIToolType               = "gen_ai.tool.type"
	GenAIToolCallArguments      = "gen_ai.tool.call.arguments"
	GenAIToolCallResult         = "gen_ai.tool.call.result"
	GenAIInputMessages          = "gen_ai.input.messages"
	GenAIOutputMessages         = "gen_ai.output.messages"
	GenAITransferMode           = "gen_ai.transfer.mode"
	GenAITransferTargetName     = "gen_ai.transfer.target.name"
	GenAITransferModeReturnCall = "return_to_caller"

	// GenAIUsageCost is not in the conventions. Langfuse and Opik read it, so Koinon writes the
	// ledger's cost there too (decision 5).
	GenAIUsageCost = "gen_ai.usage.cost"

	// SessionID groups a run's turns in Langfuse and others (decision 2).
	SessionID = "session.id"

	// The gateway's model-call span (gen_ai.client.inference at the pinned commit, ADR 0132 note of
	// 2026-12-14).
	GenAIRequestStream    = "gen_ai.request.stream"
	GenAIRequestMaxTokens = "gen_ai.request.max_tokens"
	GenAIResponseID       = "gen_ai.response.id"

	// MCPMethodName is the MCP method of an MCP span (mcp.md at the pinned commit).
	MCPMethodName = "mcp.method.name"
	// ErrorType is the class of the error an operation ended with (general conventions). ErrorTypeOther
	// is its value for a tool result marked isError.
	ErrorType      = "error.type"
	ErrorTypeOther = "_OTHER"
	// HTTPResponseStatusCode is the HTTP status of a response (general conventions).
	HTTPResponseStatusCode = "http.response.status_code"
)

// Operation names (gen_ai.operation.name) and the span-name prefixes built from them.
const (
	OperationChat        = "chat"
	OperationInvokeAgent = "invoke_agent"
	OperationExecuteTool = "execute_tool"
)

// MethodToolsCall is the MCP method of a tool call; its span is "tools/call {gen_ai.tool.name}".
const MethodToolsCall = "tools/call"

// ProviderOther is gen_ai.provider.name for a provider the gateway knows no type of.
const ProviderOther = "_OTHER"

// Koinon's own attributes, events and span links (decisions 2, 3, 5, 7, 9).
const (
	KoinonOrg             = "koinon.org"
	KoinonRun             = "koinon.run"
	KoinonTask            = "koinon.task"
	KoinonTurn            = "koinon.turn"
	KoinonRequest         = "koinon.request"
	KoinonKey             = "koinon.key"
	KoinonAgent           = "koinon.agent"
	KoinonRequestedByKind = "koinon.requested_by.kind"
	KoinonRequestedByID   = "koinon.requested_by.id"
	KoinonOutcome         = "koinon.outcome"
	KoinonFailureClass    = "koinon.failure_class"
	KoinonCostUSD         = "koinon.cost_usd"
	KoinonCostPending     = "koinon.cost_pending"
	KoinonToolKind        = "koinon.tool.kind"
	KoinonToolStatus      = "koinon.tool.status"
	KoinonSpansDropped    = "koinon.spans_dropped"
	// KoinonModelID is the ID of the catalog model a call used; the platform's copy carries it in place
	// of the org's model name.
	KoinonModelID = "koinon.model.id"
	// KoinonTest marks the synthetic trace of the test before saving a destination.
	KoinonTest = "koinon.test"
	// KoinonParkReason is the attribute of the koinon.park event.
	KoinonParkReason = "koinon.park.reason"
	// KoinonMCPMissingServers is the root span's list (comma-separated names) of the MCP servers the
	// agent may use that were not serving tools when the run started its harness, and
	// KoinonMCPMissingAttempts how many checks found any. Only the first turn's root span carries them,
	// and only on a run that recovered after the retry (1). A run that fails on the second miss never
	// starts a turn, so it has no span; its record is the run.mcp_server_missing event (attempt 2).
	KoinonMCPMissingServers  = "koinon.mcp.missing_servers"
	KoinonMCPMissingAttempts = "koinon.mcp.missing_attempts"
	// KoinonWaitSeconds is the attribute of the koinon.wait event.
	KoinonWaitSeconds = "koinon.wait.seconds"
	// KoinonMCPCredential is the kind of credential the gateway sent with an MCP tool call (none, static,
	// signin), never the credential.
	KoinonMCPCredential = "koinon.mcp.credential" //nolint:gosec // an attribute name, not a credential

	// KoinonContentAttributes lists, on a span, the names of its attributes that carry content (prompts,
	// completions, thinking, tool arguments and results). agentd sets it on every span that has any,
	// and only when the org's content level is above none; the router strips or scrubs exactly these
	// attributes per destination level and drops the marker itself.
	KoinonContentAttributes = "koinon.content.attributes"

	// EventPark ends a turn's trace at an approval, ask_user or ask_agent.
	EventPark = "koinon.park"
	// EventWait is on the next turn's root: how long the run waited.
	EventWait = "koinon.wait"

	// ToolTypeFunction is gen_ai.tool.type for ACP tool calls.
	ToolTypeFunction = "function"
)

// RequestedBy kinds.
const (
	RequestedByUser    = "user"
	RequestedByTrigger = "trigger"
	RequestedByAgent   = "agent"
)

// SpanName builds "{operation} {subject}", the name of a span in the conventions: "chat gpt-5",
// "invoke_agent triage", "execute_tool read_file". An empty subject gives the bare operation.
func SpanName(operation, subject string) string {
	if subject == "" {
		return operation
	}
	return operation + " " + subject
}

// IsKoinon reports whether an attribute name is one of Koinon's own.
func IsKoinon(name string) bool { return strings.HasPrefix(name, "koinon.") }

// RootSpanID is the span ID of the root span of the turn with this trace ID: the first 8 bytes of
// SHA-256("koinon.turn.root" + trace ID). agentd names its root span with it, and the router parents
// the model-call spans it makes on it.
func RootSpanID(traceID [16]byte) [8]byte {
	h := sha256.Sum256(append([]byte("koinon.turn.root"), traceID[:]...))
	var id [8]byte
	copy(id[:], h[:8])
	if id == ([8]byte{}) {
		id[7] = 1
	}
	return id
}

// ModelCallSpanID is the span ID of the model-call span the router makes from the ledger entry with
// this request ID: derived, so a replayed root makes the same span and a backend de-duplicates it.
func ModelCallSpanID(traceID [16]byte, requestID string) [8]byte {
	h := sha256.Sum256(append(append([]byte("koinon.model.call"), traceID[:]...), requestID...))
	var id [8]byte
	copy(id[:], h[:8])
	if id == ([8]byte{}) {
		id[7] = 1
	}
	return id
}
