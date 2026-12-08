// SPDX-License-Identifier: Apache-2.0

package agentenv

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/stateracloud/koinon/internal/db/store"
)

// MaxEnvVars is the most non-secret environment variables an operator sets on one agent.
const MaxEnvVars = 64

// Desired is what an operator sets on the agent page: the level, the host patterns, the non-secret
// environment variables and the setup script. SetOperator makes the operator's entries equal to it.
type Desired struct {
	Level  Level
	Hosts  []string
	Env    []EnvVarValue
	Script string
}

// InvalidError is returned by [Service.SetOperator] for a value that the policy always denies.
type InvalidError struct {
	Reason Reason
	Detail string
}

func (e *InvalidError) Error() string {
	if e.Detail == "" {
		return "invalid agent environment: " + string(e.Reason)
	}
	return fmt.Sprintf("invalid agent environment: %s (%s)", e.Reason, e.Detail)
}

// checkDesired runs the always-deny rules over what an operator sets. The operator is a human, so an
// outcome of "ask" is fine: only a deny stops it (a private host, a blocked host, "*" while the platform
// did not enable it, a secret-looking value).
func (s Service) checkDesired(d Desired) error {
	if !d.Level.Valid() {
		return &InvalidError{Reason: ReasonBadRequest, Detail: "unknown level"}
	}
	if len(d.Hosts) > MaxPatterns {
		return &InvalidError{Reason: ReasonBadRequest, Detail: fmt.Sprintf("at most %d host patterns", MaxPatterns)}
	}
	if len(d.Env) > MaxEnvVars {
		return &InvalidError{Reason: ReasonBadRequest, Detail: fmt.Sprintf("at most %d environment variables", MaxEnvVars)}
	}
	// A host that an operator lists stays stored when the install has no egress listener: it has no effect
	// (Decide refuses a request for it at request time), and the operator can still change the other
	// settings of an install that keeps the listener off (an upgrade with --reuse-values).
	c := s.ceiling().stored()
	if d.Level == LevelUnrestricted && !c.UnrestrictedEnabled {
		return &InvalidError{Reason: ReasonNotEnabled, Detail: "the unrestricted level"}
	}
	seen := map[string]bool{}
	for _, h := range d.Hosts {
		if seen[h] {
			return &InvalidError{Reason: ReasonBadRequest, Detail: "the pattern " + h + " is listed twice"}
		}
		seen[h] = true
		if dec := Decide(Request{Kind: KindNetwork, Patterns: []string{h}}, LevelCustom, c); dec.Outcome == Deny {
			return &InvalidError{Reason: dec.Reason, Detail: dec.Detail}
		}
	}
	names := map[string]bool{}
	for _, e := range d.Env {
		if names[e.Name] {
			return &InvalidError{Reason: ReasonBadRequest, Detail: "the variable " + e.Name + " is listed twice"}
		}
		names[e.Name] = true
		if dec := Decide(Request{Kind: KindEnvVar, Name: e.Name, Value: e.Value}, LevelDefault, c); dec.Outcome == Deny {
			return &InvalidError{Reason: dec.Reason, Detail: dec.Detail}
		}
	}
	if d.Script != "" {
		if dec := Decide(Request{Kind: KindSetupStep, Command: d.Script}, LevelDefault, c); dec.Outcome == Deny {
			return &InvalidError{Reason: dec.Reason, Detail: dec.Detail}
		}
	}
	return nil
}

// SetOperator makes the agent's operator entries equal to d, in one transaction: it sets the level, revokes
// the operator entries that d no longer lists and writes the new ones as active. Entries that an agent
// requested are left alone; an operator ends one with [Service.Revoke]. It returns the agent with its new
// level.
func (s Service) SetOperator(ctx context.Context, agent store.Agent, d Desired, by pgtype.UUID) (store.Agent, error) {
	if err := s.checkDesired(d); err != nil {
		return store.Agent{}, err
	}
	out := agent
	err := s.inTx(ctx, func(q *store.Queries) error {
		var err error
		if out, err = q.SetAgentEnvironmentLevel(ctx, store.SetAgentEnvironmentLevelParams{OrgID: agent.OrgID, ID: agent.ID, Level: string(d.Level)}); err != nil {
			return err
		}
		rows, err := q.ListAgentEnvironmentEntries(ctx, store.ListAgentEnvironmentEntriesParams{OrgID: agent.OrgID, AgentID: agent.ID})
		if err != nil {
			return err
		}
		want := map[string][]byte{} // kind + "\x00" + identity -> value
		for _, h := range d.Hosts {
			b, _ := json.Marshal(NetworkValue{Host: h})
			want["network\x00"+h] = b
		}
		for _, e := range d.Env {
			b, _ := json.Marshal(e)
			want["env_var\x00"+e.Name] = b
		}
		if d.Script != "" {
			b, _ := json.Marshal(SetupStepValue{Command: d.Script})
			want["setup_step\x00script"] = b
		}
		have := map[string]bool{}
		for _, r := range rows {
			if r.Source != "operator" || r.State != "active" {
				continue
			}
			id := operatorKey(r)
			if w, ok := want[id]; ok && sameJSON(w, r.Value) && !have[id] {
				have[id] = true
				continue
			}
			if _, err := q.RevokeAgentEnvironmentEntry(ctx, store.RevokeAgentEnvironmentEntryParams{
				OrgID: agent.OrgID, ID: r.ID, DecidedBy: by, DecisionReason: "replaced by the operator",
			}); err != nil {
				return err
			}
		}
		for _, id := range sortedKeys(want) {
			if have[id] {
				continue
			}
			kind := id[:slices.Index([]byte(id), 0)]
			if _, err := q.InsertAgentEnvironmentEntry(ctx, store.InsertAgentEnvironmentEntryParams{
				OrgID: agent.OrgID, AgentID: agent.ID, Kind: kind, Source: "operator", State: "active", Value: want[id],
				Scope: "agent", DecisionReason: "set by the operator", DecidedBy: by, CreatedBy: by,
			}); err != nil {
				return err
			}
		}
		return nil
	})
	return out, err
}

// operatorKey is the identity of an entry inside the operator's desired set.
func operatorKey(r store.AgentEnvironmentEntry) string {
	switch r.Kind {
	case "network":
		var v NetworkValue
		_ = json.Unmarshal(r.Value, &v)
		return "network\x00" + v.Host
	case "env_var":
		return "env_var\x00" + keyOf(r)
	case "setup_step":
		return "setup_step\x00script"
	}
	return r.Kind + "\x00" + r.ID.String()
}

func sortedKeys(m map[string][]byte) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// Entries lists every entry of the agent, oldest first, for the agent page.
func (s Service) Entries(ctx context.Context, agent store.Agent) ([]store.AgentEnvironmentEntry, error) {
	return s.Q.ListAgentEnvironmentEntries(ctx, store.ListAgentEnvironmentEntriesParams{OrgID: agent.OrgID, AgentID: agent.ID})
}

// CeilingNow returns the platform ceiling, for the agent page.
func (s Service) CeilingNow() Ceiling { return s.ceiling() }
