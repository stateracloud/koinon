-- SPDX-License-Identifier: Apache-2.0
--
-- The tool surface of an agent (ADR 0132, amendment of 2026-12-14 for #1918; issue #1920, slice 3 of #1917).
--
--  - agents.tool_surface: 'full' (the default: tools/list gives every tool the agent may call) or 'progressive'
--    (tools/list gives only search_tools and call_tool). A setting of the agent, not of a version.
--  - mcp_call_log.matches: the number of tools that a search_tools call gave. NULL for every other call. The row of
--    a search has no target and never holds the query.
--
-- Expand only (ADR 0085): two new columns with a default or NULL. An N-1 binary does not read or write them; its
-- agents have the full surface, as before.

-- +goose Up

ALTER TABLE agents ADD COLUMN tool_surface text NOT NULL DEFAULT 'full' CHECK (tool_surface IN ('full', 'progressive'));

ALTER TABLE mcp_call_log ADD COLUMN matches integer CHECK (matches >= 0);

-- +goose Down

ALTER TABLE mcp_call_log DROP COLUMN matches;

ALTER TABLE agents DROP COLUMN tool_surface;
