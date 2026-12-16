-- The per-run idempotency records of MCP writes (issue #1899). Only koinon-gateway runs these.

-- name: BeginMCPWriteRecord :execrows
-- Starts the record of a write. 0 rows: a record of the same call is there already.
INSERT INTO mcp_write_records (org_slug, run_id, call_hash)
VALUES (@org_slug, @run_id, @call_hash)
ON CONFLICT (org_slug, run_id, call_hash) DO NOTHING;

-- name: GetMCPWriteRecord :one
SELECT started_at, finished_at, outcome
FROM mcp_write_records
WHERE org_slug = @org_slug AND run_id = @run_id AND call_hash = @call_hash;

-- name: FinishMCPWriteRecord :execrows
-- Ends a started record. A record ends once.
UPDATE mcp_write_records
SET finished_at = now(), outcome = @outcome
WHERE org_slug = @org_slug AND run_id = @run_id AND call_hash = @call_hash AND finished_at IS NULL;

-- name: AbandonMCPWriteRecord :exec
-- Removes a started record whose call sent nothing to the target.
DELETE FROM mcp_write_records
WHERE org_slug = @org_slug AND run_id = @run_id AND call_hash = @call_hash AND finished_at IS NULL;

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
