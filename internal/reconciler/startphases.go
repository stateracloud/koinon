// SPDX-License-Identifier: Apache-2.0

package reconciler

import (
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
)

// Start phases of an agent that wait for koinon-gateway (the phase table of ADR 0132). Each one is logged once,
// when it ends, with how long it took, so a slow start shows which phase waited (#1610).
const (
	phaseKeyAcked     = "key_acked"     // the agent's key is held back until every served copy acked the revision that holds it
	phaseModelServed  = "model_served"  // a stored State revision until every served copy acked it (models, provider key files)
	phaseForgeServed  = "forge_served"  // the forge credential of an agent until every served copy acked its revision
	phaseKeyIssued    = "key_issued"    // from the create of the agent to its gateway key issued (the key file write)
	phaseWakePass     = "wake_pass"     // from a NOTIFY that wakes the loop to the start of the pass that answers it
	phaseSandboxReady = "sandbox_ready" // from the create of the sandbox to the first pass that sees it Ready
)

// maxOpenPhases bounds the phases that began and never ended (an agent that left, a revision that no copy acks).
const maxOpenPhases = 4096

// startPhases times the phases of the agent start. begin is idempotent: the first call of a phase for an id
// sets its start. It is safe for concurrent use.
type startPhases struct {
	mu    sync.Mutex
	began map[string]time.Time
}

func (p *startPhases) begin(at time.Time, phase, id string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	k := phase + "\x00" + id
	if _, ok := p.began[k]; ok {
		return
	}
	if p.began == nil || len(p.began) >= maxOpenPhases {
		p.began = map[string]time.Time{}
	}
	p.began[k] = at
}

// beginLatest begins phase for id and drops every other open id of the same phase: the phase has one open
// instance at a time. model_served is begun for each stored revision, and an ack of a newer revision covers
// the older ones, so the phase of a superseded revision would never end and would fill the map.
func (p *startPhases) beginLatest(at time.Time, phase, id string) {
	p.mu.Lock()
	prefix := phase + "\x00"
	keep := prefix + id
	for k := range p.began {
		if k != keep && strings.HasPrefix(k, prefix) {
			delete(p.began, k)
		}
	}
	p.mu.Unlock()
	p.begin(at, phase, id)
}

// end returns how long the phase ran and true when it began; the phase is closed.
func (p *startPhases) end(at time.Time, phase, id string) (time.Duration, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	k := phase + "\x00" + id
	t, ok := p.began[k]
	if !ok {
		return 0, false
	}
	delete(p.began, k)
	return at.Sub(t), true
}

// phaseBegin starts the clock of a phase for id.
func (r *Reconciler) phaseBegin(phase, id string) { r.phases.begin(r.cfg.Now(), phase, id) }

// phaseBeginLatest starts the clock of a phase for id and drops the open instances of that phase for other
// ids (beginLatest).
func (r *Reconciler) phaseBeginLatest(phase, id string) { r.phases.beginLatest(r.cfg.Now(), phase, id) }

// phaseEnd logs the phase of id when it began: `ms` is the phase duration and, when created is set (the create
// time of the agent), `since_create_ms` is the time from that create to now, so a slow start can be read as one
// timeline (#1610). attrs name the agent or revision.
func (r *Reconciler) phaseEnd(phase, id string, created pgtype.Timestamptz, attrs ...any) {
	now := r.cfg.Now()
	d, ok := r.phases.end(now, phase, id)
	if !ok {
		return
	}
	kv := []any{"phase", phase, "ms", phaseMs(d)}
	if created.Valid {
		kv = append(kv, "since_create_ms", phaseMs(now.Sub(created.Time)))
	}
	r.log.Info("agent start phase", append(kv, attrs...)...)
}

// phasePoint logs a phase that is one moment: ms is the time from since (the create time of the agent) to now.
func (r *Reconciler) phasePoint(phase string, since pgtype.Timestamptz, attrs ...any) {
	if !since.Valid {
		return
	}
	ms := phaseMs(r.cfg.Now().Sub(since.Time))
	r.log.Info("agent start phase", append([]any{"phase", phase, "ms", ms, "since_create_ms", ms}, attrs...)...)
}

// phaseMs is d in whole milliseconds, and 0 for a negative d. A start time from the database clock (the create
// time of the agent) and an end time from the reconciler's clock give a negative d when the database clock is
// ahead (#1763): the phase took no measurable time.
func phaseMs(d time.Duration) int64 { return max(d.Milliseconds(), 0) }

// keyPhaseAttrs are the log attributes of the key_acked line: the agent and the State revision that holds its key.
func (r *Reconciler) keyPhaseAttrs(w *work) []any {
	attrs := w.logAttrs()
	if rev, ok := r.keyRev(w.key.ID); ok {
		attrs = append(attrs, "revision", rev)
	}
	return attrs
}
