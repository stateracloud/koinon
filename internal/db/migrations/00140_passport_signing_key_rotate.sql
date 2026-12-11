-- SPDX-License-Identifier: Apache-2.0
--
-- The rotation of the passport signing keys (ADR 0073, amendment of 2026-12-10, P1.6, P1.7, P1.10; ADR 0097,
-- amendment of 2026-12-10; issue #1845, slice 3 of #1746). Migration 00139 has the table, the store function of the
-- first key and the state trigger; this migration adds the rotate function, which koinon-gateway runs at each read of
-- the key table (every 10 s, P1.5).
--
-- Each step of a rotation, with database times (now()), so that no gateway clock decides:
--
--  - A `previous` key leaves the JWK set 960 s after it stopped signing (the longest passport lifetime, 900 s, plus
--    the clock skew, 60 s): it becomes `retired`, and the state trigger deletes its envelope.
--  - A `next` key sealed to a gateway key that is no longer the `active` one becomes `retired`: it never signed. A
--    gateway key rotation does not re-seal a passport key (P1.7; ADR 0131, amendment of 2026-12-10, item 3).
--  - The `next` key becomes `current`, and the `current` key becomes `previous`, when the next key has been in the
--    JWK set for 24 hours and the current key has signed for 30 days, or is sealed to a gateway key that is no
--    longer active. With no `current` key at all, the next key becomes current at once: it is already published,
--    and otherwise nothing could sign.
--  - With no `next` key, the function asks for one. The gateway makes a key pair, seals it to the active gateway
--    key, and calls the function again with it. The function adds it as `next` only if no next key is there yet.
--    When no key is `current` either (only `previous` keys, which never sign again, or no key), it adds the key as
--    `current`, and it signs at once (P1.8). The store function of 00139 refuses a key while any key is published.
--
-- The function lists pg_temp last in its search_path, as 00019 does.
--
-- The function locks the table as the store function does, so two gateway copies rotate one after the other: each
-- step happens once, and one key only becomes `next`. A unique index adds the same rule for every writer. Each step
-- writes one install audit event in the same transaction, with kids and never key material (P1.10):
-- `passport.key.create` (a new next key), `passport.key.rotate` (a new current key) and `passport.key.retire` (a key
-- left the JWK set).
--
-- The grants are in migrations.go, as for the store function (00139): only koinon_gateway may execute it.
--
-- Expand only (ADR 0085): a new function and a new index. An older binary does not call it.

-- +goose Up

-- One key only waits to sign (P1.7).
CREATE UNIQUE INDEX passport_signing_keys_one_next ON passport_signing_keys ((true)) WHERE state = 'next';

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

-- +goose Down

DROP FUNCTION passport_signing_key_rotate(text, jsonb, jsonb, text);
DROP INDEX passport_signing_keys_one_next;
