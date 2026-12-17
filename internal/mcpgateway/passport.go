// SPDX-License-Identifier: Apache-2.0

package mcpgateway

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/stateracloud/koinon/internal/gateway"
	"github.com/stateracloud/koinon/internal/gateway/credkind"
	"github.com/stateracloud/koinon/internal/mcpargs"
)

// The agent passport on the MCP path (ADR 0073 amendment 2026-12-14, #1747). A tools/call and a tools/list to a
// target that wants a passport (gateway.MCPTarget.WantsPassport) carry one in gateway.PassportHeader, for the
// caller's run. The gateway gets it before the request goes upstream; when it cannot get one, the request is refused
// with a fixed reason and nothing goes upstream. The other messages of the upstream session carry none (D4.2). No
// log line, span or audit row holds a passport.

// The scopes of a passport (D4.1).
const (
	PassportScopeCall = "tools/call"
	PassportScopeList = "tools/list"
)

// The fixed reasons of a refusal on the passport step. A refusal of the token service or the signer is
// "passport_" and its own fixed reason.
const (
	// ReasonPassportNoRun: the caller has no run, so it gets no passport (D5.3).
	ReasonPassportNoRun = "passport_no_run"
	// ReasonPassportUnavailable: the gateway has no passport source, the State names no org UUID for the caller,
	// or the token service or the signer did not answer.
	ReasonPassportUnavailable = "passport_unavailable"
)

// PassportRequest names one passport: the caller (the UUID of its org, its agent and its run), the audience
// (the target's URL), the scope and, for a tools/call, the tool.
type PassportRequest struct {
	OrgID, Agent, Run, Audience, Scope, Tool string
	// Approval and ArgsSHA256 name the approval of the executor's call and the hex SHA-256 of the canonical
	// arguments the gateway received (D3.2). With them the request names no agent or run.
	Approval, ArgsSHA256 string
	// Discovery asks for the prober's discovery passport (D5.2): the request names no agent and no run.
	Discovery bool
}

// ApprovalMetaKey is the _meta key of the executor's call that names its approval (D3.1).
const ApprovalMetaKey = "dev.koinon/approval"

// approvalOf gives the approval and the hash of the arguments of the executor's call, or "", "" for every other
// caller: the gateway reads the approval from the org's executor key only (D3.1).
func approvalOf(agent gateway.AgentRef, meta map[string]any, args json.RawMessage) (approval, hash string) {
	if agent.Name != gateway.MCPExecAgentName {
		return "", ""
	}
	id, _ := meta[ApprovalMetaKey].(string)
	if id == "" {
		return "", ""
	}
	canonical, err := mcpargs.Canonical(args)
	if err != nil {
		return "", ""
	}
	return id, mcpargs.Hash(canonical)
}

// Passport is a signed passport: the compact JWS and its jti.
type Passport struct {
	Token, ID string
}

// PassportSource gets the passports of the MCP path, from a cache in front of the token service and the signer.
type PassportSource interface {
	Passport(ctx context.Context, r PassportRequest) (Passport, error)
}

// PassportError is a refusal with a fixed reason of the token service or the signer.
type PassportError struct {
	Reason string
	// Transient says that a later try can pass: the token service or the signer did not answer, or the signer holds
	// no key that may sign now. Every other refusal is final.
	Transient bool
	Err       error
}

func (e *PassportError) Error() string { return "mcpgateway: no passport: " + e.Reason }

func (e *PassportError) Unwrap() error { return e.Err }

// callerKey holds the gateway.Caller of a request.
type callerKey struct{}

func callerOf(ctx context.Context) (gateway.Caller, bool) {
	c, ok := ctx.Value(callerKey{}).(gateway.Caller)
	return c, ok
}

// passportKey holds the passport that the transport puts on the upstream request.
type passportKey struct{}

// withPassport marks ctx so that the upstream request made with it carries p. Set it around the one tools/call or
// tools/list, after the session is open: the messages of the session carry none.
func withPassport(ctx context.Context, p Passport) context.Context {
	if p.Token == "" {
		return ctx
	}
	return context.WithValue(ctx, passportKey{}, p.Token)
}

func passportOf(ctx context.Context) (string, bool) {
	t, ok := ctx.Value(passportKey{}).(string)
	return t, ok && t != ""
}

// passport gets the passport of one request to t with scope and tool, and for the executor's call its approval and
// the hash of its arguments. A target that wants none gives a zero Passport and nil. A refusal gives a *PassportError
// with the fixed reason of the passport step and its class; the request must then not go upstream.
func (g *Gateway) passport(ctx context.Context, t gateway.MCPTarget, scope, tool, approval, argsHash string) (Passport, *PassportError) {
	if !t.WantsPassport() {
		return Passport{}, nil
	}
	if g.o.Passports == nil {
		// A copy that cannot sign passports: no gateway key (D6.1). It logged an error at start; the call stops here,
		// and Koinon's own tool servers never fall back to the agent header alone.
		return Passport{}, refusalUnavailable
	}
	c, ok := callerOf(ctx)
	// The prober, and the executor when it re-checks a list before an approved call, list an org's server with a
	// discovery passport (D5.2).
	discovery := ok && c.Run == "" && scope == PassportScopeList &&
		(strings.HasPrefix(c.Agent.Name, gateway.MCPProbeAgentPrefix) || c.Agent.Name == gateway.MCPExecAgentName) &&
		t.Org != "" && !t.Ask
	switch {
	case !ok || (c.Run == "" && approval == "" && !discovery):
		return Passport{}, &PassportError{Reason: ReasonPassportNoRun}
	case c.OrgID == "":
		return Passport{}, refusalUnavailable
	}
	req := PassportRequest{OrgID: c.OrgID, Agent: c.Agent.Name, Run: c.Run, Audience: t.URL, Scope: scope, Tool: tool}
	switch {
	case approval != "":
		// The token service reads the agent and the run from the approval row (D3.2).
		req = PassportRequest{OrgID: c.OrgID, Audience: t.URL, Scope: scope, Tool: tool, Approval: approval, ArgsSHA256: argsHash}
	case discovery:
		req = PassportRequest{OrgID: c.OrgID, Audience: t.URL, Scope: scope, Discovery: true}
	}
	p, err := g.o.Passports.Passport(ctx, req)
	var pe *PassportError
	switch {
	case err == nil && p.Token != "":
		// The passport is recorded before any use, so every later text of the gateway masks it: the tool list, a
		// tool result, an error, a progress message, a log line and a span.
		g.o.Scrub.Record(credkind.Passport, c.Agent.Org, p.Token)
		return p, nil
	case errors.As(err, &pe) && pe.Reason != "":
		return Passport{}, &PassportError{Reason: "passport_" + pe.Reason, Transient: pe.Transient}
	default:
		return Passport{}, refusalUnavailable
	}
}

// refusalUnavailable is the refusal when the gateway has no passport source, the State names no org UUID for the
// caller, or the token service or the signer did not answer. A later try can pass.
var refusalUnavailable = &PassportError{Reason: ReasonPassportUnavailable, Transient: true}

// passportReasonOf is the fixed reason of a refusal on the passport step, "" for any other error. A log line holds it,
// never the passport.
func passportReasonOf(err error) string {
	var pe *PassportError
	if errors.As(err, &pe) {
		return pe.Reason
	}
	return ""
}
