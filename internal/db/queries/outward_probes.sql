-- SPDX-License-Identifier: Apache-2.0

-- name: LockOrgOutwardProbes :exec
-- The domain lock of the outward probe limit of one org (internal/probelimit), taken before the org's audit chain
-- head: two calls of one org count and record their probe one after the other, across API replicas.
SELECT pg_advisory_xact_lock(hashtextextended('outward-probe:' || (sqlc.arg(org_id)::uuid)::text, 0));

-- name: CountOrgOutwardProbes :one
-- The outward probes of the org in the last window_seconds, by the database's clock: its audit events of the
-- action outward.probe. The index audit_events_time limits the read to the window. created_at is now(), the start of
-- the writing transaction, so the window is measured from now() too: a transaction that waited for the lock counts
-- from its own start, which counts more events, never fewer.
SELECT count(*)::bigint AS probes FROM audit_events
WHERE org_id = sqlc.arg(org_id)::uuid
  AND created_at > now() - make_interval(secs => sqlc.arg(window_seconds)::float8)
  AND action = 'outward.probe';
