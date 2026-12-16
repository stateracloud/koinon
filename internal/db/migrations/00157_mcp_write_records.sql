-- SPDX-License-Identifier: Apache-2.0
--
-- The per-run idempotency records of MCP writes (ADR 0029 "Repeating turns must be safe", issue #1899). A
-- resumed run may repeat the turns after its last saved turn. koinon-gateway sends each write of a run to its
-- target once: the first call starts a row, the end of the call finishes it, and a repeat of the same call in
-- the same run gets the recorded answer and does not reach the target. All gateway copies share the rows.
--
-- The key is the org, the run and the hex SHA-256 of the call (agent, target, tool and the arguments in
-- canonical JSON), and the outcome of the call. The row holds no argument, no result and no token value.
--
-- Only the gateway reads and writes it (migrations.GrantGateway). The gateway deletes a row 72 hours after its
-- run finished, or 72 hours after it started when Koinon knows no such run; a row of a run that has not finished
-- stays, because the run can still resume. The org and the run are kept as the text the gateway saw, with no foreign key, as in mcp_call_log.
--
-- Expand only (ADR 0085): a new table. An N-1 binary ignores it.

-- +goose Up

CREATE TABLE mcp_write_records (
    org_slug    text NOT NULL CHECK (length(org_slug) <= 128),
    run_id      text NOT NULL CHECK (length(run_id) <= 128),
    call_hash   text NOT NULL CHECK (call_hash ~ '^[0-9a-f]{64}$'),
    started_at  timestamptz NOT NULL DEFAULT now(),
    finished_at timestamptz,
    outcome     text CHECK (outcome IS NULL OR length(outcome) <= 32),
    PRIMARY KEY (org_slug, run_id, call_hash),
    CHECK ((finished_at IS NULL) = (outcome IS NULL))
);

CREATE INDEX mcp_write_records_started_at ON mcp_write_records (started_at);

ALTER TABLE mcp_call_log DROP CONSTRAINT mcp_call_log_outcome_check;
ALTER TABLE mcp_call_log ADD CONSTRAINT mcp_call_log_outcome_check
    CHECK (outcome IN ('ok', 'tool_error', 'refused_grant', 'refused_guard', 'upstream_error', 'card_changed',
                       'refused_busy', 'repeated'));

-- +goose Down

ALTER TABLE mcp_call_log DROP CONSTRAINT mcp_call_log_outcome_check;
ALTER TABLE mcp_call_log ADD CONSTRAINT mcp_call_log_outcome_check
    CHECK (outcome IN ('ok', 'tool_error', 'refused_grant', 'refused_guard', 'upstream_error', 'card_changed',
                       'refused_busy'));

DROP TABLE mcp_write_records;
