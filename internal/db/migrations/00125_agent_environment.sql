-- SPDX-License-Identifier: Apache-2.0
--
-- The agent environment spec (ADR 0129, issue #616): the host patterns, tools, environment variables and
-- setup steps of one agent, as server-side rows. The rows are the authority: the agent home never holds
-- policy. One row is one entry. An operator writes an entry (source 'operator', state 'active'); an agent
-- asks for one with the environment_request tool (source 'request'), and the Koinon API decides: 'active'
-- (auto), 'pending' (ask: a human decides) or 'denied'. The reconciler turns the active host patterns into
-- gateway routes, and agentd replays the active entries on a new or restored sandbox.
--
--   * kind: network (value {"host": "*.example.org", "methods": ["POST"]}), tool ({"name", "version"}),
--     env_var ({"name", "value"}, never a secret) or setup_step ({"command"}). A registry preset is stored
--     as its network hosts, one row each.
--   * state: pending, active, denied or revoked. Rows are never deleted: the history is the audit trail.
--   * scope 'agent' keeps the entry until it is revoked or expires; 'task' ties it to one task.
--   * decision_reason: the fixed reason code of the policy (agentenv.Reason), or a human note.
--
-- agents.environment_level is the package access level of ADR 0113 (decision 4): off, default, custom or
-- unrestricted. It is the ceiling of what the agent may request without a human.
--
-- Expand only (ADR 0085): a new table and a new column with a default.

-- +goose Up
ALTER TABLE agents
    ADD COLUMN environment_level text NOT NULL DEFAULT 'default'
        CHECK (environment_level IN ('off', 'default', 'custom', 'unrestricted'));

CREATE TABLE agent_environment_entries (
    org_id          uuid        NOT NULL REFERENCES orgs (id),
    id              uuid        NOT NULL DEFAULT uuidv7(),
    agent_id        uuid        NOT NULL,
    kind            text        NOT NULL CHECK (kind IN ('network', 'tool', 'env_var', 'setup_step')),
    source          text        NOT NULL CHECK (source IN ('operator', 'request')),
    state           text        NOT NULL CHECK (state IN ('pending', 'active', 'denied', 'revoked')),
    value           jsonb       NOT NULL CHECK (jsonb_typeof(value) = 'object' AND pg_column_size(value) <= 8192),
    purpose         text        NOT NULL DEFAULT '' CHECK (length(purpose) <= 1000),
    scope           text        NOT NULL DEFAULT 'agent' CHECK (scope IN ('agent', 'task')),
    task_id         uuid,
    expires_at      timestamptz,
    -- The approval request of an ask decision (ADR 0129 decision 5): the human decides it in the usual
    -- approval flow, with its scope (once, task, agent) and expiry. NULL for an entry that needed none.
    approval_id     uuid,
    decision_reason text        NOT NULL DEFAULT '' CHECK (length(decision_reason) <= 300),
    -- The human who decided or revoked; NULL for an automatic decision.
    decided_by      uuid        REFERENCES users (id),
    created_by      uuid        REFERENCES users (id),
    created_at      timestamptz NOT NULL DEFAULT now(),
    updated_at      timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (org_id, id),
    FOREIGN KEY (org_id, agent_id) REFERENCES agents (org_id, id),
    FOREIGN KEY (org_id, task_id) REFERENCES tasks (org_id, id),
    FOREIGN KEY (org_id, approval_id) REFERENCES approval_requests (org_id, id),
    CHECK ((scope = 'task') = (task_id IS NOT NULL))
);

-- The reconciler's read (active entries of an org) and the agent page's list.
CREATE INDEX agent_environment_entries_agent ON agent_environment_entries (org_id, agent_id, created_at, id);
CREATE INDEX agent_environment_entries_live ON agent_environment_entries (org_id, agent_id)
    WHERE state IN ('active', 'pending');

CREATE TRIGGER agent_environment_entries_set_updated_at BEFORE UPDATE ON agent_environment_entries
    FOR EACH ROW EXECUTE FUNCTION set_updated_at();

-- +goose Down
DROP TABLE agent_environment_entries;
ALTER TABLE agents DROP COLUMN environment_level;
