-- SPDX-License-Identifier: Apache-2.0
--
-- The per-run idempotency records of MCP writes (ADR 0029 "Repeating turns must be safe", issue #1899). A
-- resumed run may repeat the turns after its last saved turn. A call starts a row, and the end of the call
-- finishes it. attempt is the attempt of the run (runs.epoch) whose harness made the call. In the same attempt
-- an identical call is sent again and starts the row again; prior_outcome keeps the outcome of the earlier call
-- until the new one ends. The first identical call of a later attempt does not reach the target: it gets an
-- answer that names the recorded outcome, or says that the outcome is unknown, and moves the row to its
-- attempt. All gateway copies share the rows.
--
-- The key is the org, the run and the hex SHA-256 of the call (agent, target, tool and the arguments in
-- canonical JSON). The row holds no argument, no result and no token value.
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
    call_hash     text NOT NULL CHECK (call_hash ~ '^[0-9a-f]{64}$'),
    attempt       bigint NOT NULL CHECK (attempt >= 0),
    started_at    timestamptz NOT NULL DEFAULT now(),
    finished_at   timestamptz,
    outcome       text CHECK (outcome IS NULL OR length(outcome) <= 32),
    prior_outcome text CHECK (prior_outcome IS NULL OR length(prior_outcome) <= 32),
    PRIMARY KEY (org_slug, run_id, call_hash),
    CHECK ((finished_at IS NULL) = (outcome IS NULL)),
    CHECK (prior_outcome IS NULL OR finished_at IS NULL)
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
