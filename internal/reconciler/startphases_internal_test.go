// SPDX-License-Identifier: Apache-2.0

package reconciler

import (
	"strconv"
	"testing"
	"time"
)

// A model_served phase begins for each stored revision; an ack of a newer revision covers the older ones, so
// the phases of superseded revisions must not stay open and fill the map (#1610).
func TestBeginLatestDropsSupersededPhases(t *testing.T) {
	var p startPhases
	t0 := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	p.begin(t0, phaseKeyAcked, "agent-1")
	for rev := 1; rev <= 10*maxOpenPhases; rev++ {
		p.beginLatest(t0.Add(time.Duration(rev)*time.Millisecond), phaseModelServed, strconv.Itoa(rev))
	}
	if n := len(p.began); n != 2 {
		t.Fatalf("open phases = %d, want 2 (the newest model_served and the other phase)", n)
	}
	if _, ok := p.end(t0, phaseModelServed, "1"); ok {
		t.Fatal("the phase of a superseded revision is still open")
	}
	last := strconv.Itoa(10 * maxOpenPhases)
	if d, ok := p.end(t0.Add(time.Duration(10*maxOpenPhases+5)*time.Millisecond), phaseModelServed, last); !ok || d != 5*time.Millisecond {
		t.Fatalf("newest phase = %v, %v; want 5ms, true", d, ok)
	}
	if _, ok := p.end(t0.Add(time.Second), phaseKeyAcked, "agent-1"); !ok {
		t.Fatal("a phase of another name was dropped")
	}
	// begin again for the same id keeps its start.
	p.beginLatest(t0, phaseModelServed, "x")
	p.beginLatest(t0.Add(time.Second), phaseModelServed, "x")
	if d, ok := p.end(t0.Add(2*time.Second), phaseModelServed, "x"); !ok || d != 2*time.Second {
		t.Fatalf("repeated begin = %v, %v; want 2s, true", d, ok)
	}
}
