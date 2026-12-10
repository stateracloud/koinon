-- SPDX-License-Identifier: Apache-2.0
--
-- The sign-in flow of MCP sign-ins (ADR 0096, amendment of 2026-12-10 for #1799; issue #1799, slice 3b of #237).
-- Six changes to the tables of migration 00135:
--
--  - mcp_sign_in_flows.iss_required: the authorization server said in its metadata that it sends `iss` on the
--    callback (authorization_response_iss_parameter_supported, RFC 9207). koinon-api records it when the sign-in
--    starts. The callback then refuses an answer without `iss` (RFC 9207 section 2.4).
--  - mcp_sign_in_flows.claimed_at: when a callback claimed the flow. koinon-api claims a flow in one UPDATE before
--    it hands the code to the gateway, so two callbacks with the same state cannot both send a code to the token
--    endpoint. It is a column of its own: a NULL code_verifier means that keys forget cleared the verifier, and
--    keys verify counts such flows.
--  - mcp_sign_ins.has_refresh_token: whether the sign-in holds a refresh token. koinon-api cannot read the token
--    columns (A1.4), but the UI says when runs will park because the AS gave no refresh token (A2.2).
--  - mcp_sign_in_store takes the ID of the sign-in. The gateway seals the tokens before it stores them, and the
--    binding of an envelope names the row (A1.1). So the gateway must know the ID of the row: the ID of the
--    server's sign-in when there is one, else a new ID that it chooses. The function refuses another ID with
--    serialization_failure (40001): a sign-in to the same server stored a row in between, and the gateway seals
--    again for its ID. The old function (migration 00135) had no caller and is dropped.
--  - mcp_sign_in_pending_audits: the audit event of each stored sign-in and each DCR client, written in the
--    transaction of the store. The gateway stores and koinon-api audits (A6.3), and the answer of the gateway can
--    be lost after the store. koinon-api writes the audit event and deletes the row in one transaction, so each
--    stored row gets one event, by the person who started the flow, also when koinon-api did not get the answer.
--  - mcp_oauth_client_store_dcr: the gateway stores a DCR client through this function only. It locks the pending
--    flow of the start that asked for the client, as mcp_sign_in_store does, and writes the pending audit event.
--
-- No schema promise before v0.3 (internal/db/AGENTS.md, the patch-line rule), so the old function goes.

-- +goose Up

ALTER TABLE mcp_sign_in_flows ADD COLUMN iss_required boolean NOT NULL DEFAULT false;

ALTER TABLE mcp_sign_in_flows ADD COLUMN claimed_at timestamptz;

ALTER TABLE mcp_sign_ins ADD COLUMN has_refresh_token boolean GENERATED ALWAYS AS (refresh_token IS NOT NULL) STORED;

-- The audit event of a stored sign-in or DCR client that koinon-api has not written yet. Only the store functions
-- insert a row, in the transaction of the store; koinon-api reads it, writes the event and deletes it in one
-- transaction. flow_id is the flow of the store: koinon-api finds the event of its own flow by it. actor_id is the
-- person who started the flow. before and after are the audit summaries; they name no token and no secret.
CREATE TABLE mcp_sign_in_pending_audits (
    org_id      uuid        NOT NULL REFERENCES orgs (id) ON DELETE CASCADE,
    id          uuid        NOT NULL DEFAULT uuidv7(),
    flow_id     uuid        NOT NULL,
    target_kind text        NOT NULL CHECK (target_kind IN ('mcp_sign_in', 'mcp_oauth_client')),
    target_id   uuid        NOT NULL,
    action      text        NOT NULL CHECK (action IN ('mcp_sign_in.create', 'mcp_sign_in.replace', 'mcp_oauth_client.register')),
    actor_id    uuid        NOT NULL,
    before      jsonb       CHECK (jsonb_typeof(before) = 'object'),
    after       jsonb       NOT NULL CHECK (jsonb_typeof(after) = 'object'),
    created_at  timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (org_id, id),
    CONSTRAINT mcp_sign_in_pending_audits_one_per_flow UNIQUE (org_id, flow_id, target_kind)
);

DROP FUNCTION mcp_sign_in_store(uuid, uuid, uuid, text, text, jsonb, jsonb, timestamptz, text[]);

-- Store a redeemed sign-in (A1.4, A6.2). As in migration 00135, with the ID of the sign-in: p_sign_in_id is the row
-- that the gateway sealed the tokens for. A new sign-in gets that ID. A sign-in again or a step-up keeps the ID of
-- the server's row, so p_sign_in_id must be that ID.
--
-- The store writes the audit event of the sign-in to mcp_sign_in_pending_audits: mcp_sign_in.create, or
-- mcp_sign_in.replace with the summary of the row before. The flow row stays locked until the store commits, so a
-- delete of the flow by koinon-api waits for the store, and a store after that delete finds no flow.
--
-- Errors: no_data_found when the flow does not exist or has expired; invalid_parameter_value when the flow row does
-- not match what the gateway used; object_not_in_prerequisite_state when the sign-in of the server is `revoked`;
-- serialization_failure when the server's sign-in has another ID than p_sign_in_id. On each error the flow stays.
-- +goose StatementBegin
CREATE FUNCTION mcp_sign_in_store(p_sign_in_id uuid, p_flow_id uuid, p_org_id uuid, p_mcp_server_id uuid, p_issuer text,
    p_resource text, p_access_token jsonb, p_refresh_token jsonb, p_expires_at timestamptz, p_scopes text[]) RETURNS uuid
    LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, public, pg_temp AS $$
DECLARE
    f        mcp_sign_in_flows%ROWTYPE;
    v_id     uuid;
    v_status text;
    v_before jsonb;
    v_after  jsonb;
BEGIN
    IF p_sign_in_id IS NULL THEN
        RAISE EXCEPTION 'the ID of the sign-in is required' USING ERRCODE = 'invalid_parameter_value';
    END IF;
    -- FOR UPDATE: two redemptions of one flow run one after the other, and the second finds no flow.
    SELECT * INTO f FROM mcp_sign_in_flows WHERE id = p_flow_id FOR UPDATE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'no pending sign-in flow %', p_flow_id USING ERRCODE = 'no_data_found';
    END IF;
    IF f.expires_at <= now() THEN
        RAISE EXCEPTION 'the pending sign-in flow % has expired', p_flow_id USING ERRCODE = 'no_data_found';
    END IF;
    IF f.org_id IS DISTINCT FROM p_org_id OR f.mcp_server_id IS DISTINCT FROM p_mcp_server_id
        OR f.issuer IS DISTINCT FROM p_issuer OR f.resource IS DISTINCT FROM p_resource THEN
        RAISE EXCEPTION 'the pending sign-in flow % does not match the token request: its org, server, issuer or resource changed (ADR 0096 A1.5)', p_flow_id
            USING ERRCODE = 'invalid_parameter_value';
    END IF;
    -- The audit summary of the server's sign-in before the store, when it has one. The lock keeps it to the commit.
    SELECT jsonb_build_object('serverId', s.mcp_server_id, 'issuer', s.issuer, 'resource', s.resource,
        'scopes', to_jsonb(s.scopes), 'signedInBy', s.signed_in_by, 'status', s.status,
        'renewable', s.refresh_token IS NOT NULL)
    INTO v_before
    FROM mcp_sign_ins s
    WHERE s.org_id = f.org_id AND s.mcp_server_id = f.mcp_server_id AND s.owner_kind = f.owner_kind AND s.owner_id = f.owner_id
    FOR UPDATE;
    INSERT INTO mcp_sign_ins AS s (org_id, id, owner_kind, owner_id, mcp_server_id, issuer, resource, signed_in_by,
        access_token, refresh_token, expires_at, scopes, status)
    VALUES (f.org_id, p_sign_in_id, f.owner_kind, f.owner_id, f.mcp_server_id, f.issuer, f.resource, f.started_by,
        p_access_token, p_refresh_token, p_expires_at, coalesce(p_scopes, f.scopes), 'active')
    ON CONFLICT ON CONSTRAINT mcp_sign_ins_one_per_owner DO UPDATE SET
        issuer = EXCLUDED.issuer, resource = EXCLUDED.resource, signed_in_by = EXCLUDED.signed_in_by,
        signed_in_at = now(), access_token = EXCLUDED.access_token, refresh_token = EXCLUDED.refresh_token,
        expires_at = EXCLUDED.expires_at, scopes = EXCLUDED.scopes, status = 'active', refreshed_at = NULL,
        last_error = NULL, refresh_version = s.refresh_version + 1, lease_holder = NULL, lease_until = NULL
    WHERE s.status <> 'revoked' AND s.id = p_sign_in_id
    RETURNING s.id, jsonb_build_object('serverId', s.mcp_server_id, 'issuer', s.issuer, 'resource', s.resource,
        'scopes', to_jsonb(s.scopes), 'signedInBy', s.signed_in_by, 'status', s.status,
        'renewable', s.refresh_token IS NOT NULL)
    INTO v_id, v_after;
    IF v_id IS NULL THEN
        SELECT status INTO v_status FROM mcp_sign_ins
        WHERE org_id = f.org_id AND mcp_server_id = f.mcp_server_id AND owner_kind = f.owner_kind AND owner_id = f.owner_id;
        IF v_status = 'revoked' THEN
            RAISE EXCEPTION 'the sign-in of this server is revoked: sign in again after it is deleted (ADR 0096 A4)'
                USING ERRCODE = 'object_not_in_prerequisite_state';
        END IF;
        RAISE EXCEPTION 'the sign-in of this server has another ID than the one the tokens are sealed for'
            USING ERRCODE = 'serialization_failure';
    END IF;
    INSERT INTO mcp_sign_in_pending_audits (org_id, flow_id, target_kind, target_id, action, actor_id, before, after)
    VALUES (f.org_id, f.id, 'mcp_sign_in', v_id,
        CASE WHEN v_before IS NULL THEN 'mcp_sign_in.create' ELSE 'mcp_sign_in.replace' END, f.started_by, v_before, v_after);
    DELETE FROM mcp_sign_in_flows WHERE org_id = f.org_id AND id = f.id;
    RETURN v_id;
END;
$$;
-- +goose StatementEnd

-- Store a client that the gateway registered by DCR (A6.3) for the start of the flow p_flow_id. The flow row is
-- locked to the commit, as in mcp_sign_in_store, and must belong to the org and name the issuer. The audit event
-- (mcp_oauth_client.register, by the person who started the flow) goes to mcp_sign_in_pending_audits in the same
-- transaction. The client keeps no link to the flow: the flow ends with the sign-in.
--
-- Errors: no_data_found when the flow does not exist or has expired; invalid_parameter_value when the flow is of
-- another org or issuer; unique_violation when the org has a client of the issuer already.
-- +goose StatementBegin
CREATE FUNCTION mcp_oauth_client_store_dcr(p_flow_id uuid, p_org_id uuid, p_id uuid, p_issuer text, p_client_id text,
    p_auth_method text, p_client_secret jsonb, p_client_secret_expires_at timestamptz,
    p_registration_access_token jsonb, p_registration_client_uri text) RETURNS void
    LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, public, pg_temp AS $$
DECLARE
    f mcp_sign_in_flows%ROWTYPE;
BEGIN
    SELECT * INTO f FROM mcp_sign_in_flows WHERE id = p_flow_id FOR UPDATE;
    IF NOT FOUND OR f.expires_at <= now() THEN
        RAISE EXCEPTION 'no pending sign-in flow %', p_flow_id USING ERRCODE = 'no_data_found';
    END IF;
    IF f.org_id IS DISTINCT FROM p_org_id OR f.issuer IS DISTINCT FROM p_issuer THEN
        RAISE EXCEPTION 'the pending sign-in flow % is of another org or issuer', p_flow_id
            USING ERRCODE = 'invalid_parameter_value';
    END IF;
    INSERT INTO mcp_oauth_clients (org_id, id, issuer, source, client_id, token_endpoint_auth_method, client_secret,
        client_secret_expires_at, registration_access_token, registration_client_uri)
    VALUES (f.org_id, p_id, f.issuer, 'dcr', p_client_id, p_auth_method, p_client_secret, p_client_secret_expires_at,
        p_registration_access_token, p_registration_client_uri);
    INSERT INTO mcp_sign_in_pending_audits (org_id, flow_id, target_kind, target_id, action, actor_id, after)
    VALUES (f.org_id, f.id, 'mcp_oauth_client', p_id, 'mcp_oauth_client.register', f.started_by,
        jsonb_build_object('issuer', f.issuer, 'source', 'dcr', 'clientId', p_client_id, 'authMethod', p_auth_method));
END;
$$;
-- +goose StatementEnd

-- The store functions are the gateway's only. The grants are in migrations.go (GrantGateway).
REVOKE EXECUTE ON FUNCTION mcp_sign_in_store(uuid, uuid, uuid, uuid, text, text, jsonb, jsonb, timestamptz, text[]) FROM PUBLIC;
REVOKE EXECUTE ON FUNCTION mcp_oauth_client_store_dcr(uuid, uuid, uuid, text, text, text, jsonb, timestamptz, jsonb, text) FROM PUBLIC;

-- +goose Down

DROP FUNCTION mcp_oauth_client_store_dcr(uuid, uuid, uuid, text, text, text, jsonb, timestamptz, jsonb, text);
DROP FUNCTION mcp_sign_in_store(uuid, uuid, uuid, uuid, text, text, jsonb, jsonb, timestamptz, text[]);
DROP TABLE mcp_sign_in_pending_audits;

-- +goose StatementBegin
CREATE FUNCTION mcp_sign_in_store(p_flow_id uuid, p_org_id uuid, p_mcp_server_id uuid, p_issuer text, p_resource text,
    p_access_token jsonb, p_refresh_token jsonb, p_expires_at timestamptz, p_scopes text[]) RETURNS uuid
    LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, public, pg_temp AS $$
DECLARE
    f    mcp_sign_in_flows%ROWTYPE;
    v_id uuid;
BEGIN
    SELECT * INTO f FROM mcp_sign_in_flows WHERE id = p_flow_id FOR UPDATE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'no pending sign-in flow %', p_flow_id USING ERRCODE = 'no_data_found';
    END IF;
    IF f.expires_at <= now() THEN
        RAISE EXCEPTION 'the pending sign-in flow % has expired', p_flow_id USING ERRCODE = 'no_data_found';
    END IF;
    IF f.org_id IS DISTINCT FROM p_org_id OR f.mcp_server_id IS DISTINCT FROM p_mcp_server_id
        OR f.issuer IS DISTINCT FROM p_issuer OR f.resource IS DISTINCT FROM p_resource THEN
        RAISE EXCEPTION 'the pending sign-in flow % does not match the token request: its org, server, issuer or resource changed (ADR 0096 A1.5)', p_flow_id
            USING ERRCODE = 'invalid_parameter_value';
    END IF;
    INSERT INTO mcp_sign_ins AS s (org_id, owner_kind, owner_id, mcp_server_id, issuer, resource, signed_in_by,
        access_token, refresh_token, expires_at, scopes, status)
    VALUES (f.org_id, f.owner_kind, f.owner_id, f.mcp_server_id, f.issuer, f.resource, f.started_by,
        p_access_token, p_refresh_token, p_expires_at, coalesce(p_scopes, f.scopes), 'active')
    ON CONFLICT ON CONSTRAINT mcp_sign_ins_one_per_owner DO UPDATE SET
        issuer = EXCLUDED.issuer, resource = EXCLUDED.resource, signed_in_by = EXCLUDED.signed_in_by,
        signed_in_at = now(), access_token = EXCLUDED.access_token, refresh_token = EXCLUDED.refresh_token,
        expires_at = EXCLUDED.expires_at, scopes = EXCLUDED.scopes, status = 'active', refreshed_at = NULL,
        last_error = NULL, refresh_version = s.refresh_version + 1, lease_holder = NULL, lease_until = NULL
    WHERE s.status <> 'revoked'
    RETURNING s.id INTO v_id;
    IF v_id IS NULL THEN
        RAISE EXCEPTION 'the sign-in of this server is revoked: sign in again after it is deleted (ADR 0096 A4)'
            USING ERRCODE = 'object_not_in_prerequisite_state';
    END IF;
    DELETE FROM mcp_sign_in_flows WHERE org_id = f.org_id AND id = f.id;
    RETURN v_id;
END;
$$;
-- +goose StatementEnd
REVOKE EXECUTE ON FUNCTION mcp_sign_in_store(uuid, uuid, uuid, text, text, jsonb, jsonb, timestamptz, text[]) FROM PUBLIC;
ALTER TABLE mcp_sign_ins DROP COLUMN has_refresh_token;
ALTER TABLE mcp_sign_in_flows DROP COLUMN claimed_at;
ALTER TABLE mcp_sign_in_flows DROP COLUMN iss_required;
