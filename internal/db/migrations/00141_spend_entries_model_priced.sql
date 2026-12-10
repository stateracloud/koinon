-- SPDX-License-Identifier: Apache-2.0
--
-- The latest earlier request of a model name that a matched price priced (ADR 0056, amendment of
-- 2026-12-10; issue #1755). The ledger reads it when the model of a usage record is deleted: its
-- provider, if that still exists, or else its price_ref names the price of the request. The lookup is
-- GetEarlierPricedSpend: one org, one model name, a 30-day window, newest first, LIMIT 1. Without this
-- index it scans spend_entries for a name that no matched price priced in the window.
--
-- Partial: only the entries whose price_ref names an org, platform or default entry. The fallback price
-- and an unpriced entry name no matched price, and the query skips them with the same predicate.
--
-- Expand only (ADR 0085): a new index. Building it reads spend_entries once, under a SHARE lock: writes
-- to the ledger wait for it, reads do not.

-- +goose Up

CREATE INDEX spend_entries_model_priced ON spend_entries (org_id, model, occurred_at DESC)
    WHERE price_ref IS NOT NULL AND price_ref NOT LIKE 'fallback@%';

-- +goose Down

DROP INDEX spend_entries_model_priced;
