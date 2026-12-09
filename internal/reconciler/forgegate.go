// SPDX-License-Identifier: Apache-2.0

package reconciler

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/stateracloud/koinon/internal/catalog"
	"github.com/stateracloud/koinon/internal/db/store"
	"github.com/stateracloud/koinon/internal/execution"
	"github.com/stateracloud/koinon/internal/gateway"
	"github.com/stateracloud/koinon/internal/gateway/route"
	"github.com/stateracloud/koinon/internal/gateway/staterev"
	gwv1 "github.com/stateracloud/koinon/internal/gen/koinon/gateway/v1alpha1"
	"github.com/stateracloud/koinon/internal/reconciler/gatewayplan"
)

// The forge gate (#1086 part C2), and on Agent Substrate the actor gate (issue #1489). An agent with a
// forge read grant clones through koinon-gateway's egress listener, and the gateway attaches the agent's sealed code-host token there. The State
// names the sealed envelope (org ID, ID, hash); the gateway fetches it from koinon-api, checks the hash, opens
// it, and acks the revision only then (slice 1d of #1610). Until every live copy acked the revision, a clone
// fails with 503 credential_unavailable. So the reconciler records, per agent, the revision that serves the
// credential, and koinon-agentd starts the harness only when every live copy acked it (agentd waitForge) and
// no copy reports a fault for the credential (forgeFaults). The sandbox work does not wait.

// forgeFailureMax bounds the stored cause. The cause is an error of the reconciler, never a token.
const forgeFailureMax = 1000

// forgeRow is what gateway_agent_forge holds for one agent.
type forgeRow struct {
	// rev is the first State revision that holds the credential; 0 while no stored revision holds it.
	rev     int64
	failure string
	served  bool
	// run is the run that rev binds the agent's actor to (ADR 0073 decision 7), "" for none.
	run string
}

// noteForge records, for each forge credential that revision rev holds, the first revision that held
// it. A credential the map already has keeps its earlier revision; a credential rev does not hold is
// dropped, so when it comes back (a new grant, after its file settled) it waits for a new revision.
// After a start the first revision seen counts: an agent waits once for the copies to ack it.
func (r *Reconciler) noteForge(creds []route.Credential, rev int64) {
	r.keyRevMu.Lock()
	defer r.keyRevMu.Unlock()
	next := make(map[string]int64, len(creds))
	for _, c := range creds {
		k := forgeRevKey(c.Name, c.Hash)
		if old, ok := r.forgeRevs[k]; ok && old <= rev {
			next[k] = old
		} else {
			next[k] = rev
		}
	}
	r.forgeRevs = next
}

// forgeRevKey keys forgeRevs by name and hash: a new seal of the same name is a new envelope, so it waits
// for the first revision that names it, not for the revision of the older seal.
func forgeRevKey(name, hash string) string { return name + "\x00" + hash }

// forgeFailure is the stored cause: at most forgeFailureMax bytes, cut on a rune boundary, so the text
// stays valid UTF-8 for Postgres.
func forgeFailure(cause string) string {
	msg := "koinon-reconciler has no forge credential for the agent: " + cause
	if len(msg) <= forgeFailureMax {
		return msg
	}
	return strings.ToValidUTF8(msg[:forgeFailureMax], "")
}

// forgeRef is the name of the sealed envelope of an agent's forge credential.
func forgeRef(c *gatewayplan.ForgeCredential) gateway.SealedRef {
	return gateway.SealedRef{OrgID: c.OrgID, ID: c.ID, Hash: c.Hash}
}

// forgeFaultCause is the text of a final fault: the fixed reason and nothing of the envelope.
func forgeFaultCause(reason gateway.FaultReason) string {
	return "koinon-gateway cannot use the sealed credential (" + string(reason) + ") although it was sealed again once"
}

// forgeFaults reads the credential faults that the serving koinon-gateway copies report for the forge
// credential of each agent (ADR 0132 decision 6, rule 1) and acts on them:
//
//   - a transient fault (fetch_unavailable, not_found, unknown_key) keeps the credential "not served": the
//     copies try again and report again when it clears;
//   - a permanent fault (hash_mismatch, open_failed, format) seals the token again once, with a new hash, and
//     the first revision that names the new envelope is the one the run waits for;
//   - a permanent fault that comes back for the new seal is final: forgeWant gives the row its failure.
//
// It returns the agents whose credential has a fault of any kind, so recordForge does not mark them served.
// When the faults cannot be read, every agent in refs is marked faulty (not served) and the next pass reads
// again.
func (r *Reconciler) forgeFaults(ctx context.Context, gate *keyGate, refs map[agentKey]*gatewayplan.ForgeCredential) map[agentKey]bool {
	faulty := map[agentKey]bool{}
	if len(refs) == 0 || gate == nil || gate.liveErr != nil || len(gate.live) == 0 {
		return faulty
	}
	lists, err := staterev.CopyFaults(ctx, r.pool, gwv1.Half_HALF_MCP, gate.live)
	if err != nil {
		r.log.Warn("reading the gateway credential faults failed; the forge credentials that wait for koinon-gateway keep waiting", "err", err)
		// A copy acks a revision also when it holds a fault, so the ack alone does not show that it holds the
		// envelope: with no fault list, every credential stays not served.
		for k := range refs {
			faulty[k] = true
		}
		return faulty
	}
	reseal := false
	for k, c := range refs {
		ref := forgeRef(c)
		for _, hf := range lists {
			for _, f := range hf.Faults {
				if f.ID != ref.ID || f.Hash != ref.Hash {
					continue // a fault of an older seal does not block this one
				}
				faulty[k] = true
				if !f.Reason.Permanent() {
					continue
				}
				if r.forgeFault(k, ref, f.Reason) {
					continue // final: forgeWant gives the row its failure on this and the next passes
				}
				// Sealed again on the next pass. The new envelope has a new hash, so the run waits for the
				// first revision that names it, not for the one that named the faulty envelope.
				r.keyRevMu.Lock()
				delete(r.forgeRevs, forgeRevKey(c.Name, ref.Hash))
				r.keyRevMu.Unlock()
				reseal = true
			}
		}
	}
	if reseal {
		notifySelf(r.pool, r.log)
	}
	return faulty
}

// forgeRev is the first stored revision that holds the forge credential name, if one does.
func (r *Reconciler) forgeRev(name, hash string) (int64, bool) {
	r.keyRevMu.Lock()
	defer r.keyRevMu.Unlock()
	rev, ok := r.forgeRevs[forgeRevKey(name, hash)]
	return rev, ok
}

// forgeWant is what the active agent w expects of its forge credential and, on a backend that names
// actors, of its actor; false when it expects neither. The forge rule is agentEgress's (forgeExpects):
// the install has the egress listener and the agent has a forge read grant (codehost.Registry.ReadGrant,
// which koinon-agentd reads too). An agent that expects a credential and has none gets its cause.
//
// On a backend that names actors (Agent Substrate) every active agent gets a row, also without a forge
// grant (issue #1489): koinon-gateway checks the actor JWT on the model, MCP and egress listeners, and
// knows an actor only from the State revision that carries it. So the row waits for the later of the
// credential's and the actor's revisions, and koinon-agentd starts the harness only when every live copy
// acked it (agentd waitForge). The wait goes through the State stream and the database: no kubelet volume
// sync is on its path.
func (r *Reconciler) forgeWant(w *work) (forgeRow, bool) {
	_, names := execution.ActorNamerOf(r.backend)
	if w.agent.Status != store.AgentStatusActive || !w.forgeExpects && !names {
		return forgeRow{}, false
	}
	if r.blockedAsPlanned(w) {
		// The State carries no forge binding and no actor for a row this install may not run (issue #1548): the
		// row stays unserved and koinon-agentd waits, as for a sandbox that is not made yet. No failure row: the
		// credential is not broken, the sandbox is not this install's yet.
		return forgeRow{}, true
	}
	var (
		rev     int64
		failure string
	)
	if w.forgeExpects {
		if catalog.IsTemporary(w.forgeErr) {
			// A DNS lookup did not answer (#1552): the next pass tries again. No failure row, and no
			// revision, so the row stays unserved and koinon-agentd keeps waiting within its serve timeout.
			return forgeRow{}, true
		}
		if w.forgeErr != nil || w.forge == nil {
			cause := "no credential was made"
			if w.forgeErr != nil {
				cause = w.forgeErr.Error()
			}
			failure = forgeFailure(cause)
		} else {
			var ok bool
			if rev, ok = r.forgeRev(w.forge.Name, w.forge.Hash); !ok {
				return forgeRow{}, true
			}
			// A permanent fault that came back after the one seal again is final (ADR 0132 decision 6, rule 1):
			// the run fails at once with the reason of the fault. The failure stays while this seal is current.
			if reason := r.forgeFailureOf(agentKey{w.org.ID, w.agent.ID}, forgeRef(w.forge)); reason != "" {
				failure = forgeFailure(forgeFaultCause(reason))
			}
		}
	}
	if !names {
		return forgeRow{rev: rev, failure: failure}, true
	}
	// The gateway knows a Substrate actor only from the revision that carries it (issues #1386 and #1489):
	// the run waits for the later of the two revisions. A backend that names actors and has no actor for w
	// yet (its sandbox is not made, or it was deleted): the gateway refuses its requests, so the run waits.
	// A credential failure keeps the actor revision in its row: a run pinned to a version without a forge
	// grant ignores the failure and waits only for its actor.
	if w.actor == nil {
		return forgeRow{failure: failure}, true
	}
	// The actor is bound to the run that is executing, and the row names that run: koinon-agentd starts the
	// harness of a run only on a served row that names it, so the run's first request uses its own key.
	arev, ok := r.actorRev(*w.actor)
	if !ok {
		return forgeRow{failure: failure}, true
	}
	return forgeRow{rev: max(rev, arev), failure: failure, run: w.actor.Run}, true
}

// recordForge writes what each agent of the pass expects of its forge credential (gateway_agent_forge)
// and marks the rows whose revision every live koinon-gateway copy acked. A row whose revision is not
// acked yet stays unserved: the pass does not wait, and the ack wakes the loop, so the next pass marks
// it (an ack of a later revision counts). An agent that no longer expects a credential loses its row.
// Only changes go to the database.
func (r *Reconciler) recordForge(ctx context.Context, items []*work) error {
	first := r.forgeRows == nil
	if first {
		r.forgeRows = map[agentKey]forgeRow{}
	}
	want := map[agentKey]forgeRow{}
	drop := map[pgtype.UUID][]pgtype.UUID{}
	var maxRev int64
	refs := map[agentKey]*gatewayplan.ForgeCredential{}
	for _, w := range items {
		k := agentKey{w.org.ID, w.agent.ID}
		if w.forge != nil && w.agent.Status == store.AgentStatusActive {
			refs[k] = w.forge
		}
		row, ok := r.forgeWant(w)
		if !ok {
			if _, had := r.forgeRows[k]; had || first {
				drop[w.org.ID] = append(drop[w.org.ID], w.agent.ID)
			}
			continue
		}
		if old, had := r.forgeRows[k]; had && old.rev == row.rev && old.failure == row.failure && old.run == row.run {
			row.served = old.served
		}
		if row.rev > 0 && !row.served {
			maxRev = max(maxRev, row.rev)
		}
		want[k] = row
	}
	created := make(map[agentKey]pgtype.Timestamptz, len(items))
	for _, w := range items {
		created[agentKey{w.org.ID, w.agent.ID}] = w.agent.CreatedAt
	}
	var gate *keyGate
	if maxRev > 0 || len(refs) > 0 {
		gate = r.newKeyGate(ctx, nil)
	}
	// The acks first, then the faults. A copy stores its fault list and its ack in one Report transaction, the
	// list first, and its list describes the revision it acks (stateclient). So a fault read after an ack sees
	// at least the list of the Report that stored the ack: a credential that the acking copy reported as faulty
	// is never marked served. Read the other way round, a Report that commits between the two reads would add
	// the ack and hide its fault.
	acked := map[agentKey]bool{}
	for k, row := range want {
		if row.rev > 0 && !row.served {
			r.phaseBegin(phaseForgeServed, k.agent.String())
			acked[k] = gate.actorAckedRev(ctx, row.rev)
		}
	}
	if r.forgeReadHook != nil {
		r.forgeReadHook()
	}
	faulty := r.forgeFaults(ctx, gate, refs)
	var errs []error
	for k, row := range want {
		if row.rev > 0 && !row.served {
			id := k.agent.String()
			// Served: every serving copy acked the revision and none reports a fault for the credential.
			row.served = acked[k] && !faulty[k]
			if row.served {
				r.phaseEnd(phaseForgeServed, id, created[k], "agent", id, "revision", row.rev)
			}
		}
		old, had := r.forgeRows[k]
		if !had || old.rev != row.rev || old.failure != row.failure || old.run != row.run {
			if err := r.q.SetGatewayAgentForge(ctx, store.SetGatewayAgentForgeParams{
				OrgID: k.org, AgentID: k.agent, StateRevision: pgtype.Int8{Int64: row.rev, Valid: row.rev > 0}, Failure: row.failure,
				RunID: runUUID(row.run),
			}); err != nil {
				errs = append(errs, err)
				delete(r.forgeRows, k)
				continue
			}
			old = forgeRow{rev: row.rev, failure: row.failure, run: row.run}
		}
		if row.served && !old.served {
			if err := r.q.MarkGatewayAgentForgeServed(ctx, store.MarkGatewayAgentForgeServedParams{
				OrgID: k.org, AgentID: k.agent, StateRevision: pgtype.Int8{Int64: row.rev, Valid: true},
			}); err != nil {
				errs = append(errs, err)
				row.served = false
			}
		}
		r.forgeRows[k] = row
	}
	for org, ids := range drop {
		if err := r.q.DeleteGatewayAgentForge(ctx, store.DeleteGatewayAgentForgeParams{OrgID: org, AgentIds: ids}); err != nil {
			errs = append(errs, err)
			continue
		}
		for _, id := range ids {
			delete(r.forgeRows, agentKey{org, id})
		}
	}
	// The rows of agents that left the pass stay in the database (an agent whose prepare failed keeps
	// what it had); the next pass that has them writes them again if they changed.
	live := make(map[agentKey]bool, len(items))
	for _, w := range items {
		live[agentKey{w.org.ID, w.agent.ID}] = true
	}
	for k := range r.forgeRows {
		if !live[k] {
			delete(r.forgeRows, k)
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("reconciler: record the forge credential state: %w", errors.Join(errs...))
	}
	return nil
}

// runUUID is the run ID of a forge row, NULL for none.
func runUUID(run string) pgtype.UUID {
	var id pgtype.UUID
	if run == "" || id.Scan(run) != nil {
		return pgtype.UUID{}
	}
	return id
}
