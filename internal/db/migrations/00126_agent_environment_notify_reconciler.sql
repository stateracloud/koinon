-- SPDX-License-Identifier: Apache-2.0
--
-- Wake the reconciler when an agent environment entry changes (ADR 0129, #616). A granted host must reach the
-- gateway route and the sandbox's egress listener live. Without a wake the reconciler saw a new or revoked entry
-- only at its next resync (30 s), and Substrate's egress policy cache (10 s) came on top of that. It is a trigger,
-- like the MCP servers trigger (00059), so every writer wakes it: the API, the agent's environment_request and an
-- approval decision.
--
-- Only the columns that the reconciler reads for routes and gateway access wake it (state, value, expires_at).
-- Expand only (ADR 0085): a trigger and a function; an N-1 binary is unaffected by an extra NOTIFY.

-- +goose Up

-- +goose StatementBegin
CREATE FUNCTION notify_reconciler_agent_environment() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    PERFORM pg_notify('koinon_reconcile', NEW.org_id::text);
    RETURN NULL;
END;
$$;
-- +goose StatementEnd

-- Rows are never deleted (00125), so INSERT and UPDATE are enough.
CREATE TRIGGER agent_environment_entries_notify_reconciler
    AFTER INSERT OR UPDATE OF state, value, expires_at ON agent_environment_entries
    FOR EACH ROW EXECUTE FUNCTION notify_reconciler_agent_environment();

-- +goose Down
DROP TRIGGER agent_environment_entries_notify_reconciler ON agent_environment_entries;
DROP FUNCTION notify_reconciler_agent_environment();
