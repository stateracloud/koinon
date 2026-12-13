// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"net/http"
	"strings"
)

// The do-not-retry marker (ADR 0056, 2026-11-01 amendment, points 4 and 6; old issue 342).
//
// Contract, for every consumer of a model or MCP response from the gateway:
//
//  1. A refusal the gateway itself generates (a bad or missing key, a revoked key, a key over its
//     budget or run cap, a model or tool the key may not use, a request the policy rejects) and a
//     403 from a provider or aggregator (a policy refusal) carry the response header
//     DoNotRetryHeader with the value DoNotRetryValue.
//  2. The status of a marked response is in 400..499. A marked response is final: no layer (the
//     harness, agentd, a Koinon client) retries it, and none honours its Retry-After.
//  3. A response without the marker is not a refusal. A provider's own 429, 5xx and network
//     failure stay retryable; a gateway failure that is not a refusal (5xx) carries no marker.
//
// The header is the harness-neutral one OpenCode and the Anthropic and OpenAI SDKs already honour
// ("x-should-retry: false" beats any status rule), so a harness needs no Koinon-specific code.
// Code that decides retries reads it with DoNotRetry and never parses a body.
const (
	// DoNotRetryHeader is the response header that carries the marker.
	DoNotRetryHeader = "x-should-retry"
	// DoNotRetryValue is its value on a refusal.
	DoNotRetryValue = "false"
)

// The answer of an open circuit breaker of a provider entry (ADR 0097, amendment of 2026-12-13): a 503 with
// this error type and code and the message ProviderUnavailableType + ": " + ProviderUnavailableText.
const (
	// ProviderUnavailableType is the error type and code of the breaker's answer.
	ProviderUnavailableType = "provider_unavailable"
	// ProviderUnavailableText is the message after the type. A harness may pass on only the message text, without
	// the type, the code or the status, so koinon-agentd also matches this text.
	ProviderUnavailableText = "the model provider failed repeatedly, so koinon-gateway pauses calls to it; retry after the Retry-After"
)

// DoNotRetry reports whether h marks its response as a refusal that must not be retried.
func DoNotRetry(h http.Header) bool {
	return strings.EqualFold(strings.TrimSpace(h.Get(DoNotRetryHeader)), DoNotRetryValue)
}
