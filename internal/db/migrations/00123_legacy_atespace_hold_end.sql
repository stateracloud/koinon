-- SPDX-License-Identifier: Apache-2.0
--
-- The database ends the hold of a legacy atespace (issue #1563, ADR 0128 decision 6). A hold that a row interrupted
-- must not survive: when a row stops or starts to name the legacy atespace of an org, the next time no row names it
-- starts a new full hold. The reconciler also ends the hold when it sees such a row, but that write can fail, and a
-- row can name the atespace and leave again between two visits, or while no lead runs. These triggers delete the
-- hold record in the transaction that changes the row, so no lost write and no missed visit keeps an old start, and
-- the writes of an older release are covered too.
--
-- The rows that name an atespace are the ones that LegacyAtespaceNamed reads: agent_sandboxes and org_workspaces.
-- A trigger fires only when the row is inserted or deleted, or when its org_id or workspace changes, and only when
-- the old or the new name has the legacy form ("kw-" and 16 hex characters, execution.WorkspaceName). The WHEN
-- condition is checked without a function call, so a row of the install form (issue #1548) and an update of other
-- columns (state, snapshot times) cost only that check. The delete is by the primary key of a table with at most
-- one row per org. It deletes the hold of the old and the new org of the row: a hold that ends with no need only
-- starts again, which is the safe way.
--
-- Expand only (ADR 0085): a new function and new triggers.

-- +goose Up

-- +goose StatementBegin
CREATE FUNCTION end_legacy_atespace_hold() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP IN ('UPDATE', 'DELETE') THEN
        DELETE FROM legacy_atespace_holds WHERE org_id = OLD.org_id;
    END IF;
    IF TG_OP IN ('INSERT', 'UPDATE') THEN
        DELETE FROM legacy_atespace_holds WHERE org_id = NEW.org_id;
    END IF;
    RETURN NULL;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER agent_sandboxes_legacy_hold_insert AFTER INSERT ON agent_sandboxes
    FOR EACH ROW WHEN (NEW.workspace ~ '^kw-[0-9a-f]{16}$')
    EXECUTE FUNCTION end_legacy_atespace_hold();
CREATE TRIGGER agent_sandboxes_legacy_hold_update AFTER UPDATE OF org_id, workspace ON agent_sandboxes
    FOR EACH ROW WHEN ((OLD.org_id, OLD.workspace) IS DISTINCT FROM (NEW.org_id, NEW.workspace)
        AND (OLD.workspace ~ '^kw-[0-9a-f]{16}$' OR NEW.workspace ~ '^kw-[0-9a-f]{16}$'))
    EXECUTE FUNCTION end_legacy_atespace_hold();
CREATE TRIGGER agent_sandboxes_legacy_hold_delete AFTER DELETE ON agent_sandboxes
    FOR EACH ROW WHEN (OLD.workspace ~ '^kw-[0-9a-f]{16}$')
    EXECUTE FUNCTION end_legacy_atespace_hold();

CREATE TRIGGER org_workspaces_legacy_hold_insert AFTER INSERT ON org_workspaces
    FOR EACH ROW WHEN (NEW.workspace ~ '^kw-[0-9a-f]{16}$')
    EXECUTE FUNCTION end_legacy_atespace_hold();
CREATE TRIGGER org_workspaces_legacy_hold_update AFTER UPDATE OF org_id, workspace ON org_workspaces
    FOR EACH ROW WHEN ((OLD.org_id, OLD.workspace) IS DISTINCT FROM (NEW.org_id, NEW.workspace)
        AND (OLD.workspace ~ '^kw-[0-9a-f]{16}$' OR NEW.workspace ~ '^kw-[0-9a-f]{16}$'))
    EXECUTE FUNCTION end_legacy_atespace_hold();
CREATE TRIGGER org_workspaces_legacy_hold_delete AFTER DELETE ON org_workspaces
    FOR EACH ROW WHEN (OLD.workspace ~ '^kw-[0-9a-f]{16}$')
    EXECUTE FUNCTION end_legacy_atespace_hold();
