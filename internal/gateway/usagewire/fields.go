// SPDX-License-Identifier: Apache-2.0

package usagewire

// Attributes of the usage record on the wire: koinon-gateway's model path writes them ([Encode]) and
// [Decode] maps them back to usage records. Nothing else reads them (ADR 0097 decision 2.5).
const (
	// LogFieldKey is the gateway key's ID (Key.ID).
	LogFieldKey = "koinon.key"
	// LogFieldAgent is the key's agent (AgentRef.String: "<org slug>/<agent>").
	LogFieldAgent = "koinon.agent"
	// LogFieldRun is the run of a per-run key (Key.Run, ADR 0073 decision 7), absent for a key with no
	// run. The ledger attributes the record to that run.
	LogFieldRun = "koinon.run"
	// LogFieldRequest is a per-request UUID; the ledger is idempotent on it.
	LogFieldRequest = "koinon.request"

	// LogFieldInput and the fields after it carry the usage in consistent
	// semantics (llm.inputTokens includes cache reads and writes, llm.outputTokens includes
	// reasoning), so the usage record has disjoint buckets whatever the provider's convention.
	LogFieldInput      = "koinon.in"
	LogFieldOutput     = "koinon.out"
	LogFieldCacheRead  = "koinon.cache_read"
	LogFieldCacheWrite = "koinon.cache_write"
	LogFieldReasoning  = "koinon.reasoning"
	// LogFieldStatus is the HTTP status the gateway answered; a 2xx LLM record without usage
	// is a request whose usage must be estimated (an aborted stream, a provider that
	// reports none).
	LogFieldStatus = "koinon.status"
	// LogFieldMaxTokens is the request's max_tokens, to settle an aborted request that bills
	// hidden thinking.
	LogFieldMaxTokens = "koinon.max_tokens" //nolint:gosec // attribute name, not a credential
	// LogFieldFormat is the wire format of the request (a modelformat.Format value, "" for a path that
	// is not a model route), read from the request path alone, so the log needs no body. The usage
	// record carries it, and the ledger tells a cut Messages stream by it (ADR 0069 amendment).
	LogFieldFormat = "koinon.format"
	// LogFieldStream is llm.streaming: whether the request streamed its response.
	LogFieldStream = "koinon.stream"
	// LogFieldError is proxy.error.reason: why the proxy failed the request, absent when it did not.
	// A response that was cut mid-stream is logged with its 200 status and the reason here.
	LogFieldError = "koinon.error"
	// LogFieldRequestBytes is the request's Content-Length: the byte count the estimate and its
	// calibration use.
	LogFieldRequestBytes = "koinon.req_bytes"
	// LogFieldResponseID is the provider's response ID from a response header (an OpenRouter
	// generation ID, x-generation-id), so the ledger can ask the provider later what it billed for a
	// response cut short (ADR 0056, amendment 2026-10-28).
	LogFieldResponseID = "koinon.response_id"
	// LogFieldUpstream (a boolean) tells a status the provider answered from one the gateway made itself (a
	// bad or revoked key, a model the key may not use, its own budget): the ledger charges and attributes the
	// first and ignores the second (ADR 0056, amendment 2026-10-29). transportError in internal/modelgateway
	// sets it false in two cases only: the gateway could not connect to the provider (a dial error), or the
	// provider answered with a redirect that the gateway does not follow. Any other transport error leaves it
	// true (ADR 0132, note of 2026-12-10). A record without the field is one of an older gateway.
	LogFieldUpstream = "koinon.upstream"
	// LogFieldServiceTier is the service tier an openai provider reported for the response (ADR 0069,
	// amendment of 2026-12-11), absent when there is none. The ledger prices it.
	LogFieldServiceTier = "koinon.service_tier"
	// LogFieldDuration is the time of the call in whole milliseconds, from its arrival at the gateway to the end of
	// its answer; LogFieldTTFT is the time from its arrival to the first bytes of a streamed answer (#1839). A time
	// below a millisecond is sent as 1. Each is absent when the gateway recorded none.
	LogFieldDuration = "koinon.duration_ms"
	LogFieldTTFT     = "koinon.ttft_ms"
)
