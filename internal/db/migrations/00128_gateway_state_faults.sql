-- SPDX-License-Identifier: Apache-2.0

-- +goose Up

-- The newest credential fault list of each gateway copy and half (ADR 0132 decision 6, #1610 slice 1c). A
-- copy lists each credential that it could not use, with the ID, the hash and a fixed reason, in the ack
-- that it sends with Report. The row holds the newest list, so a list that is empty clears the faults. The
-- list never holds a credential value, only IDs, hashes and reasons.
CREATE TABLE gateway_state_faults (
    copy_id    text        NOT NULL CHECK (char_length(copy_id) BETWEEN 1 AND 253),
    half       text        NOT NULL CHECK (half IN ('model', 'mcp')),
    -- The copy counts up one number for each change of the list. A Report that arrives late (it went to
    -- another koinon-api replica) never overwrites a newer list: the store takes a list only when its
    -- generation is higher than the stored one.
    generation bigint      NOT NULL CHECK (generation >= 0),
    -- The State revision that the copy served when it made the list.
    revision   bigint      NOT NULL CHECK (revision >= 0),
    -- A JSON array of {credential_id, hash, reason}. At most 256 entries (the server checks).
    faults     jsonb       NOT NULL DEFAULT '[]'::jsonb,
    updated_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (copy_id, half)
);

-- Whether the copy serves the model half. A copy that runs without --model-path never acks it, so the
-- reconciler must not wait for its model ack. A copy that serves both halves acks each half apart, and a
-- failing half no longer hides behind the ack of the other.
ALTER TABLE gateway_state_copies ADD COLUMN serves_model boolean NOT NULL DEFAULT true;

-- +goose Down

ALTER TABLE gateway_state_copies DROP COLUMN serves_model;
DROP TABLE gateway_state_faults;
