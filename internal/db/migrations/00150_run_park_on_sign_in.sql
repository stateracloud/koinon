-- SPDX-License-Identifier: Apache-2.0
--
-- A run parks on an MCP sign-in that cannot be used (ADR 0096, amendment of 2026-12-09, A3.1; issue #1801).
--
--  - runs.park_mcp_server_id: the server whose sign-in the run waits for, with park reason
--    `authorization_required` only. The delete of the server sets it NULL (the park of the run is resolved by
--    the delete, see runpark.ResolveServer).
--  - The check before the sandbox parks a run that is still `starting`: the transition starting -> parked joins
--    the list of runs_check_transition (ADR 0030; the marker is in ADR 0096, amendment for #1801).

-- +goose Up

ALTER TABLE runs ADD COLUMN park_mcp_server_id uuid;
ALTER TABLE runs ADD CONSTRAINT runs_park_mcp_server
    FOREIGN KEY (org_id, park_mcp_server_id) REFERENCES mcp_servers (org_id, id) ON DELETE SET NULL (park_mcp_server_id);
ALTER TABLE runs ADD CONSTRAINT runs_park_mcp_server_reason
    CHECK (park_mcp_server_id IS NULL OR park_reason = 'authorization_required');
CREATE INDEX runs_parked_on_mcp_server ON runs (org_id, park_mcp_server_id)
    WHERE state = 'parked' AND park_mcp_server_id IS NOT NULL;

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION runs_check_transition() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'INSERT' THEN
        IF NEW.state <> 'queued' THEN
            RAISE EXCEPTION 'run % must be created queued, not %', NEW.id, NEW.state
                USING ERRCODE = 'check_violation';
        END IF;
        RETURN NEW;
    END IF;

    IF NEW.epoch < OLD.epoch THEN
        RAISE EXCEPTION 'run % epoch must not decrease (% -> %)', OLD.id, OLD.epoch, NEW.epoch
            USING ERRCODE = 'check_violation';
    END IF;

    IF NEW.state = OLD.state OR (OLD.state, NEW.state) IN (
        ('queued',   'starting'),
        ('queued',   'canceled'),
        -- The sandbox was not ready in time: the run waits in the queue (ADR 0066).
        ('starting', 'queued'),
        ('starting', 'running'),
        ('starting', 'failed'),
        ('starting', 'canceled'),
        -- The check before the sandbox found an MCP sign-in that cannot be used (ADR 0096 A3.1).
        ('starting', 'parked'),
        ('running',  'parked'),
        ('running',  'succeeded'),
        ('running',  'failed'),
        ('running',  'canceled'),
        ('parked',   'starting'),
        ('parked',   'canceled'))
    THEN
        RETURN NEW;
    END IF;

    RAISE EXCEPTION 'illegal run state transition % -> % (run %)', OLD.state, NEW.state, OLD.id
        USING ERRCODE = 'check_violation';
END;
$$;
-- +goose StatementEnd

-- +goose Down

-- A run parked from starting keeps its state: parked -> starting and parked -> canceled stay legal.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION runs_check_transition() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'INSERT' THEN
        IF NEW.state <> 'queued' THEN
            RAISE EXCEPTION 'run % must be created queued, not %', NEW.id, NEW.state
                USING ERRCODE = 'check_violation';
        END IF;
        RETURN NEW;
    END IF;

    IF NEW.epoch < OLD.epoch THEN
        RAISE EXCEPTION 'run % epoch must not decrease (% -> %)', OLD.id, OLD.epoch, NEW.epoch
            USING ERRCODE = 'check_violation';
    END IF;

    IF NEW.state = OLD.state OR (OLD.state, NEW.state) IN (
        ('queued',   'starting'),
        ('queued',   'canceled'),
        -- The sandbox was not ready in time: the run waits in the queue (ADR 0066).
        ('starting', 'queued'),
        ('starting', 'running'),
        ('starting', 'failed'),
        ('starting', 'canceled'),
        ('running',  'parked'),
        ('running',  'succeeded'),
        ('running',  'failed'),
        ('running',  'canceled'),
        ('parked',   'starting'),
        ('parked',   'canceled'))
    THEN
        RETURN NEW;
    END IF;

    RAISE EXCEPTION 'illegal run state transition % -> % (run %)', OLD.state, NEW.state, OLD.id
        USING ERRCODE = 'check_violation';
END;
$$;
-- +goose StatementEnd
DROP INDEX runs_parked_on_mcp_server;
ALTER TABLE runs DROP CONSTRAINT runs_park_mcp_server_reason;
ALTER TABLE runs DROP CONSTRAINT runs_park_mcp_server;
ALTER TABLE runs DROP COLUMN park_mcp_server_id;
