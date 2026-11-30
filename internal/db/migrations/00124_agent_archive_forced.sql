-- SPDX-License-Identifier: Apache-2.0
--
-- A platform admin can archive an agent without its final home backup (issue #1568). With retention
-- delete the archive of an agent waits for a final home checkpoint, and a failed backup keeps it
-- waiting. This column is the explicit, one-shot force: the reconciler reads it and goes on without
-- the backup. The time of the request is the record; the action is audited when it is made.

-- +goose Up
ALTER TABLE agents ADD COLUMN archive_forced_at timestamptz;
ALTER TABLE agents ADD CONSTRAINT agents_archive_forced
    CHECK (archive_forced_at IS NULL OR archived_at IS NOT NULL);

-- +goose Down
ALTER TABLE agents DROP CONSTRAINT agents_archive_forced;
ALTER TABLE agents DROP COLUMN archive_forced_at;
