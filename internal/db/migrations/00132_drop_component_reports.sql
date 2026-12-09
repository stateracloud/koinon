-- SPDX-License-Identifier: Apache-2.0
--
-- Drop component_reports (ADR 0097, amendment 2026-12-08; #1151 slice 5). Migration 00102 added the table for the
-- format gate: each process wrote the stored formats that it reads. The format gate and its reporters are deleted,
-- so no component of this release writes or reads the table, and koinon-gateway has no grant on it.
--
-- A contract step. The marker hack/migrate-patch-line is none (ADR 0099), so a drop is allowed. A release from
-- before this migration still writes the table, so it cannot use this schema. This migration sets
-- min_reader_version to its own version (ADR 0085, item 8): koinon-api, koinon-agentd and koinon-reconciler of
-- such a release stay not Ready on this schema. The upgrade is stop, migrate, start (ADR 0085 decision 5).

-- +goose Up

DROP TABLE component_reports;

UPDATE schema_compat SET min_reader_version = 132;

-- +goose Down

-- The table comes back empty, as 00102 created it. The rows do not come back: they were reports that each process
-- refreshed on a timer, and no process of this release writes them. The Down leaves min_reader_version as it is.

CREATE TABLE component_reports (
    component   text        NOT NULL CHECK (component ~ '^[a-z][a-z0-9-]{0,31}$'),
    instance    text        NOT NULL CHECK (instance <> '' AND length(instance) <= 253),
    reads       text[]      NOT NULL DEFAULT '{}',
    reported_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (component, instance)
);
