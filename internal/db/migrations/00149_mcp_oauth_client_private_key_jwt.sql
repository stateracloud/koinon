-- SPDX-License-Identifier: Apache-2.0
--
-- private_key_jwt as a client authentication method of an MCP OAuth client (ADR 0096, amendment of 2026-12-14 for
-- #1806, A6.5). Such a client signs a client assertion with a client-assertion key of the gateway and has no
-- client secret.
--
--  - token_endpoint_auth_method also takes `private_key_jwt`. The check of 00135 had no name; it gets one here.
--  - mcp_oauth_clients_key_no_secret: a private_key_jwt client stores no client secret.
--  - assertion_audience: the aud of the client assertions. `issuer` (the default, RFC 7523 as updated) or
--    `token_endpoint`, for authorization servers that want the token endpoint URL. Only an admin-entered
--    private_key_jwt client has `token_endpoint`; a DCR client always sends the issuer.
--  - mcp_oauth_clients_issuer_client_id: an OAuth client's issuer and client ID belong to one org. A client
--    registration is one org's: the authorization server gave the client ID to that org, and a sign-in with it acts
--    for that org.

-- +goose Up

ALTER TABLE mcp_oauth_clients DROP CONSTRAINT mcp_oauth_clients_token_endpoint_auth_method_check;
ALTER TABLE mcp_oauth_clients ADD CONSTRAINT mcp_oauth_clients_auth_method
    CHECK (token_endpoint_auth_method IN ('none', 'client_secret_basic', 'client_secret_post', 'private_key_jwt'));
ALTER TABLE mcp_oauth_clients ADD CONSTRAINT mcp_oauth_clients_key_no_secret
    CHECK (token_endpoint_auth_method <> 'private_key_jwt' OR client_secret IS NULL);
ALTER TABLE mcp_oauth_clients ADD COLUMN assertion_audience text NOT NULL DEFAULT 'issuer'
    CONSTRAINT mcp_oauth_clients_assertion_audience CHECK (assertion_audience IN ('issuer', 'token_endpoint'));
ALTER TABLE mcp_oauth_clients ADD CONSTRAINT mcp_oauth_clients_audience_of_admin_key
    CHECK (assertion_audience = 'issuer' OR (token_endpoint_auth_method = 'private_key_jwt' AND source = 'admin'));
ALTER TABLE mcp_oauth_clients ADD CONSTRAINT mcp_oauth_clients_issuer_client_id UNIQUE (issuer, client_id);

-- +goose Down

ALTER TABLE mcp_oauth_clients DROP CONSTRAINT mcp_oauth_clients_issuer_client_id;
DELETE FROM mcp_oauth_clients WHERE token_endpoint_auth_method = 'private_key_jwt';
ALTER TABLE mcp_oauth_clients DROP COLUMN assertion_audience;
ALTER TABLE mcp_oauth_clients DROP CONSTRAINT mcp_oauth_clients_key_no_secret;
ALTER TABLE mcp_oauth_clients DROP CONSTRAINT mcp_oauth_clients_auth_method;
ALTER TABLE mcp_oauth_clients ADD CONSTRAINT mcp_oauth_clients_token_endpoint_auth_method_check
    CHECK (token_endpoint_auth_method IN ('none', 'client_secret_basic', 'client_secret_post'));
