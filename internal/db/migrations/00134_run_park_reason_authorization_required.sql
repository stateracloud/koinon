-- SPDX-License-Identifier: Apache-2.0
--
-- The park reason `authorization_required`: a run waits for an MCP sign-in that is missing or no longer
-- works (ADR 0096, amendment of 2026-12-09, A3; issue #1796). The value is alone in this migration because
-- Postgres does not let a transaction use an enum value that the same transaction added. No code parks a
-- run with it yet (slice 5 of the amendment).

-- +goose Up

-- Expand only (ADR 0085): old binaries never write the value.
ALTER TYPE run_park_reason ADD VALUE 'authorization_required';
