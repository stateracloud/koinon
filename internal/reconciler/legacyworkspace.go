// SPDX-License-Identifier: Apache-2.0

package reconciler

import (
	"context"
	"errors"
	"time"

	"github.com/stateracloud/koinon/internal/db/store"
	"github.com/stateracloud/koinon/internal/execution"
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
	r.wsMu.Lock()
	defer r.wsMu.Unlock()
	if r.recreated[w.org.ID.Bytes] {
		return AtespaceRecreatedReason
	}
	return reason
}

// legacyCleanupTimeout bounds one clean-up call, so a slow provisioner does not hold the pass.
const legacyCleanupTimeout = 30 * time.Second

// The results of a legacy atespace clean-up, the label values of [Metrics.LegacyAtespaceCleanups].
const (
	legacyResultCleaned   = "cleaned"
	legacyResultNotProven = "not_proven"
	legacyResultForeign   = "foreign"
	legacyResultError     = "error"
)

var legacyResults = []string{legacyResultCleaned, legacyResultNotProven, legacyResultForeign, legacyResultError}

// cleanupLegacyWorkspace removes the org's atespace of the form from before issue #1548 ("kw-" and 16 hex, the name
// [execution.WorkspaceName] gives) once no row of the org uses it any more. The driver sends the clean-up to the
// provisioner, which deletes only when the atespace's access policy names this install (ADR 0128 amendment): a
// database restored next to the live install derives the same legacy name, and its provisioner finds the live
// install's principals in the policy and deletes nothing. Each call is one step (actors, then tags, then templates,
// then the atespace); the pass calls again until the atespace is gone. An atespace that is not proven to be this
// install's is left as it is, and the reason is logged and counted once per process.
func (r *Reconciler) cleanupLegacyWorkspace(ctx context.Context, org store.ListOrgsToReconcileRow) {
	if r.cfg.InstallOwner == "" {
		return
	}
	c := execution.LegacyWorkspaceCleanerOf(r.backend)
	if c == nil {
		return
	}
	r.wsMu.Lock()
	done := r.legacyDone[org.ID.Bytes]
	r.wsMu.Unlock()
	if done {
		return
	}
	name := execution.WorkspaceName(org.ID.Bytes)
	cctx, cancel := context.WithTimeout(ctx, legacyCleanupTimeout)
	defer cancel()
	outcome, reason, err := c.CleanupLegacyWorkspace(cctx, name)
	attrs := []any{"org", org.Slug, "atespace", name}
	switch {
	case errors.Is(err, execution.ErrUnsupported):
		// The driver has no provisioner that may delete an atespace: nothing to ask, in this process.
		done = true
	case errors.Is(err, execution.ErrForeign):
		r.m.LegacyAtespaceCleanups.WithLabelValues(legacyResultForeign).Inc()
		r.log.Warn("the legacy atespace of an org belongs to another install; it is left as it is", append(attrs, "err", err)...)
		done = true
	case err != nil:
		// The next pass tries again.
		r.m.LegacyAtespaceCleanups.WithLabelValues(legacyResultError).Inc()
		r.log.Warn("cleaning up the legacy atespace of an org failed; the next pass tries again", append(attrs, "err", err)...)
	case outcome == execution.LegacyGone:
		done = true
	case outcome == execution.LegacyCleaned:
		r.m.LegacyAtespaceCleanups.WithLabelValues(legacyResultCleaned).Inc()
		r.log.Info("deleted the legacy atespace of an org", attrs...)
		done = true
	case outcome == execution.LegacyNotProven:
		r.m.LegacyAtespaceCleanups.WithLabelValues(legacyResultNotProven).Inc()
		r.log.Warn("the legacy atespace of an org is not proven to be this install's; it is left as it is",
			append(attrs, "why", reason)...)
		done = true
	default: // execution.LegacyInProgress
		r.log.Info("cleaning up the legacy atespace of an org", append(attrs, "step", reason)...)
	}
	if done {
		r.wsMu.Lock()
		r.legacyDone[org.ID.Bytes] = true
		r.wsMu.Unlock()
	}
}
