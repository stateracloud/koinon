-- SPDX-License-Identifier: Apache-2.0
--
-- Registry connections of an org (ADR 0139 decision 9, issue #2005): a private package registry, such as
-- Artifactory, at one host and port. The record names the path prefixes, the package formats, the download hosts
-- (for example the cloud storage that a registry redirects to), the Go hosts (GOPRIVATE) and the placeholder names
-- that projects use. The login is sealed to the gateway key when an admin enters it (envelope v2, ADR 0097
-- decision 12): koinon-api seals it with the public key alone and stores only the envelope. Only a gateway copy can
-- open it. login_user is the user name of a basic login and is not secret; the password or token is in the
-- envelope.
--
-- The login column is a GatewayOnly column of the sealed-column registry (ADR 0131): the key-check trigger
-- (gateway_sealed_columns_key_check, migration 00135) refuses an envelope that is not v2 sealed to an `active` or
-- `retiring` gateway key, gateway_recipient_key_in_use counts it, and the re-seal Job of a gateway key rotation
-- moves it (its grant is in migrations.go). The shared application role reads the envelope, because the reconciler
-- puts it in the gateway State (staterev, kind `registry`), as it does with the other sealed credentials of the
-- State. The envelope is ciphertext that only the gateway key opens.
--
-- agent_registry_connections is the grant: an agent gets a connection only by a row here. Both tables are keyed by
-- the org, so a connection of another org can never be granted.
--
-- Nothing uses a connection for a request yet: slice 5 of #1998 adds the login to requests.
--
-- Expand only (ADR 0085): new tables, a new trigger, a wider check of gateway_sealed_envelopes.kind, and a function
-- that keeps its signature (gateway_recipient_key_in_use).

-- +goose Up

CREATE TABLE registry_connections (
    org_id          uuid        NOT NULL REFERENCES orgs (id) ON DELETE CASCADE,
    id              uuid        NOT NULL,
    name            text        NOT NULL CHECK (length(name) BETWEEN 1 AND 64),
    host            text        NOT NULL CHECK (host ~ '^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)+$'
                                                AND length(host) <= 253),
    port            integer     NOT NULL DEFAULT 443 CHECK (port BETWEEN 1 AND 65535),
    path_prefixes   text[]      NOT NULL DEFAULT '{}' CHECK (cardinality(path_prefixes) <= 32),
    formats         text[]      NOT NULL DEFAULT '{}' CHECK (cardinality(formats) <= 16),
    download_hosts  text[]      NOT NULL DEFAULT '{}' CHECK (cardinality(download_hosts) <= 32),
    go_hosts        text[]      NOT NULL DEFAULT '{}' CHECK (cardinality(go_hosts) <= 32),
    placeholders    text[]      NOT NULL DEFAULT '{}' CHECK (cardinality(placeholders) <= 32),
    login_scheme    text        NOT NULL CHECK (login_scheme IN ('basic', 'bearer')),
    login_user      text        NOT NULL DEFAULT '' CHECK (length(login_user) <= 256),
    login           jsonb       NOT NULL CHECK (jsonb_typeof(login) = 'object' AND octet_length(login::text) <= 65536),
    created_by      uuid        REFERENCES users (id) ON DELETE SET NULL,
    created_at      timestamptz NOT NULL DEFAULT now(),
    updated_at      timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (org_id, id),
    CONSTRAINT registry_connections_org_host_port UNIQUE (org_id, host, port),
    CONSTRAINT registry_connections_basic_user CHECK ((login_scheme = 'basic') = (login_user <> ''))
);

CREATE TRIGGER registry_connections_set_updated_at BEFORE UPDATE ON registry_connections
    FOR EACH ROW EXECUTE FUNCTION set_updated_at();

CREATE TRIGGER registry_connections_key_check BEFORE INSERT OR UPDATE OF login ON registry_connections
    FOR EACH ROW EXECUTE FUNCTION gateway_sealed_columns_key_check('login');

CREATE TRIGGER registry_connections_notify_reconciler
    AFTER INSERT OR DELETE OR UPDATE ON registry_connections
    FOR EACH ROW EXECUTE FUNCTION notify_reconciler_mcp_server();

CREATE TABLE agent_registry_connections (
    org_id                  uuid        NOT NULL,
    agent_id                uuid        NOT NULL,
    registry_connection_id  uuid        NOT NULL,
    granted_by              uuid        REFERENCES users (id) ON DELETE SET NULL,
    granted_at              timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (org_id, agent_id, registry_connection_id),
    FOREIGN KEY (org_id, agent_id) REFERENCES agents (org_id, id) ON DELETE CASCADE,
    FOREIGN KEY (org_id, registry_connection_id) REFERENCES registry_connections (org_id, id) ON DELETE CASCADE
);

CREATE INDEX agent_registry_connections_connection ON agent_registry_connections (org_id, registry_connection_id);

CREATE TRIGGER agent_registry_connections_notify_reconciler
    AFTER INSERT OR DELETE OR UPDATE ON agent_registry_connections
    FOR EACH ROW EXECUTE FUNCTION notify_reconciler_mcp_server();

-- The State carries the login as a sealed envelope of its own kind (staterev, gateway.KindRegistry).
ALTER TABLE gateway_sealed_envelopes DROP CONSTRAINT gateway_sealed_envelopes_kind_check;
ALTER TABLE gateway_sealed_envelopes ADD CONSTRAINT gateway_sealed_envelopes_kind_check CHECK (kind IN ('forge', 'registry'));

-- A gateway key cannot retire while a registry login is sealed to it (ADR 0097 12.4).
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION gateway_recipient_key_in_use(p_key_id text) RETURNS bigint
    LANGUAGE sql STABLE SECURITY DEFINER SET search_path = pg_catalog, public, pg_temp AS $$
    SELECT (SELECT count(*) FROM mcp_servers
            WHERE credential ->> 'fmt' = '2' AND credential ->> 'recipient_key_id' = p_key_id)
         + (SELECT count(*) FROM gateway_sealed_envelopes WHERE recipient_key_id = p_key_id)
         + (SELECT count(*) FROM mcp_sign_ins WHERE access_token ->> 'recipient_key_id' = p_key_id)
         + (SELECT count(*) FROM mcp_sign_ins WHERE refresh_token ->> 'recipient_key_id' = p_key_id)
         + (SELECT count(*) FROM mcp_oauth_clients WHERE client_secret ->> 'recipient_key_id' = p_key_id)
         + (SELECT count(*) FROM mcp_oauth_clients WHERE registration_access_token ->> 'recipient_key_id' = p_key_id)
         + (SELECT count(*) FROM passport_signing_keys WHERE envelope ->> 'recipient_key_id' = p_key_id)
         + (SELECT count(*) FROM registry_connections WHERE login ->> 'recipient_key_id' = p_key_id)
$$;
-- +goose StatementEnd

-- +goose Down

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION gateway_recipient_key_in_use(p_key_id text) RETURNS bigint
    LANGUAGE sql STABLE SECURITY DEFINER SET search_path = pg_catalog, public, pg_temp AS $$
    SELECT (SELECT count(*) FROM mcp_servers
            WHERE credential ->> 'fmt' = '2' AND credential ->> 'recipient_key_id' = p_key_id)
         + (SELECT count(*) FROM gateway_sealed_envelopes WHERE recipient_key_id = p_key_id)
         + (SELECT count(*) FROM mcp_sign_ins WHERE access_token ->> 'recipient_key_id' = p_key_id)
         + (SELECT count(*) FROM mcp_sign_ins WHERE refresh_token ->> 'recipient_key_id' = p_key_id)
         + (SELECT count(*) FROM mcp_oauth_clients WHERE client_secret ->> 'recipient_key_id' = p_key_id)
         + (SELECT count(*) FROM mcp_oauth_clients WHERE registration_access_token ->> 'recipient_key_id' = p_key_id)
         + (SELECT count(*) FROM passport_signing_keys WHERE envelope ->> 'recipient_key_id' = p_key_id)
$$;
-- +goose StatementEnd
DELETE FROM gateway_sealed_envelopes WHERE kind = 'registry';
ALTER TABLE gateway_sealed_envelopes DROP CONSTRAINT gateway_sealed_envelopes_kind_check;
ALTER TABLE gateway_sealed_envelopes ADD CONSTRAINT gateway_sealed_envelopes_kind_check CHECK (kind IN ('forge'));
DROP TABLE agent_registry_connections;
DROP TABLE registry_connections;
