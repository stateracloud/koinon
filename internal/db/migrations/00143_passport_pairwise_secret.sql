-- SPDX-License-Identifier: Apache-2.0
--
-- The pairwise secret of the agent passport (ADR 0073, amendment of 2026-12-10, P4.4 to P4.8; issue #1846). The
-- token service in koinon-api derives the pairwise subject and claim IDs of a passport for an org's server from it:
-- base64url(HMAC-SHA256(secret, lengthPrefixed("koinon/passport/pairwise/v<version>", claim, audience, org, value))).
--
-- One row for the install. The secret is 32 random bytes in an envelope under the KEK, a platform column of the
-- sealed-column registry (ADR 0131): its binding names the org and the row `platform`, this table and the column.
-- The plaintext also holds the version, and koinon-api refuses an envelope whose version is not the row's.
--
-- koinon-api makes version 1 at the first mint. `koinon-api keys passport-pairwise-rotate` makes the next version
-- and writes one install audit event. keys forget clears the envelope and sets lost_at; the next mint then makes
-- the next version. keys rewrap and reencrypt seal it again and keep the value and the version. It goes with the
-- database in a backup and a restore, so the pairwise values stay the same after a restore.
--
-- Grants: the default privileges of the chart give koinon_app DML on it. koinon-gateway has no grant.
--
-- Expand only (ADR 0085): a new table.

-- +goose Up
CREATE TABLE passport_pairwise_secret (
    singleton  boolean     PRIMARY KEY DEFAULT true CHECK (singleton),
    version    integer     NOT NULL CHECK (version >= 1),
    secret     jsonb       CHECK (secret IS NULL OR jsonb_typeof(secret) = 'object'),
    lost_at    timestamptz,
    created_at timestamptz NOT NULL DEFAULT now(),
    rotated_at timestamptz
);

-- +goose Down
DROP TABLE passport_pairwise_secret;
