-- SPDX-License-Identifier: Apache-2.0
--
-- The class of an agent (ADR 0139 decision 6, issue #2004). internal/egressclass.HomeMark is the model of
-- these writes and of the parts of RecordAgentSandbox and SetSandboxRestore that keep the home mark.

-- name: MarkHomePrivateData :one
-- A reconciler pass renders a source of private data into the agent's sandbox: the present home, and a home
-- that is being made, hold private data. Written before the gateway state and the sandbox work of the pass.
-- The mark only goes up; a new, empty home (RecordAgentSandbox) starts a new one.
UPDATE agent_sandboxes
SET private_data_held = true,
    private_data_next = true,
    private_data_generation = home_generation
WHERE org_id = @org_id AND agent_id = @agent_id
RETURNING *;

-- name: StartEmptyHomeMark :one
-- The reconciler makes a sandbox with no home to restore: the new home holds what the pass renders into it.
-- RecordAgentSandbox moves this to private_data_held when it records the new generation. With a restore pending
-- the new sandbox keeps the home and its mark (RecordAgentSandbox keeps the generation), so the row does not
-- change, also when the caller read it before the restore was set: a mark never goes down inside one home.
-- No row: a restore is pending.
UPDATE agent_sandboxes
SET private_data_next = @listed::bool
WHERE org_id = @org_id AND agent_id = @agent_id AND restore_checkpoint_id IS NULL
RETURNING *;

-- name: SetAgentEgressClassStrict :one
-- The choice of an org admin to make the agent listed. The caller audits it.
UPDATE agents
SET egress_class_strict = @strict::bool
WHERE org_id = @org_id AND id = @id
RETURNING *;

-- name: ListAgentEgressLinks :many
-- The sources of private data of an agent that an admin links to it apart from its version: the org MCP
-- servers it can call (each one, whatever its exposes_private_data says) and the remote agents it can call.
-- A removed MCP server is not one the agent can call.
SELECT 'mcp_server'::text AS kind, s.name::text AS name
FROM agent_mcp_servers a
JOIN mcp_servers s ON s.org_id = a.org_id AND s.id = a.server_id
WHERE a.org_id = @org_id AND a.agent_id = @agent_id AND s.removed_at IS NULL
UNION ALL
SELECT 'remote_agent'::text AS kind, r.name::text AS name
FROM agent_remote_agents a
JOIN remote_agents r ON r.org_id = a.org_id AND r.id = a.remote_agent_id
WHERE a.org_id = @org_id AND a.agent_id = @agent_id
ORDER BY kind, name;

-- name: ForgetCleanHomeMarks :execrows
-- ForgetCleanHomeMarks is egressclass.HomeMark.DatabaseRestored for every home: koinon-api runs it when it
-- starts in restore hold. A clean mark becomes unknown (NULL); a held mark stays.
UPDATE agent_sandboxes
SET private_data_held = CASE WHEN private_data_held THEN true END,
    private_data_next = CASE WHEN private_data_next THEN true END
WHERE private_data_held IS FALSE OR private_data_next IS FALSE;

-- name: ListEgressLinkedAgents :many
-- ListEgressLinkedAgents is ListAgentEgressLinks for every agent of every org, for one reconciler pass.
SELECT a.org_id, a.agent_id, 'mcp_server'::text AS kind, s.name::text AS name
FROM agent_mcp_servers a
JOIN mcp_servers s ON s.org_id = a.org_id AND s.id = a.server_id
WHERE s.removed_at IS NULL
UNION ALL
SELECT a.org_id, a.agent_id, 'remote_agent'::text AS kind, r.name::text AS name
FROM agent_remote_agents a
JOIN remote_agents r ON r.org_id = a.org_id AND r.id = a.remote_agent_id
ORDER BY org_id, agent_id, kind, name;

-- name: MarkHomeRestoringFrom :exec
-- koinon-agentd restores a checkpoint of home generation @generation into the agent's home. It restores the newest
-- checkpoint that restores, of any home generation, so it writes this before the first byte of each one reaches
-- the sandbox. A checkpoint of another home can hold what that home held: a clean mark becomes unknown
-- (internal/egressclass.HomeMark.RestoreFrom), as in SetSandboxRestore and RestoreFromMark.
UPDATE agent_sandboxes
SET private_data_held = NULL
WHERE org_id = @org_id AND agent_id = @agent_id AND private_data_held = false
  AND nullif(@generation::text, '') IS DISTINCT FROM home_generation;
