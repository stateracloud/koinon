-- The per-run idempotency records of MCP writes (issue #1899). Only koinon-gateway runs these.

-- name: GetRunAttempt :one
-- The current attempt of a run: the epoch of its current owner. The gateway reads it for each write.
SELECT r.epoch
FROM runs AS r
JOIN orgs AS o ON o.id = r.org_id
WHERE o.slug = @org_slug AND r.id = @run_id::uuid;

-- name: BeginMCPWriteRecord :execrows
-- Starts the record of a write. 0 rows: a record of the same call is there already.
INSERT INTO mcp_write_records (org_slug, run_id, call_hash, attempt)
VALUES (@org_slug, @run_id, @call_hash, @attempt)
ON CONFLICT (org_slug, run_id, call_hash) DO NOTHING;

-- name: LockMCPWriteRecord :one
-- Reads a record and holds it until the end of the transaction, so two calls never decide on one record at the
-- same time.
SELECT attempt, started_at, finished_at, outcome
FROM mcp_write_records
WHERE org_slug = @org_slug AND run_id = @run_id AND call_hash = @call_hash
FOR UPDATE;

-- name: RestartMCPWriteRecord :exec
-- Starts a finished record again in the same attempt. prior_outcome keeps the outcome until the new call ends.
UPDATE mcp_write_records
SET started_at = now(), finished_at = NULL, prior_outcome = outcome, outcome = NULL
WHERE org_slug = @org_slug AND run_id = @run_id AND call_hash = @call_hash AND finished_at IS NOT NULL;

-- name: MoveMCPWriteRecord :exec
-- Moves a record to a later attempt after its first repeat there was blocked. A record that has no result gets
-- the outcome unknown; the end of its call in the earlier attempt no longer matches it.
UPDATE mcp_write_records
SET attempt = @attempt, finished_at = COALESCE(finished_at, now()), outcome = COALESCE(outcome, 'unknown'),
    prior_outcome = NULL
WHERE org_slug = @org_slug AND run_id = @run_id AND call_hash = @call_hash AND attempt < @attempt;

-- name: FinishMCPWriteRecord :execrows
-- Ends a record that is started in the attempt. A record ends once per start.
UPDATE mcp_write_records
SET finished_at = now(), outcome = @outcome, prior_outcome = NULL
WHERE org_slug = @org_slug AND run_id = @run_id AND call_hash = @call_hash AND attempt = @attempt
  AND finished_at IS NULL;

-- name: AbandonMCPWriteRecord :exec
-- Removes a new record whose call sent nothing to the target.
DELETE FROM mcp_write_records
WHERE org_slug = @org_slug AND run_id = @run_id AND call_hash = @call_hash AND attempt = @attempt
  AND finished_at IS NULL AND prior_outcome IS NULL;

-- name: RevertMCPWriteRecord :exec
-- Gives a started-again record whose call sent nothing its earlier outcome back.
UPDATE mcp_write_records
SET finished_at = now(), outcome = prior_outcome, prior_outcome = NULL
WHERE org_slug = @org_slug AND run_id = @run_id AND call_hash = @call_hash AND attempt = @attempt
  AND finished_at IS NULL AND prior_outcome IS NOT NULL;

-- name: PruneMCPWriteRecords :execrows
-- Removes up to @max_rows records whose run can no longer resume: the run finished before @before, or Koinon
-- knows no such run and the record started before @before. A record of a run that has not finished stays.
DELETE FROM mcp_write_records AS w
WHERE w.ctid IN (
    SELECT r.ctid
    FROM mcp_write_records AS r
    LEFT JOIN orgs AS o ON o.slug = r.org_slug
    LEFT JOIN runs AS u ON u.org_id = o.id AND u.id::text = r.run_id
    WHERE r.started_at < @before::timestamptz
      AND (u.id IS NULL OR u.finished_at < @before::timestamptz)
    ORDER BY r.started_at
    LIMIT @max_rows::int
);
