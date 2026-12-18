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
-- rotation moves it. The forget of a lost gateway key (migration 00161, ADR 0097 amendment of 2026-12-17) clears a
-- login sealed to that key and sets login_lost_at, as for the client secret of an admin-entered OAuth client: the
-- State then names no login of the connection, and an org admin enters it again.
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
-- Expand only (ADR 0085): new tables, new triggers, and three functions made again with one more count
-- (gateway_recipient_key_in_use keeps its signature; gateway_recipient_key_usage and gateway_recipient_key_forget get
-- a column at their end, which an N-1 binary does not read).

-- +goose Up

CREATE TABLE registry_connections (
    org_id          uuid        NOT NULL REFERENCES orgs (id) ON DELETE CASCADE,
    id              uuid        NOT NULL,
    name            text        NOT NULL CHECK (length(name) BETWEEN 1 AND 64),
    host            text        NOT NULL CHECK (host ~ '^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)+$'
                                                AND length(host) <= 253 AND host !~ '\.([0-9]+|0x[0-9a-f]*)$'),
    port            integer     NOT NULL DEFAULT 443 CHECK (port BETWEEN 1 AND 65535),
    path_prefixes   text[]      NOT NULL DEFAULT '{}' CHECK (cardinality(path_prefixes) <= 32),
    formats         text[]      NOT NULL DEFAULT '{}' CHECK (cardinality(formats) <= 16),
    download_hosts  text[]      NOT NULL DEFAULT '{}' CHECK (cardinality(download_hosts) <= 32),
    go_hosts        text[]      NOT NULL DEFAULT '{}' CHECK (cardinality(go_hosts) <= 32),
    placeholders    text[]      NOT NULL DEFAULT '{}' CHECK (cardinality(placeholders) <= 32),
    login_scheme    text        NOT NULL CHECK (login_scheme IN ('basic', 'bearer')),
    login_user      text        NOT NULL DEFAULT '' CHECK (length(login_user) <= 256),
    -- login is NULL only after the forget of a lost gateway key (login_lost_at set); an admin enters it again.
    login           jsonb       CHECK (login IS NULL OR (jsonb_typeof(login) = 'object' AND octet_length(login::text) <= 65536)),
    login_hash      text        NOT NULL DEFAULT '',
    login_lost_at   timestamptz,
    created_by      uuid        REFERENCES users (id) ON DELETE SET NULL,
    created_at      timestamptz NOT NULL DEFAULT now(),
    updated_at      timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (org_id, id),
    CONSTRAINT registry_connections_org_host_port UNIQUE (org_id, host, port),
    CONSTRAINT registry_connections_basic_user CHECK ((login_scheme = 'basic') = (login_user <> '')),
    CONSTRAINT registry_connections_login_lost CHECK ((login IS NULL) = (login_lost_at IS NOT NULL))
);

CREATE TRIGGER registry_connections_set_updated_at BEFORE UPDATE ON registry_connections
    FOR EACH ROW EXECUTE FUNCTION set_updated_at();

CREATE TRIGGER registry_connections_key_check BEFORE INSERT OR UPDATE OF login ON registry_connections
    FOR EACH ROW EXECUTE FUNCTION gateway_sealed_columns_key_check('login');

-- login_hash is "sha256:<hex>" of the text of the stored envelope, as a gateway copy reads it, and empty for a lost
-- login. The trigger sets it on each write, so no writer chooses it and a re-seal changes it. A new login also clears
-- login_lost_at.
-- +goose StatementBegin
CREATE FUNCTION registry_connections_login_hash() RETURNS trigger
    LANGUAGE plpgsql SET search_path = pg_catalog, public, pg_temp AS $$
BEGIN
    IF NEW.login IS NULL THEN
        NEW.login_hash := '';
    ELSE
        NEW.login_hash := 'sha256:' || encode(sha256(convert_to(NEW.login::text, 'UTF8')), 'hex');
        NEW.login_lost_at := NULL;
    END IF;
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

-- The forget of a lost gateway key (migration 00161) clears each registry login sealed to it and marks it lost, as
-- it does for the client secret of an admin-entered OAuth client. A new output column changes the return type, so
-- the function is made again, with its grants.
DROP FUNCTION gateway_recipient_key_forget(text, text);
-- +goose StatementBegin
CREATE FUNCTION gateway_recipient_key_forget(p_key_id text, p_koinon_version text DEFAULT '')
    RETURNS TABLE (state_before text, already boolean, mcp_credentials bigint, state_envelopes bigint, sign_ins bigint,
        revoked_sign_ins bigint, oauth_clients bigint, passport_keys bigint, registry_logins bigint)
    LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, public, pg_temp AS $$
DECLARE
    k gateway_recipient_keys%ROWTYPE;
    u record;
    o record;
    v_counts jsonb;
BEGIN
    SELECT * INTO k FROM gateway_recipient_keys WHERE key_id = p_key_id FOR UPDATE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'no gateway key has the ID %', p_key_id USING ERRCODE = 'KG001';
    END IF;
    IF k.state = 'retired' AND k.lost_at IS NOT NULL THEN
        -- Forgotten by an earlier run: nothing changes, and no event is written.
        RETURN QUERY SELECT 'retired'::text, true, 0::bigint, 0::bigint, 0::bigint, 0::bigint, 0::bigint, 0::bigint, 0::bigint;
        RETURN;
    END IF;
    IF k.state = 'pending' THEN
        RAISE EXCEPTION 'a pending gateway key is not forgotten: init and rotate retire it' USING ERRCODE = 'KG002';
    END IF;
    IF k.state = 'retired' THEN
        RAISE EXCEPTION 'the gateway key % was retired by a rotation: nothing names it, so there is nothing to forget', p_key_id
            USING ERRCODE = 'KG003';
    END IF;

    SELECT * INTO u FROM gateway_recipient_key_usage(p_key_id);
    v_counts := jsonb_build_object('mcp_credentials', u.mcp_credentials, 'state_envelopes', u.state_envelopes,
        'sign_ins', u.sign_ins, 'revoked_sign_ins', u.revoked_sign_ins, 'oauth_clients', u.oauth_clients,
        'passport_keys', u.passport_keys, 'registry_logins', u.registry_logins);

    -- The org audit events first: they count the values of each org before they change.
    FOR o IN
        SELECT org_id,
            count(*) FILTER (WHERE kind = 'mcp_credential') AS mcp_credentials,
            count(*) FILTER (WHERE kind = 'sign_in') AS sign_ins,
            count(*) FILTER (WHERE kind = 'dcr_client') AS dcr_clients,
            count(*) FILTER (WHERE kind = 'admin_client') AS admin_clients,
            count(*) FILTER (WHERE kind = 'registry_login') AS registry_logins
        FROM (
            SELECT org_id, 'mcp_credential' AS kind FROM mcp_servers
                WHERE credential ->> 'fmt' = '2' AND credential ->> 'recipient_key_id' = p_key_id
            UNION ALL
            SELECT org_id, 'sign_in' FROM mcp_sign_ins
                WHERE status IN ('active', 'needs_sign_in')
                    AND (access_token ->> 'recipient_key_id' = p_key_id OR refresh_token ->> 'recipient_key_id' = p_key_id)
            UNION ALL
            SELECT org_id, CASE source WHEN 'dcr' THEN 'dcr_client' ELSE 'admin_client' END FROM mcp_oauth_clients
                WHERE client_secret ->> 'recipient_key_id' = p_key_id OR registration_access_token ->> 'recipient_key_id' = p_key_id
            UNION ALL
            SELECT org_id, 'registry_login' FROM registry_connections WHERE login ->> 'recipient_key_id' = p_key_id
        ) v
        GROUP BY org_id
        ORDER BY org_id
    LOOP
        INSERT INTO audit_events (org_id, actor_kind, actor_id, action, target_kind, target_id, summary)
        VALUES (o.org_id, 'system', 'koinon-gateway:key-admin', 'gateway_key.forget', 'gateway_key', p_key_id,
            jsonb_build_object('after', jsonb_build_object('mcp_credentials_lost', o.mcp_credentials,
                'sign_ins_lost', o.sign_ins, 'dcr_clients_deleted', o.dcr_clients,
                'client_secrets_lost', o.admin_clients, 'registry_logins_lost', o.registry_logins)));
    END LOOP;

    PERFORM set_config('koinon.gateway_key_forget', p_key_id, true);
    UPDATE gateway_recipient_keys SET state = 'retired', retired_at = now(), lost_at = now()
        WHERE key_id = p_key_id;
    PERFORM set_config('koinon.gateway_key_forget', '', true);

    UPDATE mcp_servers SET credential = NULL, credential_lost_at = now()
        WHERE credential ->> 'fmt' = '2' AND credential ->> 'recipient_key_id' = p_key_id;

    UPDATE mcp_sign_ins SET status = 'lost', access_token = NULL, refresh_token = NULL,
            refresh_version = refresh_version + 1, lease_holder = NULL, lease_until = NULL,
            last_error = 'the gateway key that sealed its tokens is lost (retired or unknown): sign in again'
        WHERE status IN ('active', 'needs_sign_in')
            AND (access_token ->> 'recipient_key_id' = p_key_id OR refresh_token ->> 'recipient_key_id' = p_key_id);

    -- No RFC 7592 delete is possible: the registration access token is lost. The next sign-in registers again.
    DELETE FROM mcp_oauth_clients WHERE source = 'dcr'
        AND (client_secret ->> 'recipient_key_id' = p_key_id OR registration_access_token ->> 'recipient_key_id' = p_key_id);
    UPDATE mcp_oauth_clients SET client_secret = NULL, secret_lost_at = now()
        WHERE source = 'admin' AND client_secret ->> 'recipient_key_id' = p_key_id;

    -- A registry login is cleared: an org admin enters it again. Until then the State names no login of the
    -- connection (ADR 0139 decision 9).
    UPDATE registry_connections SET login = NULL, login_lost_at = now()
        WHERE login ->> 'recipient_key_id' = p_key_id;

    UPDATE passport_signing_keys SET state = 'revoked'
        WHERE envelope ->> 'recipient_key_id' = p_key_id AND state NOT IN ('retired', 'revoked');

    INSERT INTO install_audit_events (actor_kind, actor_id, action, target_kind, target_id, summary)
    VALUES ('system', 'koinon-gateway:key-admin', 'gateway_key.lost', 'gateway_key', p_key_id,
        jsonb_build_object('state_before', k.state, 'counts', v_counts,
            'koinon_version', coalesce(nullif(p_koinon_version, ''), 'unknown')));

    -- A hint to koinon-reconciler: seal the State credentials to the active key now. Its resync is the guarantee.
    PERFORM pg_notify('koinon_reconcile', '');

    RETURN QUERY SELECT k.state, false, u.mcp_credentials, u.state_envelopes, u.sign_ins, u.revoked_sign_ins,
        u.oauth_clients, u.passport_keys, u.registry_logins;
END;
$$;
-- +goose StatementEnd
REVOKE EXECUTE ON FUNCTION gateway_recipient_key_forget(text, text) FROM PUBLIC;
-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'koinon_app') THEN
        REVOKE EXECUTE ON FUNCTION gateway_recipient_key_forget(text, text) FROM koinon_app;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'koinon_gateway_key_admin') THEN
        GRANT EXECUTE ON FUNCTION gateway_recipient_key_forget(text, text) TO koinon_gateway_key_admin;
    END IF;
END
$$;
-- +goose StatementEnd

-- +goose Down

DROP FUNCTION gateway_recipient_key_forget(text, text);
-- +goose StatementBegin
CREATE FUNCTION gateway_recipient_key_forget(p_key_id text, p_koinon_version text DEFAULT '')
    RETURNS TABLE (state_before text, already boolean, mcp_credentials bigint, state_envelopes bigint, sign_ins bigint,
        revoked_sign_ins bigint, oauth_clients bigint, passport_keys bigint)
    LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, public, pg_temp AS $$
DECLARE
    k gateway_recipient_keys%ROWTYPE;
    u record;
    o record;
    v_counts jsonb;
BEGIN
    SELECT * INTO k FROM gateway_recipient_keys WHERE key_id = p_key_id FOR UPDATE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'no gateway key has the ID %', p_key_id USING ERRCODE = 'KG001';
    END IF;
    IF k.state = 'retired' AND k.lost_at IS NOT NULL THEN
        -- Forgotten by an earlier run: nothing changes, and no event is written.
        RETURN QUERY SELECT 'retired'::text, true, 0::bigint, 0::bigint, 0::bigint, 0::bigint, 0::bigint, 0::bigint;
        RETURN;
    END IF;
    IF k.state = 'pending' THEN
        RAISE EXCEPTION 'a pending gateway key is not forgotten: init and rotate retire it' USING ERRCODE = 'KG002';
    END IF;
    IF k.state = 'retired' THEN
        RAISE EXCEPTION 'the gateway key % was retired by a rotation: nothing names it, so there is nothing to forget', p_key_id
            USING ERRCODE = 'KG003';
    END IF;

    SELECT * INTO u FROM gateway_recipient_key_usage(p_key_id);
    v_counts := jsonb_build_object('mcp_credentials', u.mcp_credentials, 'state_envelopes', u.state_envelopes,
        'sign_ins', u.sign_ins, 'revoked_sign_ins', u.revoked_sign_ins, 'oauth_clients', u.oauth_clients,
        'passport_keys', u.passport_keys);

    -- The org audit events first: they count the values of each org before they change.
    FOR o IN
        SELECT org_id,
            count(*) FILTER (WHERE kind = 'mcp_credential') AS mcp_credentials,
            count(*) FILTER (WHERE kind = 'sign_in') AS sign_ins,
            count(*) FILTER (WHERE kind = 'dcr_client') AS dcr_clients,
            count(*) FILTER (WHERE kind = 'admin_client') AS admin_clients
        FROM (
            SELECT org_id, 'mcp_credential' AS kind FROM mcp_servers
                WHERE credential ->> 'fmt' = '2' AND credential ->> 'recipient_key_id' = p_key_id
            UNION ALL
            SELECT org_id, 'sign_in' FROM mcp_sign_ins
                WHERE status IN ('active', 'needs_sign_in')
                    AND (access_token ->> 'recipient_key_id' = p_key_id OR refresh_token ->> 'recipient_key_id' = p_key_id)
            UNION ALL
            SELECT org_id, CASE source WHEN 'dcr' THEN 'dcr_client' ELSE 'admin_client' END FROM mcp_oauth_clients
                WHERE client_secret ->> 'recipient_key_id' = p_key_id OR registration_access_token ->> 'recipient_key_id' = p_key_id
        ) v
        GROUP BY org_id
        ORDER BY org_id
    LOOP
        INSERT INTO audit_events (org_id, actor_kind, actor_id, action, target_kind, target_id, summary)
        VALUES (o.org_id, 'system', 'koinon-gateway:key-admin', 'gateway_key.forget', 'gateway_key', p_key_id,
            jsonb_build_object('after', jsonb_build_object('mcp_credentials_lost', o.mcp_credentials,
                'sign_ins_lost', o.sign_ins, 'dcr_clients_deleted', o.dcr_clients,
                'client_secrets_lost', o.admin_clients)));
    END LOOP;

    PERFORM set_config('koinon.gateway_key_forget', p_key_id, true);
    UPDATE gateway_recipient_keys SET state = 'retired', retired_at = now(), lost_at = now()
        WHERE key_id = p_key_id;
    PERFORM set_config('koinon.gateway_key_forget', '', true);

    UPDATE mcp_servers SET credential = NULL, credential_lost_at = now()
        WHERE credential ->> 'fmt' = '2' AND credential ->> 'recipient_key_id' = p_key_id;

    UPDATE mcp_sign_ins SET status = 'lost', access_token = NULL, refresh_token = NULL,
            refresh_version = refresh_version + 1, lease_holder = NULL, lease_until = NULL,
            last_error = 'the gateway key that sealed its tokens is lost (retired or unknown): sign in again'
        WHERE status IN ('active', 'needs_sign_in')
            AND (access_token ->> 'recipient_key_id' = p_key_id OR refresh_token ->> 'recipient_key_id' = p_key_id);

    -- No RFC 7592 delete is possible: the registration access token is lost. The next sign-in registers again.
    DELETE FROM mcp_oauth_clients WHERE source = 'dcr'
        AND (client_secret ->> 'recipient_key_id' = p_key_id OR registration_access_token ->> 'recipient_key_id' = p_key_id);
    UPDATE mcp_oauth_clients SET client_secret = NULL, secret_lost_at = now()
        WHERE source = 'admin' AND client_secret ->> 'recipient_key_id' = p_key_id;

    UPDATE passport_signing_keys SET state = 'revoked'
        WHERE envelope ->> 'recipient_key_id' = p_key_id AND state NOT IN ('retired', 'revoked');

    INSERT INTO install_audit_events (actor_kind, actor_id, action, target_kind, target_id, summary)
    VALUES ('system', 'koinon-gateway:key-admin', 'gateway_key.lost', 'gateway_key', p_key_id,
        jsonb_build_object('state_before', k.state, 'counts', v_counts,
            'koinon_version', coalesce(nullif(p_koinon_version, ''), 'unknown')));

    -- A hint to koinon-reconciler: seal the State credentials to the active key now. Its resync is the guarantee.
    PERFORM pg_notify('koinon_reconcile', '');

    RETURN QUERY SELECT k.state, false, u.mcp_credentials, u.state_envelopes, u.sign_ins, u.revoked_sign_ins,
        u.oauth_clients, u.passport_keys;
END;
$$;
-- +goose StatementEnd
REVOKE EXECUTE ON FUNCTION gateway_recipient_key_forget(text, text) FROM PUBLIC;
-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'koinon_app') THEN
        REVOKE EXECUTE ON FUNCTION gateway_recipient_key_forget(text, text) FROM koinon_app;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'koinon_gateway_key_admin') THEN
        GRANT EXECUTE ON FUNCTION gateway_recipient_key_forget(text, text) TO koinon_gateway_key_admin;
    END IF;
END
$$;
-- +goose StatementEnd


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
