-- SPDX-License-Identifier: Apache-2.0
--
-- The fetch hosts that a person declares for an agent (issue #1894, ADR 0091 amendment 2026-12-14).
--
-- agent_versions.fetch_hosts is the "fetchHosts" list of the version's config, as a column of its
-- own. The leak guard in koinon-gateway reads it for the agent's active version. The gateway's role
-- gets SELECT on this column, org_id and id only (migrations.go, gatewayGrants): it reads no other
-- part of a version, such as the instructions. Postgres computes the column from config, so the two
-- cannot differ.
--
-- org_settings.forbid_agent_fetch_hosts is the org setting that forbids per-agent fetch hosts. When
-- it is on, the guard ignores the hosts and an edit cannot propose them.
--
-- Expand only (ADR 0085): a generated column and a column with a default.

-- +goose Up

ALTER TABLE agent_versions
    ADD COLUMN fetch_hosts jsonb GENERATED ALWAYS AS (config -> 'fetchHosts') STORED;

ALTER TABLE org_settings
    ADD COLUMN forbid_agent_fetch_hosts boolean NOT NULL DEFAULT false;
