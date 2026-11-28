// SPDX-License-Identifier: Apache-2.0

package reconciler

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stateracloud/koinon/internal/catalog"
	"github.com/stateracloud/koinon/internal/db/store"
)

// A long cause is cut to forgeFailureMax bytes on a rune boundary, so Postgres accepts the text.
func TestForgeFailureCutsOnARuneBoundary(t *testing.T) {
	short := forgeFailure("mint the code-host token: suspended")
	if short != "koinon-reconciler has no forge credential for the agent: mint the code-host token: suspended" {
		t.Fatalf("a short cause changed: %q", short)
	}
	// A three-byte rune that crosses the limit at every offset.
	for pad := range 3 {
		got := forgeFailure(strings.Repeat("x", pad) + strings.Repeat("€", forgeFailureMax))
		if len(got) > forgeFailureMax {
			t.Fatalf("pad %d: %d bytes, more than %d", pad, len(got), forgeFailureMax)
		}
		if !utf8.ValidString(got) {
			t.Fatalf("pad %d: the cut text is not valid UTF-8", pad)
		}
		if len(got) < forgeFailureMax-utf8.UTFMax {
			t.Fatalf("pad %d: %d bytes, cut more than one rune", pad, len(got))
		}
	}
}

// A DNS lookup that did not answer (#1552) leaves a waiting row, so koinon-agentd waits; a refused URL
// leaves a failure row, so it fails the run at once.
func TestForgeWantTemporaryCauseWaits(t *testing.T) {
	r := &Reconciler{}
	w := func(err error) *work {
		w := &work{forgeExpects: true, forgeErr: err}
		w.agent.Status = store.AgentStatusActive
		return w
	}
	temp := fmt.Errorf("github grant: %w", &catalog.TemporaryError{Msg: "lookup timed out", Err: errors.New("i/o timeout")})
	row, ok := r.forgeWant(w(temp))
	if !ok || row.failure != "" || row.rev != 0 {
		t.Fatalf("a temporary cause must leave a waiting row, got %+v ok=%v", row, ok)
	}
	row, ok = r.forgeWant(w(errors.New("github grant: the url's host is a short name")))
	if !ok || row.failure == "" {
		t.Fatalf("a refused URL must leave a failure row, got %+v ok=%v", row, ok)
	}
}
