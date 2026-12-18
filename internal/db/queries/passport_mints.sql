-- SPDX-License-Identifier: Apache-2.0
--
-- The mint rows of the agent passport (ADR 0073 decision 10, amendment of 2026-12-10, P2.6; issue #1847).
--
-- Every query on an org-owned table takes @org_id (TestQueriesAreOrgScoped).

-- name: InsertPassportMint :exec
INSERT INTO passport_mints (jti, org_id, agent_id, run_id, audience, scope, tool, issued_at, expires_at)
VALUES (@jti, @org_id, @agent_id, sqlc.narg(run_id), @audience, sqlc.narg(scope), sqlc.narg(tool), @issued_at, @expires_at);
