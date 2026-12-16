-- SPDX-License-Identifier: Apache-2.0
--
-- A mint row of a discovery passport names no agent (ADR 0073 amendment 2026-12-14, D5.2; issue #1747). The prober
-- of an org's MCP servers lists their tools with a passport of a fixed subject, which is no agent and no run. Such a
-- row has no agent_id and no run_id; every other row names its agent.
--
-- Expand only (ADR 0085): the column takes NULL, and a check keeps a run only on a row with an agent.

-- +goose Up
ALTER TABLE passport_mints ALTER COLUMN agent_id DROP NOT NULL;
ALTER TABLE passport_mints ADD CONSTRAINT passport_mints_run_has_agent CHECK (run_id IS NULL OR agent_id IS NOT NULL);

-- +goose Down
DELETE FROM passport_mints WHERE agent_id IS NULL;
ALTER TABLE passport_mints DROP CONSTRAINT passport_mints_run_has_agent;
ALTER TABLE passport_mints ALTER COLUMN agent_id SET NOT NULL;
