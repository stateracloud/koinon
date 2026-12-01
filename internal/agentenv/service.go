// SPDX-License-Identifier: Apache-2.0

package agentenv

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/stateracloud/koinon/internal/audit"
	"github.com/stateracloud/koinon/internal/db/store"
)

// Caps of one agent's spec, so a loop of requests cannot grow the table or flood the human.
const (
	MaxActiveEntries  = 200
	MaxPendingEntries = 20
)

// ReasonTooMany is the reason when the caps above stop a request.
const ReasonTooMany Reason = "too_many_entries"

// Status is what the agent reads after an environment_request.
type Status string

// Statuses (ADR 0129 decision 4).
const (
	StatusApplied Status = "applied"
	StatusPending Status = "pending"
	StatusDenied  Status = "denied"
)

// Result is the answer to one request. It carries no value of the request, so it is safe in a tool result
// and in a log.
type Result struct {
	Status Status
	Reason Reason
	// Detail names the offending pattern or name for a refusal; never a value that looked like a secret.
	Detail string
	// EntryIDs are the rows that the request wrote: one per host of a preset, one for every other kind.
	// A pending request is decided through them.
	EntryIDs []pgtype.UUID
}

// Service stores the spec and applies the policy. It runs in koinon-api: the decision is never made in the
// guest (ADR 0120 section 3).
type Service struct {
	Q *store.Queries
	// Begin starts a transaction; the caps and the write of one request are one unit.
	Begin func(ctx context.Context) (pgx.Tx, error)
	// Ceiling returns the platform ceiling now.
	Ceiling func() Ceiling
	// Now is the clock; nil means time.Now.
	Now func() time.Time
	// ApprovalTTL is how long a parked request waits for a human; zero means DefaultApprovalTTL.
	ApprovalTTL time.Duration
}

func (s Service) ceiling() Ceiling {
	if s.Ceiling == nil {
		return Ceiling{}
	}
	return s.Ceiling()
}

// Request decides the request of an agent and records it: an auto request becomes active entries, an ask
// request pending entries, a deny request one denied row (the audit trail). The agent's level is read from
// the agent row the caller loaded.
func (s Service) Request(ctx context.Context, agent store.Agent, req Request) (Result, error) {
	level := Level(agent.EnvironmentLevel)
	d := Decide(req, level, s.ceiling())
	values, err := valuesOf(req)
	if err != nil {
		return Result{Status: StatusDenied, Reason: ReasonBadRequest}, nil //nolint:nilerr // a request that cannot be stored is a refusal
	}
	state := map[Outcome]string{Auto: "active", Ask: "pending", Deny: "denied"}[d.Outcome]
	var res Result
	err = s.inAuditTx(ctx, func(q *store.Queries, b audit.Batch) error {
		if d.Outcome != Deny {
			n, err := q.CountAgentEnvironmentEntries(ctx, store.CountAgentEnvironmentEntriesParams{OrgID: agent.OrgID, AgentID: agent.ID})
			if err != nil {
				return err
			}
			if (d.Outcome == Auto && n.Active+int64(len(values)) > MaxActiveEntries) || (d.Outcome == Ask && n.Pending+1 > MaxPendingEntries) {
				d = Decision{Deny, ReasonTooMany, ""}
				state = "denied"
			}
		}
		res = Result{Status: statusOf(d.Outcome), Reason: d.Reason, Detail: d.Detail}
		if d.Outcome == Deny {
			// One audit row, with the reason code and no value: the value of a denied request may be a
			// secret.
			row, err := q.InsertAgentEnvironmentEntry(ctx, store.InsertAgentEnvironmentEntryParams{
				OrgID: agent.OrgID, AgentID: agent.ID, Kind: kindColumn(req.Kind), Source: "request", State: state,
				Value: []byte(`{}`), Purpose: clip(req.Purpose, 1000), Scope: "agent", DecisionReason: string(d.Reason),
			})
			if err != nil {
				return err
			}
			res.EntryIDs = []pgtype.UUID{row.ID}
			return nil
		}
		for _, v := range values {
			if d.Outcome == Auto {
				done, err := s.supersede(ctx, q, agent, v)
				if err != nil {
					return err
				}
				if done {
					continue
				}
			}
			row, err := q.InsertAgentEnvironmentEntry(ctx, store.InsertAgentEnvironmentEntryParams{
				OrgID: agent.OrgID, AgentID: agent.ID, Kind: v.kind, Source: "request", State: state, Value: v.json,
				Purpose: clip(req.Purpose, 1000), Scope: "agent", DecisionReason: string(d.Reason),
			})
			if err != nil {
				return err
			}
			res.EntryIDs = append(res.EntryIDs, row.ID)
		}
		if d.Outcome == Auto && len(res.EntryIDs) > 0 {
			// An auto decision is audited, not prompted (ADR 0129 decision 5). The row names the kind and
			// the subject (a host, a preset, a tool or a variable name), never a variable value or a command.
			b.Org(audit.Event{
				Org: agent.OrgID, Actor: audit.Agent(agent.ID), Action: "agent.environment.auto_applied",
				TargetKind: "agent", TargetID: agent.ID.String(),
				After: map[string]any{"kind": string(req.Kind), "subject": auditSubject(req), "entries": len(res.EntryIDs), "reason": string(d.Reason)},
			})
		}
		return nil
	})
	return res, err
}

// auditSubject is what an audit row says about a request: never the value of a variable or the text of a
// setup step.
func auditSubject(req Request) any {
	switch req.Kind {
	case KindNetwork:
		return slices.Clone(req.Patterns)
	case KindRegistry:
		return req.Preset
	case KindTool, KindEnvVar:
		return req.Name
	}
	return string(req.Kind)
}

func statusOf(o Outcome) Status {
	switch o {
	case Auto:
		return StatusApplied
	case Ask:
		return StatusPending
	}
	return StatusDenied
}

// supersede makes an auto write idempotent: an active entry that says the same is kept (done), and an
// active entry of the same tool or environment variable name is revoked so the new value replaces it.
func (s Service) supersede(ctx context.Context, q *store.Queries, agent store.Agent, v entryValue) (done bool, err error) {
	rows, err := q.ListActiveAgentEnvironmentEntries(ctx, store.ListActiveAgentEnvironmentEntriesParams{OrgID: agent.OrgID, AgentID: agent.ID})
	if err != nil {
		return false, err
	}
	for _, r := range rows {
		if r.Kind != v.kind {
			continue
		}
		if sameJSON(r.Value, v.json) {
			return true, nil
		}
		if v.key != "" && keyOf(r) == v.key {
			if _, err := q.RevokeAgentEnvironmentEntry(ctx, store.RevokeAgentEnvironmentEntryParams{
				OrgID: agent.OrgID, ID: r.ID, DecisionReason: "replaced by a newer request",
			}); err != nil {
				return false, err
			}
		}
	}
	return false, nil
}

// entryValue is one row to write.
type entryValue struct {
	kind string
	json []byte
	// key is the name that a newer value replaces: a tool name or an environment variable name.
	key string
}

func keyOf(r store.AgentEnvironmentEntry) string {
	var v struct {
		Name string `json:"name"`
	}
	if json.Unmarshal(r.Value, &v) != nil {
		return ""
	}
	return v.Name
}

func sameJSON(a, b []byte) bool {
	var x, y any
	if json.Unmarshal(a, &x) != nil || json.Unmarshal(b, &y) != nil {
		return false
	}
	na, _ := json.Marshal(x)
	nb, _ := json.Marshal(y)
	return string(na) == string(nb)
}

func valuesOf(req Request) ([]entryValue, error) {
	mk := func(kind string, v any, key string) (entryValue, error) {
		b, err := json.Marshal(v)
		return entryValue{kind: kind, json: b, key: key}, err
	}
	var out []entryValue
	add := func(kind string, v any, key string) error {
		e, err := mk(kind, v, key)
		if err != nil {
			return err
		}
		out = append(out, e)
		return nil
	}
	switch req.Kind {
	case KindNetwork, KindRegistry:
		methods := slices.Clone(req.Methods)
		if req.Kind == KindRegistry {
			methods = nil
		}
		slices.Sort(methods)
		for _, h := range req.HostPatterns() {
			if err := add("network", NetworkValue{Host: h, Methods: methods}, ""); err != nil {
				return nil, err
			}
		}
	case KindTool:
		return out, add("tool", ToolValue{Name: req.Name, Version: req.Value}, req.Name)
	case KindEnvVar:
		return out, add("env_var", EnvVarValue{Name: req.Name, Value: req.Value}, req.Name)
	case KindSetupStep:
		return out, add("setup_step", SetupStepValue{Command: req.Command}, "")
	default:
		return nil, fmt.Errorf("unknown kind %q", req.Kind)
	}
	return out, nil
}

// kindColumn is the kind column of a request: a registry request is a network entry.
func kindColumn(k Kind) string {
	switch k {
	case KindRegistry, KindNetwork:
		return "network"
	case KindTool, KindEnvVar, KindSetupStep:
		return string(k)
	}
	return "network"
}

func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

// ErrNotPending is returned by [Service.Decide] for an entry that is not waiting for a decision.
var ErrNotPending = errors.New("the entry is not pending")

// Decide is the human decision on a pending entry. An approval is checked again against the agent's level
// and the ceiling, so a human cannot approve what the policy always denies (a private host, a secret,
// "*" when the platform did not enable the unrestricted level). expiresAt is optional.
func (s Service) Decide(ctx context.Context, agent store.Agent, id pgtype.UUID, approve bool, by pgtype.UUID, note string, expiresAt *time.Time) (store.AgentEnvironmentEntry, error) {
	var out store.AgentEnvironmentEntry
	err := s.inTx(ctx, func(q *store.Queries) error {
		row, err := q.GetAgentEnvironmentEntry(ctx, store.GetAgentEnvironmentEntryParams{OrgID: agent.OrgID, ID: id})
		if err != nil {
			return err
		}
		if row.AgentID != agent.ID || row.State != "pending" {
			return ErrNotPending
		}
		state := "denied"
		if approve {
			state = "active"
			if err := s.recheck(row, agent); err != nil {
				return err
			}
		}
		var exp pgtype.Timestamptz
		if expiresAt != nil && approve {
			exp = pgtype.Timestamptz{Time: *expiresAt, Valid: true}
		}
		out, err = q.DecideAgentEnvironmentEntry(ctx, store.DecideAgentEnvironmentEntryParams{
			OrgID: agent.OrgID, ID: id, State: state, DecidedBy: by, DecisionReason: clip(note, 300), ExpiresAt: exp,
		})
		return err
	})
	return out, err
}

// ErrPolicyDenies is returned when a human approval would put in the spec what the policy always denies.
var ErrPolicyDenies = errors.New("the policy denies this entry, so no approval can make it active")

// recheck runs the deny rules of the policy over a stored entry. It uses the unrestricted level so that only
// the always-deny rules can fire: the human has taken over the ask rules.
func (s Service) recheck(row store.AgentEnvironmentEntry, agent store.Agent) error {
	if Level(agent.EnvironmentLevel) == LevelOff {
		return ErrPolicyDenies
	}
	c := s.ceiling()
	if _, err := SpecOf(LevelDefault, c, []store.AgentEnvironmentEntry{{ID: row.ID, Kind: row.Kind, State: "active", Value: row.Value}}); err != nil {
		return fmt.Errorf("%w: %w", ErrPolicyDenies, err)
	}
	if row.Kind == "network" {
		var v NetworkValue
		_ = json.Unmarshal(row.Value, &v)
		if d := Decide(Request{Kind: KindNetwork, Patterns: []string{v.Host}, Methods: v.Methods}, LevelUnrestricted, c); d.Outcome == Deny {
			return fmt.Errorf("%w: %s", ErrPolicyDenies, d.Reason)
		}
	}
	return nil
}

// Revoke ends an active or pending entry. The row stays as the audit trail.
func (s Service) Revoke(ctx context.Context, agent store.Agent, id, by pgtype.UUID, note string) error {
	_, err := s.Q.RevokeAgentEnvironmentEntry(ctx, store.RevokeAgentEnvironmentEntryParams{
		OrgID: agent.OrgID, ID: id, DecidedBy: by, DecisionReason: clip(note, 300),
	})
	return err
}

// Active returns the effective spec of one agent now.
func (s Service) Active(ctx context.Context, agent store.Agent) (Spec, error) {
	rows, err := s.Q.ListActiveAgentEnvironmentEntries(ctx, store.ListActiveAgentEnvironmentEntriesParams{OrgID: agent.OrgID, AgentID: agent.ID})
	if err != nil {
		return Spec{}, err
	}
	return SpecOf(Level(agent.EnvironmentLevel), s.ceiling(), rows)
}

// beginner adapts Service.Begin to the audit runner.
type beginner func(ctx context.Context) (pgx.Tx, error)

func (b beginner) Begin(ctx context.Context) (pgx.Tx, error) { return b(ctx) }

// inAuditTx runs f in one transaction with an audit batch, so the change and its audit rows commit together
// (ADR 0100 decision 1.2).
func (s Service) inAuditTx(ctx context.Context, f func(q *store.Queries, b audit.Batch) error) error {
	if s.Begin == nil {
		return errors.New("agentenv: the service has no transaction (Begin), so it cannot audit a change")
	}
	_, err := audit.InTx(ctx, beginner(s.Begin), f)
	return err
}

func (s Service) inTx(ctx context.Context, f func(q *store.Queries) error) error {
	if s.Begin == nil {
		return f(s.Q)
	}
	tx, err := s.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := f(s.Q.WithTx(tx)); err != nil {
		return err
	}
	return tx.Commit(ctx)
}
