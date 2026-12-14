-- SPDX-License-Identifier: Apache-2.0
--
-- The purpose of a signing key (ADR 0096, amendment of 2026-12-14 for #1806; ADR 0073 P1). The client assertions of
-- private_key_jwt (RFC 7523) are signed with keys of the passport key machinery: the same table, sealing to the
-- gateway key, states and rotation, with a purpose column. A key of one purpose never signs a token of the other.
--
--  - purpose: `passport` (every key before this migration) or `client_assertion`. It never changes.
--  - One `current` key and one `next` key for each purpose: the unique indexes of 00139 and 00140 become per purpose.
--  - passport_signing_key_rotate takes the purpose as its first argument and rotates only the keys of that purpose.
--    The old function has no caller after this change and is dropped.
--  - passport_signing_key_store (the first passport key, 00139) and the JWK set read only `passport` keys.
--  - The state trigger keeps the purpose of a key as it keeps its kid.
--
-- No schema promise before v0.3 (internal/db/AGENTS.md, the patch-line rule), so the old function goes.

-- +goose Up

ALTER TABLE passport_signing_keys ADD COLUMN purpose text NOT NULL DEFAULT 'passport'
    CHECK (purpose IN ('passport', 'client_assertion'));

DROP INDEX passport_signing_keys_one_current;
CREATE UNIQUE INDEX passport_signing_keys_one_current ON passport_signing_keys (purpose) WHERE state = 'current';
DROP INDEX passport_signing_keys_one_next;
CREATE UNIQUE INDEX passport_signing_keys_one_next ON passport_signing_keys (purpose) WHERE state = 'next';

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
CREATE OR REPLACE FUNCTION passport_signing_key_store(p_kid text, p_public_jwk jsonb, p_envelope jsonb, p_koinon_version text)
    RETURNS text
    LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, public, pg_temp AS $$
DECLARE
    v_kid text;
BEGIN
    LOCK TABLE passport_signing_keys IN SHARE ROW EXCLUSIVE MODE;
    IF EXISTS (SELECT 1 FROM passport_signing_keys WHERE purpose = 'passport' AND state IN ('next', 'current', 'previous')) THEN
        SELECT kid INTO v_kid FROM passport_signing_keys WHERE purpose = 'passport' AND state = 'current';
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

DROP FUNCTION passport_signing_key_rotate(text, jsonb, jsonb, text);

-- One rotation step for the keys of one purpose, as in migration 00140.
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

-- The rotate function is the gateway's only. The grants are in migrations.go.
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

-- +goose Down

-- The keys of the other purpose go first: the table of 00139 holds passport keys only, one current and one next.
DELETE FROM passport_signing_keys WHERE purpose <> 'passport';
DROP FUNCTION passport_signing_key_rotate(text, text, jsonb, jsonb, text);
DROP INDEX passport_signing_keys_one_next;
CREATE UNIQUE INDEX passport_signing_keys_one_next ON passport_signing_keys ((true)) WHERE state = 'next';
DROP INDEX passport_signing_keys_one_current;
CREATE UNIQUE INDEX passport_signing_keys_one_current ON passport_signing_keys ((true)) WHERE state = 'current';

-- The state guard and the store function of 00139, and the rotate function of 00140, as they were.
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

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION passport_signing_key_store(p_kid text, p_public_jwk jsonb, p_envelope jsonb, p_koinon_version text)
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

-- +goose StatementBegin
CREATE FUNCTION passport_signing_key_rotate(p_kid text, p_public_jwk jsonb, p_envelope jsonb, p_koinon_version text)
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
    LOCK TABLE passport_signing_keys IN SHARE ROW EXCLUSIVE MODE;
    SELECT key_id INTO v_active FROM gateway_recipient_keys WHERE state = 'active';

    -- A previous key stays published for the longest passport lifetime plus the clock skew (P1.7).
    FOR r IN UPDATE passport_signing_keys SET state = 'retired'
        WHERE state = 'previous' AND previous_at <= now() - interval '960 seconds' RETURNING kid
    LOOP
        INSERT INTO install_audit_events (actor_kind, actor_id, action, target_kind, target_id, summary)
        VALUES ('system', 'koinon-gateway:passport-keys', 'passport.key.retire', 'passport_signing_key', r.kid,
            jsonb_build_object('before', jsonb_build_object('kid', r.kid, 'state', 'previous'),
                'after', jsonb_build_object('kid', r.kid, 'state', 'retired'),
                'reason', 'verification_window', 'koinon_version', v_version));
    END LOOP;

    -- A next key sealed to an older gateway key is replaced, not re-sealed (P1.7).
    IF v_active IS NOT NULL THEN
        FOR r IN UPDATE passport_signing_keys SET state = 'retired'
            WHERE state = 'next' AND envelope ->> 'recipient_key_id' IS DISTINCT FROM v_active RETURNING kid
        LOOP
            INSERT INTO install_audit_events (actor_kind, actor_id, action, target_kind, target_id, summary)
            VALUES ('system', 'koinon-gateway:passport-keys', 'passport.key.retire', 'passport_signing_key', r.kid,
                jsonb_build_object('before', jsonb_build_object('kid', r.kid, 'state', 'next'),
                    'after', jsonb_build_object('kid', r.kid, 'state', 'retired'),
                    'reason', 'gateway_key', 'koinon_version', v_version));
        END LOOP;
    END IF;

    SELECT kid, current_at, envelope ->> 'recipient_key_id' INTO v_cur, v_cur_at, v_cur_to
        FROM passport_signing_keys WHERE state = 'current';
    SELECT kid, created_at INTO v_next, v_next_at FROM passport_signing_keys WHERE state = 'next';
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
                'reason', v_reason, 'koinon_version', v_version));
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
            INSERT INTO passport_signing_keys (kid, alg, public_jwk, state, envelope, current_at)
            VALUES (p_kid, 'ES256', p_public_jwk, 'current', p_envelope, now());
            current_kid := p_kid;
        ELSE
            INSERT INTO passport_signing_keys (kid, alg, public_jwk, state, envelope)
            VALUES (p_kid, 'ES256', p_public_jwk, 'next', p_envelope);
            needs_next := false;
        END IF;
        INSERT INTO install_audit_events (actor_kind, actor_id, action, target_kind, target_id, summary)
        VALUES ('system', 'koinon-gateway:passport-keys', 'passport.key.create', 'passport_signing_key', p_kid,
            jsonb_build_object('after', jsonb_build_object('kid', p_kid,
                'state', CASE WHEN v_cur IS NULL THEN 'current' ELSE 'next' END), 'koinon_version', v_version));
    END IF;
    RETURN NEXT;
END;
$$;
-- +goose StatementEnd

-- The rotate function is the gateway's only. The grants are in migrations.go (see the header); the default
-- privileges give the shared application role EXECUTE on each new function, so it loses it here too.
REVOKE EXECUTE ON FUNCTION passport_signing_key_rotate(text, jsonb, jsonb, text) FROM PUBLIC;
-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'koinon_app') THEN
        REVOKE EXECUTE ON FUNCTION passport_signing_key_rotate(text, jsonb, jsonb, text) FROM koinon_app;
    END IF;
END
$$;
-- +goose StatementEnd

ALTER TABLE passport_signing_keys DROP COLUMN purpose;
