-- SPDX-License-Identifier: Apache-2.0
--
-- The warnings of a failed revocation of an MCP sign-in (ADR 0096 A4.3, amendment of 2026-12-14 for #1803; issue
-- #1803, slice 7 of #237). koinon-api deletes its copy of a sign-in also when the authorization server did not
-- confirm the revocation. Then it keeps one warning row: the Servers page shows it until an admin dismisses it, so
-- the operator can revoke Koinon's access at the provider by hand.
--
-- A row holds no token: the server, the issuer, the reason class and who removed the sign-in. The server can be
-- deleted already (a deleted server revokes its sign-in first), so its ID has no foreign key and its name is kept.
-- koinon-api writes, reads and deletes the rows (the default privileges of koinon_app); the gateway has no access.
--
-- Expand only (ADR 0085): a new table. An older binary ignores it.

-- +goose Up

CREATE TABLE mcp_sign_in_revocation_warnings (
    org_id        uuid        NOT NULL REFERENCES orgs (id) ON DELETE CASCADE,
    id            uuid        NOT NULL DEFAULT uuidv7(),
    mcp_server_id uuid        NOT NULL,
    server_name   text        NOT NULL CHECK (length(server_name) BETWEEN 1 AND 253),
    issuer        text        NOT NULL CHECK (issuer ~ '^https?://[^[:space:]]+$' AND length(issuer) <= 2048),
    reason        text        NOT NULL CHECK (reason IN ('no_endpoint', 'unreachable', 'error_response', 'gateway_unavailable')),
    removed_by    uuid        REFERENCES users (id) ON DELETE SET NULL,
    created_at    timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (org_id, id)
);

-- +goose Down

DROP TABLE mcp_sign_in_revocation_warnings;
