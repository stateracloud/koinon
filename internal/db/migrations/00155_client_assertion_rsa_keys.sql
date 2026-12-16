-- SPDX-License-Identifier: Apache-2.0
--
-- RSA client-assertion keys for private_key_jwt (ADR 0096, amendment of 2026-12-15 for #1931). Some authorization
-- servers accept only RSA client assertions with a public key or a certificate that an admin uploads (Auth0,
-- Microsoft Entra ID). The gateway makes these keys in the passport key machinery, as it makes the other keys.
--
--  - The algorithm of a key: ES256 for a passport key; ES256, PS256 or RS256 for a client-assertion key. Each key
--    signs with its one algorithm only (RFC 8725 section 3.1), so the PS256 and the RS256 keys are different keys.
--  - The public JWK of an RSA key: kty RSA, n, e, kid, alg and use, with a modulus of 2048 bits or more.
--  - x509_certificate: the self-signed certificate (DER) of an RSA key, made and signed by the gateway when it makes
--    the key, for an authorization server that takes a certificate. Every RSA key has one; an ES256 key has none. It
--    never changes.
--  - One current and one next key for each purpose and algorithm: the unique indexes of 00148 become per purpose
--    and algorithm.
--  - passport_signing_key_rotate takes the algorithm and the certificate too. The function of 00148 has no caller
--    after this change and is dropped (no schema promise before v0.3, internal/db/AGENTS.md).
--  - mcp_oauth_clients.assertion_key: the key type of the client assertions of a private_key_jwt client, `ec` (the
--    default, ES256) or `rsa` (PS256 or RS256). Only an admin-entered private_key_jwt client has `rsa`.

-- +goose Up

-- The length in bits of the RSA modulus n of a JWK, base64url with no padding (RFC 7518 section 6.3.1.1).
-- +goose StatementBegin
CREATE FUNCTION jwk_rsa_modulus_bits(p_n text) RETURNS integer
    LANGUAGE sql IMMUTABLE STRICT PARALLEL SAFE SET search_path = pg_catalog AS $$
    SELECT (octet_length(b) - 1) * 8 + length(ltrim(get_byte(b, 0)::bit(8)::text, '0'))
    FROM (SELECT decode(translate(p_n, '-_', '+/') || repeat('=', (4 - length(p_n) % 4) % 4), 'base64') AS b) AS m
    WHERE octet_length(b) > 0;
$$;
-- +goose StatementEnd

ALTER TABLE passport_signing_keys ADD COLUMN x509_certificate bytea;

ALTER TABLE passport_signing_keys DROP CONSTRAINT passport_signing_keys_alg_check;
ALTER TABLE passport_signing_keys ADD CONSTRAINT passport_signing_keys_purpose_alg CHECK (
    (purpose = 'passport' AND alg = 'ES256')
    OR (purpose = 'client_assertion' AND alg IN ('ES256', 'PS256', 'RS256')));
ALTER TABLE passport_signing_keys DROP CONSTRAINT passport_signing_keys_public_jwk;
ALTER TABLE passport_signing_keys ADD CONSTRAINT passport_signing_keys_public_jwk CHECK (
    jsonb_typeof(public_jwk) = 'object'
    AND public_jwk ->> 'alg' = alg AND public_jwk ->> 'use' = 'sig' AND public_jwk ->> 'kid' = kid
    AND NOT public_jwk ?| ARRAY['d', 'p', 'q', 'dp', 'dq', 'qi', 'k', 'oth']
    AND CASE WHEN alg = 'ES256' THEN
            public_jwk ->> 'kty' = 'EC' AND public_jwk ->> 'crv' = 'P-256'
            AND jsonb_typeof(public_jwk -> 'x') = 'string' AND jsonb_typeof(public_jwk -> 'y') = 'string'
        ELSE
            public_jwk ->> 'kty' = 'RSA'
            AND jsonb_typeof(public_jwk -> 'n') = 'string' AND jsonb_typeof(public_jwk -> 'e') = 'string'
            AND coalesce(jwk_rsa_modulus_bits(public_jwk ->> 'n'), 0) >= 2048
        END);
ALTER TABLE passport_signing_keys ADD CONSTRAINT passport_signing_keys_certificate CHECK (
    (alg = 'ES256') = (x509_certificate IS NULL));

DROP INDEX passport_signing_keys_one_current;
CREATE UNIQUE INDEX passport_signing_keys_one_current ON passport_signing_keys (purpose, alg) WHERE state = 'current';
DROP INDEX passport_signing_keys_one_next;
CREATE UNIQUE INDEX passport_signing_keys_one_next ON passport_signing_keys (purpose, alg) WHERE state = 'next';

-- The state guard of 00148, and the certificate never changes.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION passport_signing_keys_state_guard() RETURNS trigger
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
            OR NEW.public_jwk IS DISTINCT FROM OLD.public_jwk OR NEW.created_at IS DISTINCT FROM OLD.created_at
            OR NEW.purpose IS DISTINCT FROM OLD.purpose OR NEW.x509_certificate IS DISTINCT FROM OLD.x509_certificate THEN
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

DROP FUNCTION passport_signing_key_rotate(text, text, jsonb, jsonb, text);

-- One rotation step for the keys of one purpose and algorithm, as in migrations 00140 and 00148.
-- +goose StatementBegin
CREATE FUNCTION passport_signing_key_rotate(p_purpose text, p_alg text, p_kid text, p_public_jwk jsonb, p_envelope jsonb,
    p_certificate bytea, p_koinon_version text)
    RETURNS TABLE (current_kid text, needs_next boolean)
    LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, public, pg_temp AS $$
DECLARE
    v_version text := coalesce(nullif(p_koinon_version, ''), 'unknown');
    v_active  text;
    v_cur     text;
    v_cur_at  timestamptz;
    v_cur_to  text;
    v_next    text;
    v_next_at timestamptz;
    v_reason  text;
    r         record;
BEGIN
    IF p_purpose IS NULL OR NOT ((p_purpose = 'passport' AND p_alg = 'ES256')
        OR (p_purpose = 'client_assertion' AND p_alg IN ('ES256', 'PS256', 'RS256'))) THEN
        RAISE EXCEPTION 'a signing key of the purpose % does not sign with %', p_purpose, p_alg
            USING ERRCODE = 'invalid_parameter_value';
    END IF;
    LOCK TABLE passport_signing_keys IN SHARE ROW EXCLUSIVE MODE;
    SELECT key_id INTO v_active FROM gateway_recipient_keys WHERE state = 'active';

    -- A previous key stays published for the longest passport lifetime plus the clock skew (P1.7).
    FOR r IN UPDATE passport_signing_keys SET state = 'retired'
        WHERE purpose = p_purpose AND alg = p_alg AND state = 'previous' AND previous_at <= now() - interval '960 seconds'
        RETURNING kid
    LOOP
        INSERT INTO install_audit_events (actor_kind, actor_id, action, target_kind, target_id, summary)
        VALUES ('system', 'koinon-gateway:passport-keys', 'passport.key.retire', 'passport_signing_key', r.kid,
            jsonb_build_object('before', jsonb_build_object('kid', r.kid, 'state', 'previous'),
                'after', jsonb_build_object('kid', r.kid, 'state', 'retired'),
                'reason', 'verification_window', 'purpose', p_purpose, 'alg', p_alg, 'koinon_version', v_version));
    END LOOP;

    -- A next key sealed to an older gateway key is replaced, not re-sealed (P1.7).
    IF v_active IS NOT NULL THEN
        FOR r IN UPDATE passport_signing_keys SET state = 'retired'
            WHERE purpose = p_purpose AND alg = p_alg AND state = 'next'
                AND envelope ->> 'recipient_key_id' IS DISTINCT FROM v_active
            RETURNING kid
        LOOP
            INSERT INTO install_audit_events (actor_kind, actor_id, action, target_kind, target_id, summary)
            VALUES ('system', 'koinon-gateway:passport-keys', 'passport.key.retire', 'passport_signing_key', r.kid,
                jsonb_build_object('before', jsonb_build_object('kid', r.kid, 'state', 'next'),
                    'after', jsonb_build_object('kid', r.kid, 'state', 'retired'),
                    'reason', 'gateway_key', 'purpose', p_purpose, 'alg', p_alg, 'koinon_version', v_version));
        END LOOP;
    END IF;

    SELECT kid, current_at, envelope ->> 'recipient_key_id' INTO v_cur, v_cur_at, v_cur_to
        FROM passport_signing_keys WHERE purpose = p_purpose AND alg = p_alg AND state = 'current';
    SELECT kid, created_at INTO v_next, v_next_at
        FROM passport_signing_keys WHERE purpose = p_purpose AND alg = p_alg AND state = 'next';
    IF v_next IS NOT NULL THEN
        IF v_cur IS NULL THEN
            v_reason := 'no_current';
        ELSIF v_next_at <= now() - interval '24 hours' THEN
            IF v_cur_at <= now() - interval '30 days' THEN
                v_reason := 'schedule';
            ELSIF v_active IS NOT NULL AND v_cur_to IS DISTINCT FROM v_active THEN
                v_reason := 'gateway_key';
            END IF;
        END IF;
    END IF;
    IF v_reason IS NOT NULL THEN
        -- The old key stops signing first: one key only is current (P1.6).
        UPDATE passport_signing_keys SET state = 'previous', previous_at = now() WHERE kid = v_cur;
        UPDATE passport_signing_keys SET state = 'current', current_at = now() WHERE kid = v_next;
        INSERT INTO install_audit_events (actor_kind, actor_id, action, target_kind, target_id, summary)
        VALUES ('system', 'koinon-gateway:passport-keys', 'passport.key.rotate', 'passport_signing_key', v_next,
            jsonb_build_object('before', jsonb_strip_nulls(jsonb_build_object('current', v_cur, 'next', v_next)),
                'after', jsonb_strip_nulls(jsonb_build_object('current', v_next, 'previous', v_cur)),
                'reason', v_reason, 'purpose', p_purpose, 'alg', p_alg, 'koinon_version', v_version));
        v_cur := v_next;
        v_next := NULL;
    END IF;

    current_kid := v_cur;
    needs_next := v_next IS NULL AND v_active IS NOT NULL;
    IF needs_next AND p_kid IS NOT NULL THEN
        IF p_envelope ->> 'recipient_key_id' IS DISTINCT FROM v_active THEN
            RAISE EXCEPTION 'a new next passport signing key must be sealed to the active gateway key (ADR 0073 P1.7)'
                USING ERRCODE = 'check_violation';
        END IF;
        IF v_cur IS NULL THEN
            -- No key is current and none is next: only previous keys, which never sign again, or none. The offered
            -- key signs at once (P1.8), and the gateway then offers its next key.
            INSERT INTO passport_signing_keys (kid, alg, public_jwk, state, envelope, current_at, purpose, x509_certificate)
            VALUES (p_kid, p_alg, p_public_jwk, 'current', p_envelope, now(), p_purpose, p_certificate);
            current_kid := p_kid;
        ELSE
            INSERT INTO passport_signing_keys (kid, alg, public_jwk, state, envelope, purpose, x509_certificate)
            VALUES (p_kid, p_alg, p_public_jwk, 'next', p_envelope, p_purpose, p_certificate);
            needs_next := false;
        END IF;
        INSERT INTO install_audit_events (actor_kind, actor_id, action, target_kind, target_id, summary)
        VALUES ('system', 'koinon-gateway:passport-keys', 'passport.key.create', 'passport_signing_key', p_kid,
            jsonb_build_object('after', jsonb_build_object('kid', p_kid,
                'state', CASE WHEN v_cur IS NULL THEN 'current' ELSE 'next' END),
                'purpose', p_purpose, 'alg', p_alg, 'koinon_version', v_version));
    END IF;
    RETURN NEXT;
END;
$$;
-- +goose StatementEnd

-- The rotate function is the gateway's only. The grants are in migrations.go.
REVOKE EXECUTE ON FUNCTION passport_signing_key_rotate(text, text, text, jsonb, jsonb, bytea, text) FROM PUBLIC;
-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'koinon_app') THEN
        REVOKE EXECUTE ON FUNCTION passport_signing_key_rotate(text, text, text, jsonb, jsonb, bytea, text) FROM koinon_app;
    END IF;
END
$$;
-- +goose StatementEnd

ALTER TABLE mcp_oauth_clients ADD COLUMN assertion_key text NOT NULL DEFAULT 'ec'
    CONSTRAINT mcp_oauth_clients_assertion_key CHECK (assertion_key IN ('ec', 'rsa'));
ALTER TABLE mcp_oauth_clients ADD CONSTRAINT mcp_oauth_clients_rsa_of_admin_key
    CHECK (assertion_key = 'ec' OR (token_endpoint_auth_method = 'private_key_jwt' AND source = 'admin'));

-- +goose Down

-- An RSA client goes: after this, the gateway would sign its assertions with an ES256 key that the authorization
-- server does not know. The RSA keys go too: the table of 00148 holds ES256 keys only.
DELETE FROM mcp_oauth_clients WHERE assertion_key <> 'ec';
ALTER TABLE mcp_oauth_clients DROP CONSTRAINT mcp_oauth_clients_rsa_of_admin_key;
ALTER TABLE mcp_oauth_clients DROP COLUMN assertion_key;

DELETE FROM passport_signing_keys WHERE alg <> 'ES256';
DROP FUNCTION passport_signing_key_rotate(text, text, text, jsonb, jsonb, bytea, text);

-- The state guard and the rotate function of 00148, as they were.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION passport_signing_keys_state_guard() RETURNS trigger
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
            OR NEW.public_jwk IS DISTINCT FROM OLD.public_jwk OR NEW.created_at IS DISTINCT FROM OLD.created_at
            OR NEW.purpose IS DISTINCT FROM OLD.purpose THEN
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

-- +goose StatementBegin
CREATE FUNCTION passport_signing_key_rotate(p_purpose text, p_kid text, p_public_jwk jsonb, p_envelope jsonb, p_koinon_version text)
    RETURNS TABLE (current_kid text, needs_next boolean)
    LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, public, pg_temp AS $$
DECLARE
    v_version text := coalesce(nullif(p_koinon_version, ''), 'unknown');
    v_active  text;
    v_cur     text;
    v_cur_at  timestamptz;
    v_cur_to  text;
    v_next    text;
    v_next_at timestamptz;
    v_reason  text;
    r         record;
BEGIN
    IF p_purpose IS NULL OR p_purpose NOT IN ('passport', 'client_assertion') THEN
        RAISE EXCEPTION 'unknown purpose of a signing key: %', p_purpose USING ERRCODE = 'invalid_parameter_value';
    END IF;
    LOCK TABLE passport_signing_keys IN SHARE ROW EXCLUSIVE MODE;
    SELECT key_id INTO v_active FROM gateway_recipient_keys WHERE state = 'active';

    -- A previous key stays published for the longest passport lifetime plus the clock skew (P1.7).
    FOR r IN UPDATE passport_signing_keys SET state = 'retired'
        WHERE purpose = p_purpose AND state = 'previous' AND previous_at <= now() - interval '960 seconds' RETURNING kid
    LOOP
        INSERT INTO install_audit_events (actor_kind, actor_id, action, target_kind, target_id, summary)
        VALUES ('system', 'koinon-gateway:passport-keys', 'passport.key.retire', 'passport_signing_key', r.kid,
            jsonb_build_object('before', jsonb_build_object('kid', r.kid, 'state', 'previous'),
                'after', jsonb_build_object('kid', r.kid, 'state', 'retired'),
                'reason', 'verification_window', 'purpose', p_purpose, 'koinon_version', v_version));
    END LOOP;

    -- A next key sealed to an older gateway key is replaced, not re-sealed (P1.7).
    IF v_active IS NOT NULL THEN
        FOR r IN UPDATE passport_signing_keys SET state = 'retired'
            WHERE purpose = p_purpose AND state = 'next' AND envelope ->> 'recipient_key_id' IS DISTINCT FROM v_active RETURNING kid
        LOOP
            INSERT INTO install_audit_events (actor_kind, actor_id, action, target_kind, target_id, summary)
            VALUES ('system', 'koinon-gateway:passport-keys', 'passport.key.retire', 'passport_signing_key', r.kid,
                jsonb_build_object('before', jsonb_build_object('kid', r.kid, 'state', 'next'),
                    'after', jsonb_build_object('kid', r.kid, 'state', 'retired'),
                    'reason', 'gateway_key', 'purpose', p_purpose, 'koinon_version', v_version));
        END LOOP;
    END IF;

    SELECT kid, current_at, envelope ->> 'recipient_key_id' INTO v_cur, v_cur_at, v_cur_to
        FROM passport_signing_keys WHERE purpose = p_purpose AND state = 'current';
    SELECT kid, created_at INTO v_next, v_next_at FROM passport_signing_keys WHERE purpose = p_purpose AND state = 'next';
    IF v_next IS NOT NULL THEN
        IF v_cur IS NULL THEN
            v_reason := 'no_current';
        ELSIF v_next_at <= now() - interval '24 hours' THEN
            IF v_cur_at <= now() - interval '30 days' THEN
                v_reason := 'schedule';
            ELSIF v_active IS NOT NULL AND v_cur_to IS DISTINCT FROM v_active THEN
                v_reason := 'gateway_key';
            END IF;
        END IF;
    END IF;
    IF v_reason IS NOT NULL THEN
        -- The old key stops signing first: one key only is current (P1.6).
        UPDATE passport_signing_keys SET state = 'previous', previous_at = now() WHERE kid = v_cur;
        UPDATE passport_signing_keys SET state = 'current', current_at = now() WHERE kid = v_next;
        INSERT INTO install_audit_events (actor_kind, actor_id, action, target_kind, target_id, summary)
        VALUES ('system', 'koinon-gateway:passport-keys', 'passport.key.rotate', 'passport_signing_key', v_next,
            jsonb_build_object('before', jsonb_strip_nulls(jsonb_build_object('current', v_cur, 'next', v_next)),
                'after', jsonb_strip_nulls(jsonb_build_object('current', v_next, 'previous', v_cur)),
                'reason', v_reason, 'purpose', p_purpose, 'koinon_version', v_version));
        v_cur := v_next;
        v_next := NULL;
    END IF;

    current_kid := v_cur;
    needs_next := v_next IS NULL AND v_active IS NOT NULL;
    IF needs_next AND p_kid IS NOT NULL THEN
        IF p_envelope ->> 'recipient_key_id' IS DISTINCT FROM v_active THEN
            RAISE EXCEPTION 'a new next passport signing key must be sealed to the active gateway key (ADR 0073 P1.7)'
                USING ERRCODE = 'check_violation';
        END IF;
        IF v_cur IS NULL THEN
            -- No key is current and none is next: only previous keys, which never sign again, or none. The offered
            -- key signs at once (P1.8), and the gateway then offers its next key.
            INSERT INTO passport_signing_keys (kid, alg, public_jwk, state, envelope, current_at, purpose)
            VALUES (p_kid, 'ES256', p_public_jwk, 'current', p_envelope, now(), p_purpose);
            current_kid := p_kid;
        ELSE
            INSERT INTO passport_signing_keys (kid, alg, public_jwk, state, envelope, purpose)
            VALUES (p_kid, 'ES256', p_public_jwk, 'next', p_envelope, p_purpose);
            needs_next := false;
        END IF;
        INSERT INTO install_audit_events (actor_kind, actor_id, action, target_kind, target_id, summary)
        VALUES ('system', 'koinon-gateway:passport-keys', 'passport.key.create', 'passport_signing_key', p_kid,
            jsonb_build_object('after', jsonb_build_object('kid', p_kid,
                'state', CASE WHEN v_cur IS NULL THEN 'current' ELSE 'next' END), 'purpose', p_purpose, 'koinon_version', v_version));
    END IF;
    RETURN NEXT;
END;
$$;
-- +goose StatementEnd

REVOKE EXECUTE ON FUNCTION passport_signing_key_rotate(text, text, jsonb, jsonb, text) FROM PUBLIC;
-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'koinon_app') THEN
        REVOKE EXECUTE ON FUNCTION passport_signing_key_rotate(text, text, jsonb, jsonb, text) FROM koinon_app;
    END IF;
END
$$;
-- +goose StatementEnd

DROP INDEX passport_signing_keys_one_next;
CREATE UNIQUE INDEX passport_signing_keys_one_next ON passport_signing_keys (purpose) WHERE state = 'next';
DROP INDEX passport_signing_keys_one_current;
CREATE UNIQUE INDEX passport_signing_keys_one_current ON passport_signing_keys (purpose) WHERE state = 'current';

ALTER TABLE passport_signing_keys DROP CONSTRAINT passport_signing_keys_certificate;
ALTER TABLE passport_signing_keys DROP CONSTRAINT passport_signing_keys_public_jwk;
ALTER TABLE passport_signing_keys ADD CONSTRAINT passport_signing_keys_public_jwk CHECK (
    jsonb_typeof(public_jwk) = 'object'
    AND public_jwk ->> 'kty' = 'EC' AND public_jwk ->> 'crv' = 'P-256' AND public_jwk ->> 'alg' = 'ES256'
    AND public_jwk ->> 'use' = 'sig' AND public_jwk ->> 'kid' = kid
    AND jsonb_typeof(public_jwk -> 'x') = 'string' AND jsonb_typeof(public_jwk -> 'y') = 'string'
    AND NOT public_jwk ?| ARRAY['d', 'p', 'q', 'dp', 'dq', 'qi', 'k', 'oth']);
ALTER TABLE passport_signing_keys DROP CONSTRAINT passport_signing_keys_purpose_alg;
ALTER TABLE passport_signing_keys ADD CONSTRAINT passport_signing_keys_alg_check CHECK (alg = 'ES256');
ALTER TABLE passport_signing_keys DROP COLUMN x509_certificate;

DROP FUNCTION jwk_rsa_modulus_bits(text);
