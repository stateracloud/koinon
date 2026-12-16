-- SPDX-License-Identifier: Apache-2.0
--
-- The hold of a trigger whose run parked on an MCP sign-in (ADR 0096, amendment of 2026-12-09, A3.2; issue #1802).
-- A hold row names the org, the agent, the trigger (triggers.UUID of the agent and the trigger ID), the server whose
-- sign-in the run waits for, when the hold began, and the number of due times it skipped. The fire of a held trigger
-- adds one to the count inside the dedupe claim of its due time (services.CreateTriggeredTask) and creates no task.
-- A sign-in, the delete of the server, and the other releases of A3.3 delete the row.

-- +goose Up

CREATE TABLE trigger_sign_in_holds (
    org_id        uuid        NOT NULL REFERENCES orgs (id) ON DELETE CASCADE,
    trigger_id    uuid        NOT NULL,
    agent_id      uuid        NOT NULL,
    mcp_server_id uuid        NOT NULL,
    held_at       timestamptz NOT NULL DEFAULT now(),
    skipped       integer     NOT NULL DEFAULT 0 CHECK (skipped >= 0),
    PRIMARY KEY (org_id, trigger_id),
    FOREIGN KEY (org_id, agent_id) REFERENCES agents (org_id, id) ON DELETE CASCADE,
    -- The delete of the server releases its holds with an audit event first (mcpservers.Delete); the cascade is
    -- the backstop.
    FOREIGN KEY (org_id, mcp_server_id) REFERENCES mcp_servers (org_id, id) ON DELETE CASCADE
);

CREATE INDEX trigger_sign_in_holds_server ON trigger_sign_in_holds (org_id, mcp_server_id);

-- +goose Down

DROP TABLE trigger_sign_in_holds;
