-- SPDX-License-Identifier: Apache-2.0
--
-- The OpenAI Responses API becomes a model format (ADR 0069, amendment of 2026-12-10, #1767).
--
-- models.format gets the value 'responses'. internal/modelformat is the one table of formats; the
-- CHECK lists the same values. No row changes here: koinon-api's startup re-derivation moves the
-- models that are not overridden when the table's defaults change.

-- +goose Up

ALTER TABLE models
    DROP CONSTRAINT models_format_check,
    ADD CONSTRAINT models_format_check CHECK (format IN ('openai', 'anthropic', 'responses'));
