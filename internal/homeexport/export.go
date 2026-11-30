// SPDX-License-Identifier: Apache-2.0

// Package homeexport is "koinon-agentd home export" (#1568): it writes an agent's home checkpoint
// as a tar archive, so an operator can get the home of an archived (retained) agent, or of an agent
// of a legacy atespace, out of the checkpoint store without Substrate or OpenShell.
//
// It reads the bucket only. The writer is read-only (checkpoint.Writer.ReadOnly), the repository
// password comes from koinon-api (checkpoint.Remote, which opens retired epochs too), and the
// checkpoint is restored through Writer.Restore, which stages the snapshot, checks its content
// digest and writes the tar only when it matches. Two audit events record each export: StartAction
// before any byte leaves (no audit, no bytes: stdout cannot take bytes back), and Action after, with
// the number of bytes written and whether the archive is complete. They hold the org, the agent and
// the checkpoint, never the contents and never the repository password or the storage keys.
//
// Platform administrators run it with kubectl exec in the koinon-agentd pod. Which agents it can
// export is a question of the database and the bucket, not of the agent's status or of where its
// sandbox row names its atespace: a repository is keyed by org and agent (checkpoint.Prefix).
package homeexport

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/stateracloud/koinon/internal/audit"
	"github.com/stateracloud/koinon/internal/checkpoint"
	"github.com/stateracloud/koinon/internal/db/store"
)

const (
	// StartAction is the audit action written before an export releases its first byte, in the
	// agent's org. An export whose start cannot be audited writes nothing.
	StartAction = "home.export_started"
	// Action is the audit action that ends each started export: the bytes written and whether the
	// archive is complete.
	Action = "home.exported"
)

// actor names the command in the audit log (actor kind cli).
var actor = audit.CLI("koinon-agentd home export")

var (
	// ErrNoCheckpoints is returned when the install does not take home checkpoints.
	ErrNoCheckpoints = errors.New("this install has no home checkpoints (checkpoints.enabled is false), so there is no home to export")
	// ErrNoAgent is returned for an agent the org does not have.
	ErrNoAgent = errors.New("the org has no such agent")
	// ErrNoCheckpoint is returned when the agent has no complete checkpoint to export.
	ErrNoCheckpoint = errors.New("the agent has no complete home checkpoint")
)

// Store is the checkpoint writer as export uses it (checkpoint.Writer, read-only).
type Store interface {
	Restore(ctx context.Context, prefix, password, snapshotID, wantDigest string, dst io.Writer) error
}

// Repositories hands out the repository of an agent's epoch (checkpoint.Remote).
type Repositories interface {
	At(ctx context.Context, org, agent pgtype.UUID, epoch int32) (checkpoint.Repository, error)
}

// Tool exports homes.
type Tool struct {
	DB           store.DBTX
	Store        Store
	Repositories Repositories
	// Checkpoints is whether the install takes home checkpoints at all.
	Checkpoints bool
	// Log receives one line per export (never the password or the keys). Nil: no log.
	Log func(msg string, args ...any)
}

// Result is what one export wrote.
type Result struct {
	CheckpointID string
	SnapshotID   string
	TakenAt      time.Time
	Bytes        int64
	// Verified is whether the archive was checked against the checkpoint's content digest. A
	// checkpoint from before digests were recorded has none.
	Verified bool
}

// Export writes the agent's home as a tar archive to dst: the checkpoint named by checkpointID, or
// the newest complete one when it is not valid. It writes the StartAction audit event before the
// first byte, and writes no byte when that fails. After the restore, success or not, it writes the
// Action event with the bytes written; when that fails Export fails too, so a caller that keeps
// the output only on success (the command's file) never keeps an export without its end event.
// It writes no audit event when it fails before the start (no agent, no checkpoint, no repository).
func (t *Tool) Export(ctx context.Context, org, agent, checkpointID pgtype.UUID, dst io.Writer) (Result, error) {
	if !t.Checkpoints {
		return Result{}, ErrNoCheckpoints
	}
	q := store.New(t.DB)
	if _, err := q.GetAgent(ctx, store.GetAgentParams{OrgID: org, ID: agent}); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return Result{}, fmt.Errorf("%w: agent %s of org %s", ErrNoAgent, agent, org)
		}
		return Result{}, fmt.Errorf("read the agent: %w", err)
	}
	cp, err := t.pick(ctx, q, org, agent, checkpointID)
	if err != nil {
		return Result{}, err
	}
	repo, err := t.Repositories.At(ctx, org, agent, cp.RepositoryEpoch)
	switch {
	case errors.Is(err, checkpoint.ErrNoRepository):
		return Result{}, fmt.Errorf("checkpoint %s: the agent has no repository of epoch %d: %w", cp.ID, cp.RepositoryEpoch, err)
	case errors.Is(err, checkpoint.ErrRepositoryLost):
		return Result{}, fmt.Errorf("checkpoint %s: the password of the repository (epoch %d) was lost with its key-encryption key, so the home cannot be read: %w", cp.ID, cp.RepositoryEpoch, err)
	case err != nil:
		return Result{}, fmt.Errorf("checkpoint %s: %w", cp.ID, err)
	}
	res := Result{
		CheckpointID: cp.ID.String(), SnapshotID: cp.SnapshotID.String, TakenAt: cp.FinishedAt.Time.UTC(),
		Verified: cp.ContentDigest.String != "",
	}
	// The start is audited before any byte can leave: with -o - the bytes go to the operator at
	// once, and an audit failure after them could not take them back.
	if err := t.audit(ctx, org, agent, StartAction, res, nil); err != nil {
		return res, err
	}
	w := &counter{w: dst}
	// Restore stages the snapshot, checks the digest and only then writes: a mismatch writes nothing.
	rerr := t.Store.Restore(ctx, repo.Prefix, repo.Password, cp.SnapshotID.String, cp.ContentDigest.String, w)
	res.Bytes = w.n
	// The end is audited even when the operator stopped the export (a cancelled context).
	actx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	if rerr != nil {
		if aerr := t.audit(actx, org, agent, Action, res, rerr); aerr != nil {
			rerr = errors.Join(rerr, aerr)
		}
		if errors.Is(rerr, checkpoint.ErrDigestMismatch) {
			return res, fmt.Errorf("checkpoint %s is corrupt, nothing was written; export an older one with --checkpoint: %w", cp.ID, rerr)
		}
		return res, fmt.Errorf("exporting checkpoint %s: %w", cp.ID, rerr)
	}
	if err := t.audit(actx, org, agent, Action, res, nil); err != nil {
		return res, err
	}
	if t.Log != nil {
		t.Log("exported a home", "org", org.String(), "agent", agent.String(), "checkpoint", res.CheckpointID, "bytes", res.Bytes, "verified", res.Verified)
	}
	return res, nil
}

// pick chooses the checkpoint: the named one, when it is the agent's, complete and one a restore may
// use, else the newest such one (the one a restore starts with: ListCompleteHomeCheckpoints).
func (t *Tool) pick(ctx context.Context, q *store.Queries, org, agent, id pgtype.UUID) (store.HomeCheckpoint, error) {
	if id.Valid {
		cp, err := q.GetHomeCheckpoint(ctx, store.GetHomeCheckpointParams{OrgID: org, ID: id})
		if errors.Is(err, pgx.ErrNoRows) || err == nil && cp.AgentID != agent {
			return cp, fmt.Errorf("%w: checkpoint %s is not one of agent %s", ErrNoCheckpoint, id, agent)
		}
		if err != nil {
			return cp, fmt.Errorf("read the checkpoint: %w", err)
		}
		if cp.Status != store.CheckpointStatusComplete || !cp.SnapshotID.Valid {
			return cp, fmt.Errorf("%w: checkpoint %s is %s", ErrNoCheckpoint, id, cp.Status)
		}
		// The checkpoint must be one a restore may use: the same query, so the two cannot drift. A
		// checkpoint from an ownership epoch above any run's (a stale or forked writer, ADR 0032) or of a
		// deleted repository is hidden from a restore, and from an export too.
		usable, err := q.ListCompleteHomeCheckpoints(ctx, store.ListCompleteHomeCheckpointsParams{OrgID: org, AgentID: agent, MaxRows: math.MaxInt32})
		if err != nil {
			return cp, fmt.Errorf("list the checkpoints: %w", err)
		}
		if !slices.ContainsFunc(usable, func(u store.HomeCheckpoint) bool { return u.ID == cp.ID }) {
			return cp, fmt.Errorf("%w: checkpoint %s is hidden from a restore (its ownership epoch %d is above the newest run's, or its repository was deleted), so it is not exported either", ErrNoCheckpoint, id, cp.Epoch)
		}
		return cp, nil
	}
	cps, err := q.ListCompleteHomeCheckpoints(ctx, store.ListCompleteHomeCheckpointsParams{OrgID: org, AgentID: agent, MaxRows: 1})
	if err != nil {
		return store.HomeCheckpoint{}, fmt.Errorf("list the checkpoints: %w", err)
	}
	if len(cps) == 0 {
		return store.HomeCheckpoint{}, fmt.Errorf("%w: agent %s never completed one, or its repository was deleted", ErrNoCheckpoint, agent)
	}
	return cps[0], nil
}

// audit writes one event of the export: action is StartAction (before any byte, no byte count) or
// Action (the end: the bytes written, and the result, from cause). Never the contents, the password
// or the storage keys.
func (t *Tool) audit(ctx context.Context, org, agent pgtype.UUID, action string, res Result, cause error) error {
	after := map[string]any{
		"checkpoint": res.CheckpointID, "snapshot": res.SnapshotID,
		"verified": res.Verified, "taken_at": res.TakenAt.Format(time.RFC3339),
	}
	if action == Action {
		after["bytes"] = res.Bytes
		after["complete"] = cause == nil
		switch {
		case cause == nil:
			after["result"] = "complete"
		case errors.Is(cause, checkpoint.ErrDigestMismatch):
			after["result"] = "corrupt"
		default:
			after["result"] = "failed"
		}
	}
	if err := audit.RecordAfter(ctx, t.DB, audit.Event{
		Org: org, Actor: actor, Action: action, TargetKind: "agent", TargetID: agent.String(), After: after,
	}); err != nil {
		if action == StartAction {
			return fmt.Errorf("the export could not be audited, so nothing was written: %w", err)
		}
		return fmt.Errorf("the export could not be audited: %w", err)
	}
	return nil
}

// counter counts the bytes written through it.
type counter struct {
	w io.Writer
	n int64
}

func (c *counter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}
