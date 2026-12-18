// SPDX-License-Identifier: Apache-2.0

package reconciler

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/stateracloud/koinon/internal/db/store"
	"github.com/stateracloud/koinon/internal/egressclass"
	"github.com/stateracloud/koinon/internal/execution"
	"github.com/stateracloud/koinon/internal/reconciler/gatewayplan"
)

// The home mark of ADR 0139 decision 6 (issue #2004): an agent that was listed stays listed until it has a new,
// empty home, because the home keeps what the agent read. The reconciler is where the sources of an agent reach
// its sandbox (the gateway state of the pass and its sandbox work), so it writes the mark there. It changes no
// route and no policy: nothing reads the class for them yet.

// markHomes writes the home mark of each active agent that has a source of private data: the same sources that
// the API counts (egressclass.SourceFacts of its active version and its links), and also an MCP server of the
// allowlist that the pass renders.
// allowances is what the gateway plan of the pass reads. A failed write returns an error: the caller stops the
// pass before the gateway state is applied, so no new source reaches a sandbox unmarked.
func (r *Reconciler) markHomes(ctx context.Context, items []*work, allowances map[string]map[pgtype.UUID][]gatewayplan.Allowed) error {
	rows, err := r.q.ListEgressLinkedAgents(ctx)
	if err != nil {
		return fmt.Errorf("%w: read the linked sources of the agents: %w", errAbortPass, err)
	}
	links := map[pgtype.UUID][]egressclass.Link{}
	for _, row := range rows {
		links[row.AgentID] = append(links[row.AgentID], egressclass.Link{Kind: row.Kind, Name: row.Name})
	}
	for _, w := range items {
		if w.agent.Status != store.AgentStatusActive {
			continue
		}
		// The same facts as the API (egressclass.SourceFacts). The config of an active agent is known here: a
		// config that does not parse stops the pass before this (activeConfig). The MCP allowlist that the pass
		// renders also counts, so a server that reaches the sandbox always marks the home.
		sources, known := egressclass.SourceFacts(w.cfg, true, links[w.agent.ID])
		listed := !known || len(sources) > 0 || len(allowances[w.org.Slug][w.agent.ID]) > 0
		w.homeKnown, w.homeListed = true, listed
		if !listed || (w.sb.PrivateDataHeld.Valid && w.sb.PrivateDataHeld.Bool && w.sb.PrivateDataNext.Valid && w.sb.PrivateDataNext.Bool) {
			continue
		}
		sb, err := r.q.MarkHomePrivateData(ctx, store.MarkHomePrivateDataParams{OrgID: w.org.ID, AgentID: w.agent.ID})
		if err != nil {
			return fmt.Errorf("%w: mark the home of agent %s: %w", errAbortPass, execution.UUIDString(w.agent.ID.Bytes), err)
		}
		w.sb.PrivateDataHeld, w.sb.PrivateDataNext, w.sb.PrivateDataGeneration = sb.PrivateDataHeld, sb.PrivateDataNext, sb.PrivateDataGeneration
	}
	return nil
}

// startEmptyHome is called just before the reconciler makes a sandbox. With no home to restore the sandbox has a
// new, empty home: it holds what this pass renders into it. With a restore pending the home stays, and so does
// its mark. When markHomes did not run for the agent, the new home counts as listed.
func (r *Reconciler) startEmptyHome(ctx context.Context, w *work) error {
	if w.sb.RestoreCheckpointID.Valid {
		return nil
	}
	listed := !w.homeKnown || w.homeListed
	sb, err := r.q.StartEmptyHomeMark(ctx, store.StartEmptyHomeMarkParams{OrgID: w.org.ID, AgentID: w.agent.ID, Listed: listed})
	if errors.Is(err, pgx.ErrNoRows) {
		// The query writes no row when a restore is pending: the new sandbox keeps the home and its mark. Any
		// other cause of no row stops the create.
		cur, rerr := r.q.GetAgentSandbox(ctx, store.GetAgentSandboxParams{OrgID: w.org.ID, AgentID: w.agent.ID})
		if rerr != nil {
			return fmt.Errorf("start the home mark of agent %s: read the sandbox row: %w", execution.UUIDString(w.agent.ID.Bytes), rerr)
		}
		if cur.RestoreCheckpointID.Valid {
			w.sb = cur
			return nil
		}
		return fmt.Errorf("start the home mark of agent %s: no restore is pending and no row was written: %w", execution.UUIDString(w.agent.ID.Bytes), err)
	}
	if err != nil {
		return fmt.Errorf("start the home mark of agent %s: %w", execution.UUIDString(w.agent.ID.Bytes), err)
	}
	w.sb.PrivateDataNext = sb.PrivateDataNext
	return nil
}
