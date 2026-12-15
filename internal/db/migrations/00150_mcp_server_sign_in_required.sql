-- SPDX-License-Identifier: Apache-2.0
--
-- The mark of a remote MCP server that asks each user to sign in with OAuth (ADR 0096, amendment of 2026-12-14 for
-- #1801, item 1; issue #1805). koinon-api sets it when it adds the server, or when the URL, transport or TLS trust
-- of the server changes, from the add-time check: a 401 that names the protected resource metadata (RFC 9728).
-- A server with the mark and no active org sign-in waits for a sign-in: the UI says "needs sign-in", and a run of an
-- agent that may use it parks before its sandbox. A server that is not marked parks a run only through its sign-in
-- row, as before.

-- +goose Up

ALTER TABLE mcp_servers ADD COLUMN sign_in_required boolean NOT NULL DEFAULT false;

-- +goose Down

ALTER TABLE mcp_servers DROP COLUMN sign_in_required;
