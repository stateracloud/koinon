-- SPDX-License-Identifier: Apache-2.0
--
-- The client of a sign-in (ADR 0096, amendment of 2026-12-14 for #1800; issue #1800, slice 4 of #237).
--
--  - mcp_sign_ins.client_id: the OAuth client ID that the gateway used in the token request of the sign-in. A
--    refresh authenticates as the client that the refresh token was issued to (RFC 6749 section 6), so the gateway
--    reads it here: the pending flow, which names the CIMD client by its redirect URI, is gone after the store. It
--    is not a secret. NULL only for a row that an older store wrote: the gateway does not refresh such a row.
--  - mcp_sign_in_store takes the client ID as its last argument and writes it. Else it is the function of migration
--    00138. The old function has no caller after this change and is dropped.
--
-- No schema promise before v0.3 (internal/db/AGENTS.md, the patch-line rule), so the old function goes.

-- +goose Up

ALTER TABLE mcp_sign_ins ADD COLUMN client_id text CHECK (length(client_id) BETWEEN 1 AND 2048);

DROP FUNCTION mcp_sign_in_store(uuid, uuid, uuid, uuid, text, text, jsonb, jsonb, timestamptz, text[]);

-- Store a redeemed sign-in (A1.4, A6.2), as in migration 00138, with the client ID of the token request.
-- +goose StatementBegin
CREATE FUNCTION mcp_sign_in_store(p_sign_in_id uuid, p_flow_id uuid, p_org_id uuid, p_mcp_server_id uuid, p_issuer text,
    p_resource text, p_access_token jsonb, p_refresh_token jsonb, p_expires_at timestamptz, p_scopes text[], p_client_id text) RETURNS uuid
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
    IF p_client_id IS NULL OR p_client_id = '' THEN
        RAISE EXCEPTION 'the client ID of the token request is required' USING ERRCODE = 'invalid_parameter_value';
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
        access_token, refresh_token, expires_at, scopes, status, client_id)
    VALUES (f.org_id, p_sign_in_id, f.owner_kind, f.owner_id, f.mcp_server_id, f.issuer, f.resource, f.started_by,
        p_access_token, p_refresh_token, p_expires_at, coalesce(p_scopes, f.scopes), 'active', p_client_id)
    ON CONFLICT ON CONSTRAINT mcp_sign_ins_one_per_owner DO UPDATE SET
        issuer = EXCLUDED.issuer, resource = EXCLUDED.resource, signed_in_by = EXCLUDED.signed_in_by,
        signed_in_at = now(), access_token = EXCLUDED.access_token, refresh_token = EXCLUDED.refresh_token,
        expires_at = EXCLUDED.expires_at, scopes = EXCLUDED.scopes, client_id = EXCLUDED.client_id, status = 'active', refreshed_at = NULL,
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

-- The store function is the gateway's only. The grant is in migrations.go (GrantGateway).
REVOKE EXECUTE ON FUNCTION mcp_sign_in_store(uuid, uuid, uuid, uuid, text, text, jsonb, jsonb, timestamptz, text[], text) FROM PUBLIC;

-- +goose Down

DROP FUNCTION mcp_sign_in_store(uuid, uuid, uuid, uuid, text, text, jsonb, jsonb, timestamptz, text[], text);
ALTER TABLE mcp_sign_ins DROP COLUMN client_id;
