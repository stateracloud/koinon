-- SPDX-License-Identifier: Apache-2.0
--
-- The mint rows of the agent passport (ADR 0073 decision 10; amendment of 2026-12-10, P2.6; issue #1847). The token
-- service in koinon-api writes one row for each passport payload it returns to koinon-gateway: the jti, the org,
-- the agent, the run (none when the actor has no run), the audience and the times. A row never holds a payload, a
-- passport or a claim value beyond these, and no log line or span holds one either.
--
-- Rows are kept as mcp_call_log rows are. There is no foreign key: a row outlives a deleted agent, run or org,
-- and joins a receiver's log by its jti.
--
-- Grants: the default privileges of the chart give koinon_app DML on it. koinon-gateway has no grant.
--
-- Expand only (ADR 0085): a new table.

-- +goose Up
CREATE TABLE passport_mints (
    jti        text        PRIMARY KEY CHECK (jti ~ '^[A-Za-z0-9_-]{22}$'),
    org_id     uuid        NOT NULL,
    agent_id   uuid        NOT NULL,
    run_id     uuid,
    audience   text        NOT NULL CHECK (audience <> '' AND length(audience) <= 2048),
    issued_at  timestamptz NOT NULL,
    expires_at timestamptz NOT NULL,
    CHECK (expires_at > issued_at)
);

CREATE INDEX passport_mints_run ON passport_mints (org_id, run_id, issued_at) WHERE run_id IS NOT NULL;
CREATE INDEX passport_mints_agent ON passport_mints (org_id, agent_id, issued_at);

-- +goose Down
DROP TABLE passport_mints;
