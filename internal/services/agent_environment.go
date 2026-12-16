// SPDX-License-Identifier: Apache-2.0

package services

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"

	connect "connectrpc.com/connect/v2"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"google.golang.org/protobuf/types/known/timestamppb"

	agentv1alpha1 "github.com/stateracloud/koinon/internal/gen/koinon/agent/v1alpha1"

	"github.com/stateracloud/koinon/internal/agentenv"
	"github.com/stateracloud/koinon/internal/audit"
	"github.com/stateracloud/koinon/internal/db/store"
)

// The agent environment RPCs of AgentService (ADR 0129, issue #616). The agent asks for changes through the
// MCP tool environment_request; these RPCs are the operator's side: read, set, decide and revoke.

func (s *Server) environmentService() (agentenv.Service, error) {
	if s.environment == nil {
		return agentenv.Service{}, connect.NewError(connect.CodeUnimplemented, "the agent environment is not configured")
	}
	return *s.environment, nil
}

// environmentAgent loads the agent of a request, for its level, and refuses an archived one.
func (s *Server) environmentAgent(ctx context.Context, org, id pgtype.UUID) (store.Agent, error) {
	a, err := s.q.GetAgent(ctx, store.GetAgentParams{OrgID: org, ID: id})
	if err != nil {
		return store.Agent{}, s.dbError(err, "agent")
	}
	if a.Status == store.AgentStatusArchived {
		return store.Agent{}, connect.NewError(connect.CodeFailedPrecondition, "the agent is archived")
	}
	return a, nil
}

func (s *Server) environmentError(err error, what string) error {
	var inv *agentenv.InvalidError
	switch {
	case errors.As(err, &inv):
		return connect.NewError(connect.CodeInvalidArgument, inv.Error())
	case errors.Is(err, agentenv.ErrNotPending), errors.Is(err, agentenv.ErrPolicyDenies):
		return connect.NewError(connect.CodeFailedPrecondition, err.Error())
	case errors.Is(err, pgx.ErrNoRows):
		return connect.NewError(connect.CodeNotFound, what+" not found")
	}
	return s.dbError(err, what)
}

// GetAgentEnvironment implements AgentService.
func (s *Server) GetAgentEnvironment(ctx context.Context, req *agentv1alpha1.GetAgentEnvironmentRequest) (*agentv1alpha1.GetAgentEnvironmentResponse, error) {
	c, err := authorize(ctx, req.GetOrgId(), store.OrgRoleAdmin)
	if err != nil {
		return nil, err
	}
	svc, err := s.environmentService()
	if err != nil {
		return nil, err
	}
	id, err := parseID("agent_id", req.GetAgentId())
	if err != nil {
		return nil, err
	}
	a, err := s.q.GetAgent(ctx, store.GetAgentParams{OrgID: c.org, ID: id})
	if err != nil {
		return nil, s.dbError(err, "agent")
	}
	env, err := s.environmentView(ctx, svc, a)
	if err != nil {
		return nil, s.dbError(err, "agent environment")
	}
	return &agentv1alpha1.GetAgentEnvironmentResponse{Environment: env}, nil
}

// SetAgentEnvironment implements AgentService.
func (s *Server) SetAgentEnvironment(ctx context.Context, req *agentv1alpha1.SetAgentEnvironmentRequest) (*agentv1alpha1.SetAgentEnvironmentResponse, error) {
	c, err := authorize(ctx, req.GetOrgId(), store.OrgRoleAdmin)
	if err != nil {
		return nil, err
	}
	svc, err := s.environmentService()
	if err != nil {
		return nil, err
	}
	id, err := parseID("agent_id", req.GetAgentId())
	if err != nil {
		return nil, err
	}
	a, err := s.environmentAgent(ctx, c.org, id)
	if err != nil {
		return nil, err
	}
	want := agentenv.Desired{Level: agentenv.Level(req.GetLevel()), Hosts: req.GetHosts(), Script: strings.TrimSpace(req.GetSetupScript())}
	for _, e := range req.GetEnv() {
		want.Env = append(want.Env, agentenv.EnvVarValue{Name: e.GetName(), Value: e.GetValue()})
	}
	before, err := svc.Entries(requestCtx(ctx), a)
	if err != nil {
		return nil, s.dbError(err, "agent environment")
	}
	na, err := svc.SetOperator(requestCtx(ctx), a, want, c.p.UserID)
	if err != nil {
		return nil, s.environmentError(err, "agent")
	}
	// The audit row carries the names and hosts, never a value: an environment variable value is not secret
	// by policy, but the audit trail does not need it.
	err = s.inAuditTx(ctx, func(_ *store.Queries, b audit.Batch) error {
		names := make([]string, 0, len(want.Env))
		for _, e := range want.Env {
			names = append(names, e.Name)
		}
		slices.Sort(names)
		b.Org(audit.Event{
			Org: c.org, Actor: c.auditActor(), Action: "agent.environment.set", TargetKind: "agent", TargetID: id.String(),
			Before: map[string]any{"level": a.EnvironmentLevel, "entries": len(before)},
			After:  map[string]any{"level": na.EnvironmentLevel, "hosts": want.Hosts, "env": names, "setupScript": want.Script != ""},
		})
		return nil
	})
	if err != nil {
		return nil, s.dbError(err, "agent environment")
	}
	env, err := s.environmentView(ctx, svc, na)
	if err != nil {
		return nil, s.dbError(err, "agent environment")
	}
	return &agentv1alpha1.SetAgentEnvironmentResponse{Environment: env}, nil
}

// DecideAgentEnvironmentEntry implements AgentService.
func (s *Server) DecideAgentEnvironmentEntry(ctx context.Context, req *agentv1alpha1.DecideAgentEnvironmentEntryRequest) (*agentv1alpha1.DecideAgentEnvironmentEntryResponse, error) {
	c, err := authorize(ctx, req.GetOrgId(), store.OrgRoleAdmin)
	if err != nil {
		return nil, err
	}
	svc, err := s.environmentService()
	if err != nil {
		return nil, err
	}
	aid, err := parseID("agent_id", req.GetAgentId())
	if err != nil {
		return nil, err
	}
	eid, err := parseID("entry_id", req.GetEntryId())
	if err != nil {
		return nil, err
	}
	a, err := s.environmentAgent(ctx, c.org, aid)
	if err != nil {
		return nil, err
	}
	row, err := s.q.GetAgentEnvironmentEntry(ctx, store.GetAgentEnvironmentEntryParams{OrgID: c.org, ID: eid})
	if err != nil {
		return nil, s.environmentError(err, "entry")
	}
	if row.AgentID != a.ID {
		return nil, connect.NewError(connect.CodeNotFound, "entry not found")
	}
	if row.ApprovalID.Valid {
		return nil, connect.NewError(connect.CodeFailedPrecondition, "this entry waits in the approval flow: decide the approval request")
	}
	out, err := svc.Decide(requestCtx(ctx), a, eid, req.GetApprove(), c.p.UserID, req.GetNote(), nil)
	if err != nil {
		return nil, s.environmentError(err, "entry")
	}
	err = s.inAuditTx(ctx, func(_ *store.Queries, b audit.Batch) error {
		b.Org(audit.Event{
			Org: c.org, Actor: c.auditActor(), Action: "agent.environment.decide", TargetKind: "agent", TargetID: aid.String(),
			Before: map[string]any{"entry": eid.String(), "state": row.State},
			After:  map[string]any{"entry": eid.String(), "state": out.State, "kind": out.Kind},
		})
		return nil
	})
	if err != nil {
		return nil, s.dbError(err, "agent environment")
	}
	env, err := s.environmentView(ctx, svc, a)
	if err != nil {
		return nil, s.dbError(err, "agent environment")
	}
	return &agentv1alpha1.DecideAgentEnvironmentEntryResponse{Environment: env}, nil
}

// RevokeAgentEnvironmentEntry implements AgentService.
func (s *Server) RevokeAgentEnvironmentEntry(ctx context.Context, req *agentv1alpha1.RevokeAgentEnvironmentEntryRequest) (*agentv1alpha1.RevokeAgentEnvironmentEntryResponse, error) {
	c, err := authorize(ctx, req.GetOrgId(), store.OrgRoleAdmin)
	if err != nil {
		return nil, err
	}
	svc, err := s.environmentService()
	if err != nil {
		return nil, err
	}
	aid, err := parseID("agent_id", req.GetAgentId())
	if err != nil {
		return nil, err
	}
	eid, err := parseID("entry_id", req.GetEntryId())
	if err != nil {
		return nil, err
	}
	a, err := s.q.GetAgent(ctx, store.GetAgentParams{OrgID: c.org, ID: aid})
	if err != nil {
		return nil, s.dbError(err, "agent")
	}
	row, err := s.q.GetAgentEnvironmentEntry(ctx, store.GetAgentEnvironmentEntryParams{OrgID: c.org, ID: eid})
	if err != nil || row.AgentID != a.ID {
		return nil, connect.NewError(connect.CodeNotFound, "entry not found")
	}
	if err := svc.Revoke(requestCtx(ctx), a, eid, c.p.UserID, req.GetNote()); err != nil {
		return nil, s.environmentError(err, "entry")
	}
	err = s.inAuditTx(ctx, func(_ *store.Queries, b audit.Batch) error {
		b.Org(audit.Event{
			Org: c.org, Actor: c.auditActor(), Action: "agent.environment.revoke", TargetKind: "agent", TargetID: aid.String(),
			Before: map[string]any{"entry": eid.String(), "state": row.State},
			After:  map[string]any{"entry": eid.String(), "state": "revoked", "kind": row.Kind},
		})
		return nil
	})
	if err != nil {
		return nil, s.dbError(err, "agent environment")
	}
	env, err := s.environmentView(ctx, svc, a)
	if err != nil {
		return nil, s.dbError(err, "agent environment")
	}
	return &agentv1alpha1.RevokeAgentEnvironmentEntryResponse{Environment: env}, nil
}

// environmentView builds the agent page's view. A denied entry holds no value, so none is shown.
func (s *Server) environmentView(ctx context.Context, svc agentenv.Service, a store.Agent) (*agentv1alpha1.AgentEnvironment, error) {
	// Read the level again: a caller may hold an older agent row.
	cur, err := s.q.GetAgent(ctx, store.GetAgentParams{OrgID: a.OrgID, ID: a.ID})
	if err != nil {
		return nil, err
	}
	rows, err := svc.Entries(ctx, cur)
	if err != nil {
		return nil, err
	}
	out := &agentv1alpha1.AgentEnvironment{Level: cur.EnvironmentLevel}
	for _, r := range rows {
		out.Entries = append(out.Entries, environmentEntryProto(r))
	}
	c := svc.CeilingNow()
	out.Ceiling = &agentv1alpha1.EnvironmentCeiling{
		AllowedHosts: slices.Clone(c.Patterns), BlockedHosts: slices.Clone(c.Blocked), UnrestrictedEnabled: c.UnrestrictedEnabled,
		Presets: map[string]*agentv1alpha1.EnvironmentPreset{},
	}
	for name, hosts := range agentenv.Presets {
		out.Ceiling.Presets[name] = &agentv1alpha1.EnvironmentPreset{Hosts: slices.Clone(hosts)}
	}
	return out, nil
}

// environmentCeiling is the platform ceiling of the agent environment: the zero ceiling (no "*", no unrestricted
// level) when the agent environment is not configured.
func (s *Server) environmentCeiling() agentenv.Ceiling {
	if s.environment == nil {
		return agentenv.Ceiling{}
	}
	return s.environment.CeilingNow()
}

// unrestrictedNetworkOf marks one agent (Agent.unrestricted_network): the read of GetAgent and of every agentView
// outside a list (archived == nil), which reads only this agent's active entries.
func (s *Server) unrestrictedNetworkOf(ctx context.Context, q *store.Queries, a store.Agent) (bool, error) {
	marks, err := s.unrestrictedNetwork(ctx, q, a.OrgID, a.ID, map[pgtype.UUID]string{a.ID: a.EnvironmentLevel})
	return marks[a.ID], err
}

// unrestrictedNetwork marks the agents that Koinon's egress controls do not protect (Agent.unrestricted_network,
// ADR 0113 decision 6, ADR 0129 decision 9). levels maps each agent to mark to its environment level. onlyAgent
// names the agent for the single-agent read (unrestrictedNetworkOf); the zero UUID reads the active entries of
// every agent of the org in one query, for a list page (ListAgents, ListAgentSummaries).
func (s *Server) unrestrictedNetwork(ctx context.Context, q *store.Queries, org, onlyAgent pgtype.UUID, levels map[pgtype.UUID]string) (map[pgtype.UUID]bool, error) {
	out := make(map[pgtype.UUID]bool, len(levels))
	c := s.environmentCeiling()
	if len(levels) == 0 || !c.UnrestrictedEnabled {
		// Neither the unrestricted level nor "*" is in effect anywhere: no read.
		return out, nil
	}
	rows, err := q.ListActiveAgentEnvironmentEntries(ctx, store.ListActiveAgentEnvironmentEntriesParams{OrgID: org, AgentID: onlyAgent})
	if err != nil {
		return nil, err
	}
	byAgent := map[pgtype.UUID][]store.AgentEnvironmentEntry{}
	for _, r := range rows {
		byAgent[r.AgentID] = append(byAgent[r.AgentID], r)
	}
	for id, level := range levels {
		out[id] = agentenv.UnrestrictedNetwork(agentenv.Level(level), c, byAgent[id])
	}
	return out, nil
}

func environmentEntryProto(r store.AgentEnvironmentEntry) *agentv1alpha1.EnvironmentEntry {
	e := &agentv1alpha1.EnvironmentEntry{
		Id: r.ID.String(), Kind: r.Kind, Source: r.Source, State: r.State, Purpose: r.Purpose,
		DecisionReason: r.DecisionReason, Scope: r.Scope, CreatedAt: timestamppb.New(r.CreatedAt.Time),
	}
	if r.ApprovalID.Valid {
		e.ApprovalId = r.ApprovalID.String()
	}
	if r.ExpiresAt.Valid {
		e.ExpiresAt = timestamppb.New(r.ExpiresAt.Time)
	}
	switch r.Kind {
	case "network":
		var v agentenv.NetworkValue
		_ = json.Unmarshal(r.Value, &v)
		e.Host, e.Methods = v.Host, v.Methods
	case "tool":
		var v agentenv.ToolValue
		_ = json.Unmarshal(r.Value, &v)
		e.Name, e.Value = v.Name, v.Version
	case "env_var":
		var v agentenv.EnvVarValue
		_ = json.Unmarshal(r.Value, &v)
		e.Name, e.Value = v.Name, v.Value
	case "setup_step":
		var v agentenv.SetupStepValue
		_ = json.Unmarshal(r.Value, &v)
		e.Command = v.Command
	}
	return e
}
