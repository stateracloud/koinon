// SPDX-License-Identifier: Apache-2.0

package reconciler

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/stateracloud/koinon/internal/codehost/providers"
	"github.com/stateracloud/koinon/internal/db/store"
	"github.com/stateracloud/koinon/internal/egressclass"
	"github.com/stateracloud/koinon/internal/execution"
	"github.com/stateracloud/koinon/internal/reconciler/gatewayplan"
)

// The home mark of ADR 0139 decision 6 (issue #2004): an agent that was listed stays listed until it has a new,
// empty home, because the home keeps what the agent read. The reconciler is where the sources of an agent reach
// its sandbox (the gateway state of the pass and its sandbox work), so it writes the mark there. It changes no
// route and no policy: nothing reads the class for them yet.

// markHomes writes the home mark of each active agent that the pass renders a source of private data for: a
// grant or a binding of its active version, its direct_message trigger, or an MCP server of its allowlist.
// allowances is what the gateway plan of the pass reads. A failed write returns an error: the caller stops the
// pass before the gateway state is applied, so no new source reaches a sandbox unmarked.
func (r *Reconciler) markHomes(ctx context.Context, items []*work, allowances map[string]map[pgtype.UUID][]gatewayplan.Allowed) error {
	for _, w := range items {
		if w.agent.Status != store.AgentStatusActive {
			continue
		}
		listed := len(egressclass.SourcesOf(w.cfg, isCodeHost, egressclass.Links{})) > 0 || len(allowances[w.org.Slug][w.agent.ID]) > 0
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
	if err != nil {
		return fmt.Errorf("start the home mark of agent %s: %w", execution.UUIDString(w.agent.ID.Bytes), err)
	}
	w.sb.PrivateDataNext = sb.PrivateDataNext
	return nil
}

// isCodeHost reports whether a connector type is a code host.
func isCodeHost(connector string) bool {
	_, ok := providers.Default().Get(connector)
	return ok
}
