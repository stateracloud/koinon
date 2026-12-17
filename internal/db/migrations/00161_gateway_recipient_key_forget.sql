-- SPDX-License-Identifier: Apache-2.0
--
-- The forget of a lost gateway key (ADR 0097, amendment of 2026-12-17, #1829). The operator gives up a gateway key
-- whose wrapped private key is no longer in the gateway key Secret. The key-admin Job checks the Secret; this
-- function makes every database change in one transaction:
--
--  - the key row moves to `retired` from `active` or `retiring`, also while values name it, and gets `lost_at`;
--  - each MCP credential sealed to it is cleared and marked lost (`credential_lost_at`, as keys forget does);
--  - each sign-in in status `active` or `needs_sign_in` with a token under it becomes `lost`;
--  - a DCR client with a value under it is deleted; an admin-entered client loses its secret and gets
--    `secret_lost_at`;
--  - each passport signing key sealed to it is revoked;
--  - one install audit event and one audit event per org hold the counts; a NOTIFY asks koinon-reconciler for a
--    new State revision (the resync is the guarantee).
--
-- Only the key-admin role has EXECUTE (migrations.go). The guard of the key table allows `active` to `retired` and
-- a write of `lost_at` only when two things hold: the writer has the rights of the table owner, and the
-- transaction-local setting koinon.gateway_key_forget names the row. This function is the only code that sets that
-- setting; it runs as the table owner. The guard trusts the table owner, as the guard of 00098 does: a role with the
-- owner's rights can also turn the trigger off, so the guard limits the application roles, not the owner. The
-- key-admin role has no UPDATE of lost_at and cannot act as the owner, so it changes a key only by the moves of
-- 00098 or through this function. A second call for a key that it forgot changes nothing.
--
-- The refusals of the function have their own codes, which the Job maps to its errors (gatewaykeys.Forget):
-- KG001 no key has the ID; KG002 the key is pending; KG003 the key was retired by a rotation.
--
-- Expand only (ADR 0085): new nullable columns, a new function, a guard that allows one more move. An N-1 binary
-- ignores them.

-- +goose Up

ALTER TABLE gateway_recipient_keys ADD COLUMN lost_at timestamptz;
ALTER TABLE gateway_recipient_keys ADD CONSTRAINT gateway_recipient_keys_lost
    CHECK (lost_at IS NULL OR state = 'retired');

-- An admin-entered client whose secret was sealed to a lost gateway key: the admin enters the secret again.
ALTER TABLE mcp_oauth_clients ADD COLUMN secret_lost_at timestamptz;
ALTER TABLE mcp_oauth_clients ADD CONSTRAINT mcp_oauth_clients_secret_lost
    CHECK (secret_lost_at IS NULL OR (client_secret IS NULL AND source = 'admin'));

-- An update that writes a new client secret clears the mark, as credential_lost_clear does for a credential. So does
-- a change to a client authentication that has no client secret (none, private_key_jwt).
-- +goose StatementBegin
CREATE FUNCTION mcp_oauth_clients_secret_lost_clear() RETURNS trigger
    LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.secret_lost_at IS NOT NULL AND (
        (NEW.client_secret IS NOT NULL AND NEW.client_secret IS DISTINCT FROM OLD.client_secret)
        OR NEW.token_endpoint_auth_method NOT IN ('client_secret_basic', 'client_secret_post')) THEN
        NEW.secret_lost_at := NULL;
    END IF;
    RETURN NEW;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER mcp_oauth_clients_secret_lost_clear BEFORE UPDATE ON mcp_oauth_clients
    FOR EACH ROW EXECUTE FUNCTION mcp_oauth_clients_secret_lost_clear();

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION gateway_recipient_keys_guard() RETURNS trigger
    LANGUAGE plpgsql SET search_path = pg_catalog, public, pg_temp AS $$
DECLARE
    forget boolean := false;
BEGIN
    IF TG_OP <> 'UPDATE' THEN
        RAISE EXCEPTION 'gateway_recipient_keys rows are never deleted: a key is retired, not removed (ADR 0097 12.4)'
            USING ERRCODE = 'insufficient_privilege';
    END IF;
    -- The forget of a lost key (amendment of 2026-12-17): gateway_recipient_key_forget runs as the table owner and
    -- names the row in a setting that ends with its transaction. The owner is trusted (see the header).
    forget := pg_has_role(current_user, (SELECT relowner FROM pg_class WHERE oid = TG_RELID), 'USAGE')
        AND coalesce(current_setting('koinon.gateway_key_forget', true), '') = OLD.key_id;
    IF NEW.key_id IS DISTINCT FROM OLD.key_id
        OR NEW.recipient IS DISTINCT FROM OLD.recipient
        OR NEW.public_key IS DISTINCT FROM OLD.public_key
        OR NEW.created_at IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'a gateway recipient key changes only its state (ADR 0097 12.4)'
            USING ERRCODE = 'insufficient_privilege';
    END IF;
    IF NEW.lost_at IS DISTINCT FROM OLD.lost_at AND NOT (forget AND OLD.lost_at IS NULL) THEN
        RAISE EXCEPTION 'only the forget of a lost gateway key sets lost_at (ADR 0097, amendment of 2026-12-17)'
            USING ERRCODE = 'insufficient_privilege';
    END IF;
    IF NEW.state = OLD.state THEN
        IF NEW IS DISTINCT FROM OLD THEN
            RAISE EXCEPTION 'a gateway recipient key changes only with its state (ADR 0097 12.4)'
                USING ERRCODE = 'insufficient_privilege';
        END IF;
        RETURN NEW;
    END IF;
    -- The only moves: pending to active, active to retiring, retiring to retired. A pending key that is
    -- never used may be retired at once (a rotation that was abandoned). The forget retires an active key.
    IF NOT ((OLD.state = 'pending' AND NEW.state IN ('active', 'retired'))
        OR (OLD.state = 'active' AND NEW.state = 'retiring')
        OR (OLD.state = 'retiring' AND NEW.state = 'retired')
        OR (forget AND OLD.state = 'active' AND NEW.state = 'retired')) THEN
        RAISE EXCEPTION 'a gateway recipient key cannot move from % to % (ADR 0097 12.4)', OLD.state, NEW.state
            USING ERRCODE = 'insufficient_privilege';
    END IF;
    -- A time already set stays.
    IF (OLD.activated_at IS NOT NULL AND NEW.activated_at IS DISTINCT FROM OLD.activated_at)
        OR (OLD.retiring_at IS NOT NULL AND NEW.retiring_at IS DISTINCT FROM OLD.retiring_at)
        OR OLD.retired_at IS NOT NULL THEN
        RAISE EXCEPTION 'the times of a gateway recipient key never change once set (ADR 0097 12.4)'
            USING ERRCODE = 'insufficient_privilege';
    END IF;
    RETURN NEW;
END;
$$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE FUNCTION gateway_recipient_key_forget(p_key_id text, p_koinon_version text DEFAULT '')
    RETURNS TABLE (state_before text, already boolean, mcp_credentials bigint, state_envelopes bigint, sign_ins bigint,
        revoked_sign_ins bigint, oauth_clients bigint, passport_keys bigint)
    LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, public, pg_temp AS $$
DECLARE
    k gateway_recipient_keys%ROWTYPE;
    u record;
    o record;
    v_counts jsonb;
BEGIN
    SELECT * INTO k FROM gateway_recipient_keys WHERE key_id = p_key_id FOR UPDATE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'no gateway key has the ID %', p_key_id USING ERRCODE = 'KG001';
    END IF;
    IF k.state = 'retired' AND k.lost_at IS NOT NULL THEN
        -- Forgotten by an earlier run: nothing changes, and no event is written.
        RETURN QUERY SELECT 'retired'::text, true, 0::bigint, 0::bigint, 0::bigint, 0::bigint, 0::bigint, 0::bigint;
        RETURN;
    END IF;
    IF k.state = 'pending' THEN
        RAISE EXCEPTION 'a pending gateway key is not forgotten: init and rotate retire it' USING ERRCODE = 'KG002';
    END IF;
    IF k.state = 'retired' THEN
        RAISE EXCEPTION 'the gateway key % was retired by a rotation: nothing names it, so there is nothing to forget', p_key_id
            USING ERRCODE = 'KG003';
    END IF;

    SELECT * INTO u FROM gateway_recipient_key_usage(p_key_id);
    v_counts := jsonb_build_object('mcp_credentials', u.mcp_credentials, 'state_envelopes', u.state_envelopes,
        'sign_ins', u.sign_ins, 'revoked_sign_ins', u.revoked_sign_ins, 'oauth_clients', u.oauth_clients,
        'passport_keys', u.passport_keys);

    -- The org audit events first: they count the values of each org before they change.
    FOR o IN
        SELECT org_id,
            count(*) FILTER (WHERE kind = 'mcp_credential') AS mcp_credentials,
            count(*) FILTER (WHERE kind = 'sign_in') AS sign_ins,
            count(*) FILTER (WHERE kind = 'dcr_client') AS dcr_clients,
            count(*) FILTER (WHERE kind = 'admin_client') AS admin_clients
        FROM (
            SELECT org_id, 'mcp_credential' AS kind FROM mcp_servers
                WHERE credential ->> 'fmt' = '2' AND credential ->> 'recipient_key_id' = p_key_id
            UNION ALL
            SELECT org_id, 'sign_in' FROM mcp_sign_ins
                WHERE status IN ('active', 'needs_sign_in')
                    AND (access_token ->> 'recipient_key_id' = p_key_id OR refresh_token ->> 'recipient_key_id' = p_key_id)
            UNION ALL
            SELECT org_id, CASE source WHEN 'dcr' THEN 'dcr_client' ELSE 'admin_client' END FROM mcp_oauth_clients
                WHERE client_secret ->> 'recipient_key_id' = p_key_id OR registration_access_token ->> 'recipient_key_id' = p_key_id
        ) v
        GROUP BY org_id
        ORDER BY org_id
    LOOP
        INSERT INTO audit_events (org_id, actor_kind, actor_id, action, target_kind, target_id, summary)
        VALUES (o.org_id, 'system', 'koinon-gateway:key-admin', 'gateway_key.forget', 'gateway_key', p_key_id,
            jsonb_build_object('after', jsonb_build_object('mcp_credentials_lost', o.mcp_credentials,
                'sign_ins_lost', o.sign_ins, 'dcr_clients_deleted', o.dcr_clients,
                'client_secrets_lost', o.admin_clients)));
    END LOOP;

    PERFORM set_config('koinon.gateway_key_forget', p_key_id, true);
    UPDATE gateway_recipient_keys SET state = 'retired', retired_at = now(), lost_at = now()
        WHERE key_id = p_key_id;
    PERFORM set_config('koinon.gateway_key_forget', '', true);

    UPDATE mcp_servers SET credential = NULL, credential_lost_at = now()
        WHERE credential ->> 'fmt' = '2' AND credential ->> 'recipient_key_id' = p_key_id;

    UPDATE mcp_sign_ins SET status = 'lost', access_token = NULL, refresh_token = NULL,
            refresh_version = refresh_version + 1, lease_holder = NULL, lease_until = NULL,
            last_error = 'the gateway key that sealed its tokens is lost (retired or unknown): sign in again'
        WHERE status IN ('active', 'needs_sign_in')
            AND (access_token ->> 'recipient_key_id' = p_key_id OR refresh_token ->> 'recipient_key_id' = p_key_id);

    -- No RFC 7592 delete is possible: the registration access token is lost. The next sign-in registers again.
    DELETE FROM mcp_oauth_clients WHERE source = 'dcr'
        AND (client_secret ->> 'recipient_key_id' = p_key_id OR registration_access_token ->> 'recipient_key_id' = p_key_id);
    UPDATE mcp_oauth_clients SET client_secret = NULL, secret_lost_at = now()
        WHERE source = 'admin' AND client_secret ->> 'recipient_key_id' = p_key_id;

    UPDATE passport_signing_keys SET state = 'revoked'
        WHERE envelope ->> 'recipient_key_id' = p_key_id AND state NOT IN ('retired', 'revoked');

    INSERT INTO install_audit_events (actor_kind, actor_id, action, target_kind, target_id, summary)
    VALUES ('system', 'koinon-gateway:key-admin', 'gateway_key.lost', 'gateway_key', p_key_id,
        jsonb_build_object('state_before', k.state, 'counts', v_counts,
            'koinon_version', coalesce(nullif(p_koinon_version, ''), 'unknown')));

    -- A hint to koinon-reconciler: seal the State credentials to the active key now. Its resync is the guarantee.
    PERFORM pg_notify('koinon_reconcile', '');

    RETURN QUERY SELECT k.state, false, u.mcp_credentials, u.state_envelopes, u.sign_ins, u.revoked_sign_ins,
        u.oauth_clients, u.passport_keys;
END;
$$;
-- +goose StatementEnd

REVOKE EXECUTE ON FUNCTION gateway_recipient_key_forget(text, text) FROM PUBLIC;
-- Default privileges give koinon_app EXECUTE on a new function: take it back in this transaction, so no window
-- opens before koinon-api migrate gives the grants again (migrations.GrantGatewayKeyRoles).
-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'koinon_app') THEN
        REVOKE EXECUTE ON FUNCTION gateway_recipient_key_forget(text, text) FROM koinon_app;
        REVOKE EXECUTE ON FUNCTION mcp_oauth_clients_secret_lost_clear() FROM koinon_app;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'koinon_gateway_key_admin') THEN
        GRANT EXECUTE ON FUNCTION gateway_recipient_key_forget(text, text) TO koinon_gateway_key_admin;
    END IF;
END
$$;
-- +goose StatementEnd

-- +goose Down

DROP FUNCTION gateway_recipient_key_forget(text, text);

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION gateway_recipient_keys_guard() RETURNS trigger
    LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP <> 'UPDATE' THEN
        RAISE EXCEPTION 'gateway_recipient_keys rows are never deleted: a key is retired, not removed (ADR 0097 12.4)'
            USING ERRCODE = 'insufficient_privilege';
    END IF;
    IF NEW.key_id IS DISTINCT FROM OLD.key_id
        OR NEW.recipient IS DISTINCT FROM OLD.recipient
        OR NEW.public_key IS DISTINCT FROM OLD.public_key
        OR NEW.created_at IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'a gateway recipient key changes only its state (ADR 0097 12.4)'
            USING ERRCODE = 'insufficient_privilege';
    END IF;
    IF NEW.state = OLD.state THEN
        IF NEW IS DISTINCT FROM OLD THEN
            RAISE EXCEPTION 'a gateway recipient key changes only with its state (ADR 0097 12.4)'
                USING ERRCODE = 'insufficient_privilege';
        END IF;
        RETURN NEW;
    END IF;
    IF NOT ((OLD.state = 'pending' AND NEW.state IN ('active', 'retired'))
        OR (OLD.state = 'active' AND NEW.state = 'retiring')
        OR (OLD.state = 'retiring' AND NEW.state = 'retired')) THEN
        RAISE EXCEPTION 'a gateway recipient key cannot move from % to % (ADR 0097 12.4)', OLD.state, NEW.state
            USING ERRCODE = 'insufficient_privilege';
    END IF;
    IF (OLD.activated_at IS NOT NULL AND NEW.activated_at IS DISTINCT FROM OLD.activated_at)
        OR (OLD.retiring_at IS NOT NULL AND NEW.retiring_at IS DISTINCT FROM OLD.retiring_at)
        OR OLD.retired_at IS NOT NULL THEN
        RAISE EXCEPTION 'the times of a gateway recipient key never change once set (ADR 0097 12.4)'
            USING ERRCODE = 'insufficient_privilege';
    END IF;
    RETURN NEW;
END;
$$;
-- +goose StatementEnd

DROP TRIGGER mcp_oauth_clients_secret_lost_clear ON mcp_oauth_clients;
DROP FUNCTION mcp_oauth_clients_secret_lost_clear();
ALTER TABLE mcp_oauth_clients DROP COLUMN secret_lost_at;
ALTER TABLE gateway_recipient_keys DROP COLUMN lost_at;
