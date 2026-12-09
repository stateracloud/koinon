// SPDX-License-Identifier: Apache-2.0

package reconciler

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/stateracloud/koinon/internal/db/store"
	"github.com/stateracloud/koinon/internal/execution"
	"github.com/stateracloud/koinon/internal/gateway"
	"github.com/stateracloud/koinon/internal/orgsettings"
)

// A gateway key per run (ADR 0073 decision 7, #1737). On a backend that names actors (Agent Substrate) the
// guest holds no key: it sends the actor token placeholder, and the egress layer outside the guest puts the
// actor's JWT in its place. The gateway finds the agent of the JWT in the State. So the run key is a key of
// the State that nobody holds: the State binds the agent's actor to the run that is executing
// (EgressActor.Run), and the model path charges each request of the actor to that run's key (Key.Run). The
// usage record then names the run, and the ledger attributes the request to it, also when it finishes after
// the run ended.
//
// The reconciler issues a key for each run that is starting or running, and keeps it while the run is
// parked, until the run has been parked for the org's idle timeout. A run that ended or parked past that
// time loses its key (revoked_at; the next State leaves it out). A resumed run gets a new key. The agent's
// own key stays: budgets are keyed by agent (ADR 0073 decision 7), and an actor with no run uses it.
//
// koinon-agentd starts the harness of a run only when every live gateway copy acked the revision that binds
// the actor to that run (gateway_agent_forge.run_id, agentd waitForge), so the run's first request already
// uses its own key.

// runKeysOn reports whether the reconciler issues per-run keys: only on a backend that names actors,
// where the State can bind an actor to its run.
func (r *Reconciler) runKeysOn() bool {
	_, ok := execution.ActorNamerOf(r.backend)
	return ok
}

// ensureRunKeys sets w.runKeys to the live keys of the agent's runs, issuing a key for a run that has
// none and revoking the keys of runs that no longer hold one, and w.run to the run that is executing. An
// agent that is not active keeps no run key.
func (r *Reconciler) ensureRunKeys(ctx context.Context, w *work) error {
	if !r.runKeysOn() {
		return nil
	}
	// An empty list, not nil: nil is NULL in SQL, and run_id = ANY(NULL) would keep every key.
	keep := []pgtype.UUID{}
	if w.agent.Status == store.AgentStatusActive {
		tune, err := orgsettings.Get(ctx, r.q, w.org.ID, orgsettings.Settings{IdleTimeout: r.cfg.IdleTimeout, ParkWarm: r.cfg.ParkWarm})
		if err != nil {
			return fmt.Errorf("read org settings: %w", err)
		}
		rows, err := r.q.ListRunKeyRuns(ctx, store.ListRunKeyRunsParams{
			OrgID: w.org.ID, AgentID: w.agent.ID,
			Now:         pgtype.Timestamptz{Time: r.cfg.Now(), Valid: true},
			IdleSeconds: int32(tune.IdleTimeout.Seconds()),
		})
		if err != nil {
			return fmt.Errorf("list the runs that hold a gateway key: %w", err)
		}
		ref := agentRef(w.org, w.agent.ID)
		for i, row := range rows {
			run := execution.UUIDString(row.ID.Bytes)
			k := gateway.Key{ID: row.KeyID.String, Agent: ref, Hash: row.KeyHash.String, Run: run}
			if !row.KeyID.Valid || !row.KeyHash.Valid {
				// The material is not kept: nobody presents the key, the actor's JWT stands for it.
				issued, err := r.gw.IssueKey(ctx, ref)
				if err != nil {
					return fmt.Errorf("issue the gateway key of run %s: %w", run, err)
				}
				if err := r.q.InsertRunGatewayKey(ctx, store.InsertRunGatewayKeyParams{
					OrgID: w.org.ID, KeyID: issued.ID, AgentID: w.agent.ID, RunID: row.ID, KeyHash: issued.Hash,
				}); err != nil {
					return fmt.Errorf("record the gateway key of run %s: %w", run, err)
				}
				k.ID, k.Hash = issued.ID, issued.Hash
				r.keyIssued(issued.ID)
				r.log.Info("issued the gateway key of a run", append(w.logAttrs(), "run", run, "key_id", issued.ID)...)
			}
			keep = append(keep, row.ID)
			w.runKeys = append(w.runKeys, k)
			// The first row is the executing run, when one is starting or running (ListRunKeyRuns).
			if i == 0 && (row.State == store.RunStateStarting || row.State == store.RunStateRunning) {
				w.run = run
			}
		}
	}
	revoked, err := r.q.RevokeRunGatewayKeys(ctx, store.RevokeRunGatewayKeysParams{OrgID: w.org.ID, AgentID: w.agent.ID, Keep: keep})
	if err != nil {
		return fmt.Errorf("revoke the gateway keys of ended runs: %w", err)
	}
	for _, k := range revoked {
		r.log.Info("revoked the gateway key of a run", append(w.logAttrs(), "run", execution.UUIDString(k.RunID.Bytes), "key_id", k.KeyID)...)
	}
	return nil
}
