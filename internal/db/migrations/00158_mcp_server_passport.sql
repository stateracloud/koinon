-- SPDX-License-Identifier: Apache-2.0
--
-- The passport setting of an org's MCP server (ADR 0073 decision 8; issue #1747, the maintainer's decision on its
-- point 2). When it is on, koinon-gateway sends that server an agent passport with each call. It is off by default
-- for every server that an org registers, because the record cannot tell a server that the org runs from a
-- third party's: sending the run, the user and the approval to a server is a disclosure in itself. Only an org admin
-- turns it on, and each change writes the audit event mcp_server.passport.set. Koinon's own tool servers are not
-- rows of this table and always get a passport.
--
-- A declared server (source 'secret') keeps the setting: its Secret does not carry it, as with the data class.
--
-- Expand only (ADR 0085): a new column with a default. An older binary ignores it.

-- +goose Up
ALTER TABLE mcp_servers ADD COLUMN passport boolean NOT NULL DEFAULT false;

-- +goose Down
ALTER TABLE mcp_servers DROP COLUMN passport;
