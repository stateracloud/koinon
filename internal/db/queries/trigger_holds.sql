-- SPDX-License-Identifier: Apache-2.0
-- The holds of triggers whose runs parked on an MCP sign-in (ADR 0096 A3.2, A3.3; issue #1802).

-- name: HoldTrigger :execrows
-- A run that the trigger started parked on the sign-in of the server: the trigger is held, once.
INSERT INTO trigger_sign_in_holds (org_id, trigger_id, agent_id, mcp_server_id)
VALUES (@org_id, @trigger_id, @agent_id, @mcp_server_id)
ON CONFLICT (org_id, trigger_id) DO NOTHING;

-- name: GetTriggerHoldForUpdate :one
-- The hold of the trigger, locked until the fire or the Run now that reads it commits.
SELECT h.org_id, h.trigger_id, h.agent_id, h.mcp_server_id, h.held_at, h.skipped, s.name AS server_name
FROM trigger_sign_in_holds h
JOIN mcp_servers s ON s.org_id = h.org_id AND s.id = h.mcp_server_id
WHERE h.org_id = @org_id AND h.trigger_id = @trigger_id
FOR UPDATE OF h;

-- name: SkipHeldTrigger :exec
-- A due time of a held trigger: counted, no task (A3.2).
UPDATE trigger_sign_in_holds SET skipped = skipped + 1
WHERE org_id = @org_id AND trigger_id = @trigger_id;

-- name: ReleaseTriggerHold :one
DELETE FROM trigger_sign_in_holds
WHERE org_id = @org_id AND trigger_id = @trigger_id
RETURNING org_id, trigger_id, agent_id, mcp_server_id, held_at, skipped;

-- name: ReleaseTriggerHoldsOfServer :many
-- A sign-in to the server, or its delete, releases every hold that waits for it (A3.3).
DELETE FROM trigger_sign_in_holds
WHERE org_id = @org_id AND mcp_server_id = @mcp_server_id
RETURNING org_id, trigger_id, agent_id, mcp_server_id, held_at, skipped;

-- name: ReleaseTriggerHoldsUsable :many
-- The sweep of the holds (A3.3): a hold whose server has an `active` org sign-in again, is disabled or removed, or
-- that the agent may not use any more.
DELETE FROM trigger_sign_in_holds h
WHERE h.org_id = @org_id AND (
    EXISTS (SELECT 1 FROM mcp_servers s WHERE s.org_id = h.org_id AND s.id = h.mcp_server_id
            AND (s.admin_disabled_at IS NOT NULL OR s.removed_at IS NOT NULL))
    OR EXISTS (SELECT 1 FROM mcp_sign_ins si WHERE si.org_id = h.org_id AND si.mcp_server_id = h.mcp_server_id
               AND si.owner_kind = 'org' AND si.owner_id = h.org_id AND si.status = 'active')
    OR NOT EXISTS (SELECT 1 FROM agent_mcp_servers a WHERE a.org_id = h.org_id AND a.agent_id = h.agent_id
                   AND a.server_id = h.mcp_server_id))
RETURNING h.org_id, h.trigger_id, h.agent_id, h.mcp_server_id, h.held_at, h.skipped;

-- name: ReleaseTriggerHoldIfUsable :one
-- Run now on a held trigger (A3.6): the hold ends when the sweep would end it (ReleaseTriggerHoldsUsable). No row: the
-- hold stays, and Run now is refused.
DELETE FROM trigger_sign_in_holds h
WHERE h.org_id = @org_id AND h.trigger_id = @trigger_id AND (
    EXISTS (SELECT 1 FROM mcp_servers s WHERE s.org_id = h.org_id AND s.id = h.mcp_server_id
            AND (s.admin_disabled_at IS NOT NULL OR s.removed_at IS NOT NULL))
    OR EXISTS (SELECT 1 FROM mcp_sign_ins si WHERE si.org_id = h.org_id AND si.mcp_server_id = h.mcp_server_id
               AND si.owner_kind = 'org' AND si.owner_id = h.org_id AND si.status = 'active')
    OR NOT EXISTS (SELECT 1 FROM agent_mcp_servers a WHERE a.org_id = h.org_id AND a.agent_id = h.agent_id
                   AND a.server_id = h.mcp_server_id))
RETURNING h.org_id, h.trigger_id, h.agent_id, h.mcp_server_id, h.held_at, h.skipped;

-- name: ReleaseTriggerHoldsOfAgentExcept :many
-- The triggers of the agent that left its active version (A3.3): every hold of the agent whose trigger is not in
-- @kept (triggers.UUID of the triggers of the version in effect).
DELETE FROM trigger_sign_in_holds
WHERE org_id = @org_id AND agent_id = @agent_id AND NOT (trigger_id = ANY(@kept::uuid[]))
RETURNING org_id, trigger_id, agent_id, mcp_server_id, held_at, skipped;

-- name: ListTriggerHoldsOfAgent :many
-- The held triggers of the agent, for its trigger list.
SELECT h.trigger_id, h.mcp_server_id, s.name AS server_name, h.held_at, h.skipped
FROM trigger_sign_in_holds h
JOIN mcp_servers s ON s.org_id = h.org_id AND s.id = h.mcp_server_id
WHERE h.org_id = @org_id AND h.agent_id = @agent_id
ORDER BY h.held_at, h.trigger_id;

-- name: ListHeldAgentsOfOrg :many
-- The agents of the org that have a held trigger, for the sweep (runpark.ResolveUsableServers).
SELECT DISTINCT agent_id FROM trigger_sign_in_holds WHERE org_id = @org_id;

-- name: ListTriggerHoldsOfOrg :many
-- The held triggers of the org with what they skipped, for the "Sign in again" item (A3.2).
SELECT h.trigger_id, h.agent_id, a.display_name AS agent_name, h.mcp_server_id, h.held_at, h.skipped
FROM trigger_sign_in_holds h
JOIN agents a ON a.org_id = h.org_id AND a.id = h.agent_id
WHERE h.org_id = @org_id
ORDER BY h.held_at, h.trigger_id;
