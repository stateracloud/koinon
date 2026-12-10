-- SPDX-License-Identifier: Apache-2.0
--
-- What names a gateway recipient key, by kind (ADR 0096 A1.7, issue #1804). `koinon-gateway keys status` runs as
-- the key-admin role, which has no read of a sealed column or of the sign-in tables. This function gives it the
-- counts and nothing else: the MCP credentials, the envelopes that a State revision names, the sign-ins (a row
-- counts once when either token names the key), the revoked sign-ins among them (the re-seal Job may not change
-- them: the key retires after koinon-api deletes them), and the OAuth clients (once when the client secret or
-- the registration access token names the key). These count rows, not envelopes: gateway_recipient_key_in_use
-- counts each token, client secret and registration access token once, so its sum can be larger.
--
-- SECURITY DEFINER, as gateway_recipient_key_in_use. The grant to the key-admin role is in migrations.go
-- (gatewayKeyAdminGrants), and GrantGatewayKeyRoles revokes it from the shared application role.
--
-- Expand only (ADR 0085): a new function.

-- +goose Up

-- +goose StatementBegin
CREATE FUNCTION gateway_recipient_key_usage(p_key_id text)
    RETURNS TABLE (mcp_credentials bigint, state_envelopes bigint, sign_ins bigint, revoked_sign_ins bigint, oauth_clients bigint)
    LANGUAGE sql STABLE SECURITY DEFINER SET search_path = pg_catalog, public AS $$
    SELECT
        (SELECT count(*) FROM mcp_servers
            WHERE credential ->> 'fmt' = '2' AND credential ->> 'recipient_key_id' = p_key_id),
        (SELECT count(*) FROM gateway_sealed_envelopes WHERE recipient_key_id = p_key_id),
        (SELECT count(*) FROM mcp_sign_ins
            WHERE access_token ->> 'recipient_key_id' = p_key_id OR refresh_token ->> 'recipient_key_id' = p_key_id),
        (SELECT count(*) FROM mcp_sign_ins
            WHERE status = 'revoked'
                AND (access_token ->> 'recipient_key_id' = p_key_id OR refresh_token ->> 'recipient_key_id' = p_key_id)),
        (SELECT count(*) FROM mcp_oauth_clients
            WHERE client_secret ->> 'recipient_key_id' = p_key_id OR registration_access_token ->> 'recipient_key_id' = p_key_id)
$$;
-- +goose StatementEnd

REVOKE EXECUTE ON FUNCTION gateway_recipient_key_usage(text) FROM PUBLIC;

-- +goose Down

DROP FUNCTION gateway_recipient_key_usage(text);
