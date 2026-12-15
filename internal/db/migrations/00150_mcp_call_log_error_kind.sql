-- SPDX-License-Identifier: Apache-2.0
--
-- The audit row of an MCP tool call that failed upstream records why, as one kind from a fixed set (issue
-- #1840): connect, connect_timeout, dns, tls, policy, timeout, reset, http_4xx, http_5xx, too_large, jsonrpc,
-- canceled or error.
-- The gateway finds the kind with typed checks on the error (package failkind). The column never holds the
-- text of an error: that text can hold a URL with a token. Every other row has the empty kind.
--
-- Expand only (ADR 0085): a new column with a default. An N-1 binary does not write it, so its rows have the
-- empty kind.

-- +goose Up

ALTER TABLE mcp_call_log ADD COLUMN error_kind text NOT NULL DEFAULT ''
    CHECK (error_kind IN ('', 'connect', 'connect_timeout', 'dns', 'tls', 'policy', 'timeout', 'reset', 'http_4xx',
                          'http_5xx', 'too_large', 'jsonrpc', 'canceled', 'error'));

-- +goose Down

ALTER TABLE mcp_call_log DROP COLUMN error_kind;
