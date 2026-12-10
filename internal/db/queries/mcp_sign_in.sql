-- SPDX-License-Identifier: Apache-2.0
--
-- MCP sign-ins (ADR 0096, amendment of 2026-12-09). koinon-api writes the OAuth clients that an admin enters
-- (source `admin`). The client secret is an envelope v2 sealed to the gateway key: koinon-api writes it once and
-- never reads it, and its database role has no SELECT on the column (migrations.AppOAuthClientColumns). So no
-- query here returns client_secret or registration_access_token, and none uses RETURNING *.
--
-- Every query on an org-owned table takes @org_id and filters on it (TestQueriesAreOrgScoped).

-- name: CreateAdminMCPOAuthClient :one
INSERT INTO mcp_oauth_clients (org_id, id, issuer, source, client_id, token_endpoint_auth_method, client_secret,
                               client_secret_expires_at, created_by)
VALUES (@org_id, @id, @issuer, 'admin', @client_id, @token_endpoint_auth_method, sqlc.narg(client_secret),
        sqlc.narg(client_secret_expires_at), sqlc.narg(created_by))
RETURNING org_id, id, issuer, source, client_id, token_endpoint_auth_method, client_secret_expires_at, created_by,
          created_at, updated_at;

-- name: ListMCPOAuthClients :many
SELECT org_id, id, issuer, source, client_id, token_endpoint_auth_method, client_secret_expires_at, created_by,
       created_at, updated_at
FROM mcp_oauth_clients
WHERE org_id = @org_id
ORDER BY issuer;

-- name: GetMCPOAuthClientByIssuer :one
SELECT org_id, id, issuer, source, client_id, token_endpoint_auth_method, client_secret_expires_at, created_by,
       created_at, updated_at
FROM mcp_oauth_clients
WHERE org_id = @org_id AND issuer = @issuer;

-- name: DeleteMCPOAuthClient :one
DELETE FROM mcp_oauth_clients
WHERE org_id = @org_id AND id = @id
RETURNING org_id, id, issuer, source, client_id, token_endpoint_auth_method, client_secret_expires_at, created_by,
          created_at, updated_at;

-- name: GetMCPOAuthClientForUpdate :one
-- The client that a replace changes, locked until the change commits (#1827).
SELECT org_id, id, issuer, source, client_id, token_endpoint_auth_method, client_secret_expires_at, created_by,
       created_at, updated_at
FROM mcp_oauth_clients
WHERE org_id = @org_id AND id = @id
FOR UPDATE;

-- name: ReplaceAdminMCPOAuthClient :one
-- Replaces the client ID, the client authentication and the sealed secret of a client that an admin entered
-- (#1827). A NULL client_secret makes a public client. The issuer does not change.
UPDATE mcp_oauth_clients
SET client_id = @client_id, token_endpoint_auth_method = @token_endpoint_auth_method,
    client_secret = sqlc.narg(client_secret), client_secret_expires_at = NULL
WHERE org_id = @org_id AND id = @id AND source = 'admin'
RETURNING org_id, id, issuer, source, client_id, token_endpoint_auth_method, client_secret_expires_at, created_by,
          created_at, updated_at;

-- name: ReplaceAdminMCPOAuthClientKeepSecret :one
-- Replaces the client ID and the client authentication of a confidential client that an admin entered, and keeps
-- its sealed secret (#1827): koinon-api cannot read the secret, so it does not write the column.
UPDATE mcp_oauth_clients
SET client_id = @client_id, token_endpoint_auth_method = @token_endpoint_auth_method
WHERE org_id = @org_id AND id = @id AND source = 'admin'
RETURNING org_id, id, issuer, source, client_id, token_endpoint_auth_method, client_secret_expires_at, created_by,
          created_at, updated_at;
