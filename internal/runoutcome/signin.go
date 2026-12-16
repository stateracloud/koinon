// SPDX-License-Identifier: Apache-2.0

package runoutcome

// A run parks on an MCP sign-in that cannot be used (ADR 0096, amendment of 2026-12-09, A3.1; issue #1801): at the
// check before the sandbox, and at the end of a turn in which a tool call got the clean sign-in error of the
// gateway. The park is decided from the stored state of the sign-in, under the run's row lock, never from the text
// of a tool result: a server cannot park a run by sending that text. A sign-in to the server resolves the park
// (mcpsignin, Flows), and the park expiry cancels the run.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/stateracloud/koinon/internal/audit"
	"github.com/stateracloud/koinon/internal/db/store"
	"github.com/stateracloud/koinon/internal/runpark"
)

// NotificationSignInRequired is the in-app notification kind for the org's owners and admins: an MCP server's
// sign-in cannot be used and runs wait for it.
const NotificationSignInRequired = "mcp.sign_in_required"

// SignInMissing is the status of a wait on a server that asks for a sign-in (mcp_servers.sign_in_required) and has
// no org sign-in yet (issue #1805).
const SignInMissing = "missing"

// SignInWait is the sign-in of a server that a run parks on.
type SignInWait struct {
	ServerID   pgtype.UUID
	ServerName string
	SignInID   pgtype.UUID
	// Status is the status of the sign-in: needs_sign_in, lost or revoked.
	Status string
	// Version is the refresh version of the sign-in: a new sign-in changes it, so the notification of a later
	// failure is sent again.
	Version int64
}

// UnusableSignIns gives the sign-ins of the servers that the agent may use that cannot be used, by server name: an
// org sign-in that is not active, and a server that asks for a sign-in and has none (status SignInMissing, no
// sign-in ID; issue #1805).
func UnusableSignIns(ctx context.Context, q *store.Queries, org, agent pgtype.UUID) ([]SignInWait, error) {
	rows, err := q.ListUnusableSignInsOfAgent(ctx, store.ListUnusableSignInsOfAgentParams{OrgID: org, AgentID: agent})
	if err != nil {
		return nil, err
	}
	unsigned, err := q.ListUnsignedMarkedServersOfAgent(ctx, store.ListUnsignedMarkedServersOfAgentParams{OrgID: org, AgentID: agent})
	if err != nil {
		return nil, err
	}
	out := make([]SignInWait, 0, len(rows)+len(unsigned))
	for _, r := range rows {
		out = append(out, SignInWait{ServerID: r.McpServerID, ServerName: r.ServerName, SignInID: r.SignInID, Status: r.Status, Version: r.RefreshVersion})
	}
	for _, r := range unsigned {
		out = append(out, SignInWait{ServerID: r.McpServerID, ServerName: r.ServerName, Status: SignInMissing})
	}
	slices.SortStableFunc(out, func(a, b SignInWait) int { return strings.Compare(a.ServerName, b.ServerName) })
	return out, nil
}

// ErrSignInUsable: the sign-in that the run was to park on can be used again (a person signed in meanwhile), and no
// other sign-in of the agent's servers is unusable. A starting run goes back to the queue.
var ErrSignInUsable = errors.New("runoutcome: the sign-ins of the agent's servers can be used again")

// SignInMessage is the text of the task note and the notification of a run that waits for the sign-in of w.
func SignInMessage(w SignInWait) string {
	if w.Status == SignInMissing {
		return fmt.Sprintf("The run waits for a sign-in to the MCP server %s: nobody has signed in to it yet. "+
			"An org admin signs in on the server's page, and the run resumes.", w.ServerName)
	}
	return fmt.Sprintf("The run waits for a sign-in to the MCP server %s: its sign-in cannot be used (%s). "+
		"An org admin signs in again on the server's page, and the run resumes.", w.ServerName, w.Status)
}

// ParkOnSignIn parks the run on the sign-in of w, from starting (the check before the sandbox) or from running. It
// reads the sign-ins again under the lock of their rows: w was read before, and a person may have signed in since.
// The run parks on w when it still cannot be used, else on the first other sign-in that cannot be used; with none, it
// returns ErrSignInUsable and changes nothing. It returns ErrFenced when the run is fenced.
func (o *Owner) ParkOnSignIn(ctx context.Context, turn Turn, w SignInWait) error {
	err := o.begin(ctx, func(q *store.Queries, b audit.Batch, src int64) error {
		run, err := q.LockRun(ctx, store.LockRunParams{OrgID: o.run.OrgID, ID: o.run.ID})
		if err != nil {
			return err
		}
		if run.Epoch != o.run.Epoch || (run.State != store.RunStateStarting && run.State != store.RunStateRunning) {
			return pgx.ErrNoRows // fenced
		}
		waits, err := UnusableSignIns(ctx, q, o.run.OrgID, o.run.AgentID)
		if err != nil {
			return err
		}
		if len(waits) == 0 {
			return ErrSignInUsable
		}
		park := waits[0]
		for _, x := range waits {
			if x.ServerID == w.ServerID {
				park = x
			}
		}
		if err := o.endRow(ctx, q, turn, "park:"+string(store.RunParkReasonAuthorizationRequired)); err != nil {
			return err
		}
		if run.State == store.RunStateRunning {
			if err := o.postReply(ctx, q); err != nil {
				return err
			}
		}
		w = park
		return o.parkOnSignInIn(ctx, q, b, src, park)
	})
	if errors.Is(err, ErrSignInUsable) {
		return err
	}
	if err != nil {
		return o.failed(ctx, turn, "park the run on a sign-in", err)
	}
	o.finished(store.RunStateParked)
	o.cfg.Log.Info("run parked on an MCP sign-in", "server", w.ServerID.String(), "status", w.Status)
	return nil
}

// parkOnSignInIn writes the park on the sign-in of w in the caller's transaction, under the run's row lock: the run
// event, the park, the task event and its move to input-required, and the notification of the org's owners and
// admins, once for each failure of the sign-in. A run that a trigger started also holds the trigger (holdTrigger).
func (o *Owner) parkOnSignInIn(ctx context.Context, q *store.Queries, b audit.Batch, src int64, w SignInWait) error {
	org := o.run.OrgID
	reason := store.RunParkReasonAuthorizationRequired
	payload, _ := json.Marshal(map[string]any{
		"reason": string(reason), "mcpServerId": w.ServerID.String(), "mcpServerName": w.ServerName, "signInStatus": w.Status,
	})
	if _, err := q.AppendRunEventOnce(ctx, store.AppendRunEventOnceParams{
		OrgID: org, RunID: o.run.ID, Epoch: o.run.Epoch, Kind: KindParked, Payload: payload, SourceSeq: src,
	}); err != nil {
		return err
	}
	if _, err := q.ParkRunOnSignIn(ctx, store.ParkRunOnSignInParams{
		OrgID: org, ID: o.run.ID, Epoch: o.run.Epoch, McpServerID: w.ServerID,
		ParkExpiresAt: pgtype.Timestamptz{Time: o.cfg.Now().Add(defaultParkTTL), Valid: true},
	}); err != nil {
		return err
	}
	if _, err := q.AppendTaskEvent(ctx, store.AppendTaskEventParams{
		OrgID: org, TaskID: o.run.TaskID, RunID: o.run.ID, Kind: KindParked, ActorKind: store.TaskActorKindSystem, Payload: payload,
	}); err != nil {
		return err
	}
	if _, err := q.SetTaskStateFrom(ctx, store.SetTaskStateFromParams{
		OrgID: org, ID: o.run.TaskID, ToState: store.TaskStateInputRequired,
		FromStates: []string{string(store.TaskStateSubmitted), string(store.TaskStateWorking)},
	}); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	if err := o.holdTrigger(ctx, q, b, w); err != nil {
		return err
	}
	users, err := q.ListOrgBudgetRecipients(ctx, org)
	if err != nil {
		return err
	}
	raw, err := json.Marshal(map[string]string{
		"mcp_server_id": w.ServerID.String(), "mcp_server_name": w.ServerName, "run_id": o.run.ID.String(),
		"agent_id": o.run.AgentID.String(), "message": SignInMessage(w),
	})
	if err != nil {
		return err
	}
	// Once for each failure of a sign-in. A server with no sign-in row (nobody signed in yet, or a revoke deleted it)
	// has no version: once a day for the server, so a wait after a revoke is told again.
	dedupe := fmt.Sprintf("%s:%s:%d", NotificationSignInRequired, w.SignInID.String(), w.Version)
	if !w.SignInID.Valid {
		dedupe = fmt.Sprintf("%s:server:%s:%s", NotificationSignInRequired, w.ServerID.String(), o.cfg.Now().UTC().Format(time.DateOnly))
	}
	for _, u := range users {
		if _, err := q.InsertNotification(ctx, store.InsertNotificationParams{
			OrgID: org, UserID: u, Kind: NotificationSignInRequired, DedupeKey: dedupe, Payload: raw,
		}); err != nil {
			return err
		}
	}
	return nil
}

// holdTrigger holds the trigger that started the run, when a trigger did (ADR 0096 A3.2): its due times start no
// tasks until a sign-in, the removal of the server or the sweep releases the hold (runpark). A run of a direct
// message is interactive and holds nothing. The first park of the trigger holds it; a later one keeps that hold.
func (o *Owner) holdTrigger(ctx context.Context, q *store.Queries, b audit.Batch, w SignInWait) error {
	if o.run.Origin != store.RunOriginScheduled {
		return nil
	}
	task, err := q.GetTask(ctx, store.GetTaskParams{OrgID: o.run.OrgID, ID: o.run.TaskID})
	if err != nil {
		return err
	}
	if task.CreatedByKind != store.TaskCreatorKindTrigger || !task.CreatedByTriggerID.Valid {
		return nil
	}
	h := store.TriggerSignInHold{
		OrgID: o.run.OrgID, TriggerID: task.CreatedByTriggerID, AgentID: o.run.AgentID, McpServerID: w.ServerID,
	}
	n, err := q.HoldTrigger(ctx, store.HoldTriggerParams{
		OrgID: h.OrgID, TriggerID: h.TriggerID, AgentID: h.AgentID, McpServerID: h.McpServerID,
	})
	if err != nil {
		return err
	}
	if n > 0 {
		b.Org(runpark.HoldEvent(h))
	}
	return nil
}
