-- SPDX-License-Identifier: Apache-2.0
--
-- The mint row of the agent passport names its scope and its tool (ADR 0073, amendment of 2026-12-10, P2.6;
-- amendment of 2026-12-14, D4; issue #2021). Both are clear claims of the passport, so the row holds no claim value
-- that the passport does not show to its receiver. A row of a passport with no tool has no tool. A row from before
-- this migration has neither: NULL means "not recorded", not "none".
--
-- Expand only (ADR 0085): two new columns that may be NULL.

-- +goose Up
ALTER TABLE passport_mints
    ADD COLUMN scope text CHECK (scope <> '' AND length(scope) <= 1024),
    ADD COLUMN tool  text CHECK (tool <> '' AND length(tool) <= 128);

-- +goose Down
ALTER TABLE passport_mints DROP COLUMN tool, DROP COLUMN scope;
