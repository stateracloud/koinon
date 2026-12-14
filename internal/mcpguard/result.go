// SPDX-License-Identifier: Apache-2.0

package mcpguard

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/stateracloud/koinon/internal/db/store"
	"github.com/stateracloud/koinon/internal/sinkclass"
)

// Result is one tools/call result as the gateway reports it.
type Result struct {
	Target, Agent, Tool string
	// Result is the JSON-RPC result (the CallToolResult), or nil for an error reply.
	Result json.RawMessage
}

// resultLegs are the legs a result of tool t sets: the tool's own declaration where it has one,
// else its server's (ADR 0091 decision 4).
func resultLegs(srv store.McpServer, d sinkclass.Declaration) Legs {
	var l Legs
	l.UntrustedInput, l.PrivateData = d.ResultLegs(srv.ExposesUntrustedInput, srv.ExposesPrivateData)
	return l
}

// CheckResult records what a result brings into the agent's session: its legs, and the
// fingerprints of a result that carries private data. An error is returned and the gateway
// withholds the result (fail closed): a result the guard did not record could be leaked unseen.
func (g *Guard) CheckResult(ctx context.Context, r Result) error {
	return g.checkResult(ctx, r, true)
}

// CheckProgress records what a progress notification of a call brings into the agent's session, as
// CheckResult does for the call's result: the legs of the call's tool, and the fingerprints of r.Result
// (the notification's message, as a JSON string). It does not close the call: the result does that
// (#1744). An error is returned and the gateway withholds the notification (fail closed).
func (g *Guard) CheckProgress(ctx context.Context, r Result) error {
	return g.checkResult(ctx, r, false)
}

// checkResult is CheckResult, and CheckProgress when closeCall is false.
func (g *Guard) checkResult(ctx context.Context, r Result, closeCall bool) error {
	ctx, cancel := context.WithTimeout(ctx, Deadline)
	defer cancel()
	c, refused, err := g.identify(ctx, r.Agent, r.Target)
	if err != nil {
		return err
	}
	if refused != nil {
		return refusedError{text: refused.Text}
	}
	if c.exempt {
		return nil
	}
	if c.own {
		legs := OwnResultLegs(r.Tool)
		if legs.Any() {
			// An own tool nobody declared sets both legs on the agent's session; find the agent.
			org, agent, o, err := g.agentOf(ctx, c.ref)
			if err != nil {
				return err
			}
			if o != nil {
				return refusedError{text: o.Text}
			}
			c.org, c.agent = org, agent
		}
		return g.recordResult(ctx, c, r, legs, closeCall)
	}
	_, decl, err := g.tool(ctx, c, r.Tool)
	if err != nil {
		return err
	}
	return g.recordResult(ctx, c, r, resultLegs(c.server, decl), closeCall)
}

// CheckUnseen handles a reply of a kind the guard has no reading for (any method but tools/call; the
// gateway is configured to send tools/call only, so this is a configuration drift or a gateway that
// widened what it hooks). The guard cannot tell what the reply brings into the agent's session, so it
// takes both legs, untrusted input and private data, on the session (#254, ADR 0097 step 1: fail
// closed for any MCP message kind the guard cannot see). An error withholds the reply, as in
// CheckResult. Only the executor and the prober are exempt; Koinon's own targets take both legs like an undeclared own tool.
// reply is the body of the reply: its canary fingerprints are recorded, so a later exact-string leak is caught.
func (g *Guard) CheckUnseen(ctx context.Context, agent, target string, reply json.RawMessage) error {
	ctx, cancel := context.WithTimeout(ctx, Deadline)
	defer cancel()
	c, refused, err := g.identify(ctx, agent, target)
	if err != nil {
		return err
	}
	if refused != nil {
		return refusedError{text: refused.Text}
	}
	if c.exempt {
		return nil
	}
	if c.own {
		// An own target is not trusted for a kind nobody declared either: as for an undeclared own
		// tool in CheckResult, both legs go on the agent's session (a github resources/read or
		// prompts/get can carry issue text that is untrusted and private).
		org, ag, o, err := g.agentOf(ctx, c.ref)
		if err != nil {
			return err
		}
		if o != nil {
			return refusedError{text: o.Text}
		}
		c.org, c.agent = org, ag
	}
	both := Legs{UntrustedInput: true, PrivateData: true}
	if _, err := g.record(ctx, c, both, reply); err != nil {
		return err
	}
	g.metrics.unseen(1)
	g.metrics.legs(both)
	return nil
}

// recordResult records a result the gateway reported and, when closeCall is set, closes its call
// (#254): only once the legs are recorded, so a result the guard could not record leaves its call
// open, and fails closed.
func (g *Guard) recordResult(ctx context.Context, c caller, r Result, legs Legs, closeCall bool) error {
	sess, err := g.record(ctx, c, legs, r.Result)
	if err != nil || sess == nil || !closeCall {
		return err
	}
	// The result is matched to a call by target and tool, not by JSON-RPC id: the ledger covers honest
	// servers and cut calls.
	return g.closeCall(ctx, *sess, r.Target, r.Tool)
}

// record sets legs, and the fingerprints of result, on c's session, and returns the session (nil
// when legs is empty: nothing was recorded, and no call was opened).
func (g *Guard) record(ctx context.Context, c caller, legs Legs, result json.RawMessage) (*Session, error) {
	if !legs.Any() {
		return nil, nil
	}
	gen, ok, err := Generation(ctx, g.q, c.org.ID, c.agent.ID)
	if err != nil {
		return nil, err
	}
	if !ok {
		// Without a sandbox there is no session to carry the legs. The agent's next external call
		// is refused for the same reason, so nothing leaks through the gap.
		return nil, refusedError{text: "refused by the leak guard: this agent has no sandbox session yet"}
	}
	pol, err := loadPolicy(ctx, g.q, c.org, nil) // reads the threshold and the org list only
	if err != nil {
		return nil, err
	}
	var texts []string
	if legs.PrivateData && len(result) > 0 {
		texts = resultTexts(result)
	}
	sess := Session{Org: c.org.ID, Agent: c.agent.ID, Generation: gen}
	if _, err := g.state.Record(ctx, sess, legs, pol.threshold(), texts); err != nil {
		return nil, err
	}
	return &sess, nil
}

// maxResultDecodes is how many times a JSON document inside a result's string is decoded, as the
// trace scrubber unpacks one (scrub.maxEmbeddedDepth).
const maxResultDecodes = 3

// resultTexts returns what is fingerprinted of a result: every string of it (Strings) and, for each
// string that is itself a JSON document (a tool's text content often is), the strings of that
// document, to maxResultDecodes levels. The document may write the private text with escapes
// (\u0041, \n) that the agent later sends decoded; the string as written is kept too. The decoded
// strings are no longer than the string they come from, so the work is bounded by the result's
// size times the levels.
func resultTexts(result json.RawMessage) []string {
	out := Strings(result)
	level := out
	for range maxResultDecodes {
		var next []string
		for _, s := range level {
			if !jsonDocument(s) {
				continue
			}
			inner := Strings([]byte(s))
			if len(inner) == 1 && inner[0] == s {
				continue // not split (too deep, too large): already fingerprinted as written
			}
			next = append(next, inner...)
		}
		if len(next) == 0 {
			break
		}
		out = append(out, next...)
		level = next
	}
	return out
}

// jsonDocument reports whether s is a JSON object, array or string (a bare number or word is
// fingerprinted as written already).
func jsonDocument(s string) bool {
	t := strings.TrimSpace(s)
	if t == "" || (t[0] != '{' && t[0] != '[' && t[0] != '"') {
		return false
	}
	return json.Valid([]byte(t))
}

// RecordApproved records the result of a call a person approved and Koinon's executor ran for the
// agent (approvals.Options.OnMCPResult): the executor's own call is exempt at the gateway, so its
// result reaches the agent's session here.
func (g *Guard) RecordApproved(ctx context.Context, row store.ApprovalRequest, srv store.McpServer, result json.RawMessage) error {
	ctx, cancel := context.WithTimeout(ctx, Deadline)
	defer cancel()
	slug, err := g.q.GetOrgSlug(ctx, row.OrgID)
	if err != nil {
		return err
	}
	org := store.Org{ID: row.OrgID, Slug: slug}
	agent, err := g.q.GetAgent(ctx, store.GetAgentParams{OrgID: row.OrgID, ID: row.AgentID})
	if err != nil {
		return err
	}
	c := caller{org: org, agent: agent, server: srv}
	_, decl, err := g.tool(ctx, c, row.Tool)
	if err != nil {
		return err
	}
	_, err = g.record(ctx, c, resultLegs(c.server, decl), result)
	return err
}

// RecordSent records a call a person allowed after the guard held it, once the executor has sent it
// (approvals.Options.OnMCPSent), and charges its bytes to the run (ADR 0091 amendment 2026-11-17: a
// held call is charged when a person allows it and it is sent; a denied or expired call is never
// charged, because its data never left). The size is read from the approved call itself, so
// another parked call of the same tool is never charged in its place. The charge and the decision
// row are one transaction under the run's lock. A call that takes the run over the threshold raises
// the one event. It is evidence, not a control: the caller logs a failure and returns the result.
// A call whose reply was lost after it left is not charged: the count is at most once.
func (g *Guard) RecordSent(ctx context.Context, row store.ApprovalRequest, srv store.McpServer) error {
	ctx, cancel := context.WithTimeout(ctx, Deadline)
	defer cancel()
	if !row.RunID.Valid {
		return nil
	}
	slug, err := g.q.GetOrgSlug(ctx, row.OrgID)
	if err != nil {
		return err
	}
	c := caller{org: store.Org{ID: row.OrgID, Slug: slug}, server: srv}
	c.agent, err = g.q.GetAgent(ctx, store.GetAgentParams{OrgID: row.OrgID, ID: row.AgentID})
	if err != nil {
		return err
	}
	_, decl, err := g.tool(ctx, c, row.Tool)
	if err != nil {
		return err
	}
	pol, err := loadPolicy(ctx, g.q, c.org, nil) // reads the threshold and the org list only
	if err != nil {
		return err
	}
	args, err := SplitArgs(json.RawMessage(row.ArgsJson), decl, pol.hosts())
	if err != nil {
		return err
	}
	class := pol.classify(srv, decl, args.Address, g.now())
	if class != sinkclass.ExternalLow && class != sinkclass.ExternalHigh {
		return nil // nothing left the org
	}
	gen, ok, err := Generation(ctx, g.q, row.OrgID, row.AgentID)
	if err != nil {
		return err
	}
	p := store.InsertSentDecisionParams{
		OrgID: row.OrgID, AgentID: row.AgentID, Generation: gen, RunID: row.RunID, Server: srv.Name, Tool: row.Tool,
		SinkClass: string(class), PayloadBytes: int32(min(args.PayloadBytes(), 1<<30)), //nolint:gosec // bounded
		DestHost: destHost(args),
	}
	if !ok {
		// No home generation (the sandbox is gone): the call left, but no session holds legs to charge.
		return g.q.InsertSentDecision(ctx, p)
	}
	legs, err := g.state.Ensure(ctx, Session{Org: row.OrgID, Agent: row.AgentID, Generation: gen})
	if err != nil {
		return err
	}
	n := 0
	if class == sinkclass.ExternalLow && legs.UntrustedInput && legs.PrivateData {
		n = args.PayloadBytes()
	}
	p.UntrustedInput = pgtype.Bool{Bool: legs.UntrustedInput, Valid: true}
	p.PrivateData = pgtype.Bool{Bool: legs.PrivateData, Valid: true}
	if n == 0 {
		return g.q.InsertSentDecision(ctx, p)
	}
	bc, err := g.chargeSent(ctx, row.OrgID, row.RunID, n, func(q *store.Queries, bc byteCharge) error {
		p.ChargedBytes = int32(min(bc.Charged, 1<<30))                                  //nolint:gosec // bounded
		p.CapUsedBefore = pgtype.Int4{Int32: int32(min(bc.Before, 1<<30)), Valid: true} //nolint:gosec // bounded
		p.OverThreshold = bc.Crossed
		return q.InsertSentDecision(ctx, p)
	})
	if err != nil {
		return err
	}
	g.raised(bc, srv.Name, row.Tool)
	return nil
}

// Assess decides an ask-tier call without charging anything, for mcpask's single card: the
// returned risk is nil when the guard has nothing to add. Its error refuses the call, and its text
// is safe for the agent to read.
func (g *Guard) Assess(ctx context.Context, org store.Org, agent store.Agent, srv store.McpServer, tool string, args json.RawMessage) (map[string]any, error) {
	risk, err := g.assessAsk(ctx, org, agent, srv, tool, args)
	if err != nil {
		if _, ok := RefusalText(err); !ok {
			g.log.Error("mcp guard: assessing an ask-tier call failed", "org", org.Slug, "tool", tool, "err", err)
			return nil, refusedError{text: errText}
		}
	}
	return risk, err
}

func (g *Guard) assessAsk(ctx context.Context, org store.Org, agent store.Agent, srv store.McpServer, tool string, args json.RawMessage) (map[string]any, error) {
	ctx, cancel := context.WithTimeout(ctx, Deadline)
	defer cancel()
	c := caller{org: org, agent: agent, server: srv}
	_, decl, err := g.tool(ctx, c, tool)
	if err != nil {
		return nil, err
	}
	a, err := g.assess(ctx, c, decl, args, false)
	if err != nil {
		return nil, err
	}
	if a.refused != nil {
		return nil, refusedError{text: a.refused.Text}
	}
	switch a.verdict.Action {
	case NeedsDecision:
		return a.risk(), nil
	case Refuse:
		return nil, refusedError{text: a.verdict.Detail}
	}
	return nil, nil
}

// refusedError is a refusal with text the agent may read.
type refusedError struct{ text string }

func (e refusedError) Error() string { return e.text }

// RefusalText returns the agent-readable text of a guard refusal, and false for any other error.
func RefusalText(err error) (string, bool) {
	var r refusedError
	if errors.As(err, &r) {
		return r.text, true
	}
	return "", false
}
