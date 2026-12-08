-- SPDX-License-Identifier: Apache-2.0
--
-- The spend ledger keeps no gateway cost (issue 1668, ADR 0132, the item for ADR 0056 decision 5).
-- koinon-gateway sends no cost of its own, so spend_entries.gateway_cost_usd stayed NULL for every
-- request it served, and the 1% comparison with Koinon's cost could never flag one. Koinon's price
-- is the only cost. The column goes with the comparison.
--
-- Contract: allowed while there is no schema promise (ADR 0099). The values that the previous gateway
-- driver wrote are dropped with the column. A release that still writes the column cannot use this
-- schema, so the migration declares itself the oldest reader (ADR 0085, item 8): such a release stays
-- not Ready instead of failing at every ledger write.

-- +goose Up

ALTER TABLE spend_entries DROP COLUMN gateway_cost_usd;

UPDATE schema_compat SET min_reader_version = 131;

-- +goose Down

ALTER TABLE spend_entries ADD COLUMN gateway_cost_usd numeric(24, 12) CHECK (gateway_cost_usd >= 0);

-- The declaration of 00046, which no later migration raised before this one.
UPDATE schema_compat SET min_reader_version = 44;
