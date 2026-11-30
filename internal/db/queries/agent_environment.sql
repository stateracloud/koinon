-- SPDX-License-Identifier: Apache-2.0

-- The agent environment spec (ADR 0129, issue #616). Rows are never deleted: a revoked or denied entry
-- stays as the audit trail.

-- name: InsertAgentEnvironmentEntry :one
INSERT INTO agent_environment_entries (org_id, agent_id, kind, source, state, value, purpose, scope, task_id,
                                       expires_at, decision_reason, decided_by, created_by)
VALUES (@org_id, @agent_id, @kind, @source, @state, @value, @purpose, @scope, sqlc.narg(task_id),
        sqlc.narg(expires_at), @decision_reason, sqlc.narg(decided_by), sqlc.narg(created_by))
RETURNING *;

-- name: GetAgentEnvironmentEntry :one
SELECT * FROM agent_environment_entries WHERE org_id = @org_id AND id = @id;

-- name: ListAgentEnvironmentEntries :many
-- Every entry of one agent, oldest first, for the agent page and the audit trail.
SELECT * FROM agent_environment_entries
WHERE org_id = @org_id AND agent_id = @agent_id
ORDER BY created_at, id
LIMIT 500;

-- name: ListActiveAgentEnvironmentEntries :many
-- The entries that count now: active, not expired. A task-scoped entry counts only while its task is
-- not finished. The reconciler reads this for every agent of an org; agentd reads it for one agent.
SELECT e.* FROM agent_environment_entries e
LEFT JOIN tasks t ON t.org_id = e.org_id AND t.id = e.task_id
WHERE e.org_id = @org_id
  AND (sqlc.narg(agent_id)::uuid IS NULL OR e.agent_id = sqlc.narg(agent_id)::uuid)
  AND e.state = 'active'
  AND (e.expires_at IS NULL OR e.expires_at > now())
  AND (e.scope = 'agent' OR t.state NOT IN ('completed', 'canceled', 'failed'))
ORDER BY e.agent_id, e.created_at, e.id;

-- name: DecideAgentEnvironmentEntry :one
-- A human decides a pending entry: active (with an optional expiry) or denied.
UPDATE agent_environment_entries
SET state = @state, decided_by = @decided_by, decision_reason = @decision_reason,
    expires_at = sqlc.narg(expires_at)
WHERE org_id = @org_id AND id = @id AND state = 'pending'
RETURNING *;

-- name: RevokeAgentEnvironmentEntry :one
UPDATE agent_environment_entries
SET state = 'revoked', decided_by = @decided_by, decision_reason = @decision_reason
WHERE org_id = @org_id AND id = @id AND state IN ('pending', 'active')
RETURNING *;

-- name: SetAgentEnvironmentLevel :one
UPDATE agents SET environment_level = @level
WHERE org_id = @org_id AND id = @id AND status <> 'archived'
RETURNING *;

-- name: CountAgentEnvironmentEntries :one
-- The live entries of one agent by state, for the per-agent caps.
SELECT count(*) FILTER (WHERE state = 'active') AS active, count(*) FILTER (WHERE state = 'pending') AS pending
FROM agent_environment_entries
WHERE org_id = @org_id AND agent_id = @agent_id;
