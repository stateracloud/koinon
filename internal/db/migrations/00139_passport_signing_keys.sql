-- SPDX-License-Identifier: Apache-2.0
--
-- The passport signing keys (ADR 0073, amendment of 2026-12-10, P1; ADR 0097, amendment of 2026-12-10; issue #1844,
-- slice 2 of #1746). koinon-gateway makes each key pair (P-256, ES256) and seals the private key to its own gateway
-- key (envelope v2). No other process of Koinon ever holds a private passport key (P1.1).
--
-- One row for each key (P1.2): the kid (the RFC 7638 thumbprint of the public key, P3.3), the algorithm, the public
-- key as a JWK, the state, the times and the envelope. The envelope is a GatewayOnly column of the sealed-column
-- registry (ADR 0131). Its binding names the org `platform` (sealed.PlatformName: a passport key belongs to the
-- install, not to an org), this table, the row (the kid) and the column.
--
-- The states (P1.6): `next` (published, signs nothing), `current` (published, signs), `previous` (published, signs
-- nothing), `retired` and `revoked` (not published, envelope deleted). The JWK set of koinon-api holds the keys in
-- `next`, `current` and `previous`. This migration has the first key only: the store function adds a key that signs
-- at once when no key is published (P1.8). The rotate function comes with #1845.
--
-- Who may write what (P1.3). All grants on this table are in migrations.go: GrantGateway for koinon_gateway, and
-- GrantGatewayKeyRoles (grantAppPassportKeys) for the shared application role koinon_app (koinon-api,
-- koinon-reconciler, koinon-agentd). koinon-api migrate applies them after the goose migrations on each run. The
-- chart creates koinon_app before the first migration, with default privileges that give it DML on each new table;
-- grantAppPassportKeys narrows it again on every migrate.
--
--  - koinon-gateway reads every column and adds a key only through passport_signing_key_store. It has no INSERT,
--    UPDATE or DELETE.
--  - koinon-api reads the public columns (never the envelope) and updates the state column only. The state trigger
--    lets it set one state only: `revoked`.
--  - The state trigger clears the envelope when the state becomes `revoked` or `retired`, whichever role writes the
--    row. A key never leaves `revoked` or `retired`, and its kid and public key never change.
--  - The key-check trigger (gateway_sealed_columns_key_check, migration 00135) refuses an envelope that is not an
--    envelope v2 sealed to an `active` or `retiring` gateway key. gateway_recipient_key_in_use counts the envelopes,
--    so a gateway key cannot retire while a published passport key is sealed to it (P1.7).
--
-- These rules stop mistakes and limit what one role can do. They do not stop the table owner or a superuser, and
-- with one shared database role (an external database that does not follow the install guide) the grants do not
-- hold (P1, residual risks).
--
-- Expand only (ADR 0085): a new table, new functions, a function that keeps its signature
-- (gateway_recipient_key_in_use) and one that gets a column at its end (gateway_recipient_key_usage, read by
-- column name). An older binary ignores them.

-- +goose Up

CREATE TABLE passport_signing_keys (
    -- The RFC 7638 thumbprint of the public key (SHA-256, base64url with no padding: 43 characters).
    kid         text        PRIMARY KEY CHECK (kid ~ '^[A-Za-z0-9_-]{43}$'),
    -- ES256 only (P3.1).
    alg         text        NOT NULL DEFAULT 'ES256' CHECK (alg = 'ES256'),
    -- The public key as the JWK set publishes it (P3.5): kty, crv, x, y, kid, alg and use. Never a private member.
    public_jwk  jsonb       NOT NULL,
    state       text        NOT NULL CHECK (state IN ('next', 'current', 'previous', 'retired', 'revoked')),
    -- The private key, an envelope v2 sealed to the gateway key. NULL once the key is retired or revoked.
    envelope    jsonb       CHECK (jsonb_typeof(envelope) = 'object'),
    -- Database times (P1.7). created_at is also when the key entered the JWK set.
    created_at  timestamptz NOT NULL DEFAULT now(),
    current_at  timestamptz,
    previous_at timestamptz,
    retired_at  timestamptz,
    revoked_at  timestamptz,
    updated_at  timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT passport_signing_keys_public_jwk CHECK (
        jsonb_typeof(public_jwk) = 'object'
        AND public_jwk ->> 'kty' = 'EC' AND public_jwk ->> 'crv' = 'P-256' AND public_jwk ->> 'alg' = 'ES256'
        AND public_jwk ->> 'use' = 'sig' AND public_jwk ->> 'kid' = kid
        AND jsonb_typeof(public_jwk -> 'x') = 'string' AND jsonb_typeof(public_jwk -> 'y') = 'string'
        AND NOT public_jwk ?| ARRAY['d', 'p', 'q', 'dp', 'dq', 'qi', 'k', 'oth']),
    -- A published key holds its envelope; a retired or revoked key holds none (P1.6).
    CONSTRAINT passport_signing_keys_envelope CHECK ((state IN ('retired', 'revoked')) = (envelope IS NULL)),
    CONSTRAINT passport_signing_keys_current_at CHECK (state <> 'current' OR current_at IS NOT NULL)
);

-- One key only signs at a time (P1.8).
CREATE UNIQUE INDEX passport_signing_keys_one_current ON passport_signing_keys ((true)) WHERE state = 'current';

CREATE TRIGGER passport_signing_keys_set_updated_at BEFORE UPDATE ON passport_signing_keys
    FOR EACH ROW EXECUTE FUNCTION set_updated_at();

CREATE TRIGGER passport_signing_keys_key_check BEFORE INSERT OR UPDATE OF envelope ON passport_signing_keys
    FOR EACH ROW EXECUTE FUNCTION gateway_sealed_columns_key_check('envelope');

-- The state trigger (P1.3, P1.6). A column grant cannot limit a value, so this limits the state that koinon-api
-- sets. It finds the role that writes as the sign-in triggers do (mcp_sign_in_writer, migration 00135). The rules
-- on the envelope and on a key that left the JWK set hold for every role, the owner too.
-- +goose StatementBegin
CREATE FUNCTION passport_signing_keys_state_guard() RETURNS trigger
    LANGUAGE plpgsql SET search_path = pg_catalog, public, pg_temp AS $$
DECLARE
    w text := mcp_sign_in_writer(TG_RELID);
BEGIN
    IF TG_OP = 'INSERT' THEN
        IF w <> 'owner' THEN
            RAISE EXCEPTION 'only passport_signing_key_store adds a passport signing key (ADR 0073 P1.3)'
                USING ERRCODE = 'insufficient_privilege';
        END IF;
    ELSE
        IF NEW.kid IS DISTINCT FROM OLD.kid OR NEW.alg IS DISTINCT FROM OLD.alg
            OR NEW.public_jwk IS DISTINCT FROM OLD.public_jwk OR NEW.created_at IS DISTINCT FROM OLD.created_at THEN
            RAISE EXCEPTION 'a passport signing key changes only its state (ADR 0073 P1.6)'
                USING ERRCODE = 'check_violation';
        END IF;
        IF OLD.state IN ('retired', 'revoked') AND NEW.state IS DISTINCT FROM OLD.state THEN
            RAISE EXCEPTION 'a % passport signing key does not change (ADR 0073 P1.6)', OLD.state
                USING ERRCODE = 'check_violation';
        END IF;
        IF w = 'api' AND NEW.state IS DISTINCT FROM OLD.state AND NEW.state <> 'revoked' THEN
            RAISE EXCEPTION 'koinon-api sets a passport signing key only to revoked, not to % (ADR 0073 P1.3)', NEW.state
                USING ERRCODE = 'insufficient_privilege';
        END IF;
    END IF;
    -- A key that left the JWK set loses its private key, whichever role writes the row (P1.6).
    IF NEW.state IN ('retired', 'revoked') THEN
        NEW.envelope := NULL;
    END IF;
    IF NEW.state = 'revoked' AND NEW.revoked_at IS NULL THEN
        NEW.revoked_at := now();
    END IF;
    IF NEW.state = 'retired' AND NEW.retired_at IS NULL THEN
        NEW.retired_at := now();
    END IF;
    RETURN NEW;
END;
$$;
-- +goose StatementEnd

-- The state trigger runs before the key check: a revoke clears the envelope, so the key check has nothing to check.
CREATE TRIGGER passport_signing_keys_a_state_guard BEFORE INSERT OR UPDATE ON passport_signing_keys
    FOR EACH ROW EXECUTE FUNCTION passport_signing_keys_state_guard();

-- Store a key that koinon-gateway made and sealed (P1.1, P1.8, P1.10). When no key is published (the first key of an
-- install, or every key revoked), the key becomes `current` at once and signs, and the function writes one install
-- audit event `passport.key.create` with the kid, never key material. When a key is published, it adds nothing. It
-- returns the kid of the `current` key, or NULL when a key is published but none is current (the rotate function
-- of #1845 handles that). The table lock makes two gateway copies store one after the other: the second adds
-- nothing and gets the key of the first.
-- +goose StatementBegin
CREATE FUNCTION passport_signing_key_store(p_kid text, p_public_jwk jsonb, p_envelope jsonb, p_koinon_version text)
    RETURNS text
    LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, public, pg_temp AS $$
DECLARE
    v_kid text;
BEGIN
    LOCK TABLE passport_signing_keys IN SHARE ROW EXCLUSIVE MODE;
    IF EXISTS (SELECT 1 FROM passport_signing_keys WHERE state IN ('next', 'current', 'previous')) THEN
        SELECT kid INTO v_kid FROM passport_signing_keys WHERE state = 'current';
        RETURN v_kid;
    END IF;
    INSERT INTO passport_signing_keys (kid, alg, public_jwk, state, envelope, current_at)
    VALUES (p_kid, 'ES256', p_public_jwk, 'current', p_envelope, now());
    INSERT INTO install_audit_events (actor_kind, actor_id, action, target_kind, target_id, summary)
    VALUES ('system', 'koinon-gateway:passport-keys', 'passport.key.create', 'passport_signing_key', p_kid,
        jsonb_build_object('after', jsonb_build_object('kid', p_kid, 'state', 'current'),
            'koinon_version', coalesce(nullif(p_koinon_version, ''), 'unknown')));
    RETURN p_kid;
END;
$$;
-- +goose StatementEnd

-- The key-admin Job counts the envelopes that still name a key before it retires the key (ADR 0097 12.4). Each
-- published passport key counts once (P1.7).
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION gateway_recipient_key_in_use(p_key_id text) RETURNS bigint
    LANGUAGE sql STABLE SECURITY DEFINER SET search_path = pg_catalog, public, pg_temp AS $$
    SELECT (SELECT count(*) FROM mcp_servers
            WHERE credential ->> 'fmt' = '2' AND credential ->> 'recipient_key_id' = p_key_id)
         + (SELECT count(*) FROM gateway_sealed_envelopes WHERE recipient_key_id = p_key_id)
         + (SELECT count(*) FROM mcp_sign_ins WHERE access_token ->> 'recipient_key_id' = p_key_id)
         + (SELECT count(*) FROM mcp_sign_ins WHERE refresh_token ->> 'recipient_key_id' = p_key_id)
         + (SELECT count(*) FROM mcp_oauth_clients WHERE client_secret ->> 'recipient_key_id' = p_key_id)
         + (SELECT count(*) FROM mcp_oauth_clients WHERE registration_access_token ->> 'recipient_key_id' = p_key_id)
         + (SELECT count(*) FROM passport_signing_keys WHERE envelope ->> 'recipient_key_id' = p_key_id)
$$;
-- +goose StatementEnd

-- `koinon-gateway keys status` shows the passport keys sealed to a key too. A new output column changes the return
-- type, so the function is made again; the grant to the key-admin role is in migrations.go, and the end of this
-- section gives it again to a role that exists.
DROP FUNCTION gateway_recipient_key_usage(text);
-- +goose StatementBegin
CREATE FUNCTION gateway_recipient_key_usage(p_key_id text)
    RETURNS TABLE (mcp_credentials bigint, state_envelopes bigint, sign_ins bigint, revoked_sign_ins bigint, oauth_clients bigint,
        passport_keys bigint)
    LANGUAGE sql STABLE SECURITY DEFINER SET search_path = pg_catalog, public, pg_temp AS $$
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
            WHERE client_secret ->> 'recipient_key_id' = p_key_id OR registration_access_token ->> 'recipient_key_id' = p_key_id),
        (SELECT count(*) FROM passport_signing_keys WHERE envelope ->> 'recipient_key_id' = p_key_id)
$$;
-- +goose StatementEnd

-- The store function is the gateway's only, and the state trigger runs only as a trigger. The grants are in
-- migrations.go (see the header).
REVOKE EXECUTE ON FUNCTION passport_signing_key_store(text, jsonb, jsonb, text) FROM PUBLIC;
REVOKE EXECUTE ON FUNCTION passport_signing_keys_state_guard() FROM PUBLIC;
REVOKE EXECUTE ON FUNCTION gateway_recipient_key_usage(text) FROM PUBLIC;
-- The default privileges grant EXECUTE on each new function to the shared application role, and the usage
-- function made again has lost the key-admin role's grant. Each role that exists gets its grants here too, so
-- they hold before migrations.go runs again after goose.
-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'koinon_app') THEN
        REVOKE EXECUTE ON FUNCTION passport_signing_key_store(text, jsonb, jsonb, text) FROM koinon_app;
        REVOKE EXECUTE ON FUNCTION passport_signing_keys_state_guard() FROM koinon_app;
        REVOKE EXECUTE ON FUNCTION gateway_recipient_key_usage(text) FROM koinon_app;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'koinon_gateway_key_admin') THEN
        GRANT EXECUTE ON FUNCTION gateway_recipient_key_usage(text) TO koinon_gateway_key_admin;
    END IF;
END
$$;
-- +goose StatementEnd

-- +goose Down

DROP FUNCTION gateway_recipient_key_usage(text);
-- +goose StatementBegin
CREATE FUNCTION gateway_recipient_key_usage(p_key_id text)
    RETURNS TABLE (mcp_credentials bigint, state_envelopes bigint, sign_ins bigint, revoked_sign_ins bigint, oauth_clients bigint)
    LANGUAGE sql STABLE SECURITY DEFINER SET search_path = pg_catalog, public, pg_temp AS $$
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
-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'koinon_app') THEN
        REVOKE EXECUTE ON FUNCTION gateway_recipient_key_usage(text) FROM koinon_app;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'koinon_gateway_key_admin') THEN
        GRANT EXECUTE ON FUNCTION gateway_recipient_key_usage(text) TO koinon_gateway_key_admin;
    END IF;
END
$$;
-- +goose StatementEnd
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION gateway_recipient_key_in_use(p_key_id text) RETURNS bigint
    LANGUAGE sql STABLE SECURITY DEFINER SET search_path = pg_catalog, public, pg_temp AS $$
    SELECT (SELECT count(*) FROM mcp_servers
            WHERE credential ->> 'fmt' = '2' AND credential ->> 'recipient_key_id' = p_key_id)
         + (SELECT count(*) FROM gateway_sealed_envelopes WHERE recipient_key_id = p_key_id)
         + (SELECT count(*) FROM mcp_sign_ins WHERE access_token ->> 'recipient_key_id' = p_key_id)
         + (SELECT count(*) FROM mcp_sign_ins WHERE refresh_token ->> 'recipient_key_id' = p_key_id)
         + (SELECT count(*) FROM mcp_oauth_clients WHERE client_secret ->> 'recipient_key_id' = p_key_id)
         + (SELECT count(*) FROM mcp_oauth_clients WHERE registration_access_token ->> 'recipient_key_id' = p_key_id)
$$;
-- +goose StatementEnd
DROP FUNCTION passport_signing_key_store(text, jsonb, jsonb, text);
DROP TABLE passport_signing_keys;
DROP FUNCTION passport_signing_keys_state_guard();
