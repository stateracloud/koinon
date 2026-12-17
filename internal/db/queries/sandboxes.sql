-- SPDX-License-Identifier: Apache-2.0
--
-- Execution state rendered by koinon-reconciler (plan item R2) and read by
-- koinon-agentd.
--
-- Every query on an org-owned table takes @org_id and filters on it
-- (TestQueriesAreOrgScoped).

-- name: ListOrgsToReconcile :many
-- The reconciler walks orgs one at a time, so every later query is org-scoped.
SELECT id, slug FROM orgs
WHERE deleted_at IS NULL
ORDER BY id;

-- name: GetOrgWorkspace :one
SELECT * FROM org_workspaces
WHERE org_id = @org_id;

-- name: UpsertOrgWorkspace :one
-- The name follows the install: a database restored from another install holds that install's atespace
-- name, and this install records its own (issue #1548). The ID is the atespace UID as last observed.
INSERT INTO org_workspaces (org_id, workspace, workspace_id)
VALUES (@org_id, @workspace, @workspace_id)
ON CONFLICT (org_id) DO UPDATE
SET workspace = EXCLUDED.workspace,
    workspace_id = EXCLUDED.workspace_id
RETURNING *;

-- name: ListAgentsToReconcile :many
-- Agents that are not archived, plus archived agents whose sandbox is not
-- cleaned up yet.
SELECT a.* FROM agents a
WHERE a.org_id = @org_id
  AND (a.status <> 'archived' OR EXISTS (
      SELECT 1 FROM agent_sandboxes s
      WHERE s.org_id = a.org_id AND s.agent_id = a.id
        AND s.state NOT IN ('deleted', 'retained')))
ORDER BY a.created_at, a.id;

-- name: GetAgentSandbox :one
SELECT * FROM agent_sandboxes
WHERE org_id = @org_id AND agent_id = @agent_id;

-- name: ListAgentSandboxNotes :many
-- What a list of agents shows from the sandbox rows of an org, in one read: the archive time (plan item AR1)
-- and the reason of a sandbox that waits (issue #1544). Rows with neither are left out.
SELECT agent_id, archived_at, reason FROM agent_sandboxes
WHERE org_id = @org_id AND (archived_at IS NOT NULL OR reason <> '');

-- name: CreateAgentSandbox :one
INSERT INTO agent_sandboxes (org_id, agent_id, workspace, sandbox_name, provider_name, key_secret_name)
VALUES (@org_id, @agent_id, @workspace, @sandbox_name, @provider_name, @key_secret_name)
RETURNING *;

-- name: SetAgentSandboxKey :one
-- Records a newly issued gateway key by ID and hash.
UPDATE agent_sandboxes
SET gateway_key_id = @gateway_key_id, gateway_key_hash = @gateway_key_hash
WHERE org_id = @org_id AND agent_id = @agent_id
RETURNING *;

-- name: ClearAgentSandboxKey :one
UPDATE agent_sandboxes
SET gateway_key_id = NULL, gateway_key_hash = NULL
WHERE org_id = @org_id AND agent_id = @agent_id
RETURNING *;

-- name: DatabaseClock :one
-- The database clock now (issue #1481). The reconciler reads it just before a backend call that can take
-- a snapshot and records it as the snapshot time (a lower bound: the snapshot holds every write before
-- it). restored_at and the checkpoint times come from this clock too, so the crash path compares times
-- of one clock only.
SELECT clock_timestamp()::timestamptz AS now;

-- name: RecordAgentSandbox :one
-- Records the observed sandbox. started_at and stopped_at are stamped on the
-- transition into ready and stopped. An empty home_generation (no sandbox
-- observed) keeps the recorded one.
UPDATE agent_sandboxes
SET state = @state::sandbox_state,
    phase = @phase,
    message = @message,
    reason = @reason::text,
    spec_hash = @spec_hash,
    -- The home generation is the home's lineage (ADR 0051 amendment): the execution layer's ID of the
    -- first sandbox, kept by a sandbox that is restored from a checkpoint (restore_checkpoint_id,
    -- set when the old one was deleted). @home_generation is the observed sandbox's ID.
    home_generation = CASE
        WHEN nullif(@home_generation::text, '') IS NULL THEN agent_sandboxes.home_generation
        WHEN nullif(agent_sandboxes.home_generation, '') IS NULL THEN @home_generation::text
        WHEN @home_generation::text = coalesce(agent_sandboxes.sandbox_id, agent_sandboxes.home_generation)
            THEN agent_sandboxes.home_generation
        WHEN agent_sandboxes.restore_checkpoint_id IS NOT NULL THEN agent_sandboxes.home_generation
        ELSE @home_generation::text END,
    -- The home mark (ADR 0139 decision 6, internal/egressclass.HomeMark): a new generation is a new, empty
    -- home, which holds what was rendered into it since the reconciler made it (private_data_next). The
    -- CASE is the one of home_generation above.
    private_data_held = CASE WHEN CASE
            WHEN nullif(@home_generation::text, '') IS NULL THEN agent_sandboxes.home_generation
            WHEN nullif(agent_sandboxes.home_generation, '') IS NULL THEN @home_generation::text
            WHEN @home_generation::text = coalesce(agent_sandboxes.sandbox_id, agent_sandboxes.home_generation)
                THEN agent_sandboxes.home_generation
            WHEN agent_sandboxes.restore_checkpoint_id IS NOT NULL THEN agent_sandboxes.home_generation
            ELSE @home_generation::text END IS DISTINCT FROM agent_sandboxes.home_generation
                             THEN agent_sandboxes.private_data_next ELSE agent_sandboxes.private_data_held END,
    private_data_generation = CASE WHEN CASE
            WHEN nullif(@home_generation::text, '') IS NULL THEN agent_sandboxes.home_generation
            WHEN nullif(agent_sandboxes.home_generation, '') IS NULL THEN @home_generation::text
            WHEN @home_generation::text = coalesce(agent_sandboxes.sandbox_id, agent_sandboxes.home_generation)
                THEN agent_sandboxes.home_generation
            WHEN agent_sandboxes.restore_checkpoint_id IS NOT NULL THEN agent_sandboxes.home_generation
            ELSE @home_generation::text END IS DISTINCT FROM agent_sandboxes.home_generation
                                   THEN nullif(@home_generation::text, '') ELSE agent_sandboxes.private_data_generation END,
    sandbox_id = coalesce(nullif(@home_generation::text, ''), agent_sandboxes.sandbox_id),
    -- The home-written clock belongs to one sandbox: a new sandbox ID has had no harness in it.
    home_dirtied_at = CASE WHEN nullif(@home_generation::text, '') IS NOT NULL
                            AND @home_generation::text IS DISTINCT FROM sandbox_id
                           THEN NULL ELSE home_dirtied_at END,
    -- The snapshot clock belongs to one sandbox too (issue #1481). A snapshot time never goes back; an
    -- unknown one (NULL) keeps the recorded time.
    last_snapshot_at = CASE WHEN nullif(@home_generation::text, '') IS NOT NULL
                             AND @home_generation::text IS DISTINCT FROM sandbox_id
                            THEN sqlc.narg('snapshot_at')::timestamptz
                            ELSE GREATEST(last_snapshot_at, sqlc.narg('snapshot_at')::timestamptz) END,
    started_at = CASE WHEN @state::sandbox_state = 'ready' AND agent_sandboxes.state <> 'ready'
                      THEN now() ELSE agent_sandboxes.started_at END,
    stopped_at = CASE WHEN @state::sandbox_state = 'stopped' AND agent_sandboxes.state <> 'stopped'
                      THEN now() ELSE agent_sandboxes.stopped_at END,
    -- The unhealthy mark ends with the sandbox it was made for (ADR 0054).
    unhealthy_at = CASE WHEN nullif(@home_generation::text, '') IS NOT NULL
                         AND nullif(@home_generation::text, '') IS DISTINCT FROM unhealthy_generation
                        THEN NULL ELSE unhealthy_at END,
    unhealthy_reason = CASE WHEN nullif(@home_generation::text, '') IS NOT NULL
                             AND nullif(@home_generation::text, '') IS DISTINCT FROM unhealthy_generation
                            THEN NULL ELSE unhealthy_reason END,
    unhealthy_generation = CASE WHEN nullif(@home_generation::text, '') IS NOT NULL
                                 AND nullif(@home_generation::text, '') IS DISTINCT FROM unhealthy_generation
                                THEN NULL ELSE unhealthy_generation END,
    -- An observed sandbox other than one being deleted ends the archive (plan item AR1).
    archived_at = CASE WHEN @state::sandbox_state IN ('starting', 'ready', 'stopping', 'stopped', 'error')
                       THEN NULL ELSE archived_at END,
    observed_at = now()
WHERE org_id = @org_id AND agent_id = @agent_id
RETURNING *;

-- name: LockAgentSandbox :one
-- The row, locked until the end of the transaction (issue #1991): the reconciler decides the home of a gone
-- sandbox from the row as it is, while a run that enters or leaves running waits.
SELECT * FROM agent_sandboxes
WHERE org_id = @org_id AND agent_id = @agent_id
FOR UPDATE;

-- name: NoteSandboxGone :one
-- The sandbox of the row went away outside Koinon (issue #1991), and the reconciler makes a new one. The
-- caller holds the row lock (LockAgentSandbox). A set @checkpoint_id becomes the restore: the new sandbox
-- keeps the home generation (RecordAgentSandbox). The gone sandbox is no longer observed, so its ID and its
-- home-written clock are cleared: a later pass finds no sandbox ID and notes the loss no second time. Its
-- restored-home mark is cleared too, as ClearSandboxRestoredMark does, so that no mark matches a later
-- sandbox. No row: a restore is owed, or the row names another sandbox.
UPDATE agent_sandboxes
SET restore_checkpoint_id = sqlc.narg('checkpoint_id')::uuid,
    restore_claimed_at = NULL,
    sandbox_id = NULL,
    home_dirtied_at = NULL,
    restored_sandbox_id = NULL,
    restored_checkpoint_id = NULL,
    restored_at = NULL
WHERE org_id = @org_id AND agent_id = @agent_id
  AND restore_checkpoint_id IS NULL
  AND sandbox_id = @sandbox_id::text
RETURNING *;

-- name: MarkSandboxArchived :one
-- The sandbox and its volume were deleted for the archive tier; the home is in the checkpoint
-- that restore_checkpoint_id names.
UPDATE agent_sandboxes
SET archived_at = now()
WHERE org_id = @org_id AND agent_id = @agent_id
RETURNING *;

-- name: GetAgentRunActivity :one
-- What the idle timeout and start-on-demand need (ADR 0049): whether a run
-- holds the agent, whether one can be claimed now (queued, or parked with its
-- park resolved, and run_claimable: not behind an unhealthy agent or a
-- parked sibling), and when a run last finished or parked. Parked runs
-- do not keep the sandbox up, but they hold off its recreation (has_held):
-- a parked run resumes its session in the same home volume.
SELECT
    coalesce(bool_or(state IN ('starting', 'running')), false)::boolean AS has_active,
    coalesce(bool_or(state = 'running'), false)::boolean AS has_running,
    coalesce(bool_or(state IN ('starting', 'running', 'parked')), false)::boolean AS has_held,
    coalesce(bool_or(run_claimable(org_id, id)) FILTER (WHERE ready_at IS NOT NULL), false)::boolean AS has_demand,
    max(greatest(finished_at, parked_at))::timestamptz AS last_activity,
    -- When the latest run that waits on a person or another agent parked: its sandbox stays warm
    -- for the org's park window instead of the idle timeout (LT1).
    max(parked_at) FILTER (WHERE state = 'parked' AND park_reason IN ('a2a', 'input_required'))::timestamptz AS warm_since
FROM runs
WHERE org_id = @org_id AND agent_id = @agent_id
  AND (state IN ('queued', 'starting', 'running', 'parked')
       OR finished_at > now() - interval '1 day');

-- name: GetEphemeralFocusTask :one
-- The task an ephemeral agent's sandbox belongs to (ADR 0065 decision 13c): the task of the run
-- that holds the agent (starting or running), else of the run that would be claimed next (the
-- claim's own order: interactive before scheduled, then FIFO), else of a parked run, else (a task
-- between runs) the task of the agent's latest finished run whose task is not in an end state.
-- Only a task's end (completed, canceled, failed) deletes its sandbox. No row: no task needs one.
SELECT r.task_id
FROM runs r
WHERE r.org_id = @org_id AND r.agent_id = @agent_id
  AND (
      (r.state IN ('queued', 'starting', 'running', 'parked')
       AND (r.state <> 'queued' OR (r.ready_at IS NOT NULL AND run_claimable(r.org_id, r.id))))
      OR (r.state NOT IN ('queued', 'starting', 'running', 'parked')
          AND EXISTS (SELECT 1 FROM tasks t
                      WHERE t.org_id = r.org_id AND t.id = r.task_id
                        AND t.state NOT IN ('completed', 'canceled', 'failed')))
  )
ORDER BY CASE
             WHEN r.state IN ('starting', 'running') THEN 0
             WHEN r.state = 'queued' AND r.ready_at IS NOT NULL AND run_claimable(r.org_id, r.id) THEN 1
             WHEN r.state IN ('queued', 'parked') THEN 2
             ELSE 3
         END,
         CASE WHEN r.state IN ('queued', 'starting', 'running', 'parked') THEN 0 ELSE 1 END,
         (r.origin = 'scheduled'), r.ready_at NULLS LAST,
         coalesce(r.finished_at, r.created_at) DESC, r.id
LIMIT 1;

-- name: SetAgentSandboxMessage :one
-- Stores an operator message and nothing else. A note written from outside the agent's work item
-- (a held-back agent, a gateway rejection) must not put an older state, phase or reason back over
-- what the agent's own item recorded in the meantime.
UPDATE agent_sandboxes
SET message = @message
WHERE org_id = @org_id AND agent_id = @agent_id
RETURNING *;

-- name: SetAgentSandboxName :one
-- Points an ephemeral agent's row at the sandbox of its next task: nothing is rendered under the
-- new name yet, so the row starts over as pending. The previous sandbox is gone by now (the
-- reconciler waits for its deletion first). The unhealthy mark and any pending home restore belonged
-- to that sandbox: a task sandbox starts its own lineage and nothing carries over between tasks.
UPDATE agent_sandboxes
SET sandbox_name = @sandbox_name,
    state = 'pending',
    phase = '',
    message = '',
    spec_hash = '',
    started_at = NULL,
    stopped_at = NULL,
    unhealthy_at = NULL,
    unhealthy_reason = NULL,
    unhealthy_generation = NULL,
    restore_checkpoint_id = NULL,
    restore_claimed_at = NULL,
    sandbox_id = NULL,
    home_generation = NULL,
    home_dirtied_at = NULL,
    -- The task sandbox is a new actor: it gets a new actor name (issue #1386).
    actor_name = NULL,
    actor_uid = NULL,
    -- A revert belonged to the previous sandbox (issue #1526). The count only goes up, so an owner that
    -- reported it is not told twice; without a revert time, a new run does not report it.
    reverted_at = NULL,
    revert_snapshot_at = NULL
WHERE org_id = @org_id AND agent_id = @agent_id
RETURNING *;

-- name: RehomeAgentSandbox :one
-- Moves a row to this install's atespace (issue #1548). The row came from another install, in a restored
-- database: its workspace and its actor belong to that install and are never addressed again. Nothing is
-- rendered in the new atespace yet, so the row starts over as pending with no actor; the home lineage and
-- the checkpoints stay, as for any sandbox that is made again. The new sandbox is made with no home gate
-- (the old one is never touched), so with @restore_home the restore pointer is written here, before the
-- sandbox exists and in the same write as the move: an open restore stays, else the newest complete
-- checkpoint of the home generation that koinon-agentd can restore: the visibility filters are the ones of
-- ListCompleteHomeCheckpoints (the ownership epoch, a deleted repository), so the pointer never names a
-- checkpoint the restore does not see. No checkpoint: the sandbox starts with no restore, as before. A restore
-- claim of the old sandbox is released (restore_claimed_at), so the first run in the new sandbox can claim it.
UPDATE agent_sandboxes a
SET workspace = @workspace,
    restore_checkpoint_id = coalesce(a.restore_checkpoint_id, CASE WHEN @restore_home::bool THEN (
        SELECT c.id FROM home_checkpoints c
        WHERE c.org_id = a.org_id AND c.agent_id = a.agent_id AND c.generation = a.home_generation
          AND c.status = 'complete'
          AND c.epoch <= coalesce((SELECT max(r.epoch) FROM runs r WHERE r.org_id = c.org_id AND r.agent_id = c.agent_id), 0)
          AND NOT EXISTS (SELECT 1 FROM home_repositories h
                          WHERE h.org_id = c.org_id AND h.agent_id = c.agent_id AND c.repository_epoch = 0 AND h.deleted_at IS NOT NULL)
          AND NOT EXISTS (SELECT 1 FROM home_repository_epochs e
                          WHERE e.org_id = c.org_id AND e.agent_id = c.agent_id AND e.repository_epoch = c.repository_epoch
                            AND e.deleted_at IS NOT NULL)
        ORDER BY c.finished_at DESC, c.id DESC
        LIMIT 1
    ) END),
    restore_claimed_at = NULL,
    state = 'pending',
    phase = '',
    message = '',
    reason = '',
    spec_hash = '',
    started_at = NULL,
    stopped_at = NULL,
    sandbox_id = NULL,
    actor_name = NULL,
    actor_uid = NULL
WHERE a.org_id = @org_id AND a.agent_id = @agent_id
RETURNING *;

-- name: SetAgentSandboxActorName :one
-- Records the name of a new actor before the driver creates it (issue #1386, ADR 0120 amendment item 6).
-- The name is new and never used again; the new actor has no observed UID yet. It also resets the agent's
-- forge row, so no run passes waitForge on a State revision of the old actor before the new UID is
-- recorded (SetAgentSandboxActorUID resets it again).
WITH forge AS (
    UPDATE gateway_agent_forge f
    SET state_revision = NULL, served_at = NULL, updated_at = now()
    WHERE f.org_id = @org_id AND f.agent_id = @agent_id
)
UPDATE agent_sandboxes a
SET actor_name = @actor_name::text,
    actor_uid = NULL
WHERE a.org_id = @org_id AND a.agent_id = @agent_id
RETURNING a.*;

-- name: SetAgentSandboxActorUID :one
-- Records the UID of the observed actor actor_name (issue #1386). A new UID also resets the agent's forge
-- row: its run waits again until every live koinon-gateway copy acked a State revision that holds the
-- actor (gateway_agent_forge, agentd waitForge). No row: the name is not the recorded one, or the UID is
-- recorded already.
WITH forge AS (
    UPDATE gateway_agent_forge f
    SET state_revision = NULL, served_at = NULL, updated_at = now()
    FROM agent_sandboxes s
    WHERE f.org_id = @org_id AND f.agent_id = @agent_id
      AND s.org_id = f.org_id AND s.agent_id = f.agent_id
      AND s.actor_name = @actor_name::text AND s.actor_uid IS DISTINCT FROM @actor_uid::text
)
UPDATE agent_sandboxes a
SET actor_uid = @actor_uid::text
WHERE a.org_id = @org_id AND a.agent_id = @agent_id
  AND a.actor_name = @actor_name::text AND a.actor_uid IS DISTINCT FROM @actor_uid::text
RETURNING a.*;

-- name: WakeAgentSandbox :one
-- The pre-wake signal (LT1, B5): a task was created, a person is typing, or a cron is about to
-- fire. It counts as activity, so an idle sandbox stays up and a stopped one starts. No row: the
-- agent has no sandbox record yet (the reconciler creates it on activation, and a new sandbox
-- starts ready anyway).
UPDATE agent_sandboxes
SET woken_at = now()
WHERE org_id = @org_id AND agent_id = @agent_id
RETURNING woken_at;

-- name: NotifyReconciler :exec
-- Wakes the reconciler for an org, as the agents and runs triggers do. agentd
-- sends it while it waits for a sandbox that is not ready, so the reconciler
-- starts it (the waiting run is the demand) without waiting for a resync.
SELECT pg_notify('koinon_reconcile', CAST(sqlc.arg(org_id)::uuid AS text));

-- name: CountAgentSandboxesByState :many
-- Platform-wide, for the reconciler's koinon_reconciler_sandboxes gauge. It returns counts only,
-- no org-owned row, so it takes no @org_id.
SELECT state, count(*)::bigint AS n FROM agent_sandboxes GROUP BY state;

-- name: NoteSandboxRevert :one
-- Records that the reconciler reverted the agent's sandbox to its last snapshot (issue #1526). The
-- reconciler does not own a run, so it writes this fact and the run's owner turns it into a run event.
-- The count goes up once per accepted revert; the snapshot time is the one known at the revert (NULL:
-- not known).
UPDATE agent_sandboxes
SET revert_count = revert_count + 1,
    reverted_at = clock_timestamp(),
    revert_snapshot_at = last_snapshot_at
WHERE org_id = @org_id AND agent_id = @agent_id
RETURNING *;

-- name: ListOrgIDsAfter :many
-- The clean-up of the legacy atespaces (issue #1563) walks every org, a deleted one too, because the atespace of
-- an org outlives its soft delete. It returns org IDs only, one page of @page_size after @after (the zero UUID
-- starts), so the walk holds one page in memory.
SELECT id FROM orgs
WHERE id > @after
ORDER BY id
LIMIT @page_size;

-- name: LegacyAtespaceNamed :one
-- Whether a row of the org names the atespace (issue #1563): a sandbox row in any state and of an agent in any
-- status, or the org_workspaces row. A row that names a legacy atespace keeps it: a draft or archived agent keeps
-- its old row until it is active again, a retained home is a row too, and a reconciler of an older release reads
-- the atespace name of the org from org_workspaces.
SELECT (EXISTS (SELECT 1 FROM agent_sandboxes s WHERE s.org_id = @org_id AND s.workspace = @workspace)
    OR EXISTS (SELECT 1 FROM org_workspaces w WHERE w.org_id = @org_id AND w.workspace = @workspace))::boolean AS named;

-- name: StartLegacyAtespaceHold :one
-- Records the start of the hold of the org's legacy atespace once, and returns the recorded start (issue #1563).
-- A start that is there already stays: a new lead does not start the hold again. The statement writes only a new
-- record (no update of an old one), and the SELECT does not see the row that the INSERT makes in the same
-- statement, so exactly one of the two gives the start.
WITH made AS (
    INSERT INTO legacy_atespace_holds (org_id, workspace, empty_since)
    VALUES (@org_id, @workspace, @now)
    ON CONFLICT (org_id) DO NOTHING
    RETURNING empty_since
)
SELECT empty_since FROM made
UNION ALL
SELECT h.empty_since FROM legacy_atespace_holds h WHERE h.org_id = @org_id
LIMIT 1;

-- name: EndLegacyAtespaceHold :exec
-- A row names the legacy atespace again: the hold starts again when that row leaves (issue #1563). The triggers of
-- migration 00123 end the hold in the transaction that changes the row; this delete only removes a record that a
-- visit wrote while the row came, and the end of the hold does not depend on it.
DELETE FROM legacy_atespace_holds WHERE org_id = @org_id;

-- name: HasUnfinishedRunBeforeHold :one
-- Whether the org has a run that is not finished and that was made before its legacy atespace hold was recorded
-- (issue #1563). A koinon-agentd of an older release fixes the atespace of a run at the start of its turn and can
-- drain for minutes after the row moved: such a run is not finished yet. Both times come from the database clock
-- (created_at and recorded_at), so a clock difference to the reconciler does not matter. The creation time is not
-- later than the start, so the check also keeps the atespace for a run that was made before the move and started
-- after it, which is safe. With no hold record, every unfinished run counts.
SELECT EXISTS (
    SELECT 1 FROM runs r
    WHERE r.org_id = @org_id
      AND r.state NOT IN ('succeeded', 'failed', 'canceled')
      AND r.created_at < COALESCE(
          (SELECT h.recorded_at FROM legacy_atespace_holds h WHERE h.org_id = @org_id), 'infinity'::timestamptz)
)::boolean AS unfinished;
