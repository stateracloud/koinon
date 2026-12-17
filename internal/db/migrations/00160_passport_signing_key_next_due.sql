-- SPDX-License-Identifier: Apache-2.0
--
-- The earliest time at which the next signing key of a purpose and an algorithm becomes current (issue #1964; ADR
-- 0073 P1.7; ADR 0096, amendment of 2026-12-17 for #1964). koinon-api shows it on the OAuth clients page, so that an
-- admin uploads the next RSA client-assertion key to the authorization server before it signs.
--
-- It is the rule of passport_signing_key_rotate (migration 00155), as a time:
--  - no key is current: the next key becomes current at the next rotation, so the time is when it was made;
--  - the current key is sealed to a gateway key that is not the active one: 24 hours after the next key was made;
--  - else the later of 24 hours after the next key was made and 30 days after the current key became current.
-- A next key sealed to a gateway key that is not the active one never becomes current: the rotation replaces it, and
-- the function gives NULL, as for no next key. The key that a rotation actually makes current is the next key at the
-- first rotation at or after this time: the gateway rotates on its own interval.
--
-- SECURITY DEFINER: the rule reads which gateway key each envelope is sealed to, a column that koinon_app may not
-- read (ADR 0073 P1.3). The function gives a time only, never a column of the envelope.
-- +goose Up
-- +goose StatementBegin
CREATE FUNCTION passport_signing_key_next_due(p_purpose text, p_alg text) RETURNS timestamptz
    LANGUAGE sql STABLE SECURITY DEFINER SET search_path = pg_catalog, public, pg_temp AS $$
    SELECT CASE
        WHEN c.kid IS NULL THEN n.created_at
        WHEN a.key_id IS NOT NULL AND c.envelope ->> 'recipient_key_id' IS DISTINCT FROM a.key_id
            THEN n.created_at + interval '24 hours'
        ELSE greatest(n.created_at + interval '24 hours', c.current_at + interval '30 days')
    END
    FROM passport_signing_keys n
    LEFT JOIN passport_signing_keys c ON c.purpose = n.purpose AND c.alg = n.alg AND c.state = 'current'
    LEFT JOIN gateway_recipient_keys a ON a.state = 'active'
    WHERE n.purpose = p_purpose AND n.alg = p_alg AND n.state = 'next'
        AND (a.key_id IS NULL OR n.envelope ->> 'recipient_key_id' = a.key_id)
$$;
-- +goose StatementEnd

-- koinon_app gets EXECUTE in migrations.go (grantAppPassportKeys), on every migrate.
REVOKE EXECUTE ON FUNCTION passport_signing_key_next_due(text, text) FROM PUBLIC;

-- +goose Down
DROP FUNCTION passport_signing_key_next_due(text, text);
