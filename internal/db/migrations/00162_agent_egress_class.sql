-- SPDX-License-Identifier: Apache-2.0
--
-- The class of an agent (ADR 0139 decision 6, issue #2004): listed or open.
--
-- The home mark says what the agent's present home has held. It is stored with the home, on the sandbox row,
-- so a restart, a restore from a checkpoint and a restore of the database keep it. Only a new, empty home (a
-- new home_generation) starts a new mark. NULL means Koinon cannot tell, which gives listed: so does every
-- row from before this migration, until its agent gets a new, empty home.
--
-- - private_data_held: the present home has held private data.
-- - private_data_generation: the home generation that a false private_data_held is true for.
-- - private_data_next: the home that is being made has had a source rendered into it. RecordAgentSandbox
--   moves it to private_data_held when it records a new generation.
--
-- egress_class_strict is the choice of an org admin to make the agent listed. It is audited.
--
-- Nothing reads the class for a route or a policy yet: a later slice of #1998 does. Expand only (ADR 0085).

-- +goose Up
ALTER TABLE agent_sandboxes
    ADD COLUMN private_data_held boolean,
    ADD COLUMN private_data_generation text CHECK (private_data_generation <> ''),
    ADD COLUMN private_data_next boolean;

ALTER TABLE agents ADD COLUMN egress_class_strict boolean NOT NULL DEFAULT false;

-- +goose Down
ALTER TABLE agents DROP COLUMN egress_class_strict;

ALTER TABLE agent_sandboxes
    DROP COLUMN private_data_next,
    DROP COLUMN private_data_generation,
    DROP COLUMN private_data_held;
