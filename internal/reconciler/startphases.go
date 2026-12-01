// SPDX-License-Identifier: Apache-2.0

package reconciler

import (
	"sync"
	"time"
)

// Start phases of an agent that wait for koinon-gateway (the phase table of ADR 0132). Each one is logged once,
// when it ends, with how long it took, so a slow start shows which phase waited (#1610).
const (
	phaseKeyAcked    = "key_acked"    // the agent's key is held back until every served copy acked the revision that holds it
	phaseModelServed = "model_served" // a stored State revision until every served copy acked it (models, provider key files)
	phaseForgeServed = "forge_served" // the forge credential of an agent until every served copy acked its revision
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

// phaseEnd logs the phase of id with its duration, when it began. attrs name the agent or revision.
func (r *Reconciler) phaseEnd(phase, id string, attrs ...any) {
	if d, ok := r.phases.end(r.cfg.Now(), phase, id); ok {
		r.log.Info("agent start phase", append([]any{"phase", phase, "duration", d.Round(time.Millisecond)}, attrs...)...)
	}
}
