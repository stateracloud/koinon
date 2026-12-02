-- SPDX-License-Identifier: Apache-2.0

-- +goose Up

-- created_at is the start of the reconciler's lag bound for a revision (ADR 0132 decision 6, #1610): the
-- reconciler drops a copy that has not acked the revision LagBound after this time. It must not be earlier
-- than the commit by more than a margin, or the reconciler could drop a copy before the copy's own
-- freshness bound has run out. now() is the start of the transaction, before the publisher waits for the
-- publish lock; clock_timestamp() is the time of the insert, after the lock.
ALTER TABLE gateway_state_revisions ALTER COLUMN created_at SET DEFAULT clock_timestamp();

-- +goose Down

ALTER TABLE gateway_state_revisions ALTER COLUMN created_at SET DEFAULT now();
