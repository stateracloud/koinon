-- SPDX-License-Identifier: Apache-2.0
--
-- MCP sign-ins (ADR 0096, amendment of 2026-12-09). koinon-api writes the OAuth clients that an admin enters
-- (source `admin`). The client secret is an envelope v2 sealed to the gateway key: koinon-api writes it once and
-- never reads it, and its database role has no SELECT on the column (migrations.AppOAuthClientColumns). So no
-- query here returns client_secret or registration_access_token, and none uses RETURNING *.
--
-- Every query on an org-owned table takes @org_id and filters on it (TestQueriesAreOrgScoped).

-- name: CreateAdminMCPOAuthClient :one
INSERT INTO mcp_oauth_clients (org_id, id, issuer, source, client_id, token_endpoint_auth_method, assertion_audience,
                               assertion_key, client_secret, client_secret_expires_at, created_by)
VALUES (@org_id, @id, @issuer, 'admin', @client_id, @token_endpoint_auth_method, @assertion_audience,
        @assertion_key, sqlc.narg(client_secret), sqlc.narg(client_secret_expires_at), sqlc.narg(created_by))
RETURNING org_id, id, issuer, source, client_id, token_endpoint_auth_method, assertion_audience, assertion_key, client_secret_expires_at,
          created_by, created_at, updated_at, secret_lost_at;

-- name: ListMCPOAuthClients :many
SELECT org_id, id, issuer, source, client_id, token_endpoint_auth_method, assertion_audience, assertion_key, client_secret_expires_at,
       created_by, created_at, updated_at, secret_lost_at
FROM mcp_oauth_clients
WHERE org_id = @org_id
ORDER BY issuer;

-- name: GetMCPOAuthClientByIssuer :one
SELECT org_id, id, issuer, source, client_id, token_endpoint_auth_method, assertion_audience, assertion_key, client_secret_expires_at,
       created_by, created_at, updated_at, secret_lost_at
FROM mcp_oauth_clients
WHERE org_id = @org_id AND issuer = @issuer;

-- name: DeleteMCPOAuthClient :one
DELETE FROM mcp_oauth_clients
WHERE org_id = @org_id AND id = @id
RETURNING org_id, id, issuer, source, client_id, token_endpoint_auth_method, assertion_audience, assertion_key, client_secret_expires_at,
          created_by, created_at, updated_at, secret_lost_at;

-- name: GetMCPOAuthClientSource :one
-- The source of a client that a delete removes: koinon-api asks the gateway to delete a DCR client at its
-- authorization server first (#1856).
SELECT source
FROM mcp_oauth_clients
WHERE org_id = @org_id AND id = @id;

-- name: GetMCPOAuthClientForUpdate :one
-- The client that a replace changes, locked until the change commits (#1827).
SELECT org_id, id, issuer, source, client_id, token_endpoint_auth_method, assertion_audience, assertion_key, client_secret_expires_at,
       created_by, created_at, updated_at, secret_lost_at
FROM mcp_oauth_clients
WHERE org_id = @org_id AND id = @id
FOR UPDATE;

-- name: ReplaceAdminMCPOAuthClient :one
-- Replaces the client ID, the client authentication and the sealed secret of a client that an admin entered
-- (#1827). A NULL client_secret makes a public client. The issuer does not change.
UPDATE mcp_oauth_clients
SET client_id = @client_id, token_endpoint_auth_method = @token_endpoint_auth_method,
    assertion_audience = @assertion_audience, assertion_key = @assertion_key, client_secret = sqlc.narg(client_secret), client_secret_expires_at = NULL
WHERE org_id = @org_id AND id = @id AND source = 'admin'
RETURNING org_id, id, issuer, source, client_id, token_endpoint_auth_method, assertion_audience, assertion_key, client_secret_expires_at,
          created_by, created_at, updated_at, secret_lost_at;

-- name: ReplaceAdminMCPOAuthClientKeepSecret :one
-- Replaces the client ID and the client authentication of a confidential client that an admin entered, and keeps
-- its sealed secret (#1827): koinon-api cannot read the secret, so it does not write the column.
UPDATE mcp_oauth_clients
SET client_id = @client_id, token_endpoint_auth_method = @token_endpoint_auth_method,
    assertion_audience = @assertion_audience, assertion_key = @assertion_key
WHERE org_id = @org_id AND id = @id AND source = 'admin'
RETURNING org_id, id, issuer, source, client_id, token_endpoint_auth_method, assertion_audience, assertion_key, client_secret_expires_at,
          created_by, created_at, updated_at, secret_lost_at;

-- The sign-in flow (issue #1799, slice 3b of #237). koinon-api writes the pending flow and checks the callback; it
-- reads a sign-in by the columns of migrations.AppSignInColumns only, never a token envelope.

-- name: CreateMCPSignInFlow :exec
INSERT INTO mcp_sign_in_flows (org_id, id, state, started_by, owner_kind, owner_id, mcp_server_id, issuer, resource,
                               redirect_uri, scopes, code_verifier, iss_required, expires_at)
VALUES (@org_id, @id, @state, @started_by, 'org', @org_id, @mcp_server_id, @issuer, @resource, @redirect_uri, @scopes,
        @code_verifier, @iss_required, @expires_at);

-- ClaimMCPSignInFlow claims the unclaimed flow of a state for the person who started it, in one statement: of
-- two callbacks with the same state, one gets the row and the other gets no row. So a code goes to the token
-- endpoint at most once.
-- name: ClaimMCPSignInFlow :one
UPDATE mcp_sign_in_flows SET claimed_at = now()
WHERE org_id = @org_id AND state = @state AND started_by = @started_by AND claimed_at IS NULL
RETURNING org_id, id, state, started_by, mcp_server_id, issuer, resource, redirect_uri, scopes, code_verifier,
          iss_required, expires_at;

-- name: DeleteMCPSignInFlow :exec
DELETE FROM mcp_sign_in_flows
WHERE org_id = @org_id AND id = @id;

-- name: DeleteExpiredMCPSignInFlows :exec
DELETE FROM mcp_sign_in_flows
WHERE org_id = @org_id AND expires_at <= now();

-- The audit events that the store functions left for koinon-api (migration 00138). koinon-api deletes a row in the
-- transaction that writes its event, so each event is written once.

-- name: TakeMCPSignInPendingAuditsOfFlow :many
DELETE FROM mcp_sign_in_pending_audits
WHERE org_id = @org_id AND flow_id = @flow_id
RETURNING org_id, id, flow_id, target_kind, target_id, action, actor_id, before, after, created_at;

-- name: ListOrgIDsWithLeftSignInAudits :many
-- The orgs with an audit event that the start or the callback of its flow did not write (older than two minutes, by
-- the clock of the database), for the periodic sweep of koinon-api (#1861). Its cost follows the orgs with such
-- events. TakeStaleMCPSignInPendingAudits checks the age again.
SELECT DISTINCT org_id FROM mcp_sign_in_pending_audits
WHERE created_at <= now() - interval '2 minutes'
ORDER BY org_id;

-- name: TakeStaleMCPSignInPendingAudits :many
-- The events that the start or the callback of their flow did not write (koinon-api stopped): those older than two
-- minutes, by the clock of the database, at most 100 at a time. Of two sweeps that pick one row, the DELETE of one
-- waits for the other and then finds no row, so each event is written once.
DELETE FROM mcp_sign_in_pending_audits AS d
WHERE d.org_id = @org_id AND d.id IN (
    SELECT p.id FROM mcp_sign_in_pending_audits p
    WHERE p.org_id = @org_id AND p.created_at <= now() - interval '2 minutes'
    ORDER BY p.created_at, p.id
    LIMIT 100)
RETURNING d.org_id, d.id, d.flow_id, d.target_kind, d.target_id, d.action, d.actor_id, d.before, d.after, d.created_at;

-- name: ListMCPSignIns :many
-- The sign-ins of an org with the name of the person who signed in (A2.2), without their tokens. signer_left says
-- the person is no longer a member of the org, or their user is gone (section 4, "Deleting a server or removing a
-- user revokes at the provider": such a sign-in is flagged, not kept in silence).
SELECT s.id, s.mcp_server_id, s.issuer, s.signed_in_by, s.signed_in_at, s.expires_at, s.scopes, s.status,
       s.has_refresh_token, coalesce(u.display_name, '')::text AS signer_name, coalesce(u.email, '')::text AS signer_email,
       (s.signed_in_by IS NULL OR NOT EXISTS (
           SELECT 1 FROM org_memberships m WHERE m.org_id = s.org_id AND m.user_id = s.signed_in_by))::boolean AS signer_left
FROM mcp_sign_ins s
LEFT JOIN users u ON u.id = s.signed_in_by
WHERE s.org_id = @org_id
ORDER BY s.signed_in_at DESC;

-- name: ListMCPSignInWaits :many
-- The servers that parked runs wait for a sign-in to (ADR 0096 A3.1): the number of runs, and since when the first
-- waits. It reads the runs, so a server whose sign-in row a revoke deleted is still in it.
SELECT park_mcp_server_id::uuid AS mcp_server_id, count(*)::integer AS runs, min(parked_at)::timestamptz AS since
FROM runs
WHERE org_id = @org_id AND state = 'parked' AND park_reason = 'authorization_required' AND ready_at IS NULL
  AND park_mcp_server_id IS NOT NULL
GROUP BY park_mcp_server_id
ORDER BY min(parked_at);

-- The gateway's side (A6.2, A6.3). It runs as the gateway's database role: it reads the inputs of the token request
-- of a flow (migrations.GatewaySignInFlowColumns), the client of an issuer with its sealed secret, and writes only
-- through the store functions.

-- name: GetMCPSignInFlowForGateway :one
-- The gateway reads a flow by the org and the ID that koinon-api names (A6.2); the store function checks the org,
-- the server, the issuer and the resource again.
SELECT org_id, id, mcp_server_id, issuer, resource, redirect_uri, scopes, expires_at
FROM mcp_sign_in_flows
WHERE org_id = @org_id AND id = @id;

-- name: GetMCPSignInIDOfServer :one
SELECT id
FROM mcp_sign_ins
WHERE org_id = @org_id AND mcp_server_id = @mcp_server_id AND owner_kind = 'org' AND owner_id = @org_id;

-- name: GetMCPOAuthClientForGateway :one
SELECT org_id, id, issuer, source, client_id, token_endpoint_auth_method, assertion_audience, assertion_key, client_secret
FROM mcp_oauth_clients
WHERE org_id = @org_id AND issuer = @issuer;

-- name: GetMCPOAuthClientForDeregistration :one
-- The gateway reads a client by the org and the row ID that koinon-api names, to delete it at its authorization
-- server (RFC 7592, #1856).
SELECT source, issuer, registration_access_token, registration_client_uri
FROM mcp_oauth_clients
WHERE org_id = @org_id AND id = @id;

-- name: StoreDCRMCPOAuthClient :exec
SELECT mcp_oauth_client_store_dcr(sqlc.arg(flow_id)::uuid, sqlc.arg(org_id)::uuid, sqlc.arg(id)::uuid,
                                  sqlc.arg(issuer)::text, sqlc.arg(client_id)::text,
                                  sqlc.arg(token_endpoint_auth_method)::text, sqlc.narg(client_secret)::jsonb,
                                  sqlc.narg(client_secret_expires_at)::timestamptz,
                                  sqlc.narg(registration_access_token)::jsonb,
                                  sqlc.narg(registration_client_uri)::text);

-- name: StoreMCPSignIn :one
SELECT mcp_sign_in_store(sqlc.arg(id)::uuid, sqlc.arg(flow_id)::uuid, sqlc.arg(org_id)::uuid,
                         sqlc.arg(mcp_server_id)::uuid, sqlc.arg(issuer)::text, sqlc.arg(resource)::text,
                         sqlc.arg(access_token)::jsonb, sqlc.narg(refresh_token)::jsonb,
                         sqlc.narg(expires_at)::timestamptz, sqlc.narg(scopes)::text[],
                         sqlc.arg(client_id)::text)::uuid AS id;

-- Delivery and refresh in the gateway (ADR 0096 A1.5, A1.6; issue #1800). The gateway reads the small state of the
-- sign-in of a server on each upstream call, and its token envelopes only when the refresh version changed.

-- name: GetMCPSignInStateForGateway :one
SELECT org_id, id, mcp_server_id, issuer, resource, status, refresh_version, expires_at, lease_holder, lease_until,
       has_refresh_token, client_id
FROM mcp_sign_ins
WHERE org_id = @org_id AND mcp_server_id = @mcp_server_id AND owner_kind = 'org' AND owner_id = @org_id;

-- name: GetMCPSignInTokensForGateway :one
SELECT id, refresh_version, status, resource, access_token, refresh_token, expires_at
FROM mcp_sign_ins
WHERE org_id = @org_id AND id = @id;

-- name: TakeMCPSignInLease :one
-- The refresh lease (A1.6): one short UPDATE that matches only an `active` row of the version that the copy read,
-- whose lease is free or has run out.
UPDATE mcp_sign_ins SET lease_holder = @holder, lease_until = now() + make_interval(secs => @lease_seconds::float8)
WHERE org_id = @org_id AND id = @id AND status = 'active' AND refresh_version = @refresh_version
  AND (lease_until IS NULL OR lease_until <= now())
RETURNING refresh_version;

-- name: StoreMCPSignInRefresh :one
-- The write of a refresh (A1.6): the new envelopes, the expiry, a new refresh version and a free lease, in one
-- UPDATE that matches only while the row is `active` and the copy still holds the lease. A NULL refresh token keeps
-- the stored one (the AS did not rotate it); NULL scopes keep the stored scopes.
UPDATE mcp_sign_ins SET access_token = @access_token, refresh_token = coalesce(sqlc.narg(refresh_token)::jsonb, refresh_token),
    expires_at = sqlc.narg(expires_at), scopes = coalesce(sqlc.narg(scopes)::text[], scopes),
    refresh_version = refresh_version + 1, refreshed_at = now(), last_error = NULL, lease_holder = NULL, lease_until = NULL
WHERE org_id = @org_id AND id = @id AND status = 'active' AND lease_holder = @holder
RETURNING refresh_version;

-- name: ReleaseMCPSignInLease :exec
UPDATE mcp_sign_ins SET lease_holder = NULL, lease_until = NULL
WHERE org_id = @org_id AND id = @id AND lease_holder = @holder;

-- name: MarkMCPSignInNeedsSignIn :execrows
-- A sign-in that the gateway cannot use any more (A1.5, A1.6): `invalid_grant` at a refresh, a changed server URL,
-- an expired token with no refresh token. A person must sign in again. The lease is cleared; the tokens stay until
-- a sign-in again replaces them or koinon-api deletes the row.
UPDATE mcp_sign_ins SET status = 'needs_sign_in', last_error = @last_error, lease_holder = NULL, lease_until = NULL
WHERE org_id = @org_id AND id = @id AND status = 'active';

-- name: MarkMCPSignInRefused :execrows
-- The MCP server refused the token of a sign-in after a refresh, or asked for more scope (ADR 0096 decision 2.2,
-- A3.1): a person must sign in again, and the runs that need it park. Only the row, the version and the resource
-- that the refused token came from change: a newer sign-in, a sign-in made again after a delete, or a sign-in for
-- another URL stays `active`.
UPDATE mcp_sign_ins SET status = 'needs_sign_in', last_error = @last_error, lease_holder = NULL, lease_until = NULL
WHERE org_id = @org_id AND id = @id AND mcp_server_id = @mcp_server_id AND owner_kind = 'org' AND owner_id = @org_id
  AND status = 'active' AND refresh_version = @refresh_version AND resource = @resource;

-- Revocation and delete (ADR 0096 A4; issue #1803). koinon-api sets the status `revoked` before it asks the gateway
-- to revoke, so no refresh starts and a refresh in flight cannot store its tokens (A1.6). It deletes the row in
-- every case.

-- name: MarkMCPSignInRevoked :one
UPDATE mcp_sign_ins SET status = 'revoked'
WHERE org_id = @org_id AND id = @id
RETURNING id, mcp_server_id, issuer, resource, signed_in_by, scopes, has_refresh_token;

-- name: ListMCPSignInIDsOfServer :many
-- Every sign-in to the server: the delete of the server removes them all, so each is revoked first. The org's own
-- sign-in comes first.
SELECT id
FROM mcp_sign_ins
WHERE org_id = @org_id AND mcp_server_id = @mcp_server_id
ORDER BY (owner_kind = 'org') DESC, id;

-- name: ListMCPSignInIDs :many
SELECT id
FROM mcp_sign_ins
WHERE org_id = @org_id
ORDER BY id;

-- name: DeleteMCPSignIn :execrows
DELETE FROM mcp_sign_ins
WHERE org_id = @org_id AND id = @id;

-- name: GetActiveMCPSignInServer :one
-- The server of an org sign-in that is `active`: the runs parked on it resume after a sign-in (ADR 0096 A3.3).
SELECT mcp_server_id
FROM mcp_sign_ins
WHERE org_id = @org_id AND id = @id AND status = 'active' AND owner_kind = 'org' AND owner_id = @org_id;

-- name: GetMCPServerNameForSignIn :one
SELECT name
FROM mcp_servers
WHERE org_id = @org_id AND id = @id;

-- name: CreateMCPSignInRevocationWarning :one
INSERT INTO mcp_sign_in_revocation_warnings (org_id, mcp_server_id, server_name, issuer, reason, removed_by)
VALUES (@org_id, @mcp_server_id, @server_name, @issuer, @reason, sqlc.narg(removed_by))
RETURNING org_id, id, mcp_server_id, server_name, issuer, reason, removed_by, created_at;

-- name: ListMCPSignInRevocationWarnings :many
SELECT org_id, id, mcp_server_id, server_name, issuer, reason, removed_by, created_at
FROM mcp_sign_in_revocation_warnings
WHERE org_id = @org_id
ORDER BY created_at DESC;

-- name: DeleteMCPSignInRevocationWarning :one
DELETE FROM mcp_sign_in_revocation_warnings
WHERE org_id = @org_id AND id = @id
RETURNING org_id, id, mcp_server_id, server_name, issuer, reason, removed_by, created_at;

-- name: GetMCPSignInForRevocation :one
-- The gateway's side of a revocation: the tokens of a `revoked` sign-in, and the issuer and client that they were
-- issued by and to.
SELECT id, status, issuer, client_id, access_token, refresh_token
FROM mcp_sign_ins
WHERE org_id = @org_id AND id = @id;
