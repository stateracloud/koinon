// SPDX-License-Identifier: Apache-2.0

package services

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	connect "connectrpc.com/connect/v2"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/stateracloud/koinon/internal/agentconfig"
	"github.com/stateracloud/koinon/internal/agentmodel"
	"github.com/stateracloud/koinon/internal/agentresources"
	"github.com/stateracloud/koinon/internal/audit"
	"github.com/stateracloud/koinon/internal/db/store"
	"github.com/stateracloud/koinon/internal/execution"
	agentv1alpha1 "github.com/stateracloud/koinon/internal/gen/koinon/agent/v1alpha1"
	templatev1alpha1 "github.com/stateracloud/koinon/internal/gen/koinon/template/v1alpha1"
	"github.com/stateracloud/koinon/internal/harness"
	"github.com/stateracloud/koinon/internal/money"
	"github.com/stateracloud/koinon/internal/runlimits"
	"github.com/stateracloud/koinon/internal/runoutcome"
	"github.com/stateracloud/koinon/internal/runpark"
	"github.com/stateracloud/koinon/internal/sandboxres"
	"github.com/stateracloud/koinon/templates"
)

var agentStatusToProto = enumTable[store.AgentStatus, agentv1alpha1.AgentStatus]{
	store.AgentStatusDraft:    agentv1alpha1.AgentStatus_AGENT_STATUS_DRAFT,
	store.AgentStatusActive:   agentv1alpha1.AgentStatus_AGENT_STATUS_ACTIVE,
	store.AgentStatusArchived: agentv1alpha1.AgentStatus_AGENT_STATUS_ARCHIVED,
}

// sandboxNote is what an agent shows from its sandbox row.
type sandboxNote struct {
	ArchivedAt pgtype.Timestamptz
	Reason     string
}

// sandboxWaitCause is the wait cause an agent shows (Agent.sandbox_wait_cause) from its sandbox row's reason.
// An archived agent shows none: its sandbox is not wanted, so nothing waits for it.
func sandboxWaitCause(a store.Agent, reason string) string {
	if a.Status == store.AgentStatusArchived {
		return ""
	}
	return string(execution.RowWaitCause(reason))
}

// agentView renders an agent with its latest and active versions. archived is the sandbox notes of a list of
// agents (ListAgentSandboxNotes), or nil to read the agent's own row. A list sets UnrestrictedNetwork itself,
// from one read for the page.
func (s *Server) agentView(ctx context.Context, q *store.Queries, a store.Agent, slugs map[pgtype.UUID]string, archived map[pgtype.UUID]sandboxNote) (*agentv1alpha1.Agent, error) {
	out := &agentv1alpha1.Agent{
		Id:               idString(a.ID),
		OrgId:            idString(a.OrgID),
		DisplayName:      a.DisplayName,
		Status:           agentStatusToProto[a.Status],
		Flavor:           flavorProto(a.Harness), //nolint:staticcheck // deprecated field, still set for older clients
		Harness:          a.Harness,
		Team:             a.Team,
		ReportsTo:        reportsToProto(a),
		TemplateId:       idString(a.TemplateID),
		LatestVersion:    a.LatestVersion,
		CreatedBy:        idString(a.CreatedBy),
		CreatedAt:        tsProto(a.CreatedAt),
		ActivatedAt:      tsProto(a.ActivatedAt),
		ArchivedAt:       tsProto(a.ArchivedAt),
		UnhealthyAt:      tsProto(a.UnhealthyAt),
		UnhealthyReason:  a.UnhealthyReason.String,
		ModelSetting:     a.Model.String,
		SandboxResources: sandboxResourcesProto(agentresources.OverrideOf(a)),
		KeepWarm:         a.KeepWarm,
		ToolSurface:      a.ToolSurface,
		// The reconciler records its decision; it grants only active agents, so a stale true on an
		// archived or draft agent is not shown.
		KeepWarmGranted: a.KeepWarm && a.KeepWarmGranted && a.Status == store.AgentStatusActive,
	}
	if archived != nil {
		n := archived[a.ID]
		out.SandboxArchivedAt = tsProto(n.ArchivedAt)
		out.SandboxWaitCause = sandboxWaitCause(a, n.Reason)
	} else if sb, err := q.GetAgentSandbox(ctx, store.GetAgentSandboxParams{OrgID: a.OrgID, AgentID: a.ID}); err == nil {
		out.SandboxArchivedAt = tsProto(sb.ArchivedAt)
		out.SandboxWaitCause = sandboxWaitCause(a, sb.Reason)
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	if archived == nil {
		// A single agent (no list): mark it here. A list marks its whole page with one read (ListAgents).
		mark, err := s.unrestrictedNetworkOf(ctx, q, a)
		if err != nil {
			return nil, err
		}
		out.UnrestrictedNetwork = mark
	}
	if a.TemplateID.Valid {
		slug, ok := slugs[a.TemplateID]
		if !ok {
			t, err := q.GetTemplate(ctx, a.TemplateID)
			if err != nil {
				return nil, err
			}
			slug = t.Slug
			if slugs != nil {
				slugs[a.TemplateID] = slug
			}
		}
		out.TemplateSlug = slug
	}
	versions, err := q.ListAgentVersions(ctx, store.ListAgentVersionsParams{OrgID: a.OrgID, AgentID: a.ID})
	if err != nil {
		return nil, err
	}
	for _, v := range versions {
		cfg, err := agentconfig.Parse(v.Config)
		if err != nil {
			return nil, err
		}
		if v.Version == a.LatestVersion {
			out.ProposedGrants = agentGrantsProto(cfg)
			out.ProposedTriggers = triggersProto(cfg.Triggers)
			out.ProposedFetchHosts = cfg.FetchHosts
			out.Instructions = cfg.Instructions
			out.Model = cfg.Model
			out.Ephemeral = agentconfig.IsEphemeral(cfg)
			// The limits a run queued now gets: the version's, with the admin's override on top.
			o, err := runlimits.GetOverride(ctx, q, a.OrgID, a.ID)
			if err != nil {
				return nil, err
			}
			out.RunLimits = runLimitsProto(o.Apply(cfg.RunLimits()))
		}
		if v.ID == a.ActiveVersionID {
			out.ActiveVersion = v.Version
			out.ApprovedGrants = agentGrantsProto(cfg)
			out.ApprovedTriggers = triggersProto(cfg.Triggers)
			out.ApprovedFetchHosts = cfg.FetchHosts
		}
	}
	return out, nil
}

// CreateAgentFromTemplate implements AgentService.
func (s *Server) CreateAgentFromTemplate(ctx context.Context, req *agentv1alpha1.CreateAgentFromTemplateRequest) (*agentv1alpha1.CreateAgentFromTemplateResponse, error) {
	c, err := authorize(ctx, req.GetOrgId(), store.OrgRoleMember)
	if err != nil {
		return nil, err
	}
	templateID, err := parseID("template_id", req.GetTemplateId())
	if err != nil {
		return nil, err
	}
	// A platform template or one of the caller's org; another org's template is not found.
	row, err := s.q.GetTemplateForOrg(ctx, store.GetTemplateForOrgParams{ID: templateID, OrgID: c.org})
	if err != nil {
		return nil, s.dbError(err, "template")
	}
	t, err := decodeTemplate(row)
	if err != nil {
		return nil, s.dbError(err, "template")
	}
	// The harness the agent runs on, by name (ADR 0112). The deprecated harness field is read only
	// when the request names no harness.
	chosen := string(t.Spec.Harness.Default)
	requested := strings.TrimSpace(req.GetHarness())
	if requested == "" && req.GetFlavor() != templatev1alpha1.Flavor_FLAVOR_UNSPECIFIED { //nolint:staticcheck // deprecated field, read for older clients
		f, ok := flavorFromProto(req.GetFlavor()) //nolint:staticcheck // deprecated field, read for older clients
		if !ok {
			return nil, connect.NewError(connect.CodeInvalidArgument, "harness is not allowed by the template")
		}
		requested = f
	}
	if requested != "" {
		if _, ok := harness.Lookup(requested); !ok || !slices.Contains(t.Spec.Harness.Allowed, templates.HarnessName(requested)) {
			return nil, connect.NewError(connect.CodeInvalidArgument, "harness is not allowed by the template")
		}
		chosen = requested
	}
	name := strings.TrimSpace(req.GetDisplayName())
	if name == "" {
		name = t.Metadata.DisplayName
	}
	if len(name) > 200 {
		return nil, connect.NewError(connect.CodeInvalidArgument, "display_name is longer than 200 characters")
	}
	bindings, err := s.bindGrants(ctx, c.org, t, req.GetGrants())
	if err != nil {
		return nil, err
	}
	cfg := agentconfig.FromTemplate(t, row.ContentHash)
	cfg.Bindings = bindings
	if req.Ephemeral != nil {
		cfg.Ephemeral = req.GetEphemeral()
	}
	config, err := cfg.Marshal()
	if err != nil {
		return nil, s.dbError(err, "agent config")
	}

	var out *agentv1alpha1.Agent
	err = s.inAuditTx(ctx, func(q *store.Queries, b audit.Batch) error {
		a, err := q.CreateAgent(ctx, store.CreateAgentParams{
			OrgID: c.org, DisplayName: name, Harness: chosen, TemplateID: row.ID, CreatedBy: c.actor(),
		})
		if err != nil {
			return err
		}
		if _, err := q.CreateAgentVersion(ctx, store.CreateAgentVersionParams{
			OrgID: c.org, AgentID: a.ID, Config: config, CreatedBy: c.actor(),
		}); err != nil {
			return err
		}
		// The template's spendUSD is only the default: from here the limit is the agent's own,
		// which org admins change (plan item BG1).
		if err := q.InsertAgentBudgetDefault(ctx, store.InsertAgentBudgetDefaultParams{
			OrgID: c.org, AgentID: a.ID, DailyLimit: money.FromCents(t.Spec.Limits.SpendUSD.Cents()).Numeric(), UpdatedBy: "template",
		}); err != nil {
			return err
		}
		if a, err = q.GetAgent(ctx, store.GetAgentParams{OrgID: c.org, ID: a.ID}); err != nil {
			return err
		}
		out, err = s.agentView(ctx, q, a, nil, nil)
		if err != nil {
			return err
		}
		b.Org(audit.Event{
			Org: c.org, Actor: c.auditActor(), Action: "agent.create", TargetKind: "agent", TargetID: a.ID.String(),
			After: map[string]any{"displayName": name, "harness": chosen, "templateId": row.ID.String()},
		})
		return nil
	})
	if err != nil {
		return nil, s.dbError(err, "agent")
	}
	return &agentv1alpha1.CreateAgentFromTemplateResponse{Agent: out}, nil
}

// GetAgent implements AgentService.
func (s *Server) GetAgent(ctx context.Context, req *agentv1alpha1.GetAgentRequest) (*agentv1alpha1.GetAgentResponse, error) {
	c, err := authorize(ctx, req.GetOrgId(), store.OrgRoleViewer)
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
	out, err := s.agentView(ctx, s.q, a, nil, nil)
	if err != nil {
		return nil, s.dbError(err, "agent")
	}
	return &agentv1alpha1.GetAgentResponse{Agent: out}, nil
}

// ActivateAgent implements AgentService: an admin or owner activates the
// draft's latest version and so approves the grants it proposes (ADR 0020), or moves an active
// agent to its newer proposed version (ADR 0066).
// The approved grants are the active version's; a later grant change adds a
// version and returns the agent to draft.
func (s *Server) ActivateAgent(ctx context.Context, req *agentv1alpha1.ActivateAgentRequest) (*agentv1alpha1.ActivateAgentResponse, error) {
	c, err := authorize(ctx, req.GetOrgId(), store.OrgRoleAdmin)
	if err != nil {
		return nil, err
	}
	id, err := parseID("agent_id", req.GetAgentId())
	if err != nil {
		return nil, err
	}
	var out *agentv1alpha1.Agent
	restarting := 0
	err = s.inAuditTx(ctx, func(q *store.Queries, b audit.Batch) error {
		// The row lock makes the version check and the activation one step: a concurrent
		// UpdateAgent or SetAgentTriggers either commits first, and the check then fails, or
		// waits, so the version that an admin reviewed is the version that runs.
		a, err := q.GetAgentForUpdate(ctx, store.GetAgentForUpdateParams{OrgID: c.org, ID: id})
		if err != nil {
			return err
		}
		if a.Status == store.AgentStatusArchived {
			return connect.NewError(connect.CodeFailedPrecondition, "agent is archived")
		}
		if req.GetVersion() != a.LatestVersion {
			return connect.NewError(connect.CodeFailedPrecondition,
				"version does not match the agent's latest version; review it again")
		}
		versions, err := q.ListAgentVersions(ctx, store.ListAgentVersionsParams{OrgID: c.org, AgentID: a.ID})
		if err != nil {
			return err
		}
		i := slices.IndexFunc(versions, func(v store.AgentVersion) bool { return v.Version == a.LatestVersion })
		if i < 0 {
			return connect.NewError(connect.CodeFailedPrecondition, "agent has no version to activate")
		}
		newCfg, err := agentconfig.Parse(versions[i].Config)
		if err != nil {
			return err
		}
		var oldCfg agentconfig.Config
		if j := slices.IndexFunc(versions, func(v store.AgentVersion) bool { return v.ID == a.ActiveVersionID }); j >= 0 {
			if oldCfg, err = agentconfig.Parse(versions[j].Config); err != nil {
				return err
			}
		}
		// An active agent can move to a newer, proposed version (SetAgentTriggers); it cannot be
		// activated again with the version it already runs.
		if a.Status == store.AgentStatusActive && versions[i].ID == a.ActiveVersionID {
			return connect.NewError(connect.CodeFailedPrecondition, "agent is already active")
		}
		a, err = q.ActivateAgent(ctx, store.ActivateAgentParams{
			OrgID: c.org, ID: a.ID, VersionID: versions[i].ID, ActivatedBy: c.actor(),
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return connect.NewError(connect.CodeAborted, "agent changed concurrently; retry")
		}
		if err != nil {
			return err
		}
		// A held trigger that is not in the new version is released (ADR 0096 A3.3).
		if err := runpark.ReleaseLeftVersion(ctx, q, b, c.org, a.ID); err != nil {
			return err
		}
		if req.GetApplyToOpenTickets() {
			// Open tickets of the agent start a fresh session, with a handoff, at their next run.
			marked, err := q.RequestSessionRestartForAgent(ctx, store.RequestSessionRestartForAgentParams{
				OrgID: c.org, AgentID: a.ID, DmTriggerID: DirectMessageTriggerID(a.ID),
			})
			if err != nil {
				return err
			}
			restarting = len(marked)
		}
		out, err = s.agentView(ctx, q, a, nil, nil)
		if err != nil {
			return err
		}
		b.Org(audit.Event{
			Org: c.org, Actor: c.auditActor(), Action: "agent.activate", TargetKind: "agent", TargetID: a.ID.String(),
			After: map[string]any{
				"version": versions[i].Version, "triggers": triggerAudit(newCfg.Triggers, false),
				"fetchHosts":         fetchHostsAudit(newCfg.FetchHosts),
				"applyToOpenTickets": req.GetApplyToOpenTickets(), "ticketsRestarting": restarting,
			},
			Before: map[string]any{"triggers": triggerAudit(oldCfg.Triggers, false), "fetchHosts": fetchHostsAudit(oldCfg.FetchHosts)},
		})
		return nil
	})
	if err != nil {
		return nil, s.dbError(err, "agent")
	}
	s.log.Info("agent activated", "org", c.org.String(), "agent", out.GetId(),
		"version", out.GetActiveVersion(), "by", c.actor().String(),
		"apply_to_open_tickets", req.GetApplyToOpenTickets(), "tickets_restarting", restarting)
	return &agentv1alpha1.ActivateAgentResponse{Agent: out, TicketsRestarting: int32(restarting)}, nil
}

// triggerAudit renders triggers for an audit event; instruction text only when asked for.
func triggerAudit(ts []templates.Trigger, withInstruction bool) []map[string]any {
	out := make([]map[string]any, 0, len(ts))
	for _, t := range ts {
		m := map[string]any{"id": t.ID, "type": string(t.Type)}
		if t.Filter.Cron != "" {
			m["cron"], m["timezone"] = t.Filter.Cron, t.Filter.Timezone
		}
		if withInstruction {
			m["instruction"] = t.Instruction
		}
		if t.Notify != nil {
			m["notify"] = t.Notify
		}
		out = append(out, m)
	}
	return out
}

// SetAgentTriggers implements AgentService: a new version with the given triggers and everything
// else carried over from the latest one. The agent keeps running its active version; the new
// triggers take effect when ActivateAgent activates the new version (ADR 0066).
func (s *Server) SetAgentTriggers(ctx context.Context, req *agentv1alpha1.SetAgentTriggersRequest) (*agentv1alpha1.SetAgentTriggersResponse, error) {
	c, err := authorize(ctx, req.GetOrgId(), store.OrgRoleAdmin)
	if err != nil {
		return nil, err
	}
	id, err := parseID("agent_id", req.GetAgentId())
	if err != nil {
		return nil, err
	}
	triggers, err := triggersFromProto(req.GetTriggers())
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err.Error())
	}
	var out *agentv1alpha1.Agent
	err = s.inAuditTx(ctx, func(q *store.Queries, b audit.Batch) error {
		// A person who is asked must be a member who can answer (member or higher).
		if err := checkNotifyMembers(ctx, q, c.org, triggers); err != nil {
			return err
		}
		// The row lock makes the base_version check and the new version one step: a concurrent
		// proposal waits, then fails the check against the version this one created.
		a, err := q.GetAgentForUpdate(ctx, store.GetAgentForUpdateParams{OrgID: c.org, ID: id})
		if err != nil {
			return err
		}
		if a.Status == store.AgentStatusArchived {
			return connect.NewError(connect.CodeFailedPrecondition, "agent is archived")
		}
		if req.GetBaseVersion() != a.LatestVersion {
			return connect.NewError(connect.CodeFailedPrecondition,
				"base_version does not match the agent's latest version; review it again")
		}
		versions, err := q.ListAgentVersions(ctx, store.ListAgentVersionsParams{OrgID: c.org, AgentID: a.ID})
		if err != nil {
			return err
		}
		i := slices.IndexFunc(versions, func(v store.AgentVersion) bool { return v.Version == a.LatestVersion })
		if i < 0 {
			return connect.NewError(connect.CodeFailedPrecondition, "agent has no version to base the change on")
		}
		cfg, err := agentconfig.Parse(versions[i].Config)
		if err != nil {
			return err
		}
		before := cfg.Triggers
		cfg.Triggers = triggers
		raw, err := cfg.Marshal()
		if err != nil {
			return err
		}
		v, err := q.CreateAgentVersion(ctx, store.CreateAgentVersionParams{
			OrgID: c.org, AgentID: a.ID, Config: raw, CreatedBy: c.actor(),
		})
		if err != nil {
			return err
		}
		if a, err = q.GetAgent(ctx, store.GetAgentParams{OrgID: c.org, ID: a.ID}); err != nil {
			return err
		}
		if out, err = s.agentView(ctx, q, a, nil, nil); err != nil {
			return err
		}
		b.Org(audit.Event{
			Org: c.org, Actor: c.auditActor(), Action: "agent.triggers.propose", TargetKind: "agent", TargetID: a.ID.String(),
			Before: map[string]any{"version": versions[i].Version, "triggers": triggerAudit(before, true)},
			After:  map[string]any{"version": v.Version, "triggers": triggerAudit(triggers, true)},
		})
		return nil
	})
	if err != nil {
		return nil, s.dbError(err, "agent")
	}
	return &agentv1alpha1.SetAgentTriggersResponse{Agent: out}, nil
}

// ResumeAgent implements AgentService: an admin or owner clears an agent's unhealthy state (ADR 0054).
// The agent's stuck sandbox, if it is still there, is recreated, and the count of recreations
// starts again.
func (s *Server) ResumeAgent(ctx context.Context, req *agentv1alpha1.ResumeAgentRequest) (*agentv1alpha1.ResumeAgentResponse, error) {
	c, err := authorize(ctx, req.GetOrgId(), store.OrgRoleAdmin)
	if err != nil {
		return nil, err
	}
	id, err := parseID("agent_id", req.GetAgentId())
	if err != nil {
		return nil, err
	}
	var out *agentv1alpha1.Agent
	err = s.inAuditTx(ctx, func(q *store.Queries, b audit.Batch) error {
		before, err := q.GetAgent(ctx, store.GetAgentParams{OrgID: c.org, ID: id})
		if err != nil {
			return err
		}
		a, err := q.ResumeAgent(ctx, store.ResumeAgentParams{OrgID: c.org, ID: id})
		if errors.Is(err, pgx.ErrNoRows) {
			return connect.NewError(connect.CodeFailedPrecondition, "agent is not unhealthy")
		}
		if err != nil {
			return err
		}
		// Every queued run of the agent starts a fresh sandbox wait: without this a resumed agent's
		// runs would hit the sandbox wait cap again at once (ADR 0066 amendment 2026-10-28).
		if _, err := q.ClearSandboxWaitForAgent(ctx, store.ClearSandboxWaitForAgentParams{OrgID: c.org, AgentID: id}); err != nil {
			return err
		}
		// The sandbox that kept getting stuck is recreated; the reconciler is woken below.
		if _, err := q.MarkSandboxUnhealthy(ctx, store.MarkSandboxUnhealthyParams{
			OrgID: c.org, AgentID: id, Reason: "the agent was resumed after its sandbox kept getting stuck",
		}); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		out, err = s.agentView(ctx, q, a, nil, nil)
		if err != nil {
			return err
		}
		b.Org(audit.Event{
			Org: c.org, Actor: c.auditActor(), Action: "agent.resume", TargetKind: "agent", TargetID: id.String(),
			Before: map[string]any{"unhealthyReason": before.UnhealthyReason.String},
			After:  map[string]any{"unhealthy": false},
		})
		return nil
	})
	if err != nil {
		return nil, s.dbError(err, "agent")
	}
	if err := s.q.NotifyReconciler(ctx, c.org); err != nil {
		s.log.Warn("notifying the reconciler after resuming an agent failed", "err", err)
	}
	s.log.Info("agent resumed", "org", c.org.String(), "agent", id.String(), "by", c.actor().String())
	return &agentv1alpha1.ResumeAgentResponse{Agent: out}, nil
}

// ArchiveAgent implements AgentService. Unfinished runs of the agent are
// canceled, each with a ticket event.
func (s *Server) ArchiveAgent(ctx context.Context, req *agentv1alpha1.ArchiveAgentRequest) (*agentv1alpha1.ArchiveAgentResponse, error) {
	c, err := authorize(ctx, req.GetOrgId(), store.OrgRoleAdmin)
	if err != nil {
		return nil, err
	}
	id, err := parseID("agent_id", req.GetAgentId())
	if err != nil {
		return nil, err
	}
	var out *agentv1alpha1.Agent
	err = s.inAuditTx(ctx, func(q *store.Queries, b audit.Batch) error {
		a, err := q.ArchiveAgent(ctx, store.ArchiveAgentParams{OrgID: c.org, ID: id})
		if errors.Is(err, pgx.ErrNoRows) {
			if _, err := q.GetAgent(ctx, store.GetAgentParams{OrgID: c.org, ID: id}); err != nil {
				return err
			}
			return connect.NewError(connect.CodeFailedPrecondition, "agent is already archived")
		}
		if err != nil {
			return err
		}
		canceled, err := runoutcome.CancelForAgent(ctx, q, c.org, a.ID, runoutcome.Actor{UserID: c.actor()})
		if err != nil {
			return err
		}
		// An archived agent has no trigger in effect: its holds end (ADR 0096 A3.3).
		if err := runpark.ReleaseLeftVersion(ctx, q, b, c.org, a.ID); err != nil {
			return err
		}
		out, err = s.agentView(ctx, q, a, nil, nil)
		if err != nil {
			return err
		}
		b.Org(audit.Event{
			Org: c.org, Actor: c.auditActor(), Action: "agent.archive", TargetKind: "agent", TargetID: a.ID.String(),
			Before: map[string]any{"displayName": a.DisplayName},
			After:  map[string]any{"archived": true, "runsCanceled": len(canceled)},
		})
		return nil
	})
	if err != nil {
		return nil, s.dbError(err, "agent")
	}
	return &agentv1alpha1.ArchiveAgentResponse{Agent: out}, nil
}

// ArchiveAgentWithoutBackup implements AgentService: a platform admin lets the archive of an agent go on
// without its final home backup (#1568). The reconciler reads the record in its next pass. An org owner or
// admin is refused: the home may be lost, so the install's operator decides.
func (s *Server) ArchiveAgentWithoutBackup(ctx context.Context, req *agentv1alpha1.ArchiveAgentWithoutBackupRequest) (*agentv1alpha1.ArchiveAgentWithoutBackupResponse, error) {
	p, err := requirePlatformAdmin(ctx)
	if err != nil {
		return nil, err
	}
	org, err := parseID("org_id", req.GetOrgId())
	if err != nil {
		return nil, err
	}
	id, err := parseID("agent_id", req.GetAgentId())
	if err != nil {
		return nil, err
	}
	var out *agentv1alpha1.Agent
	err = s.inAuditTx(ctx, func(q *store.Queries, b audit.Batch) error {
		before, err := q.GetAgent(ctx, store.GetAgentParams{OrgID: org, ID: id})
		if err != nil {
			return err
		}
		if before.Status != store.AgentStatusArchived {
			return connect.NewError(connect.CodeFailedPrecondition, "agent is not archived")
		}
		a, err := q.ForceArchiveAgent(ctx, store.ForceArchiveAgentParams{OrgID: org, ID: id})
		if errors.Is(err, pgx.ErrNoRows) {
			return connect.NewError(connect.CodeFailedPrecondition, "the archive without a backup was already requested")
		}
		if err != nil {
			return err
		}
		out, err = s.agentView(ctx, q, a, nil, nil)
		if err != nil {
			return err
		}
		b.Org(audit.Event{
			Org: org, Actor: audit.User(p.UserID), Action: "agent.archive_without_backup", TargetKind: "agent", TargetID: id.String(),
			Before: map[string]any{"archivedAt": before.ArchivedAt.Time},
			After:  map[string]any{"archiveWithoutBackup": true},
		})
		return nil
	})
	if err != nil {
		return nil, s.dbError(err, "agent")
	}
	if err := s.q.NotifyReconciler(ctx, org); err != nil {
		s.log.Warn("notifying the reconciler after an archive without a backup failed", "err", err)
	}
	s.log.Info("archive without a home backup requested", "org", org.String(), "agent", id.String(), "by", p.UserID.String())
	return &agentv1alpha1.ArchiveAgentWithoutBackupResponse{Agent: out}, nil
}

var modelSourceProto = map[agentmodel.Source]agentv1alpha1.ModelSource{
	agentmodel.SourceAgent:      agentv1alpha1.ModelSource_MODEL_SOURCE_AGENT,
	agentmodel.SourceVersion:    agentv1alpha1.ModelSource_MODEL_SOURCE_VERSION,
	agentmodel.SourceOrgDefault: agentv1alpha1.ModelSource_MODEL_SOURCE_ORG_DEFAULT,
	agentmodel.SourceNone:       agentv1alpha1.ModelSource_MODEL_SOURCE_NONE,
}

func agentModelProto(v agentmodel.View) *agentv1alpha1.GetAgentModelResponse {
	out := &agentv1alpha1.GetAgentModelResponse{
		Setting: v.Setting, VersionModel: v.VersionModel, Effective: v.Effective,
		Source: modelSourceProto[v.Source], Problem: v.Problem,
		Thinking: &agentv1alpha1.ThinkingState{
			Setting: string(v.Thinking.Setting), VersionSetting: string(v.Thinking.VersionSetting),
			Effective: string(v.Thinking.Effective), Supported: v.Thinking.Supported(), Mode: string(v.Thinking.Mode()),
			AlwaysThinks: v.Thinking.AlwaysThinks(), OffOverridden: v.Thinking.OffOverridden(), Notice: v.Thinking.Notice(),
		},
	}
	for _, m := range v.Available {
		out.Available = append(out.Available, &agentv1alpha1.ServedModel{Name: m.Name, Provider: m.Provider})
	}
	return out
}

func (s *Server) agentModelError(err error) error {
	var inv *agentmodel.InvalidError
	switch {
	case errors.As(err, &inv):
		return connect.NewError(connect.CodeInvalidArgument, inv.Msg)
	case errors.Is(err, agentmodel.ErrNotFound):
		return connect.NewError(connect.CodeNotFound, "agent not found")
	}
	return s.dbError(err, "agent")
}

// GetAgentModel implements AgentService. Admins and owners.
func (s *Server) GetAgentModel(ctx context.Context, req *agentv1alpha1.GetAgentModelRequest) (*agentv1alpha1.GetAgentModelResponse, error) {
	c, err := authorize(ctx, req.GetOrgId(), store.OrgRoleAdmin)
	if err != nil {
		return nil, err
	}
	id, err := parseID("agent_id", req.GetAgentId())
	if err != nil {
		return nil, err
	}
	_, v, err := s.agentModels.Load(ctx, c.org, id, time.Now())
	if err != nil {
		return nil, s.agentModelError(err)
	}
	return agentModelProto(v), nil
}

// SetAgentModel implements AgentService. Admins and owners.
func (s *Server) SetAgentModel(ctx context.Context, req *agentv1alpha1.SetAgentModelRequest) (*agentv1alpha1.SetAgentModelResponse, error) {
	c, err := authorize(ctx, req.GetOrgId(), store.OrgRoleAdmin)
	if err != nil {
		return nil, err
	}
	id, err := parseID("agent_id", req.GetAgentId())
	if err != nil {
		return nil, err
	}
	if _, err := s.agentModels.Set(requestCtx(ctx), c.org, id, c.auditActor(), req.GetModel(), time.Now()); err != nil {
		return nil, s.agentModelError(err)
	}
	_, v, err := s.agentModels.Load(ctx, c.org, id, time.Now())
	if err != nil {
		return nil, s.agentModelError(err)
	}
	return &agentv1alpha1.SetAgentModelResponse{Model: agentModelProto(v)}, nil
}

// SetAgentThinking implements AgentService. Admins and owners.
func (s *Server) SetAgentThinking(ctx context.Context, req *agentv1alpha1.SetAgentThinkingRequest) (*agentv1alpha1.SetAgentThinkingResponse, error) {
	c, err := authorize(ctx, req.GetOrgId(), store.OrgRoleAdmin)
	if err != nil {
		return nil, err
	}
	id, err := parseID("agent_id", req.GetAgentId())
	if err != nil {
		return nil, err
	}
	if _, err := s.agentModels.SetThinking(requestCtx(ctx), c.org, id, c.auditActor(), req.GetThinking()); err != nil {
		return nil, s.agentModelError(err)
	}
	_, v, err := s.agentModels.Load(ctx, c.org, id, time.Now())
	if err != nil {
		return nil, s.agentModelError(err)
	}
	return &agentv1alpha1.SetAgentThinkingResponse{Model: agentModelProto(v)}, nil
}

func sandboxResourcesProto(r templates.Resources) *agentv1alpha1.SandboxResources {
	return &agentv1alpha1.SandboxResources{
		CpuRequest: r.CPU.Request, CpuLimit: r.CPU.Limit,
		MemoryRequest: r.Memory.Request, MemoryLimit: r.Memory.Limit,
	}
}

func sandboxRangeProto(r sandboxres.Range) *agentv1alpha1.SandboxRange {
	return &agentv1alpha1.SandboxRange{Min: r.Min, Max: r.Max}
}

func sandboxResourcesStateProto(v agentresources.View) *agentv1alpha1.SandboxResourcesState {
	return &agentv1alpha1.SandboxResourcesState{
		Override: sandboxResourcesProto(v.Override), Template: sandboxResourcesProto(v.Template), Effective: sandboxResourcesProto(v.Effective),
		Bounds: &agentv1alpha1.SandboxBounds{
			CpuRequest: sandboxRangeProto(v.Bounds.CPURequest), CpuLimit: sandboxRangeProto(v.Bounds.CPULimit),
			MemoryRequest: sandboxRangeProto(v.Bounds.MemoryRequest), MemoryLimit: sandboxRangeProto(v.Bounds.MemoryLimit),
		},
		MemoryRequestEqualsLimit: v.MemoryRequestEqualsLimit,
	}
}

func (s *Server) agentResourcesError(err error) error {
	var inv *agentresources.InvalidError
	switch {
	case errors.As(err, &inv):
		return connect.NewError(connect.CodeInvalidArgument, inv.Msg)
	case errors.Is(err, agentresources.ErrNotFound):
		return connect.NewError(connect.CodeNotFound, "agent not found")
	}
	return s.dbError(err, "agent")
}

// GetAgentSandboxResources implements AgentService. Admins and owners.
func (s *Server) GetAgentSandboxResources(ctx context.Context, req *agentv1alpha1.GetAgentSandboxResourcesRequest) (*agentv1alpha1.GetAgentSandboxResourcesResponse, error) {
	c, err := authorize(ctx, req.GetOrgId(), store.OrgRoleAdmin)
	if err != nil {
		return nil, err
	}
	id, err := parseID("agent_id", req.GetAgentId())
	if err != nil {
		return nil, err
	}
	v, err := s.agentResources.Load(ctx, c.org, id)
	if err != nil {
		return nil, s.agentResourcesError(err)
	}
	return &agentv1alpha1.GetAgentSandboxResourcesResponse{State: sandboxResourcesStateProto(v)}, nil
}

// SetAgentSandboxResources implements AgentService. Admins and owners.
func (s *Server) SetAgentSandboxResources(ctx context.Context, req *agentv1alpha1.SetAgentSandboxResourcesRequest) (*agentv1alpha1.SetAgentSandboxResourcesResponse, error) {
	c, err := authorize(ctx, req.GetOrgId(), store.OrgRoleAdmin)
	if err != nil {
		return nil, err
	}
	id, err := parseID("agent_id", req.GetAgentId())
	if err != nil {
		return nil, err
	}
	r := req.GetResources()
	want := templates.Resources{
		CPU:    templates.Quantities{Request: strings.TrimSpace(r.GetCpuRequest()), Limit: strings.TrimSpace(r.GetCpuLimit())},
		Memory: templates.Quantities{Request: strings.TrimSpace(r.GetMemoryRequest()), Limit: strings.TrimSpace(r.GetMemoryLimit())},
	}
	v, err := s.agentResources.Set(requestCtx(ctx), c.org, id, c.auditActor(), want)
	if err != nil {
		return nil, s.agentResourcesError(err)
	}
	return &agentv1alpha1.SetAgentSandboxResourcesResponse{State: sandboxResourcesStateProto(v)}, nil
}

// SetAgentKeepWarm implements AgentService. Admins and owners: keeping a sandbox up costs the
// org's resources, and the operator's cap is shared by the org's admins (ADR 0049 amendment
// 2026-11-01).
func (s *Server) SetAgentKeepWarm(ctx context.Context, req *agentv1alpha1.SetAgentKeepWarmRequest) (*agentv1alpha1.SetAgentKeepWarmResponse, error) {
	c, err := authorize(ctx, req.GetOrgId(), store.OrgRoleAdmin)
	if err != nil {
		return nil, err
	}
	id, err := parseID("agent_id", req.GetAgentId())
	if err != nil {
		return nil, err
	}
	var out *agentv1alpha1.Agent
	err = s.inAuditTx(requestCtx(ctx), func(q *store.Queries, b audit.Batch) error {
		cur, err := q.GetAgentForUpdate(ctx, store.GetAgentForUpdateParams{OrgID: c.org, ID: id})
		if err != nil {
			return err
		}
		if cur.Status == store.AgentStatusArchived {
			return connect.NewError(connect.CodeFailedPrecondition, "the agent is archived")
		}
		a := cur
		if cur.KeepWarm != req.GetKeepWarm() {
			a, err = q.SetAgentKeepWarm(ctx, store.SetAgentKeepWarmParams{OrgID: c.org, ID: id, KeepWarm: req.GetKeepWarm()})
			if err != nil {
				return err
			}
			b.Org(audit.Event{
				Org: c.org, Actor: c.auditActor(), Action: "agent.keep_warm.set", TargetKind: "agent", TargetID: id.String(),
				Before: map[string]any{"keepWarm": cur.KeepWarm},
				After:  map[string]any{"keepWarm": a.KeepWarm},
			})
		}
		out, err = s.agentView(ctx, q, a, nil, nil)
		return err
	})
	if err != nil {
		return nil, s.dbError(err, "agent")
	}
	return &agentv1alpha1.SetAgentKeepWarmResponse{Agent: out}, nil
}

// SetAgentToolSurface implements AgentService. Admins and owners: the surface changes what the agent's model sees
// of its tools (ADR 0132, amendment of 2026-12-14 for #1918; #1920).
func (s *Server) SetAgentToolSurface(ctx context.Context, req *agentv1alpha1.SetAgentToolSurfaceRequest) (*agentv1alpha1.SetAgentToolSurfaceResponse, error) {
	c, err := authorize(ctx, req.GetOrgId(), store.OrgRoleAdmin)
	if err != nil {
		return nil, err
	}
	id, err := parseID("agent_id", req.GetAgentId())
	if err != nil {
		return nil, err
	}
	surface := req.GetToolSurface()
	if surface != toolSurfaceFull && surface != toolSurfaceProgressive {
		return nil, connect.NewError(connect.CodeInvalidArgument, `tool_surface must be "full" or "progressive"`)
	}
	var out *agentv1alpha1.Agent
	err = s.inAuditTx(requestCtx(ctx), func(q *store.Queries, b audit.Batch) error {
		cur, err := q.GetAgentForUpdate(ctx, store.GetAgentForUpdateParams{OrgID: c.org, ID: id})
		if err != nil {
			return err
		}
		if cur.Status == store.AgentStatusArchived {
			return connect.NewError(connect.CodeFailedPrecondition, "the agent is archived")
		}
		a := cur
		if cur.ToolSurface != surface {
			a, err = q.SetAgentToolSurface(ctx, store.SetAgentToolSurfaceParams{OrgID: c.org, ID: id, ToolSurface: surface})
			if err != nil {
				return err
			}
			b.Org(audit.Event{
				Org: c.org, Actor: c.auditActor(), Action: "agent.tool_surface.set", TargetKind: "agent", TargetID: id.String(),
				Before: map[string]any{"toolSurface": cur.ToolSurface},
				After:  map[string]any{"toolSurface": a.ToolSurface},
			})
		}
		out, err = s.agentView(ctx, q, a, nil, nil)
		return err
	})
	if err != nil {
		return nil, s.dbError(err, "agent")
	}
	return &agentv1alpha1.SetAgentToolSurfaceResponse{Agent: out}, nil
}

// The values of agents.tool_surface (#1920).
const (
	toolSurfaceFull        = "full"
	toolSurfaceProgressive = "progressive"
)
