// SPDX-License-Identifier: Apache-2.0

package agentenv

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/stateracloud/koinon/internal/approvalscope"
	"github.com/stateracloud/koinon/internal/audit"
	"github.com/stateracloud/koinon/internal/db/store"
)

// The approval request of an ask decision (ADR 0129 decision 5). It is an ordinary approval request of the
// ADR 0042 flow, so the human sees the usual card and chooses the usual scope (once, task, agent) and expiry.
const (
	// ConnectorID is the connector recorded on the approval requests of environment requests.
	ConnectorID = "koinon-environment"
	// ToolRequest is the tool of such a request, and the name of the gateway tool.
	ToolRequest = "environment_request"
	// KindApprovalRequested is the task event written when the request is parked (the same as the other
	// ask-tier tools write).
	KindApprovalRequested = "approval.requested"
	// DefaultApprovalTTL is how long a pending request waits for a human (ADR 0049).
	DefaultApprovalTTL = 7 * 24 * time.Hour
)

// ErrNoRun is returned when an ask request has no running run to park: the tool is for a run that works on
// a task.
var ErrNoRun = errors.New("this agent has no running run; the environment can be asked for only while working on a task")

// Item is the answer to one part of a request: a request for several host patterns is decided by pattern,
// because an approval covers one pattern (so a scope can match it again).
type Item struct {
	// Subject is the host pattern, the preset, the tool, the variable name or "setup_step".
	Subject string
	Status  Status
	Reason  Reason
	Detail  string
	// ApprovalID is set for a pending item.
	ApprovalID pgtype.UUID
}

// approvalArgs are the arguments recorded on the approval request. They name the pending entries, so the
// approver sees exactly what is asked and the executor activates exactly those rows.
type approvalArgs struct {
	Agent   string            `json:"agent"`
	Kind    string            `json:"kind"`
	Subject string            `json:"subject"`
	Purpose string            `json:"purpose,omitempty"`
	Entries []approvalEntryID `json:"entries"`
}

type approvalEntryID struct {
	ID    string          `json:"id"`
	Value json.RawMessage `json:"value"`
}

// split makes one request per decision: a network request has one per host pattern.
func split(req Request) []Request {
	if req.Kind != KindNetwork || len(req.Patterns) < 2 {
		return []Request{req}
	}
	out := make([]Request, 0, len(req.Patterns))
	for _, p := range req.Patterns {
		r := req
		r.Patterns = []string{p}
		out = append(out, r)
	}
	return out
}

func subjectOf(req Request) string {
	switch req.Kind {
	case KindNetwork:
		if len(req.Patterns) > 0 {
			return req.Patterns[0]
		}
	case KindRegistry:
		return req.Preset
	case KindTool, KindEnvVar:
		return req.Name
	}
	return string(req.Kind)
}

// targetOf is the target of the approval request. A scope matches it exactly, so an approval of "*.example.org"
// with the agent scope covers that pattern and no other, and a request with a write method is a different
// target from one with GET and HEAD.
func targetOf(req Request) string {
	t := "env:" + string(req.Kind) + ":" + subjectOf(req)
	if m := extraMethods(req); len(m) > 0 {
		t += "+" + strings.Join(m, ",")
	}
	if len(t) > 300 {
		sum := sha256.Sum256([]byte(t))
		t = t[:200] + "#" + hex.EncodeToString(sum[:])[:16]
	}
	return t
}

func extraMethods(req Request) []string {
	var out []string
	for _, m := range req.Methods {
		if m != "GET" && m != "HEAD" {
			out = append(out, strings.ToUpper(m))
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// RequestAll decides the request of the agent run, one decision per host pattern. A routine part is applied,
// a part that needs a human is parked as an approval request of the run, and a part the policy denies is
// recorded as denied. A scoped approval of this agent or task for exactly the same pattern applies it at once.
func (s Service) RequestAll(ctx context.Context, agent store.Agent, req Request) ([]Item, error) {
	var items []Item
	for _, sub := range split(req) {
		it, err := s.requestOne(ctx, agent, sub)
		if err != nil {
			return items, err
		}
		items = append(items, it)
	}
	return items, nil
}

func (s Service) requestOne(ctx context.Context, agent store.Agent, req Request) (Item, error) {
	it := Item{Subject: subjectOf(req)}
	d := Decide(req, Level(agent.EnvironmentLevel), s.ceiling())
	var run store.Run
	if d.Outcome == Ask {
		// Stale pending entries must not fill the cap, and a request needs a run to park.
		if _, err := s.Q.ExpireStaleAgentEnvironmentEntries(ctx, store.ExpireStaleAgentEnvironmentEntriesParams{OrgID: agent.OrgID, AgentID: agent.ID}); err != nil {
			return it, err
		}
		var err error
		run, err = s.Q.GetRunningRunForAgent(ctx, store.GetRunningRunForAgentParams{OrgID: agent.OrgID, AgentID: agent.ID})
		if errors.Is(err, pgx.ErrNoRows) {
			return it, ErrNoRun
		}
		if err != nil {
			return it, err
		}
	}
	res, err := s.Request(ctx, agent, req)
	if err != nil {
		return it, err
	}
	it.Status, it.Reason, it.Detail = res.Status, res.Reason, res.Detail
	if res.Status != StatusPending {
		return it, nil
	}
	id, err := s.park(ctx, agent, run, req, res.EntryIDs)
	if err != nil {
		return it, err
	}
	it.ApprovalID = id
	// A scoped approval covers it: the entry is active now.
	row, err := s.Q.GetApprovalRequest(ctx, store.GetApprovalRequestParams{OrgID: agent.OrgID, ID: id})
	if err != nil {
		return it, err
	}
	if row.Status == store.ApprovalStatusApproved {
		if _, err := s.Activate(ctx, row); err != nil {
			return it, err
		}
		it.Status, it.ApprovalID = StatusApplied, pgtype.UUID{}
	}
	return it, nil
}

// park records the approval request of the pending entries. A scope of the agent that covers exactly this
// target makes it approved at once; the caller activates the entries.
func (s Service) park(ctx context.Context, agent store.Agent, run store.Run, req Request, entryIDs []pgtype.UUID) (pgtype.UUID, error) {
	args := approvalArgs{Agent: agent.ID.String(), Kind: string(req.Kind), Subject: subjectOf(req), Purpose: clip(req.Purpose, 300)}
	for _, id := range entryIDs {
		e, err := s.Q.GetAgentEnvironmentEntry(ctx, store.GetAgentEnvironmentEntryParams{OrgID: agent.OrgID, ID: id})
		if err != nil {
			return pgtype.UUID{}, err
		}
		args.Entries = append(args.Entries, approvalEntryID{ID: id.String(), Value: json.RawMessage(e.Value)})
	}
	canonical, err := json.Marshal(args)
	if err != nil {
		return pgtype.UUID{}, err
	}
	sum := sha256.Sum256(canonical)
	ttl := s.ApprovalTTL
	if ttl <= 0 {
		ttl = DefaultApprovalTTL
	}
	params := store.CreateApprovalRequestParams{
		OrgID: agent.OrgID, TaskID: run.TaskID, RunID: run.ID, AgentID: agent.ID,
		Connector: ConnectorID, Tool: ToolRequest, Target: targetOf(req),
		ArgsJson: string(canonical), ArgsSha256: hex.EncodeToString(sum[:]), Risk: []byte(`{}`),
		Decision: store.ApprovalDecisionAsk, Status: store.ApprovalStatusPending,
		ExpiresAt: pgtype.Timestamptz{Time: s.now().Add(ttl), Valid: true},
	}
	var out pgtype.UUID
	err = s.inTx(ctx, func(q *store.Queries) error {
		var scope store.ApprovalScope
		sc, ok, err := approvalscope.Match(ctx, q, params.OrgID, params.AgentID, params.TaskID, ConnectorID, ToolRequest, params.Target, nil, s.now())
		if err != nil {
			return err
		}
		if ok {
			scope = sc
			params.Decision, params.Status, params.ScopeID = store.ApprovalDecisionAllow, store.ApprovalStatusApproved, sc.ID
		}
		row, err := q.CreateApprovalRequest(ctx, params)
		if err != nil {
			return err
		}
		out = row.ID
		pm := map[string]any{
			"approval_id": row.ID.String(), "tool": ToolRequest, "target": row.Target, "args_sha256": row.ArgsSha256,
			"decision": string(row.Decision), "risk": json.RawMessage(row.Risk), "approvals_required": row.ApprovalsRequired,
		}
		if scope.ID.Valid {
			for k, v := range approvalscope.Payload(scope) {
				pm[k] = v
			}
		}
		payload, err := json.Marshal(pm)
		if err != nil {
			return err
		}
		if _, err := q.AppendTaskEvent(ctx, store.AppendTaskEventParams{
			OrgID: row.OrgID, TaskID: row.TaskID, Kind: KindApprovalRequested, ActorKind: store.TaskActorKindAgent,
			ActorAgentID: row.AgentID, RunID: row.RunID, Payload: payload,
		}); err != nil {
			return err
		}
		for _, id := range entryIDs {
			if err := q.SetAgentEnvironmentEntryApproval(ctx, store.SetAgentEnvironmentEntryApprovalParams{OrgID: agent.OrgID, ID: id, ApprovalID: row.ID}); err != nil {
				return err
			}
		}
		return nil
	})
	return out, err
}

// Activate makes the pending entries of an approved approval request active. It is the executor of the
// connector [ConnectorID]: the approvals service calls it after a human approved the request, or after a scope
// covered it. The scope sets the reach and the expiry of the entries:
//   - an agent scope: the entry belongs to the agent until the scope ends;
//   - a task scope, or an approval of this call once: the entry belongs to the task and ends with it (a task
//     scope also ends at its date).
//
// The policy runs again, so an approval cannot put in the spec what the policy always denies.
func (s Service) Activate(ctx context.Context, row store.ApprovalRequest) (map[string]any, error) {
	if row.Connector != ConnectorID || row.Tool != ToolRequest {
		return nil, fmt.Errorf("agentenv: approval %s is not an environment request", row.ID.String())
	}
	agent, err := s.Q.GetAgent(ctx, store.GetAgentParams{OrgID: row.OrgID, ID: row.AgentID})
	if err != nil {
		return nil, err
	}
	entries, err := s.Q.ListAgentEnvironmentEntriesByApproval(ctx, store.ListAgentEnvironmentEntriesByApprovalParams{OrgID: row.OrgID, ApprovalID: row.ID})
	if err != nil {
		return nil, err
	}
	scopeKind, expires := "task", pgtype.Timestamptz{}
	sc, found, err := s.scopeOf(ctx, row)
	if err != nil {
		return nil, err
	}
	if found {
		expires = sc.ExpiresAt
		if sc.Kind == store.ApprovalScopeKindAgent {
			scopeKind = "agent"
		}
	}
	var taskID pgtype.UUID
	if scopeKind == "task" {
		taskID = row.TaskID
	}
	actor := audit.System("koinon-api:approval-scope")
	if row.DecidedBy.Valid {
		actor = audit.User(row.DecidedBy)
	}
	activated, refused := 0, 0
	// One transaction for every entry of the approval and its audit rows: the spec never holds half of
	// an approval.
	err = s.inAuditTx(ctx, func(q *store.Queries, b audit.Batch) error {
		activated, refused = 0, 0
		for _, e := range entries {
			if e.State != "pending" {
				continue
			}
			state, reason := "active", "approved"
			if err := s.recheck(e, agent); err != nil {
				state, reason = "denied", "policy"
				refused++
			}
			var exp pgtype.Timestamptz
			if state == "active" {
				exp = expires
			}
			if _, err := q.DecideAgentEnvironmentEntry(ctx, store.DecideAgentEnvironmentEntryParams{
				OrgID: row.OrgID, ID: e.ID, State: state, DecidedBy: row.DecidedBy, DecisionReason: reason,
				ExpiresAt: exp, Scope: pgtype.Text{String: scopeKind, Valid: true}, TaskID: taskID,
			}); errors.Is(err, pgx.ErrNoRows) {
				continue // decided meanwhile
			} else if err != nil {
				return err
			}
			if state != "active" {
				continue
			}
			activated++
			if v, ok := networkHost(e); ok && v == "*" {
				// Each grant of "*" is audited (ADR 0129 decision 9): the agent is outside the destination
				// model of the leak guard from now on.
				b.Org(audit.Event{
					Org: row.OrgID, Actor: actor, Action: "agent.environment.all_hosts_granted", TargetKind: "agent",
					TargetID: agent.ID.String(),
					After:    map[string]any{"host": v, "scope": scopeKind, "approval": row.ID.String(), "expires": exp.Valid},
				})
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"activated": activated, "refused": refused, "scope": scopeKind}, nil
}

// networkHost is the host pattern of a network entry.
func networkHost(e store.AgentEnvironmentEntry) (string, bool) {
	if e.Kind != "network" {
		return "", false
	}
	var v NetworkValue
	if json.Unmarshal(e.Value, &v) != nil {
		return "", false
	}
	return v.Host, true
}

// scopeOf finds the scope that covers the approval: the one that let it run, or the one its approver granted.
func (s Service) scopeOf(ctx context.Context, row store.ApprovalRequest) (store.ApprovalScope, bool, error) {
	var sc store.ApprovalScope
	var err error
	if row.ScopeID.Valid {
		sc, err = s.Q.GetApprovalScope(ctx, store.GetApprovalScopeParams{OrgID: row.OrgID, ID: row.ScopeID})
	} else {
		sc, err = s.Q.GetApprovalScopeBySourceApproval(ctx, store.GetApprovalScopeBySourceApprovalParams{OrgID: row.OrgID, SourceApprovalID: row.ID})
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return sc, false, nil
	}
	return sc, err == nil, err
}

// Settle ends the pending entries of an approval request that a human denied or that could not run.
func (s Service) Settle(ctx context.Context, row store.ApprovalRequest, reason string) error {
	entries, err := s.Q.ListAgentEnvironmentEntriesByApproval(ctx, store.ListAgentEnvironmentEntriesByApprovalParams{OrgID: row.OrgID, ApprovalID: row.ID})
	if err != nil {
		return err
	}
	for _, e := range entries {
		if e.State != "pending" {
			continue
		}
		if _, err := s.Q.DecideAgentEnvironmentEntry(ctx, store.DecideAgentEnvironmentEntryParams{
			OrgID: row.OrgID, ID: e.ID, State: "denied", DecidedBy: row.DecidedBy, DecisionReason: clip(reason, 300),
		}); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
	}
	return nil
}

func (s Service) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}
