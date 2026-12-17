-- SPDX-License-Identifier: Apache-2.0
--
-- Registry connections of an org (ADR 0139 decision 9, issue #2005): a private package registry, such as
-- Artifactory, at one host and port. The record names the path prefixes, the package formats, the download hosts
-- (for example the cloud storage that a registry redirects to), the Go hosts (GOPRIVATE) and the placeholder names
-- that projects use. The login is sealed to the gateway key when an admin enters it (envelope v2, ADR 0097
-- decision 12): koinon-api seals it with the public key alone and stores only the envelope. login_user is the user
-- name of a basic login and is not secret; the password or token is in the envelope.
--
-- The login column follows the sealed columns of the MCP sign-ins (ADR 0096 A1.1, A1.4, A6.3). It is a GatewayOnly
-- column of the sealed-column registry (ADR 0131): the key-check trigger (gateway_sealed_columns_key_check,
-- migration 00135) refuses an envelope that is not v2 sealed to an `active` or `retiring` gateway key,
-- gateway_recipient_key_in_use and gateway_recipient_key_usage count it, and the re-seal Job of a gateway key
-- rotation moves it.
--
-- Who may read what. All grants on these tables are in migrations.go, as for the tables of migration 00135: the
-- chart creates koinon_app with default privileges that give it DML on each new table, and each migrate narrows it.
--  - koinon_app (koinon-api, koinon-reconciler) reads every column but the login. It writes the login (INSERT, and
--    an UPDATE that sets it) but never reads it. login_hash, which a trigger sets, names the stored envelope: the
--    reconciler puts it in the gateway State with the org and the ID, and never the envelope.
--  - koinon_gateway reads the whole row: a gateway copy reads the envelope that the State names and opens it with
--    the gateway key. It writes nothing.
--  - koinon_gateway_reseal reads and updates the login only.
--
-- agent_registry_connections is the grant: an agent gets a connection only by a row here. Both tables are keyed by
-- the org, so a connection of another org can never be granted.
--
-- Nothing uses a connection for a request yet: slice 5 of #1998 adds the login to requests.
--
-- Expand only (ADR 0085): new tables, new triggers, and two functions made again with one more count
-- (gateway_recipient_key_in_use keeps its signature; gateway_recipient_key_usage gets a column at its end).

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
    login_hash      text        NOT NULL DEFAULT '',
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

-- login_hash is "sha256:<hex>" of the text of the stored envelope, as a gateway copy reads it. The trigger sets it on
-- each write, so no writer chooses it and a re-seal changes it.
-- +goose StatementBegin
CREATE FUNCTION registry_connections_login_hash() RETURNS trigger
    LANGUAGE plpgsql SET search_path = pg_catalog, public, pg_temp AS $$
BEGIN
    NEW.login_hash := 'sha256:' || encode(sha256(convert_to(NEW.login::text, 'UTF8')), 'hex');
    RETURN NEW;
END;
$$;
-- +goose StatementEnd
REVOKE EXECUTE ON FUNCTION registry_connections_login_hash() FROM PUBLIC;

CREATE TRIGGER registry_connections_login_hash BEFORE INSERT OR UPDATE ON registry_connections
    FOR EACH ROW EXECUTE FUNCTION registry_connections_login_hash();

-- A login belongs to one registry (ADR 0139 decision 9: it goes only to that host and port). A change of the host,
-- the port, the login scheme or the user name must write a new login in the same UPDATE, else it fails. So no writer,
-- and no race of two writers, can keep a login for another registry.
-- +goose StatementBegin
CREATE FUNCTION registry_connections_login_follows() RETURNS trigger
    LANGUAGE plpgsql SET search_path = pg_catalog, public, pg_temp AS $$
BEGIN
    IF (NEW.host, NEW.port, NEW.login_scheme, NEW.login_user) IS DISTINCT FROM (OLD.host, OLD.port, OLD.login_scheme, OLD.login_user)
        AND NEW.login IS NOT DISTINCT FROM OLD.login THEN
        RAISE EXCEPTION 'a new host, port, login scheme or user name of a registry connection needs a new login'
            USING ERRCODE = 'check_violation', CONSTRAINT = 'registry_connections_login_follows';
    END IF;
    RETURN NEW;
END;
$$;
-- +goose StatementEnd
REVOKE EXECUTE ON FUNCTION registry_connections_login_follows() FROM PUBLIC;

CREATE TRIGGER registry_connections_login_follows BEFORE UPDATE ON registry_connections
    FOR EACH ROW EXECUTE FUNCTION registry_connections_login_follows();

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

-- `koinon-gateway keys status` shows the registry logins sealed to a key too. A new output column changes the
-- return type, so the function is made again (as in migration 00139); the end of this section gives the key-admin
-- role its grant again.
DROP FUNCTION gateway_recipient_key_usage(text);
-- +goose StatementBegin
CREATE FUNCTION gateway_recipient_key_usage(p_key_id text)
    RETURNS TABLE (mcp_credentials bigint, state_envelopes bigint, sign_ins bigint, revoked_sign_ins bigint, oauth_clients bigint,
        passport_keys bigint, registry_logins bigint)
    LANGUAGE sql STABLE SECURITY DEFINER SET search_path = pg_catalog, public, pg_temp AS $$
    SELECT
        (SELECT count(*) FROM mcp_servers
            WHERE credential ->> 'fmt' = '2' AND credential ->> 'recipient_key_id' = p_key_id),
        (SELECT count(*) FROM gateway_sealed_envelopes WHERE recipient_key_id = p_key_id),
        (SELECT count(*) FROM mcp_sign_ins
            WHERE access_token ->> 'recipient_key_id' = p_key_id OR refresh_token ->> 'recipient_key_id' = p_key_id),
        (SELECT count(*) FROM mcp_sign_ins
            WHERE status = 'revoked'
                AND (access_token ->> 'recipient_key_id' = p_key_id OR refresh_token ->> 'recipient_key_id' = p_key_id)),
        (SELECT count(*) FROM mcp_oauth_clients
            WHERE client_secret ->> 'recipient_key_id' = p_key_id OR registration_access_token ->> 'recipient_key_id' = p_key_id),
        (SELECT count(*) FROM passport_signing_keys WHERE envelope ->> 'recipient_key_id' = p_key_id),
        (SELECT count(*) FROM registry_connections WHERE login ->> 'recipient_key_id' = p_key_id)
$$;
-- +goose StatementEnd
REVOKE EXECUTE ON FUNCTION gateway_recipient_key_usage(text) FROM PUBLIC;
-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'koinon_app') THEN
        REVOKE EXECUTE ON FUNCTION gateway_recipient_key_usage(text) FROM koinon_app;
        REVOKE EXECUTE ON FUNCTION registry_connections_login_hash() FROM koinon_app;
        REVOKE EXECUTE ON FUNCTION registry_connections_login_follows() FROM koinon_app;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'koinon_gateway_key_admin') THEN
        GRANT EXECUTE ON FUNCTION gateway_recipient_key_usage(text) TO koinon_gateway_key_admin;
    END IF;
END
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
DROP FUNCTION gateway_recipient_key_usage(text);
-- +goose StatementBegin
CREATE FUNCTION gateway_recipient_key_usage(p_key_id text)
    RETURNS TABLE (mcp_credentials bigint, state_envelopes bigint, sign_ins bigint, revoked_sign_ins bigint, oauth_clients bigint,
        passport_keys bigint)
    LANGUAGE sql STABLE SECURITY DEFINER SET search_path = pg_catalog, public, pg_temp AS $$
    SELECT
        (SELECT count(*) FROM mcp_servers
            WHERE credential ->> 'fmt' = '2' AND credential ->> 'recipient_key_id' = p_key_id),
        (SELECT count(*) FROM gateway_sealed_envelopes WHERE recipient_key_id = p_key_id),
        (SELECT count(*) FROM mcp_sign_ins
            WHERE access_token ->> 'recipient_key_id' = p_key_id OR refresh_token ->> 'recipient_key_id' = p_key_id),
        (SELECT count(*) FROM mcp_sign_ins
            WHERE status = 'revoked'
                AND (access_token ->> 'recipient_key_id' = p_key_id OR refresh_token ->> 'recipient_key_id' = p_key_id)),
        (SELECT count(*) FROM mcp_oauth_clients
            WHERE client_secret ->> 'recipient_key_id' = p_key_id OR registration_access_token ->> 'recipient_key_id' = p_key_id),
        (SELECT count(*) FROM passport_signing_keys WHERE envelope ->> 'recipient_key_id' = p_key_id)
$$;
-- +goose StatementEnd
REVOKE EXECUTE ON FUNCTION gateway_recipient_key_usage(text) FROM PUBLIC;
-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'koinon_app') THEN
        REVOKE EXECUTE ON FUNCTION gateway_recipient_key_usage(text) FROM koinon_app;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'koinon_gateway_key_admin') THEN
        GRANT EXECUTE ON FUNCTION gateway_recipient_key_usage(text) TO koinon_gateway_key_admin;
    END IF;
END
$$;
-- +goose StatementEnd
DROP TABLE agent_registry_connections;
DROP TABLE registry_connections;
DROP FUNCTION registry_connections_login_hash();
DROP FUNCTION registry_connections_login_follows();
