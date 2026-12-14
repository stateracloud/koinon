// SPDX-License-Identifier: Apache-2.0

// Package runpark resolves the park of a run that waits on people: the approval service and the
// question service both resume a run through it once nothing it waits for is open. It depends on
// the store alone, so both services, and internal/runoutcome above them, can use it.
package runpark

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/stateracloud/koinon/internal/agentconfig"
	"github.com/stateracloud/koinon/internal/audit"
	"github.com/stateracloud/koinon/internal/db/store"
	"github.com/stateracloud/koinon/internal/triggers"
)

// Resolve makes a run parked on approvals or questions (reasons approval and input_required)
// claimable once none of its approval requests is open and no question of it waits for a person,
// and moves its task back from Waiting on you. It locks the run row first; call it in the
// transaction that resolved a request.
func Resolve(ctx context.Context, q *store.Queries, org, runID pgtype.UUID) error {
	run, err := q.LockRun(ctx, store.LockRunParams{OrgID: org, ID: runID})
	if err != nil {
		return err
	}
	reason := run.ParkReason.RunParkReason
	if run.State != store.RunStateParked || run.ReadyAt.Valid ||
		(reason != store.RunParkReasonApproval && reason != store.RunParkReasonInputRequired) {
		// Still running: agentd sees the outcome when it ends the turn.
		return nil
	}
	reqs, err := q.ListUndeliveredApprovalRequestsForRun(ctx, store.ListUndeliveredApprovalRequestsForRunParams{OrgID: org, RunID: runID})
	if err != nil {
		return err
	}
	for _, r := range reqs {
		if r.Status.Open() {
			return nil
		}
	}
	if n, err := q.CountOpenQuestionsForRun(ctx, store.CountOpenQuestionsForRunParams{OrgID: org, RunID: runID}); err != nil || n > 0 {
		return err
	}
	if _, err := q.ResolveRunPark(ctx, store.ResolveRunParkParams{OrgID: org, ID: runID}); err != nil {
		return err
	}
	_, err = q.SetTaskStateFrom(ctx, store.SetTaskStateFromParams{
		OrgID: org, ID: run.TaskID, ToState: store.TaskStateWorking,
		FromStates: []string{string(store.TaskStateInputRequired)},
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	return err
}

// ResolveUsableServers is the sweep of the parks and holds on a sign-in: it makes claimable every run parked on a
// server whose sign-in is `active` again, that is disabled, removed or deleted, or that the agent may not use any
// more, and moves their tasks back from Waiting on you. It releases the holds of the triggers in the same cases, with
// an audit event each (ADR 0096 A3.3). It returns the number of runs.
func ResolveUsableServers(ctx context.Context, q *store.Queries, b audit.Batch, org pgtype.UUID) (int, error) {
	holds, err := q.ReleaseTriggerHoldsUsable(ctx, org)
	if err != nil {
		return 0, err
	}
	for _, h := range holds {
		released(b, h, "sweep")
	}
	// The backstop of the release at activation: a held trigger that is not in effect any more.
	agents, err := q.ListHeldAgentsOfOrg(ctx, org)
	if err != nil {
		return 0, err
	}
	for _, agent := range agents {
		if err := ReleaseLeftVersion(ctx, q, b, org, agent); err != nil && !errors.Is(err, errUnknownTriggers) {
			return 0, err
		}
	}
	runs, err := q.ResolveRunsParkedOnUsableServers(ctx, org)
	if err != nil {
		return 0, err
	}
	for _, r := range runs {
		if err := backToWorking(ctx, q, org, r.TaskID); err != nil {
			return 0, err
		}
	}
	return len(runs), nil
}

// backToWorking moves a task from Waiting on you back to working.
func backToWorking(ctx context.Context, q *store.Queries, org, task pgtype.UUID) error {
	_, err := q.SetTaskStateFrom(ctx, store.SetTaskStateFromParams{
		OrgID: org, ID: task, ToState: store.TaskStateWorking,
		FromStates: []string{string(store.TaskStateInputRequired)},
	})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	return nil
}

// ResolveServer makes every run that is parked on the sign-in of the MCP server claimable (reason
// authorization_required), and moves their tasks back from Waiting on you: a person signed in to the server (reason
// "sign_in"), or the server is deleted ("server_deleted"). It releases the holds of the triggers that wait for the
// server, with an audit event each (ADR 0096 A3.3). A run whose sign-in still cannot be used parks again at the
// check before its sandbox. It returns the number of runs.
func ResolveServer(ctx context.Context, q *store.Queries, b audit.Batch, org, server pgtype.UUID, reason string) (int, error) {
	holds, err := q.ReleaseTriggerHoldsOfServer(ctx, store.ReleaseTriggerHoldsOfServerParams{OrgID: org, McpServerID: server})
	if err != nil {
		return 0, err
	}
	for _, h := range holds {
		released(b, h, reason)
	}
	runs, err := q.ResolveRunsParkedOnMCPServer(ctx, store.ResolveRunsParkedOnMCPServerParams{OrgID: org, McpServerID: server})
	if err != nil {
		return 0, err
	}
	for _, r := range runs {
		if err := backToWorking(ctx, q, org, r.TaskID); err != nil {
			return 0, err
		}
	}
	return len(runs), nil
}

// errUnknownTriggers: the config of the agent's active version does not parse, so its triggers are not known.
var errUnknownTriggers = errors.New("the triggers of the active version are not known")

// ReleaseLeftVersion releases the holds of the agent's triggers that are not in its active version: the trigger left
// the version, or the agent is archived and has no trigger in effect (ADR 0096 A3.3). The activation of a version calls it in its transaction, and the
// sweep calls it again as a backstop. With an active version whose config does not parse, it releases nothing.
func ReleaseLeftVersion(ctx context.Context, q *store.Queries, b audit.Batch, org, agent pgtype.UUID) error {
	ids, err := TriggerIDs(ctx, q, org, agent)
	if err != nil {
		return err
	}
	kept := make([]pgtype.UUID, 0, len(ids)) // not nil: a NULL array would keep every hold
	for id := range ids {
		kept = append(kept, id)
	}
	holds, err := q.ReleaseTriggerHoldsOfAgentExcept(ctx, store.ReleaseTriggerHoldsOfAgentExceptParams{OrgID: org, AgentID: agent, Kept: kept})
	if err != nil {
		return err
	}
	for _, h := range holds {
		released(b, h, "left_version")
	}
	return nil
}

// TriggerIDs maps the triggers.UUID of each trigger of the agent's active version to the trigger's ID. An archived
// agent, or one with no active version, has none.
func TriggerIDs(ctx context.Context, q *store.Queries, org, agent pgtype.UUID) (map[pgtype.UUID]string, error) {
	a, err := q.GetAgent(ctx, store.GetAgentParams{OrgID: org, ID: agent})
	if err != nil {
		return nil, err
	}
	out := map[pgtype.UUID]string{}
	if a.Status == store.AgentStatusArchived || !a.ActiveVersionID.Valid {
		return out, nil
	}
	v, err := q.GetAgentVersion(ctx, store.GetAgentVersionParams{OrgID: org, ID: a.ActiveVersionID})
	if err != nil {
		return nil, err
	}
	cfg, err := agentconfig.Parse(v.Config)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errUnknownTriggers, err)
	}
	for _, t := range cfg.Triggers {
		out[triggers.UUID(agent, t.ID)] = t.ID
	}
	return out, nil
}

// ActionTriggerHold and ActionTriggerHoldRelease are the audit actions of a trigger hold (ADR 0096 A3.5).
const (
	ActionTriggerHold        = "agent.trigger.hold"
	ActionTriggerHoldRelease = "agent.trigger.hold_release"
)

// HoldEvent is the audit event of a new hold of the trigger: a run that it started parked on the sign-in of the
// server.
func HoldEvent(h store.TriggerSignInHold) audit.Event {
	return audit.Event{
		Org: h.OrgID, Actor: audit.System("koinon:mcp-sign-in"), Action: ActionTriggerHold, TargetKind: "agent",
		TargetID: h.AgentID.String(), After: map[string]any{"trigger": h.TriggerID.String(), "mcpServerId": h.McpServerID.String()},
	}
}

// released writes the audit event of a released hold, with the due times that it skipped and why it ended.
func released(b audit.Batch, h store.TriggerSignInHold, reason string) {
	b.Org(ReleaseEvent(h, audit.System("koinon:mcp-sign-in"), reason))
}

// ReleaseEvent is the audit event of a released hold by actor.
func ReleaseEvent(h store.TriggerSignInHold, actor audit.Actor, reason string) audit.Event {
	return audit.Event{
		Org: h.OrgID, Actor: actor, Action: ActionTriggerHoldRelease, TargetKind: "agent", TargetID: h.AgentID.String(),
		Before: map[string]any{"trigger": h.TriggerID.String(), "mcpServerId": h.McpServerID.String(), "skipped": h.Skipped},
		After:  map[string]any{"reason": reason},
	}
}
