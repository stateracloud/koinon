// SPDX-License-Identifier: Apache-2.0

package reconciler

// The home of a sandbox that went away outside Koinon (issue #1991; ADR 0032 HC1, ADR 0051 amendment A6).
//
// Koinon deletes a sandbox only after the restore of the next one is set: by its home gate
// (checkpoint.go), the archive (archive.go), the crash path (crash.go) or, for a row of another install,
// RehomeAgentSandbox. A sandbox can also go away outside Koinon: the Substrate database is lost, or
// Substrate is installed again. The reconciler then gets ErrNotFound for the sandbox and makes a new one.
// Before the create, goneHome applies these rules:
//
//   - Checkpoints off, or an ephemeral agent: nothing. The new sandbox starts empty, as before.
//   - A restore is owed (restore_checkpoint_id is set): nothing. koinon-agentd clears the pointer when a
//     restore is done (ClearSandboxRestore), so a set pointer is a restore that no sandbox did yet.
//   - No sandbox was observed (sandbox_id is NULL): nothing. That is a new row, a row that
//     RehomeAgentSandbox moved, or a gone sandbox whose loss an earlier pass noted.
//   - The pointer is set only for a checkpoint of the current home generation. The new sandbox keeps the
//     home generation, and the first run restores the home before the harness starts.
//     A checkpoint whose snapshot is missing is failed, not complete. The restore-only mode
//     (CheckpointsReadOnly) restores too: a restore only reads.
//   - The home was written after the content time of that checkpoint: the restore goes on, and the audit
//     event agent.sandbox_gone_restore_older says which work is lost. The content time is the checkpoint's
//     started_at (requested_at when a copied row has none), not finished_at: a write between the two can be
//     missing from it (checkpointWins in crash.go). The last write is home_dirtied_at, or the time of the
//     decision while a run of the agent is running: its harness writes the home all the time, and
//     home_dirtied_at holds only the start of the run.
//   - Otherwise the new sandbox starts empty with a new home generation. When a harness wrote the home of
//     the gone sandbox, the audit event agent.sandbox_gone_home_empty says so.
//
// The decision reads the row under a lock (LockAgentSandbox), in one transaction with the write and the
// event. A run that enters or leaves running waits for it, so the clock read is the clock written. The
// write (NoteSandboxGone) clears the ID of the gone sandbox. A create that fails or waits for a worker runs
// this again on the next pass; that pass finds the pointer or no sandbox ID, and writes nothing. A row that
// names another sandbox than the gone one is an error: the pass does not create, and the next pass decides
// again.

import (
	"context"
	"fmt"
	"time"

	"github.com/stateracloud/koinon/internal/audit"
	"github.com/stateracloud/koinon/internal/db/store"
)

// The audit actions of a sandbox that went away outside Koinon.
const (
	actionGoneRestoreOlder = "agent.sandbox_gone_restore_older"
	actionGoneHomeEmpty    = "agent.sandbox_gone_home_empty"
)

// goneHome points the restore of the new sandbox at a checkpoint of the current home generation, for a
// sandbox that went away outside Koinon, and audits a loss of the home. running says that a run of the
// agent is running: its harness ran in the gone sandbox. See the top of this file.
func (r *Reconciler) goneHome(ctx context.Context, w *work, running bool) error {
	if !r.checkpointsOn(w) {
		return nil
	}
	var (
		row    store.AgentSandbox
		noted  bool
		action string
		cp     store.HomeCheckpoint
		ok     bool
		old    string
	)
	if _, err := audit.InTx(ctx, r.db, func(q *store.Queries, b audit.Batch) error {
		cur, err := q.LockAgentSandbox(ctx, store.LockAgentSandboxParams{OrgID: w.org.ID, AgentID: w.agent.ID})
		if err != nil {
			return fmt.Errorf("lock the sandbox row: %w", err)
		}
		if cur.RestoreCheckpointID.Valid || !cur.SandboxID.Valid {
			return nil // a restore is owed, or no sandbox was observed
		}
		if cur.SandboxID != w.sb.SandboxID {
			return fmt.Errorf("the sandbox row names sandbox %q, not the gone sandbox %q; the next pass decides again",
				cur.SandboxID.String, w.sb.SandboxID.String)
		}
		old = cur.SandboxID.String
		if cp, ok, err = restorableCheckpoint(ctx, q, w, cur); err != nil {
			return err
		}
		written := homeDirtiedSince(cur)
		if running {
			now, err := q.DatabaseClock(ctx)
			if err != nil {
				return fmt.Errorf("read the database clock: %w", err)
			}
			written = now.Time
		}
		if !ok && written.IsZero() {
			return nil // no checkpoint, and no harness wrote the home: nothing is lost
		}
		var after map[string]any
		action, after = goneEvent(cur, cp, ok, written)
		params := store.NoteSandboxGoneParams{OrgID: w.org.ID, AgentID: w.agent.ID, SandboxID: old}
		if ok {
			params.CheckpointID = cp.ID
		}
		if row, err = q.NoteSandboxGone(ctx, params); err != nil {
			return fmt.Errorf("note the home of the gone sandbox: %w", err) // the row is locked: no row is a bug
		}
		noted = true
		if action != "" {
			b.Org(audit.Event{
				Org: w.org.ID, Actor: audit.System("koinon-reconciler:sandbox-repair"), Action: action, TargetKind: "agent", TargetID: w.agent.ID.String(),
				After: after,
			})
		}
		return nil
	}); err != nil {
		return err
	}
	if !noted {
		return nil
	}
	w.sb = row
	switch {
	case action == actionGoneRestoreOlder:
		r.log.Warn("the sandbox went away; the new sandbox restores an older home", append(w.logAttrs(), "checkpoint", cp.ID.String(), "sandbox_gone", old)...)
	case ok:
		r.log.Info("the sandbox went away; the new sandbox restores the home", append(w.logAttrs(), "checkpoint", cp.ID.String(), "sandbox_gone", old)...)
	default:
		r.log.Warn("the sandbox went away; the new sandbox starts with an empty home", append(w.logAttrs(), "sandbox_gone", old)...)
	}
	return nil
}

// goneEvent is the audit action and summary of the loss of a home, or no action when the checkpoint holds the
// last write. written is the time of the last write, zero when none is known.
func goneEvent(sb store.AgentSandbox, cp store.HomeCheckpoint, ok bool, written time.Time) (string, map[string]any) {
	after := map[string]any{"home_generation": sb.HomeGeneration.String}
	if sb.SandboxID.String != "" {
		after["sandbox"] = sb.SandboxID.String
	}
	writtenAt := written.UTC().Format(time.RFC3339)
	if !written.IsZero() {
		after["home_written_at"] = writtenAt
	}
	if !ok {
		after["note"] = "the sandbox is gone and the home has no checkpoint of the current home generation; the new sandbox starts with an empty home"
		return actionGoneHomeEmpty, after
	}
	taken := contentTime(cp)
	if !written.After(taken) {
		return "", nil
	}
	takenAt := taken.UTC().Format(time.RFC3339)
	after["checkpoint"], after["checkpoint_at"] = cp.ID.String(), takenAt
	after["note"] = "the sandbox is gone; the new sandbox restores the checkpoint of the home (" +
		takenAt + "), and the home was written after it (" + writtenAt + "): that work is lost"
	return actionGoneRestoreOlder, after
}

// restorableCheckpoint is the checkpoint the new sandbox restores. The pointer is set only for a checkpoint of
// the current home generation; ok is false otherwise.
func restorableCheckpoint(ctx context.Context, q *store.Queries, w *work, sb store.AgentSandbox) (store.HomeCheckpoint, bool, error) {
	if sb.HomeGeneration.String == "" {
		return store.HomeCheckpoint{}, false, nil
	}
	cps, err := q.ListCompleteHomeCheckpoints(ctx, store.ListCompleteHomeCheckpointsParams{OrgID: w.org.ID, AgentID: w.agent.ID, MaxRows: 1})
	if err != nil {
		return store.HomeCheckpoint{}, false, fmt.Errorf("read the home checkpoint: %w", err)
	}
	if len(cps) == 0 || cps[0].Generation != sb.HomeGeneration.String {
		return store.HomeCheckpoint{}, false, nil
	}
	return cps[0], true, nil
}

// contentTime is the time of a checkpoint's content: its started_at, or requested_at when a copied row has none.
func contentTime(cp store.HomeCheckpoint) time.Time {
	t := cp.RequestedAt
	if cp.StartedAt.Valid {
		t = cp.StartedAt
	}
	return t.Time
}
