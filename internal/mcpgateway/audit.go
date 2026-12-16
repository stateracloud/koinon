// SPDX-License-Identifier: Apache-2.0

package mcpgateway

import (
	"context"
	"time"

	"github.com/stateracloud/koinon/internal/gateway"
	"github.com/stateracloud/koinon/internal/gateway/failkind"
)

// Outcome is how a tool call ended, as the audit row and the span say it.
type Outcome string

const (
	// OutcomeOK is a call whose result reached the agent.
	OutcomeOK Outcome = "ok"
	// OutcomeToolError is a call the target answered with a tool error (IsError).
	OutcomeToolError Outcome = "tool_error"
	// OutcomeRefusedGrant is a call to a tool the agent has no grant for, or to a target it cannot see.
	OutcomeRefusedGrant Outcome = "refused_grant"
	// OutcomeRefusedGuard is a call the guard refused, on the request or on the result, or a call that a check of the
	// gateway refused before it was sent: the tool list check, or the passport step (ADR 0073 amendment 2026-12-14).
	// The verdict holds the fixed reason.
	OutcomeRefusedGuard Outcome = "refused_guard"
	// OutcomeUpstreamError is a call that failed before a result: the target is down or the
	// credential failed.
	OutcomeUpstreamError Outcome = "upstream_error"
	// OutcomeCardChanged is a call to a remote agent whose agent card is not the pinned one (ADR 0123
	// decision 11). The call was refused before any message went out.
	OutcomeCardChanged Outcome = "card_changed"
	// OutcomeRefusedBusy is a call refused because its org, or the gateway copy, had the most calls in
	// flight that it allows (issue 1359). The call was refused before any message went upstream.
	OutcomeRefusedBusy Outcome = "refused_busy"
	// OutcomeRepeated is a write that ran earlier in the same run (issue #1899). The agent got the recorded
	// result, or a refusal while the first call has no result, and no message went upstream.
	OutcomeRepeated Outcome = "repeated"
)

// AuditRow is what the gateway records for one tool call. It names no argument, no result and no
// token value: those can hold a secret (ADR 0097 decision 5).
type AuditRow struct {
	Agent    gateway.AgentRef
	Target   string
	Tool     string
	Outcome  Outcome
	Verdict  string // the guard's reason on a refusal, "" otherwise
	CredKind string // CredentialNone, CredentialStatic, ...
	// RecipientKeyID is the ID of the gateway key that opened the call's sealed credential, "" for none.
	RecipientKeyID string
	// ErrorKind is why a call with the outcome OutcomeUpstreamError failed, from a fixed set (issue #1840);
	// "" for every other outcome. It is never the text of the error.
	ErrorKind failkind.Kind
	Duration  time.Duration
	// Matches is the number of tools that a search_tools call gave, nil for every other call. The row of a
	// search has no target and never holds the query.
	Matches *int
}

// Audit stores one row per tool call. A failing Audit must not fail the call: the gateway logs it.
type Audit interface {
	Record(ctx context.Context, row AuditRow) error
}
