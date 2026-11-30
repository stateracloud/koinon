// SPDX-License-Identifier: Apache-2.0

package reconciler

// The home checkpoint gates (plan item HC1; ADR 0032; practice B3).
//
// koinon-agentd writes the checkpoints; the reconciler only asks for them and waits. A sandbox is
// deleted for a recreation (a changed spec, a stuck or failed sandbox) or an archive only after a
// checkpoint taken since its home was last written is complete. The home is written by a harness,
// so that clock is agent_sandboxes.home_dirtied_at (a run entering or leaving running in this
// sandbox; old issue 329), not the idle clock: a wake or a start does not write the home. A sandbox no
// harness ever ran in (the clock is zero) holds what the newest checkpoint of its home generation
// holds, so it is recreated or archived without a new backup: that checkpoint, if there is one,
// becomes its restore. Otherwise the checkpoint becomes the sandbox's restore (SetSandboxRestore): the next sandbox keeps the home generation, and the first run
// restores the home before the harness starts (agentd). A failed backup blocks the recreation and
// marks the agent unhealthy with the reason, until an admin resumes it. An idle stop is also
// preceded by a checkpoint, but a failed one only delays the stop (stopping keeps the volume).

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/stateracloud/koinon/internal/agentconfig"
	"github.com/stateracloud/koinon/internal/audit"
	"github.com/stateracloud/koinon/internal/checkpoint"
	"github.com/stateracloud/koinon/internal/db/store"
	"github.com/stateracloud/koinon/internal/execution"
)

// DefaultCheckpointStopWait is how long an idle stop waits for its checkpoint.
const DefaultCheckpointStopWait = 5 * time.Minute

// checkpointsOn reports whether the agent's home is checkpointed.
func (r *Reconciler) checkpointsOn(w *work) bool {
	return r.cfg.Checkpoints && !agentconfig.IsEphemeral(w.cfg)
}

// homeDirtiedSince is when the home of the agent's current sandbox was last written: the last time
// a harness in it started or stopped running. Zero: no harness ever ran in this sandbox.
func homeDirtiedSince(sb store.AgentSandbox) time.Time {
	if sb.HomeDirtiedAt.Valid {
		return sb.HomeDirtiedAt.Time
	}
	return time.Time{}
}

// restoreUntouched points the next sandbox's restore at the newest complete checkpoint of the home
// generation, for a sandbox no harness ran in. No checkpoint: nothing to restore, the new sandbox
// starts with the (empty or image) home this one has.
func (r *Reconciler) restoreUntouched(ctx context.Context, w *work) error {
	if w.sb.HomeGeneration.String == "" {
		return nil
	}
	cp, err := r.q.LatestCompleteHomeCheckpointOfGeneration(ctx, store.LatestCompleteHomeCheckpointOfGenerationParams{
		OrgID: w.org.ID, AgentID: w.agent.ID, Generation: w.sb.HomeGeneration.String,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read the newest home checkpoint of the generation: %w", err)
	}
	if _, err := r.q.SetSandboxRestore(ctx, store.SetSandboxRestoreParams{OrgID: w.org.ID, AgentID: w.agent.ID, CheckpointID: cp.ID}); err != nil {
		return fmt.Errorf("record the home restore: %w", err)
	}
	return nil
}

// fresh reports whether a complete checkpoint was finished since the home was last written.
func fresh(cp store.HomeCheckpoint, since time.Time) bool {
	return cp.Status == store.CheckpointStatusComplete && cp.FinishedAt.Valid && !cp.FinishedAt.Time.Before(since)
}

// resumedSince reports whether an admin resumed the agent after the checkpoint failed.
func resumedSince(a store.Agent, cp store.HomeCheckpoint) bool {
	return a.ResumedAt.Valid && cp.FinishedAt.Valid && a.ResumedAt.Time.After(cp.FinishedAt.Time)
}

// requestCheckpoint asks for a checkpoint of the sandbox. An open request, whoever made it, is
// the one waited for.
func (r *Reconciler) requestCheckpoint(ctx context.Context, w *work, sb execution.Sandbox, reason store.CheckpointReason) error {
	_, err := r.q.RequestHomeCheckpoint(ctx, store.RequestHomeCheckpointParams{
		OrgID: w.org.ID, AgentID: w.agent.ID, Reason: reason, SandboxID: sb.ID, Generation: w.sb.HomeGeneration.String,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	return err
}

// homeGate decides whether the sandbox may be deleted (a recreation or an archive). It returns
// true when it may, after pointing the next sandbox's restore at the checkpoint; otherwise it
// returns the note to record while the recreation waits. since is when the home was last written
// (homeDirtiedSince); zero means no harness ever ran in the sandbox.
func (r *Reconciler) homeGate(ctx context.Context, w *work, ws string, sb execution.Sandbox, since time.Time) (proceed bool, note string, err error) {
	return r.gateHome(ctx, w, ws, sb, since, recreation)
}

// gateWords is how a gate names what it holds back in the notes and reasons it records, and what
// it does when the backup fails.
type gateWords struct {
	ing, ed string
	// goOnOnFailure lets the act go on when the backup failed or cannot be made, instead of blocking
	// it and marking the agent unhealthy. The act must keep the home itself (a stop does).
	goOnOnFailure bool
}

var (
	// recreation is the gate of a recreation (a changed spec, a stuck or failed sandbox).
	recreation = gateWords{ing: "recreating", ed: "recreated"}
	// deletion is the gate of the archive of an agent (reconcileArchived), which ends in a deletion
	// (retention delete) or a stop (retain) of the sandbox.
	deletion = gateWords{ing: "deleting", ed: "deleted"}
	// stopping is the gate of the archive with retention retain (#1568): the sandbox is only stopped and
	// its volume is the home, so a failed final backup does not hold the archive (the maintainer's
	// decision of 2026-11-30). The newest checkpoint is then older than the home, and an audit
	// event says so.
	stopping = gateWords{ing: "stopping", ed: "stopped", goOnOnFailure: true}
)

// gateHome is homeGate with the words of the act it guards. The archive of an agent uses the same
// gate as a recreation, bound included: a failed backup blocks until an admin resumes the agent.
func (r *Reconciler) gateHome(ctx context.Context, w *work, ws string, sb execution.Sandbox, since time.Time, act gateWords) (proceed bool, note string, err error) {
	if !r.checkpointsOn(w) {
		return true, "", nil
	}
	if w.sb.RestoreCheckpointID.Valid {
		// The previous recreation's home has not been restored into this sandbox yet: it is
		// still in that checkpoint, and the sandbox holds nothing newer.
		return true, "", nil
	}
	if since.IsZero() {
		// Nothing wrote the home: no new backup is needed, whatever the phase.
		return true, "", r.restoreUntouched(ctx, w)
	}
	if r.cfg.CheckpointsReadOnly {
		return r.unreadableGate(ctx, w, sb, since, act)
	}
	if sb.Phase == execution.PhaseError || sb.Phase == execution.PhaseCompleted {
		return r.unreadableGate(ctx, w, sb, since, act)
	}
	cp, err := r.q.LatestHomeCheckpointOfSandbox(ctx, store.LatestHomeCheckpointOfSandboxParams{OrgID: w.org.ID, AgentID: w.agent.ID, SandboxID: sb.ID})
	hasCP := err == nil
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return false, "", fmt.Errorf("read the latest home checkpoint: %w", err)
	}
	switch {
	case hasCP && fresh(cp, since):
		if _, err := r.q.SetSandboxRestore(ctx, store.SetSandboxRestoreParams{OrgID: w.org.ID, AgentID: w.agent.ID, CheckpointID: cp.ID}); err != nil {
			return false, "", fmt.Errorf("record the home restore: %w", err)
		}
		return true, "", nil
	case hasCP && (cp.Status == store.CheckpointStatusRequested || cp.Status == store.CheckpointStatusRunning):
		// Waiting. A stopped sandbox is started so that agentd can read it.
		return false, "waiting for the home backup before " + act.ing + " the sandbox", r.wakeForBackup(ctx, w, ws, sb)
	case hasCP && cp.Status == store.CheckpointStatusFailed && cp.Reason == store.CheckpointReasonRecreate &&
		!cp.SnapshotMissingAt.Valid && !resumedSince(w.agent, cp):
		if act.goOnOnFailure {
			return true, "", r.finalBackupSkipped(ctx, w, sb, "the home backup failed: "+cp.Error.String, cp.ID.String())
		}
		return false, "the home backup failed, so the sandbox is not " + act.ed + ": " + cp.Error.String, r.blockRecreate(ctx, w, sb, cp, act)
	}
	// Otherwise a new backup is asked for. That includes a recreate checkpoint that checkpoints
	// resync marked failed because its snapshot is gone from the bucket (#263): the backup did not
	// fail, and the home is still on the sandbox's volume, so it is backed up again.
	if err := r.requestCheckpoint(ctx, w, sb, store.CheckpointReasonRecreate); err != nil {
		return false, "", fmt.Errorf("request a home checkpoint: %w", err)
	}
	r.log.Info("requested a home checkpoint before "+act.ing+" the sandbox", w.logAttrs()...)
	return false, "waiting for the home backup before " + act.ing + " the sandbox", r.wakeForBackup(ctx, w, ws, sb)
}

// unreadableGate is the gate for a sandbox in phase Error or Completed. agentd reads a home only
// from a ready sandbox, so a request filed now would never be claimed; instead the newest complete
// checkpoint of the sandbox (hourly, stop or recreate) is used when it was taken since the
// home was last written, and otherwise the recreation is blocked at once: the home is kept and
// the agent is marked unhealthy with the reason. Stopgap until the fallback pod that reads the
// volume directly exists (ADR 0032).
func (r *Reconciler) unreadableGate(ctx context.Context, w *work, sb execution.Sandbox, since time.Time, act gateWords) (bool, string, error) {
	cp, err := r.q.LatestCompleteHomeCheckpointOfSandbox(ctx, store.LatestCompleteHomeCheckpointOfSandboxParams{OrgID: w.org.ID, AgentID: w.agent.ID, SandboxID: sb.ID})
	hasCP := err == nil
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return false, "", fmt.Errorf("read the latest complete home checkpoint: %w", err)
	}
	if hasCP && fresh(cp, since) {
		if _, err := r.q.SetSandboxRestore(ctx, store.SetSandboxRestoreParams{OrgID: w.org.ID, AgentID: w.agent.ID, CheckpointID: cp.ID}); err != nil {
			return false, "", fmt.Errorf("record the home restore: %w", err)
		}
		return true, "", nil
	}
	reason := fmt.Sprintf("the sandbox is in phase %s, so its home cannot be read and has no backup since the home was last written; it is not %s and its home is kept", sb.Phase, act.ed)
	if r.cfg.CheckpointsReadOnly {
		reason = checkpoint.ReadOnlyError + ", and the home has no backup since it was last written; the sandbox is not " + act.ed + " and its home is kept"
	}
	if hasCP {
		reason += fmt.Sprintf(" (the last backup is from %s)", cp.FinishedAt.Time.UTC().Format(time.RFC3339))
	}
	if act.goOnOnFailure {
		return true, "", r.finalBackupSkipped(ctx, w, sb, reason, cp.ID.String())
	}
	return false, reason, r.markBlocked(ctx, w, sb, reason, cp.ID.String())
}

// archiveGate is the gate of the archive of an agent (reconcileArchived): gateHome with the words of
// act, except that a platform admin's request to archive without the final backup
// (ArchiveAgentWithoutBackup, agents.archive_forced_at) skips it, with an audit event when a backup
// was due. The request is one-shot because an agent is archived once.
func (r *Reconciler) archiveGate(ctx context.Context, w *work, ws string, sb execution.Sandbox, act gateWords) (bool, string, error) {
	if r.cfg.Checkpoints {
		// prepare loads the config of an active agent only. Without it, checkpointsOn would take an
		// ephemeral agent for a checkpointed one and hold its archive for a backup that never comes.
		cfg, err := r.activeConfig(ctx, w.agent)
		if err != nil {
			return false, "", err
		}
		w.cfg = cfg
	}
	since := homeDirtiedSince(w.sb)
	if !w.agent.ArchiveForcedAt.Valid {
		return r.gateHome(ctx, w, ws, sb, since, act)
	}
	if r.checkpointsOn(w) && !w.sb.RestoreCheckpointID.Valid && !since.IsZero() {
		return true, "", r.finalBackupSkipped(ctx, w, sb, "a platform admin archived the agent without its final home backup", "")
	}
	return true, "", nil
}

// finalBackupSkipped audits that the archive of an agent goes on without waiting for a final home
// backup. checkpointID is the checkpoint the reason is about (a failed one, say), if any. The event
// also records the state of the newest complete checkpoint of the sandbox, read now: "fresh" (taken
// since the home was last written; a forced archive can race one), "stale" (older than the home,
// with its time) or "none".
func (r *Reconciler) finalBackupSkipped(ctx context.Context, w *work, sb execution.Sandbox, reason, checkpointID string) error {
	after := map[string]any{"sandbox": w.names().Sandbox, "reason": reason, "checkpoint": checkpointID}
	cp, err := r.q.LatestCompleteHomeCheckpointOfSandbox(ctx, store.LatestCompleteHomeCheckpointOfSandboxParams{OrgID: w.org.ID, AgentID: w.agent.ID, SandboxID: sb.ID})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		after["backup"] = "none"
		after["note"] = "the home has no complete checkpoint"
	case err != nil:
		return fmt.Errorf("read the latest complete home checkpoint: %w", err)
	default:
		at := cp.FinishedAt.Time.UTC().Format(time.RFC3339)
		after["newest_checkpoint"], after["newest_checkpoint_at"] = cp.ID.String(), at
		if fresh(cp, homeDirtiedSince(w.sb)) {
			after["backup"] = "fresh"
			after["note"] = "the newest checkpoint of the home (" + at + ") is as new as the home"
		} else {
			after["backup"] = "stale"
			after["note"] = "the newest checkpoint of the home (" + at + ") is older than the home"
		}
	}
	r.log.Warn("the archive goes on without waiting for a final home backup", append(w.logAttrs(), "reason", reason, "backup", after["backup"])...)
	return audit.RecordAfter(ctx, r.db, audit.Event{
		Org: w.org.ID, Actor: audit.System("koinon-reconciler:archive"), Action: "agent.archive_without_final_backup", TargetKind: "agent", TargetID: w.agent.ID.String(),
		After: after,
	})
}

// wakeForBackup starts a stopped sandbox: agentd reads the home over exec. It stops again once
// idle, with its checkpoint complete.
func (r *Reconciler) wakeForBackup(ctx context.Context, w *work, ws string, sb execution.Sandbox) error {
	if !sb.Phase.IsStopped() {
		return nil
	}
	if _, err := r.backend.StartSandbox(ctx, ws, w.names().Sandbox); err != nil {
		if execution.NoCapacity(err) {
			// A wait, not a failure: the caller records the sandbox with the wait reason, and the next pass tries again.
			r.m.SandboxWorkerRoomHeld.Inc()
			r.log.Info("no worker has room to start the sandbox for its home backup; the backup waits", append(w.logAttrs(), "err", err)...)
			w.noRoom = true
			return nil
		}
		// Another failure ends the wait: the row must not keep saying "waiting for a free worker". The
		// original error is returned, and the gate stays blocked.
		if w.sb.Reason == execution.NoWorkerRoomReason {
			if rerr := r.recordRow(ctx, w, w.sb.State, w.sb.Phase, "waiting for the home backup", "", w.sb.SpecHash, "", pgtype.Timestamptz{}); rerr != nil {
				r.log.Warn("clear the worker-room wait of the sandbox", append(w.logAttrs(), "err", rerr)...)
			}
		}
		return err
	}
	r.log.Info("started the sandbox to back up its home", w.logAttrs()...)
	return nil
}

// blockRecreate marks the agent unhealthy with the failed backup as the reason, once. An admin
// resumes it (ResumeAgent), which makes the next pass request a new backup.
func (r *Reconciler) blockRecreate(ctx context.Context, w *work, sb execution.Sandbox, cp store.HomeCheckpoint, act gateWords) error {
	return r.markBlocked(ctx, w, sb, "the home backup failed, so the sandbox is not "+act.ed+" and its home is kept: "+cp.Error.String, cp.ID.String())
}

// markBlocked marks the agent unhealthy with reason, once, and audits it.
func (r *Reconciler) markBlocked(ctx context.Context, w *work, sb execution.Sandbox, reason, checkpointID string) error {
	if w.agent.UnhealthyAt.Valid {
		return nil
	}
	if _, err := r.q.MarkAgentUnhealthy(ctx, store.MarkAgentUnhealthyParams{OrgID: w.org.ID, ID: w.agent.ID, Reason: reason}); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		return err
	}
	r.m.AgentsUnhealthy.Inc()
	r.log.Error("the sandbox is not recreated without a backup of its home", append(w.logAttrs(), "reason", reason)...)
	return audit.RecordAfter(ctx, r.db, audit.Event{
		Org: w.org.ID, Actor: audit.System("koinon-reconciler:sandbox-repair"), Action: "agent.mark_unhealthy", TargetKind: "agent", TargetID: w.agent.ID.String(),
		After: map[string]any{"sandbox": w.names().Sandbox, "reason": reason, "checkpoint": checkpointID},
	})
}

// stopGate returns true when the idle sandbox may be stopped: its home was checkpointed since it
// was last written (a sandbox no harness ran in has nothing to back up), or the checkpoint failed or is taking longer than CheckpointStopWait (a stop
// keeps the volume, so it does not wait for a backup that will not come).
func (r *Reconciler) stopGate(ctx context.Context, w *work, sb execution.Sandbox) (bool, error) {
	if !r.checkpointsOn(w) || w.sb.RestoreCheckpointID.Valid {
		return true, nil
	}
	since := homeDirtiedSince(w.sb)
	if since.IsZero() || r.cfg.CheckpointsReadOnly {
		// Restore-only: no backup will come, and a stop keeps the volume.
		return true, nil
	}
	cp, err := r.q.LatestHomeCheckpointOfSandbox(ctx, store.LatestHomeCheckpointOfSandboxParams{OrgID: w.org.ID, AgentID: w.agent.ID, SandboxID: sb.ID})
	hasCP := err == nil
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return false, err
	}
	wait := r.cfg.CheckpointStopWait
	if wait == 0 {
		wait = DefaultCheckpointStopWait
	}
	switch {
	case hasCP && fresh(cp, since):
		return true, nil
	case hasCP && cp.Status == store.CheckpointStatusFailed && cp.FinishedAt.Valid && !cp.FinishedAt.Time.Before(since):
		r.log.Warn("stopping an idle sandbox although its last home backup failed", append(w.logAttrs(), "err", cp.Error.String)...)
		return true, nil
	case hasCP && (cp.Status == store.CheckpointStatusRequested || cp.Status == store.CheckpointStatusRunning):
		return r.cfg.Now().Sub(cp.RequestedAt.Time) >= wait, nil
	}
	if err := r.requestCheckpoint(ctx, w, sb, store.CheckpointReasonStop); err != nil {
		return false, err
	}
	return false, nil
}
