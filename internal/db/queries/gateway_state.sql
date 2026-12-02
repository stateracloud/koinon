-- SPDX-License-Identifier: Apache-2.0
--
-- The State stream's revisions and acks (ADR 0097 decision 2.1). Install-wide tables: no org_id.

-- name: LockGatewayStatePublish :exec
-- Serialises publishers for the length of the transaction. The reconciler leads alone, but a lost
-- lease can leave two for a moment, and "only when it differs from the latest" must not race.
SELECT pg_advisory_xact_lock(hashtextextended('koinon.gateway_state_revisions', 0));

-- name: GetLatestGatewayStateRevision :one
SELECT revision, snapshot, digest, created_at FROM gateway_state_revisions
ORDER BY revision DESC
LIMIT 1;

-- name: InsertGatewayStateRevision :one
INSERT INTO gateway_state_revisions (snapshot, digest) VALUES (@snapshot, @digest)
RETURNING revision;

-- name: NotifyGatewayStateRevision :exec
SELECT pg_notify('koinon_gateway_state', @payload::text);

-- name: PruneGatewayStateRevisions :execrows
-- Keeps the newest @keep revisions and drops any older than @max_age_seconds; never the newest one.
-- Their acks go with them.
DELETE FROM gateway_state_revisions
WHERE revision < (SELECT max(revision) FROM gateway_state_revisions)
  AND (revision NOT IN (SELECT revision FROM gateway_state_revisions ORDER BY revision DESC LIMIT @keep::int)
       OR created_at < now() - make_interval(secs => @max_age_seconds::int));

-- name: AckGatewayStateRevision :exec
INSERT INTO gateway_state_acks (copy_id, revision, half)
VALUES (@copy_id, @revision, @half)
ON CONFLICT DO NOTHING;

-- name: AckGatewayStateRevisionIfStored :one
-- The ack of Report: no error for a revision that is not stored (pruned, or never published), because
-- that must not abort the transaction that also touches the live row. stored says the revision exists;
-- inserted says this call made the ack (a repeated ack inserts nothing).
WITH ins AS (
    INSERT INTO gateway_state_acks (copy_id, revision, half)
    SELECT @copy_id::text, r.revision, @half::text FROM gateway_state_revisions r WHERE r.revision = @revision::bigint
    ON CONFLICT DO NOTHING
    RETURNING 1
)
SELECT EXISTS (SELECT 1 FROM gateway_state_revisions WHERE revision = @revision::bigint) AS stored,
       EXISTS (SELECT 1 FROM ins) AS inserted;

-- name: GetLatestGatewayStateRevisionNumber :one
-- A separate statement after the writes of Report: at READ COMMITTED it sees every revision that
-- committed before it started, which is after the copy sent its request.
SELECT COALESCE(max(revision), 0)::bigint FROM gateway_state_revisions;

-- name: CountGatewayCopiesAcked :one
-- How many of the given copies confirmed @half at @revision or later (an ack covers every earlier
-- revision of its half).
SELECT count(DISTINCT copy_id) FROM gateway_state_acks
WHERE half = @half AND revision >= @revision AND copy_id = ANY(@copy_ids::text[]);

-- name: InsertMCPCallLog :exec
-- One row per tool call the gateway served. No arguments, results or token values (ADR 0097).
INSERT INTO mcp_call_log (org_slug, agent, target, tool, outcome, verdict, credential_kind, recipient_key_id, duration_ms)
VALUES (@org_slug, @agent, @target, @tool, @outcome, @verdict, @credential_kind, @recipient_key_id, @duration_ms);

-- name: TouchGatewayStateCopy :exec
-- A gateway copy is live now (Report; stream_id is empty there).
INSERT INTO gateway_state_copies (copy_id, last_seen, serves_mcp, stream_id) VALUES (@copy_id, now(), @serves_mcp, @stream_id)
ON CONFLICT (copy_id) DO UPDATE SET last_seen = now(), serves_mcp = EXCLUDED.serves_mcp, stream_id = EXCLUDED.stream_id;

-- name: DeleteGatewayStateCopy :exec
-- Only the stream that touched the row last removes it.
DELETE FROM gateway_state_copies WHERE copy_id = @copy_id AND stream_id = @stream_id;

-- name: ListLiveGatewayStateCopies :many
-- The copies seen within @max_age_seconds (the database clock, so replicas need no common clock).
-- With @mcp_only, only the copies that serve the MCP half.
SELECT copy_id FROM gateway_state_copies
WHERE last_seen > now() - make_interval(secs => @max_age_seconds::int)
  AND (NOT @mcp_only::bool OR serves_mcp)
ORDER BY copy_id;

-- name: ListLaggingGatewayStateCopies :many
-- The live copies (as ListLiveGatewayStateCopies) for which some stored revision is unacked although it
-- was stored @lag_seconds ago or more (the database clock). The bound runs from the OLDEST unacked
-- revision: a newer revision does not restart it, so a stuck copy lags during a burst of publishes too.
-- An ack covers every earlier revision of its half, so "unacked" means newer than the copy's newest ack,
-- and the scan reads only those revisions (the primary key range; at most the 100 that pruning keeps).
-- With @mcp_only the ack must be of the MCP half (a copy whose ApplyMCP keeps failing lags for HALF_MCP
-- although its model half acks); otherwise either half counts. An ack of the newest revision readmits.
SELECT c.copy_id FROM gateway_state_copies c
WHERE c.last_seen > now() - make_interval(secs => @max_age_seconds::int)
  AND (NOT @mcp_only::bool OR c.serves_mcp)
  AND EXISTS (
    SELECT 1 FROM gateway_state_revisions r
    WHERE r.revision > COALESCE((
        SELECT max(a.revision) FROM gateway_state_acks a
        WHERE a.copy_id = c.copy_id AND (NOT @mcp_only::bool OR a.half = 'mcp')), 0)
      AND r.created_at <= now() - make_interval(secs => @lag_seconds::int))
ORDER BY c.copy_id;

-- name: PruneGatewayStateCopies :execrows
DELETE FROM gateway_state_copies WHERE last_seen < now() - make_interval(secs => @max_age_seconds::int);
