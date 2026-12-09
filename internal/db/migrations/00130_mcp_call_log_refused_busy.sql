-- SPDX-License-Identifier: Apache-2.0
--
-- The audit row of a tool call can have the outcome refused_busy (issue 1359, ADR 0097 decision 14): the
-- calling org, or the koinon-gateway copy, had the most calls in flight that it allows, so the call was
-- refused before any message went upstream.
--
-- Expand only (ADR 0085): the check allows one more value. An N-1 binary writes only the old values, which
-- the new check allows too.

-- +goose Up

ALTER TABLE mcp_call_log DROP CONSTRAINT mcp_call_log_outcome_check;
ALTER TABLE mcp_call_log ADD CONSTRAINT mcp_call_log_outcome_check
    CHECK (outcome IN ('ok', 'tool_error', 'refused_grant', 'refused_guard', 'upstream_error', 'card_changed',
                       'refused_busy'));

-- +goose Down

ALTER TABLE mcp_call_log DROP CONSTRAINT mcp_call_log_outcome_check;
ALTER TABLE mcp_call_log ADD CONSTRAINT mcp_call_log_outcome_check
    CHECK (outcome IN ('ok', 'tool_error', 'refused_grant', 'refused_guard', 'upstream_error', 'card_changed'));
