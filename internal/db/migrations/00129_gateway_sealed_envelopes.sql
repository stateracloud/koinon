-- SPDX-License-Identifier: Apache-2.0
--
-- The sealed credentials that the State names (ADR 0132 decision 6, #1610 slice 1d). A State revision names
-- a credential by (org_id, id, hash) and never holds it. koinon-reconciler seals the credential to the
-- active gateway key (envelope v2) and stores the envelope here; a gateway copy fetches it from koinon-api
-- (GatewayCredentialService.FetchCredentials), checks the hash, opens it and only then acknowledges the
-- revision. Envoy SDS and Istio do the same: the proxy asks for a secret by name and version.
--
-- gateway_sealed_envelopes: one row for each seal. The envelope, its hash and its key never change: a new
-- seal of the same credential is a new row with a new hash. A trigger refuses every change but unnamed_at,
-- the time at which retention first saw no stored revision naming the row. Only ciphertext is here: the value
-- of the credential is never stored, and only the gateway key opens an envelope.
--
-- gateway_state_revision_envelopes: which stored revision names which envelope. A row goes with its revision
-- (ON DELETE CASCADE), and the publisher writes the rows in the transaction that stores the revision, so
-- no stored revision names an envelope that does not exist. A copy may fetch only an envelope that a row of
-- this table names, or named within the retention grace below (koinon-api checks it).
--
-- Retention: an envelope stays while one of the kept revisions (100, see staterev.DefaultKeep) names it, and
-- 10 minutes after the last one is gone (the publisher's retention step sets unnamed_at, then deletes). In
-- those 10 minutes koinon-api still gives the envelope to a copy that names it: every row was named when it
-- was stored, so a set unnamed_at means a revision named it before.
--
-- gateway_recipient_key_in_use counts these rows too, so the key-admin Job never retires a key that a stored
-- envelope still names (ADR 0097 12.4). The trigger of the last statement keeps a stale koinon-reconciler
-- from storing an envelope for a key that is not active or retiring.
--
-- Expand only (ADR 0085): new tables, a new trigger, and a function that keeps its signature.

-- +goose Up

CREATE TABLE gateway_sealed_envelopes (
    org_id           uuid        NOT NULL REFERENCES orgs (id) ON DELETE CASCADE,
    -- The credential ID, for example forge-<agent UUID>. Not a secret.
    id               text        NOT NULL CHECK (char_length(id) BETWEEN 1 AND 128),
    -- "sha256:<hex>" of envelope.
    hash             text        NOT NULL CHECK (hash ~ '^sha256:[0-9a-f]{64}$'),
    -- What the credential is for. The kind decides which half of a gateway copy may fetch it.
    kind             text        NOT NULL CHECK (kind IN ('forge')),
    -- The key that the envelope is sealed to (the envelope names it too). The count of
    -- gateway_recipient_key_in_use reads this column.
    recipient_key_id text        NOT NULL CHECK (recipient_key_id ~ '^gk-[0-9a-f]{16}$'),
    envelope         bytea       NOT NULL CHECK (octet_length(envelope) BETWEEN 1 AND 65536),
    created_at       timestamptz NOT NULL DEFAULT now(),
    -- Set by retention when no stored revision names the row, cleared when one does again.
    unnamed_at       timestamptz,
    PRIMARY KEY (org_id, id, hash)
);

CREATE INDEX gateway_sealed_envelopes_key ON gateway_sealed_envelopes (recipient_key_id);
CREATE INDEX gateway_sealed_envelopes_unnamed ON gateway_sealed_envelopes (unnamed_at) WHERE unnamed_at IS NOT NULL;

CREATE TABLE gateway_state_revision_envelopes (
    revision bigint NOT NULL REFERENCES gateway_state_revisions (revision) ON DELETE CASCADE,
    org_id   uuid   NOT NULL,
    id       text   NOT NULL,
    hash     text   NOT NULL,
    PRIMARY KEY (revision, org_id, id, hash),
    FOREIGN KEY (org_id, id, hash) REFERENCES gateway_sealed_envelopes (org_id, id, hash) ON DELETE CASCADE
);

CREATE INDEX gateway_state_revision_envelopes_ref ON gateway_state_revision_envelopes (org_id, id, hash);

-- +goose StatementBegin
CREATE FUNCTION gateway_sealed_envelopes_guard() RETURNS trigger
    LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, public AS $$
BEGIN
    IF TG_OP = 'UPDATE' THEN
        IF NEW.org_id IS DISTINCT FROM OLD.org_id OR NEW.id IS DISTINCT FROM OLD.id
            OR NEW.hash IS DISTINCT FROM OLD.hash OR NEW.kind IS DISTINCT FROM OLD.kind
            OR NEW.recipient_key_id IS DISTINCT FROM OLD.recipient_key_id
            OR NEW.envelope IS DISTINCT FROM OLD.envelope OR NEW.created_at IS DISTINCT FROM OLD.created_at THEN
            RAISE EXCEPTION 'a sealed envelope never changes: a new seal is a new row (ADR 0132 decision 6)'
                USING ERRCODE = 'insufficient_privilege';
        END IF;
        RETURN NEW;
    END IF;
    -- INSERT: the envelope must be sealed to a key that is active or retiring, as an MCP credential must be.
    -- FOR SHARE: a concurrent retire waits for this write, or sees it.
    IF NOT EXISTS (
        SELECT 1 FROM gateway_recipient_keys
        WHERE key_id = NEW.recipient_key_id AND state IN ('active', 'retiring')
        FOR SHARE
    ) THEN
        RAISE EXCEPTION 'a sealed envelope must name an active or retiring gateway key (ADR 0097 12.4)'
            USING ERRCODE = 'check_violation';
    END IF;
    RETURN NEW;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER gateway_sealed_envelopes_guard BEFORE INSERT OR UPDATE ON gateway_sealed_envelopes
    FOR EACH ROW EXECUTE FUNCTION gateway_sealed_envelopes_guard();

-- The key-admin Job counts the credentials that still name a key before it retires the key. A stored
-- envelope names its key until retention deletes it.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION gateway_recipient_key_in_use(p_key_id text) RETURNS bigint
    LANGUAGE sql STABLE SECURITY DEFINER SET search_path = pg_catalog, public AS $$
    SELECT (SELECT count(*) FROM mcp_servers
            WHERE credential ->> 'fmt' = '2' AND credential ->> 'recipient_key_id' = p_key_id)
         + (SELECT count(*) FROM gateway_sealed_envelopes WHERE recipient_key_id = p_key_id)
$$;
-- +goose StatementEnd

REVOKE EXECUTE ON FUNCTION gateway_sealed_envelopes_guard() FROM PUBLIC;

-- +goose Down

DROP TABLE gateway_state_revision_envelopes;
DROP TABLE gateway_sealed_envelopes;
DROP FUNCTION gateway_sealed_envelopes_guard();
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION gateway_recipient_key_in_use(p_key_id text) RETURNS bigint
    LANGUAGE sql STABLE SECURITY DEFINER SET search_path = pg_catalog, public AS $$
    SELECT count(*) FROM mcp_servers
    WHERE credential ->> 'fmt' = '2' AND credential ->> 'recipient_key_id' = p_key_id
$$;
-- +goose StatementEnd
