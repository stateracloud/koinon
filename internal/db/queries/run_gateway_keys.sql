-- SPDX-License-Identifier: Apache-2.0
--
-- A gateway key per run (ADR 0073 decision 7, #1737). koinon-reconciler is the only writer. Org-owned.

-- name: ListRunKeyRuns :many
-- The runs of an agent that hold a per-run key: each run that is starting or running, and a parked run
-- until it has been parked for @idle_seconds at @now. With each, its live key, if it has one. The run that
-- is executing comes first: of the starting and running runs (one at a time, ADR 0009), the one claimed
-- last.
SELECT r.id, r.state, k.key_id, k.key_hash
FROM runs r
LEFT JOIN run_gateway_keys k ON k.org_id = r.org_id AND k.run_id = r.id AND k.revoked_at IS NULL
WHERE r.org_id = @org_id AND r.agent_id = @agent_id
  AND (r.state IN ('starting', 'running')
       OR (r.state = 'parked' AND r.parked_at IS NOT NULL
           AND r.parked_at > sqlc.arg(now)::timestamptz - make_interval(secs => sqlc.arg(idle_seconds)::integer)))
ORDER BY (r.state IN ('starting', 'running')) DESC, r.claimed_at DESC NULLS LAST, r.id DESC;

-- name: InsertRunGatewayKey :exec
-- Records a new key of a run. The material is never stored. @now is the reconciler's clock, the one
-- RevokeRunGatewayKeys stamps revoked_at with.
INSERT INTO run_gateway_keys (org_id, key_id, agent_id, run_id, key_hash, issued_at)
VALUES (@org_id, @key_id, @agent_id, @run_id, @key_hash, sqlc.arg(now)::timestamptz);

-- name: RevokeRunGatewayKeys :many
-- Revokes the live keys of the agent's runs that are not in @keep: the runs that ended or parked past the
-- idle timeout, every run of an agent that is not active. Returns the revoked keys. @now is the reconciler's
-- clock, the one ListRunKeyRuns measures the park with.
UPDATE run_gateway_keys
SET revoked_at = sqlc.arg(now)::timestamptz
WHERE org_id = @org_id AND agent_id = @agent_id AND revoked_at IS NULL
  AND NOT (run_id = ANY(@keep::uuid[]))
RETURNING key_id, run_id;
