// SPDX-License-Identifier: Apache-2.0

package reconciler

import (
	"context"
	"fmt"
	"time"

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
//
// It returns an error only when a read fails (the org's idle timeout, the list of runs): without the
// list, the State would leave out the key of a run that holds one. A failed issue of one run's key does
// not stop the pass: the run keeps no key in this pass, its actor is bound to no run, so koinon-agentd
// keeps the run waiting, and the next pass tries again. A failed revocation is retried by the next pass;
// the State leaves the key out already.
func (r *Reconciler) ensureRunKeys(ctx context.Context, w *work) error {
	if !r.runKeysOn() {
		return nil
	}
	now := r.cfg.Now()
	// An empty list, not nil: nil is NULL in SQL, and run_id = ANY(NULL) would keep every key.
	keep := []pgtype.UUID{}
	if w.agent.Status == store.AgentStatusActive {
		idle, err := r.idleTimeout(ctx, w.org.ID)
		if err != nil {
			return err
		}
		rows, err := r.q.ListRunKeyRuns(ctx, store.ListRunKeyRunsParams{
			OrgID: w.org.ID, AgentID: w.agent.ID,
			Now:         pgtype.Timestamptz{Time: now, Valid: true},
			IdleSeconds: int32(idle.Seconds()),
		})
		if err != nil {
			return fmt.Errorf("list the runs that hold a gateway key: %w", err)
		}
		ref := agentRef(w.org, w.agent.ID)
		for i, row := range rows {
			run := execution.UUIDString(row.ID.Bytes)
			// The run stays in keep either way: a run that holds a key keeps it.
			keep = append(keep, row.ID)
			k, ok := gateway.Key{ID: row.KeyID.String, Agent: ref, Hash: row.KeyHash.String, Run: run}, row.KeyID.Valid && row.KeyHash.Valid
			if !ok {
				k, ok = r.issueRunKey(ctx, w, ref, row.ID, now)
			}
			if !ok {
				continue
			}
			w.runKeys = append(w.runKeys, k)
			// The first row is the executing run, when one is starting or running (ListRunKeyRuns). Only a run
			// whose key the State holds gets the actor.
			if i == 0 && (row.State == store.RunStateStarting || row.State == store.RunStateRunning) {
				w.run = run
			}
		}
	}
	revoked, err := r.q.RevokeRunGatewayKeys(ctx, store.RevokeRunGatewayKeysParams{
		OrgID: w.org.ID, AgentID: w.agent.ID, Keep: keep, Now: pgtype.Timestamptz{Time: now, Valid: true},
	})
	if err != nil {
		r.log.Warn("could not revoke the gateway keys of ended runs; the next pass tries again", append(w.logAttrs(), "error", err)...)
		return nil
	}
	for _, k := range revoked {
		r.log.Info("revoked the gateway key of a run", append(w.logAttrs(), "run", execution.UUIDString(k.RunID.Bytes), "key_id", k.KeyID)...)
	}
	return nil
}

// issueRunKey issues and records a key for run, issued at now (the pass's clock, which also stamps
// revoked_at). The material is not kept: nobody presents the key, the actor's JWT stands for it. On a
// failure it logs why and reports false.
func (r *Reconciler) issueRunKey(ctx context.Context, w *work, ref gateway.AgentRef, run pgtype.UUID, now time.Time) (gateway.Key, bool) {
	id := execution.UUIDString(run.Bytes)
	issued, err := r.gw.IssueKey(ctx, ref)
	if err == nil {
		err = r.q.InsertRunGatewayKey(ctx, store.InsertRunGatewayKeyParams{
			OrgID: w.org.ID, KeyID: issued.ID, AgentID: w.agent.ID, RunID: run, KeyHash: issued.Hash,
			Now: pgtype.Timestamptz{Time: now, Valid: true},
		})
	}
	if err != nil {
		r.log.Warn("could not issue the gateway key of a run; the run waits for the next pass", append(w.logAttrs(), "run", id, "error", err)...)
		return gateway.Key{}, false
	}
	// No keyIssued: that pending mark feeds keyGate, which gates the agent's own key only. A run waits for
	// its key through gateway_agent_forge.run_id instead (agentd waitForge).
	r.log.Info("issued the gateway key of a run", append(w.logAttrs(), "run", id, "key_id", issued.ID)...)
	return gateway.Key{ID: issued.ID, Agent: ref, Hash: issued.Hash, Run: id}, true
}

// idleTimeout is the org's idle timeout, read once per pass.
func (r *Reconciler) idleTimeout(ctx context.Context, org pgtype.UUID) (time.Duration, error) {
	r.passMu.Lock()
	d, ok := r.idleTimeouts[org.Bytes]
	r.passMu.Unlock()
	if ok {
		return d, nil
	}
	tune, err := orgsettings.Get(ctx, r.q, org, orgsettings.Settings{IdleTimeout: r.cfg.IdleTimeout, ParkWarm: r.cfg.ParkWarm})
	if err != nil {
		return 0, fmt.Errorf("read org settings: %w", err)
	}
	r.passMu.Lock()
	if r.idleTimeouts != nil {
		r.idleTimeouts[org.Bytes] = tune.IdleTimeout
	}
	r.passMu.Unlock()
	return tune.IdleTimeout, nil
}
