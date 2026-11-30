// SPDX-License-Identifier: Apache-2.0

package reconciler

import (
	"github.com/stateracloud/koinon/internal/db/store"
)

// AtespaceRecreatedReason is the reason recorded on the sandboxes of an org whose atespace the reconciler found
// with a new UID under its recorded name: the atespace was deleted and made again, so its actors are gone (ADR 0128
// amendment, issue #1548). The reconciler goes on and makes the sandboxes again. The reason stays on a sandbox
// until it is ready again, or until a later state has a reason of its own.
const AtespaceRecreatedReason = "AtespaceRecreated"

// recreatedReason returns the reason recordRow stores: AtespaceRecreatedReason for a sandbox of an org whose
// atespace was made again, while the sandbox has no other reason and is not ready, else reason as given.
func (r *Reconciler) recreatedReason(w *work, state store.SandboxState, reason string) string {
	if reason != "" || state == store.SandboxStateReady {
		return reason
	}
	if w.sb.Reason == AtespaceRecreatedReason {
		return AtespaceRecreatedReason
	}
	r.passMu.Lock()
	defer r.passMu.Unlock()
	if r.recreated[w.org.ID.Bytes] {
		return AtespaceRecreatedReason
	}
	return reason
}
