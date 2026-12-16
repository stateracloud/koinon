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
-- matches is the number of tools of a search_tools call, NULL for every other call.
INSERT INTO mcp_call_log (org_slug, agent, target, tool, outcome, verdict, credential_kind, recipient_key_id, duration_ms, matches, error_kind)
VALUES (@org_slug, @agent, @target, @tool, @outcome, @verdict, @credential_kind, @recipient_key_id, @duration_ms, sqlc.narg(matches), @error_kind);

-- name: TouchGatewayStateCopy :exec
-- A gateway copy is live now (Report; stream_id is empty there).
INSERT INTO gateway_state_copies (copy_id, last_seen, serves_mcp, serves_model, stream_id) VALUES (@copy_id, now(), @serves_mcp, @serves_model, @stream_id)
ON CONFLICT (copy_id) DO UPDATE SET last_seen = now(), serves_mcp = EXCLUDED.serves_mcp, serves_model = EXCLUDED.serves_model, stream_id = EXCLUDED.stream_id;

-- name: DeleteGatewayStateCopy :exec
-- Only the stream that touched the row last removes it.
DELETE FROM gateway_state_copies WHERE copy_id = @copy_id AND stream_id = @stream_id;

-- name: ListLiveGatewayStateCopies :many
-- The copies seen within @max_age_seconds (the database clock, so replicas need no common clock).
-- @half is 'mcp' or 'model': only the copies that serve that half. Any other value: every live copy.
SELECT copy_id FROM gateway_state_copies
WHERE last_seen > now() - make_interval(secs => @max_age_seconds::int)
  AND (@half::text NOT IN ('mcp', 'model') OR (@half::text = 'mcp' AND serves_mcp) OR (@half::text = 'model' AND serves_model))
ORDER BY copy_id;

-- name: ListLaggingGatewayStateCopies :many
-- The live copies (as ListLiveGatewayStateCopies) for which some stored revision is unacked although it
-- was stored @lag_seconds ago or more (the database clock). The bound runs from the OLDEST unacked
-- revision: a newer revision does not restart it, so a stuck copy lags during a burst of publishes too.
-- An ack covers every earlier revision of its half, so "unacked" means newer than the copy's newest ack,
-- and the scan reads only those revisions (the primary key range; at most the 100 that pruning keeps).
-- @half is 'mcp' or 'model': the ack must be of that half, so a copy that serves both halves lags for the
-- half whose apply keeps failing although the other half acks. Any other value: an ack of either half counts.
-- A copy with no ack of the half yet is new: it lags as soon as any revision is stored, without the bound,
-- because it is not ready before its first ack and gets no traffic (ADR 0132). An ack of the newest
-- revision readmits. is_new is true for such a copy, so the caller can tell it apart from a copy that lags
-- after an ack (a new copy is normal at every rollout and is not a warning).
SELECT c.copy_id,
  NOT EXISTS (
    SELECT 1 FROM gateway_state_acks a3
    WHERE a3.copy_id = c.copy_id AND (@half::text NOT IN ('mcp', 'model') OR a3.half = @half::text)) AS is_new
FROM gateway_state_copies c
WHERE c.last_seen > now() - make_interval(secs => @max_age_seconds::int)
  AND (@half::text NOT IN ('mcp', 'model') OR (@half::text = 'mcp' AND c.serves_mcp) OR (@half::text = 'model' AND c.serves_model))
  AND EXISTS (
    SELECT 1 FROM gateway_state_revisions r
    WHERE r.revision > COALESCE((
        SELECT max(a.revision) FROM gateway_state_acks a
        WHERE a.copy_id = c.copy_id AND (@half::text NOT IN ('mcp', 'model') OR a.half = @half::text)), 0)
      AND (r.created_at <= now() - make_interval(secs => @lag_seconds::int)
           OR NOT EXISTS (
             SELECT 1 FROM gateway_state_acks a2
             WHERE a2.copy_id = c.copy_id AND (@half::text NOT IN ('mcp', 'model') OR a2.half = @half::text))))
ORDER BY c.copy_id;

-- name: PruneGatewayStateCopies :execrows
DELETE FROM gateway_state_copies WHERE last_seen < now() - make_interval(secs => @max_age_seconds::int);

-- name: UpsertGatewayStateFaults :execrows
-- Stores the credential fault list of one copy and half when its generation is higher than the stored one
-- (a Report that arrives late never overwrites a newer list). Returns 1 when the row changed.
INSERT INTO gateway_state_faults (copy_id, half, generation, revision, faults)
VALUES (@copy_id, @half, @generation, @revision, @faults)
ON CONFLICT (copy_id, half) DO UPDATE
SET generation = EXCLUDED.generation, revision = EXCLUDED.revision, faults = EXCLUDED.faults, updated_at = now()
WHERE gateway_state_faults.generation < EXCLUDED.generation;

-- name: ListGatewayStateFaults :many
-- The newest fault list of each of the given copies for @half (rows with an empty list included).
SELECT copy_id, half, generation, revision, faults FROM gateway_state_faults
WHERE half = @half AND copy_id = ANY(@copy_ids::text[])
ORDER BY copy_id;

-- name: DeleteGatewayStateFaultsOfCopy :exec
DELETE FROM gateway_state_faults WHERE copy_id = @copy_id;

-- name: PruneGatewayStateFaults :execrows
-- Removes the fault lists of copies that have no live row any more.
DELETE FROM gateway_state_faults f
WHERE NOT EXISTS (SELECT 1 FROM gateway_state_copies c WHERE c.copy_id = f.copy_id);

-- name: InsertGatewaySealedEnvelope :exec
-- Stores one seal. A row never changes: the same (org, id, hash) is the same envelope, so a repeat is a no-op.
INSERT INTO gateway_sealed_envelopes (org_id, id, hash, kind, recipient_key_id, envelope)
VALUES (@org_id, @id, @hash, @kind, @recipient_key_id, @envelope)
ON CONFLICT (org_id, id, hash) DO NOTHING;

-- name: LinkGatewayStateRevisionEnvelopes :execrows
-- Records that revision names each of the given envelopes. @refs are "<org id> <id> <hash>" (single spaces;
-- an id never holds a space). Returns how many of them exist, so the caller can refuse a revision that
-- names an envelope that is not stored.
INSERT INTO gateway_state_revision_envelopes (revision, org_id, id, hash)
-- An index join on the primary key of the envelopes: the cost follows the refs, not the table.
SELECT @revision::bigint, e.org_id, e.id, e.hash
FROM unnest(@refs::text[]) AS r(k)
JOIN gateway_sealed_envelopes e
  ON e.org_id = split_part(r.k, ' ', 1)::uuid AND e.id = split_part(r.k, ' ', 2) AND e.hash = split_part(r.k, ' ', 3)
ON CONFLICT DO NOTHING;

-- name: ListNamedGatewaySealedEnvelopes :many
-- The envelopes among the given refs (as above) that a stored revision names, or that one named until less
-- than @grace_seconds ago. A copy may fetch only these. Every row was named when it was stored (the publisher
-- stores an envelope and its link in one transaction), so a set unnamed_at always means "a revision named it
-- before": the grace lets a copy that read a revision just before its retention still fetch what it names.
SELECT e.org_id, e.id, e.hash, e.kind, e.envelope
FROM unnest(@refs::text[]) AS r(k)
JOIN gateway_sealed_envelopes e
  ON e.org_id = split_part(r.k, ' ', 1)::uuid AND e.id = split_part(r.k, ' ', 2) AND e.hash = split_part(r.k, ' ', 3)
WHERE EXISTS (
    SELECT 1 FROM gateway_state_revision_envelopes l
    WHERE l.org_id = e.org_id AND l.id = e.id AND l.hash = e.hash)
   OR e.unnamed_at > now() - make_interval(secs => @grace_seconds::int);

-- name: GetGatewayStateCopyHalves :one
-- The halves a copy serves, as its last Report said. No row: the copy never reported (or left).
SELECT serves_mcp, serves_model FROM gateway_state_copies WHERE copy_id = @copy_id;

-- name: MarkUnnamedGatewaySealedEnvelopes :execrows
-- Retention step 1: an envelope that no stored revision names gets the time it was first seen so.
UPDATE gateway_sealed_envelopes e SET unnamed_at = now()
WHERE e.unnamed_at IS NULL
  AND NOT EXISTS (SELECT 1 FROM gateway_state_revision_envelopes l
                  WHERE l.org_id = e.org_id AND l.id = e.id AND l.hash = e.hash);

-- name: ClearNamedGatewaySealedEnvelopes :execrows
-- Retention step 2: an envelope that a stored revision names again is no longer unnamed.
UPDATE gateway_sealed_envelopes e SET unnamed_at = NULL
WHERE e.unnamed_at IS NOT NULL
  AND EXISTS (SELECT 1 FROM gateway_state_revision_envelopes l
              WHERE l.org_id = e.org_id AND l.id = e.id AND l.hash = e.hash);

-- name: PruneGatewaySealedEnvelopes :execrows
-- Retention step 3: an envelope that was unnamed for @grace_seconds goes.
DELETE FROM gateway_sealed_envelopes e
WHERE e.unnamed_at < now() - make_interval(secs => @grace_seconds::int)
  AND NOT EXISTS (SELECT 1 FROM gateway_state_revision_envelopes l
                  WHERE l.org_id = e.org_id AND l.id = e.id AND l.hash = e.hash);
