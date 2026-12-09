-- SPDX-License-Identifier: Apache-2.0
--
-- A gateway key per run (ADR 0073 decision 7, #1737). koinon-reconciler, the only writer, issues a key for
-- each run that is starting or running, and for a parked run until it has been parked for the org's idle
-- timeout. The key is in the gateway State with its run ID, and the State binds the agent's actor to the run
-- that is executing. koinon-gateway charges each request of the actor to that run's key, and the usage record
-- names the run, so the ledger attributes the request to it exactly. A key is revoked (revoked_at) when its
-- run ends or parks past the idle timeout: the next State leaves it out. A resumed run gets a new key. Only the
-- key's ID and the hash of its material are here: the material is never stored, because the sandbox holds
-- only the actor token placeholder (ADR 0120).
--
-- gateway_agent_forge.run_id: the run that the State revision of the row binds the agent's actor to. A run
-- starts its harness only when the served row names it (agentd waitForge), so its first request already uses
-- its own key.
--
-- Expand only (ADR 0085, ADR 0099): a new table and a new nullable column. An older binary ignores both, so
-- this migration does not raise the reader version in schema_compat.

-- +goose Up

CREATE TABLE run_gateway_keys (
    org_id     uuid        NOT NULL,
    -- The gateway key ID (gateway.Key.ID), unique like every key ID.
    key_id     text        NOT NULL CHECK (key_id ~ '^[a-z0-9][a-z0-9-]{0,62}$'),
    agent_id   uuid        NOT NULL,
    run_id     uuid        NOT NULL,
    -- "sha256:<hex>" of the key material. The material itself is not kept anywhere.
    key_hash   text        NOT NULL CHECK (key_hash ~ '^sha256:[0-9a-f]{64}$'),
    -- Both times are on koinon-reconciler's clock, the one that measures a park against the idle timeout.
    issued_at  timestamptz NOT NULL,
    revoked_at timestamptz,
    PRIMARY KEY (org_id, key_id),
    FOREIGN KEY (org_id, agent_id) REFERENCES agents (org_id, id) ON DELETE CASCADE,
    FOREIGN KEY (org_id, run_id) REFERENCES runs (org_id, id) ON DELETE CASCADE
);

-- At most one live key per run.
CREATE UNIQUE INDEX run_gateway_keys_live ON run_gateway_keys (org_id, run_id) WHERE revoked_at IS NULL;
CREATE INDEX run_gateway_keys_agent_live ON run_gateway_keys (org_id, agent_id) WHERE revoked_at IS NULL;

-- A run is never deleted on its own today; should one be, the row keeps its revision and names no run, so
-- the run's wait goes on until the next pass writes the row again.
ALTER TABLE gateway_agent_forge ADD COLUMN run_id uuid,
    ADD FOREIGN KEY (org_id, run_id) REFERENCES runs (org_id, id) ON DELETE SET NULL (run_id);

-- +goose Down

ALTER TABLE gateway_agent_forge DROP COLUMN run_id;
DROP TABLE run_gateway_keys;
