-- SPDX-License-Identifier: Apache-2.0
--
-- The sink catalog link of an MCP server (issue #1065, ADR 0092 amendment 2026-12-14).
--
-- mcp_server_sink_catalog holds at most one row per server: the catalog entry an admin linked the
-- server to, who linked it and when. Linking and unlinking are audited. A change of the server's
-- URL removes the row. The gateway's role does not read it: the catalog's declarations are written
-- into the mcp_tools rows, which the gateway reads already.
--
-- mcp_tools.declaration_source says who set the declaration of a tool: 'admin' (the API), 'catalog'
-- (a linked catalog entry) or NULL (the default). The catalog never writes over an admin's
-- declaration. Every query that writes a default declaration (a new tool, a text change, a change
-- of the server's URL) writes external-high, fixed, no address arguments and the server's legs. Only
-- an admin (the admin or Connect API) wrote any other declaration before this column existed, so
-- those rows get 'admin'. An admin's declaration that is the default stays NULL: it cannot be told
-- from the default.
--
-- Expand only (ADR 0085): a new table and a nullable column.

-- +goose Up

CREATE TABLE mcp_server_sink_catalog (
    org_id    uuid NOT NULL,
    server_id uuid NOT NULL,
    entry     text NOT NULL CHECK (entry ~ '^[a-z0-9][a-z0-9-]{0,62}$'),
    linked_by text NOT NULL,
    linked_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (org_id, server_id),
    FOREIGN KEY (org_id, server_id) REFERENCES mcp_servers (org_id, id) ON DELETE CASCADE
);

ALTER TABLE mcp_tools
    ADD COLUMN declaration_source text CHECK (declaration_source IN ('admin', 'catalog'));

UPDATE mcp_tools SET declaration_source = 'admin'
WHERE NOT (sink_class = 'external-high' AND sink_derivation = 'fixed' AND cardinality(address_args) = 0
           AND result_untrusted_input IS NULL AND result_private_data IS NULL);

-- +goose Down

ALTER TABLE mcp_tools DROP COLUMN declaration_source;

DROP TABLE mcp_server_sink_catalog;
