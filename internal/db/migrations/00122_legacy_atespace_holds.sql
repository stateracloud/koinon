-- SPDX-License-Identifier: Apache-2.0
--
-- The hold of a legacy atespace (issue #1563, ADR 0128 decision 6). The reconciler deletes the atespace of the
-- form from before issue #1548 (kw-<16 hex>) only after a hold period. The hold counts from the first time this
-- install saw the atespace with no sandbox row and no org_workspaces row that names it. The time is here, not in
-- the memory of the lead, so a new leader or a restart neither starts the hold again nor skips it.
--
--   * org_id: the org of the legacy atespace (each org had one, named from its ID).
--   * workspace: the legacy atespace name, for an operator who reads the table.
--   * empty_since: when the clean-up first saw no row that names the atespace (the reconciler's clock). A row
--     that names it again removes the record, so the hold starts again when that row leaves.
--   * recorded_at: the same moment on the database clock. The check for runs made before the hold compares it with
--     runs.created_at, so both times come from one clock.
--
-- Growth: at most one row per org. A row stays after the atespace is gone; it is a few bytes.
--
-- Expand only (ADR 0085): a new table.

-- +goose Up

CREATE TABLE legacy_atespace_holds (
    org_id      uuid        PRIMARY KEY REFERENCES orgs (id),
    workspace   text        NOT NULL CHECK (length(workspace) BETWEEN 1 AND 253),
    empty_since timestamptz NOT NULL,
    recorded_at timestamptz NOT NULL DEFAULT now()
);
