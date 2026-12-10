-- SPDX-License-Identifier: Apache-2.0
--
-- MCP sign-ins: the storage of OAuth sign-ins to remote MCP servers (ADR 0096, amendment of 2026-12-09, A1, A2,
-- A4 and A6; issue #1796, slice 1 of #237). No code writes these tables yet: an OAuth MCP server is still refused
-- when it is added (slice 9 turns the feature on).
--
-- Three tables:
--
--  - mcp_sign_ins: one stored sign-in per org and server (owner kind `org` only in the first slices, A2). The
--    access token and the refresh token are envelopes v2, sealed to the gateway key (A1.1). Only koinon-gateway
--    can open them. The refresh version and the refresh lease are the gateway's single-flight refresh (A1.5,
--    A1.6).
--  - mcp_sign_in_flows: a sign-in that a person started and that waits for its callback (about 10 minutes). It
--    holds the PKCE verifier under the KEK (A6.1). koinon-api writes it.
--  - mcp_oauth_clients: the client identity of an org at one authorization server: an admin-entered client or a
--    DCR registration. The client secret and the registration access token are envelopes v2 (A6.3).
--
-- Who may write what (A1.4). All grants on these tables are in migrations.go: GrantGateway for koinon_gateway,
-- GrantGatewayKeyRoles for koinon_gateway_reseal and for the shared application role koinon_app (koinon-api,
-- koinon-reconciler, koinon-agentd). koinon-api migrate applies them after the goose migrations on each run. The
-- chart creates koinon_app before the first migration, with default privileges that give it DML on each new table;
-- GrantGatewayKeyRoles narrows it to the grants below.
--
--  - koinon-gateway refreshes: it reads a sign-in and updates its refresh columns only. It stores a redeemed sign-in
--    only through mcp_sign_in_store. That function checks that the org, the server, the issuer and the resource of
--    the pending flow row match the values that the gateway used for the token request, and takes the owner and
--    the signer from the flow row. It has no INSERT and no DELETE on mcp_sign_ins.
--  - koinon-api revokes: it reads every column of a sign-in except the token envelopes, sets the status to
--    `revoked` and deletes the row. It cannot write a token, the resource or any other column.
--  - The status trigger limits the value: a gateway write sets only `needs_sign_in` or `lost`, a koinon-api write
--    only `revoked`. Only mcp_sign_in_store sets `active`. A `revoked` row takes no gateway write.
--  - The key-check trigger refuses a token, a client secret or a registration access token that is not an envelope
--    v2 sealed to an `active` or `retiring` gateway key, as for mcp_servers.credential (migration 00098).
--
-- These rules stop mistakes and limit what one role can do. They do not stop the table owner, and with one shared
-- database role (an external database that does not follow the install guide) the grants do not hold.
--
-- Expand only (ADR 0085): new tables, new functions, and a function that keeps its signature. An older binary
-- ignores them.

-- +goose Up

-- Which kind of role writes a row, for the triggers below. A member of the table owner (the migrations, and the
-- SECURITY DEFINER store function, which runs as the owner) is 'owner'. A superuser is a member of every role, so
-- the owner test comes first. A role in neither group (the re-seal role, an external shared role) is 'other'.
-- +goose StatementBegin
CREATE FUNCTION mcp_sign_in_writer(p_table regclass) RETURNS text
    LANGUAGE plpgsql STABLE SET search_path = pg_catalog, public AS $$
BEGIN
    IF pg_has_role(current_user, (SELECT relowner FROM pg_class WHERE oid = p_table), 'USAGE') THEN
        RETURN 'owner';
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'koinon_gateway')
        AND pg_has_role(current_user, 'koinon_gateway', 'MEMBER') THEN
        RETURN 'gateway';
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'koinon_app')
        AND pg_has_role(current_user, 'koinon_app', 'MEMBER') THEN
        RETURN 'api';
    END IF;
    RETURN 'other';
END;
$$;
-- +goose StatementEnd

-- A column sealed to the gateway key holds only an envelope v2 whose key is `active` or `retiring` (ADR 0097 12.4).
-- The trigger arguments name the columns. A v1 envelope (under a KEK) is refused: no sign-in token, client secret or
-- registration access token is ever sealed under a KEK (ADR 0096 A1.1, A6.3).
-- +goose StatementBegin
CREATE FUNCTION gateway_sealed_columns_key_check() RETURNS trigger
    LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, public AS $$
DECLARE
    col text;
    v   jsonb;
BEGIN
    FOREACH col IN ARRAY TG_ARGV LOOP
        v := to_jsonb(NEW) -> col;
        IF v IS NULL OR v = 'null'::jsonb THEN
            CONTINUE;
        END IF;
        IF TG_OP = 'UPDATE' AND v IS NOT DISTINCT FROM to_jsonb(OLD) -> col THEN
            CONTINUE;
        END IF;
        IF v ->> 'fmt' IS DISTINCT FROM '2' THEN
            RAISE EXCEPTION '%.% holds only an envelope v2 sealed to the gateway key (ADR 0096 A1.1)', TG_TABLE_NAME, col
                USING ERRCODE = 'check_violation';
        END IF;
        -- FOR SHARE: a concurrent retire (which locks the key row FOR UPDATE and then counts the envelopes) waits
        -- for this write, or this write waits for it and then sees the key retired.
        IF NOT EXISTS (
            SELECT 1 FROM gateway_recipient_keys
            WHERE key_id = v ->> 'recipient_key_id' AND state IN ('active', 'retiring')
            FOR SHARE
        ) THEN
            RAISE EXCEPTION '%.% must name an active or retiring gateway key (ADR 0097 12.4)', TG_TABLE_NAME, col
                USING ERRCODE = 'check_violation';
        END IF;
    END LOOP;
    RETURN NEW;
END;
$$;
-- +goose StatementEnd

CREATE TABLE mcp_sign_ins (
    org_id          uuid        NOT NULL REFERENCES orgs (id) ON DELETE CASCADE,
    id              uuid        NOT NULL DEFAULT uuidv7(),
    -- Whose sign-in it is (ADR 0096 decision 2.1). The first slices store only `org`, with the org as the owner;
    -- the per-user slice adds `user` without a new table (A2.1).
    owner_kind      text        NOT NULL CHECK (owner_kind IN ('org')),
    owner_id        uuid        NOT NULL,
    mcp_server_id   uuid        NOT NULL,
    -- The authorization server that issued the tokens, and the canonical URL of the MCP server that the tokens are
    -- for (RFC 8707). The gateway attaches a token only while the server's URL equals resource (A1.5).
    issuer          text        NOT NULL CHECK (issuer ~ '^https?://[^[:space:]]+$' AND length(issuer) <= 2048),
    resource        text        NOT NULL CHECK (resource ~ '^https?://[^[:space:]]+$' AND length(resource) <= 2048),
    -- The person who signed in, and when (A2.2). NULL once the user row is gone.
    signed_in_by    uuid        REFERENCES users (id) ON DELETE SET NULL,
    signed_in_at    timestamptz NOT NULL DEFAULT now(),
    -- The envelopes v2 of the tokens (A1.1). The AS may give no refresh token. A row that is not `active` may hold
    -- no token.
    access_token    jsonb       CHECK (jsonb_typeof(access_token) = 'object'),
    refresh_token   jsonb       CHECK (jsonb_typeof(refresh_token) = 'object'),
    -- When the access token expires, from expires_in. NULL when the AS gave none.
    expires_at      timestamptz,
    -- The scopes that the AS granted.
    scopes          text[]      NOT NULL DEFAULT '{}',
    status          text        NOT NULL CHECK (status IN ('active', 'needs_sign_in', 'lost', 'revoked')),
    -- The last refresh that stored new tokens, and the last refresh error (never a token).
    refreshed_at    timestamptz,
    last_error      text        CHECK (length(last_error) <= 1024),
    -- Each write of new tokens increases the version (A1.5): a gateway copy keeps an opened token only while the
    -- version is the one it opened.
    refresh_version bigint      NOT NULL DEFAULT 1 CHECK (refresh_version >= 1),
    -- The refresh lease (A1.6): the gateway copy that refreshes (pod name and a boot nonce) and when its lease ends.
    lease_holder    text        CHECK (length(lease_holder) BETWEEN 1 AND 253),
    lease_until     timestamptz,
    created_at      timestamptz NOT NULL DEFAULT now(),
    updated_at      timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (org_id, id),
    FOREIGN KEY (org_id, mcp_server_id) REFERENCES mcp_servers (org_id, id) ON DELETE CASCADE,
    -- One sign-in per owner and server: a sign-in again or a step-up replaces it (A1.4).
    CONSTRAINT mcp_sign_ins_one_per_owner UNIQUE (org_id, mcp_server_id, owner_kind, owner_id),
    CONSTRAINT mcp_sign_ins_org_owner CHECK (owner_kind <> 'org' OR owner_id = org_id),
    CONSTRAINT mcp_sign_ins_active_token CHECK (status <> 'active' OR access_token IS NOT NULL),
    CONSTRAINT mcp_sign_ins_lease CHECK ((lease_holder IS NULL) = (lease_until IS NULL))
);

CREATE TRIGGER mcp_sign_ins_set_updated_at BEFORE UPDATE ON mcp_sign_ins
    FOR EACH ROW EXECUTE FUNCTION set_updated_at();

CREATE TRIGGER mcp_sign_ins_key_check BEFORE INSERT OR UPDATE OF access_token, refresh_token ON mcp_sign_ins
    FOR EACH ROW EXECUTE FUNCTION gateway_sealed_columns_key_check('access_token', 'refresh_token');

-- The status trigger (A1.4). A column grant cannot limit a value, so this limits the status that each role sets,
-- and keeps a `revoked` row from any change but its delete (A4.1). For a gateway write it also checks that new tokens come
-- with a new refresh version, so no copy keeps an old token after a refresh (A1.5).
-- +goose StatementBegin
CREATE FUNCTION mcp_sign_ins_status_guard() RETURNS trigger
    LANGUAGE plpgsql SET search_path = pg_catalog, public AS $$
DECLARE
    w text := mcp_sign_in_writer(TG_RELID);
BEGIN
    IF w = 'owner' THEN
        RETURN NEW;
    END IF;
    IF TG_OP = 'INSERT' THEN
        RAISE EXCEPTION 'only mcp_sign_in_store adds a sign-in (ADR 0096 A1.4)'
            USING ERRCODE = 'insufficient_privilege';
    END IF;
    -- No role but the owner changes a revoked row: not the gateway, not the re-seal Job. koinon-api may only
    -- set `revoked` again, which changes nothing.
    IF OLD.status = 'revoked' AND (w <> 'api' OR NEW.status <> 'revoked') THEN
        RAISE EXCEPTION 'a revoked sign-in does not change: it is deleted (ADR 0096 A4)'
            USING ERRCODE = 'insufficient_privilege';
    END IF;
    IF w NOT IN ('gateway', 'api') THEN
        RETURN NEW;
    END IF;
    IF NEW.status IS DISTINCT FROM OLD.status THEN
        IF w = 'gateway' AND NEW.status NOT IN ('needs_sign_in', 'lost') THEN
            RAISE EXCEPTION 'koinon-gateway sets a sign-in only to needs_sign_in or lost, not to % (ADR 0096 A1.4)', NEW.status
                USING ERRCODE = 'insufficient_privilege';
        END IF;
        IF w = 'api' AND NEW.status <> 'revoked' THEN
            RAISE EXCEPTION 'koinon-api sets a sign-in only to revoked, not to % (ADR 0096 A1.4)', NEW.status
                USING ERRCODE = 'insufficient_privilege';
        END IF;
    END IF;
    IF w = 'gateway' THEN
        IF NEW.refresh_version < OLD.refresh_version THEN
            RAISE EXCEPTION 'the refresh version of a sign-in never goes down (ADR 0096 A1.5)'
                USING ERRCODE = 'check_violation';
        END IF;
        IF (NEW.access_token IS DISTINCT FROM OLD.access_token OR NEW.refresh_token IS DISTINCT FROM OLD.refresh_token)
            AND NEW.refresh_version <= OLD.refresh_version THEN
            RAISE EXCEPTION 'new sign-in tokens need a new refresh version (ADR 0096 A1.5)'
                USING ERRCODE = 'check_violation';
        END IF;
    END IF;
    RETURN NEW;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER mcp_sign_ins_status_guard BEFORE INSERT OR UPDATE ON mcp_sign_ins
    FOR EACH ROW EXECUTE FUNCTION mcp_sign_ins_status_guard();

CREATE TABLE mcp_sign_in_flows (
    org_id        uuid        NOT NULL REFERENCES orgs (id) ON DELETE CASCADE,
    id            uuid        NOT NULL DEFAULT uuidv7(),
    -- The OAuth `state` of the authorization request. The callback finds the flow by it and checks it against the
    -- person's Koinon session (A6.1).
    state         text        NOT NULL CHECK (length(state) BETWEEN 16 AND 256),
    -- The person who started the sign-in.
    started_by    uuid        NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    -- The owner of the sign-in that the flow stores (A2.1).
    owner_kind    text        NOT NULL CHECK (owner_kind IN ('org')),
    owner_id      uuid        NOT NULL,
    mcp_server_id uuid        NOT NULL,
    -- The inputs of the token request (A6.2): the recorded issuer, the resource, the redirect URI and the scopes.
    issuer        text        NOT NULL CHECK (issuer ~ '^https?://[^[:space:]]+$' AND length(issuer) <= 2048),
    resource      text        NOT NULL CHECK (resource ~ '^https?://[^[:space:]]+$' AND length(resource) <= 2048),
    redirect_uri  text        NOT NULL CHECK (redirect_uri ~ '^https?://[^[:space:]]+$' AND length(redirect_uri) <= 2048),
    scopes        text[]      NOT NULL DEFAULT '{}',
    -- The PKCE verifier, an envelope under the KEK (A6.1). NULL only after keys forget lost its KEK: the flow is
    -- then dead, and the person starts again (A1.7).
    code_verifier jsonb       CHECK (jsonb_typeof(code_verifier) = 'object'),
    created_at    timestamptz NOT NULL DEFAULT now(),
    expires_at    timestamptz NOT NULL DEFAULT now() + interval '10 minutes',
    PRIMARY KEY (org_id, id),
    -- The gateway names a flow by its ID alone (A6.2), so the ID is unique across orgs.
    CONSTRAINT mcp_sign_in_flows_id UNIQUE (id),
    CONSTRAINT mcp_sign_in_flows_state UNIQUE (state),
    FOREIGN KEY (org_id, mcp_server_id) REFERENCES mcp_servers (org_id, id) ON DELETE CASCADE,
    CONSTRAINT mcp_sign_in_flows_org_owner CHECK (owner_kind <> 'org' OR owner_id = org_id)
);

CREATE INDEX mcp_sign_in_flows_expires ON mcp_sign_in_flows (expires_at);

-- Store a redeemed sign-in (A1.4, A6.2). koinon-gateway calls it after the token request, with the ID of the pending
-- flow, the org, the server, the issuer and the resource that it read from the flow and used for the token request,
-- and the tokens it sealed to its key. The function refuses a flow row that no longer has these values, so the
-- stored resource is the one that the gateway sent to the AS (A1.5). The owner and the signer come from the flow
-- row, never from the caller. When the gateway passes NULL scopes (the AS named none), the stored scopes are the
-- requested scopes of the flow row. The match check does not cover the signer or these scopes: they are the values
-- that koinon-api wrote in the flow row, which koinon-api can delete and add again with the same ID. The gateway does
-- not use them to choose where a token goes. The function writes the tokens with status `active`, clears the
-- refresh lease, increases the refresh version and deletes the flow, in one statement each. It upserts: a sign-in
-- again or a step-up replaces the one row of the owner and server. It refuses to overwrite a `revoked` row: the
-- gateway then revokes the new tokens at the AS, and the person signs in again after the delete (A4.1).
--
-- Errors: no_data_found when the flow does not exist or has expired; invalid_parameter_value when the flow row does
-- not match what the gateway used; object_not_in_prerequisite_state when the sign-in of the server is `revoked`.
-- +goose StatementBegin
CREATE FUNCTION mcp_sign_in_store(p_flow_id uuid, p_org_id uuid, p_mcp_server_id uuid, p_issuer text, p_resource text,
    p_access_token jsonb, p_refresh_token jsonb, p_expires_at timestamptz, p_scopes text[]) RETURNS uuid
    LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, public AS $$
DECLARE
    f    mcp_sign_in_flows%ROWTYPE;
    v_id uuid;
BEGIN
    -- FOR UPDATE: two redemptions of one flow run one after the other, and the second finds no flow.
    SELECT * INTO f FROM mcp_sign_in_flows WHERE id = p_flow_id FOR UPDATE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'no pending sign-in flow %', p_flow_id USING ERRCODE = 'no_data_found';
    END IF;
    IF f.expires_at <= now() THEN
        RAISE EXCEPTION 'the pending sign-in flow % has expired', p_flow_id USING ERRCODE = 'no_data_found';
    END IF;
    IF f.org_id IS DISTINCT FROM p_org_id OR f.mcp_server_id IS DISTINCT FROM p_mcp_server_id
        OR f.issuer IS DISTINCT FROM p_issuer OR f.resource IS DISTINCT FROM p_resource THEN
        RAISE EXCEPTION 'the pending sign-in flow % does not match the token request: its org, server, issuer or resource changed (ADR 0096 A1.5)', p_flow_id
            USING ERRCODE = 'invalid_parameter_value';
    END IF;
    INSERT INTO mcp_sign_ins AS s (org_id, owner_kind, owner_id, mcp_server_id, issuer, resource, signed_in_by,
        access_token, refresh_token, expires_at, scopes, status)
    VALUES (f.org_id, f.owner_kind, f.owner_id, f.mcp_server_id, f.issuer, f.resource, f.started_by,
        p_access_token, p_refresh_token, p_expires_at, coalesce(p_scopes, f.scopes), 'active')
    ON CONFLICT ON CONSTRAINT mcp_sign_ins_one_per_owner DO UPDATE SET
        issuer = EXCLUDED.issuer, resource = EXCLUDED.resource, signed_in_by = EXCLUDED.signed_in_by,
        signed_in_at = now(), access_token = EXCLUDED.access_token, refresh_token = EXCLUDED.refresh_token,
        expires_at = EXCLUDED.expires_at, scopes = EXCLUDED.scopes, status = 'active', refreshed_at = NULL,
        last_error = NULL, refresh_version = s.refresh_version + 1, lease_holder = NULL, lease_until = NULL
    WHERE s.status <> 'revoked'
    RETURNING s.id INTO v_id;
    IF v_id IS NULL THEN
        RAISE EXCEPTION 'the sign-in of this server is revoked: sign in again after it is deleted (ADR 0096 A4)'
            USING ERRCODE = 'object_not_in_prerequisite_state';
    END IF;
    DELETE FROM mcp_sign_in_flows WHERE org_id = f.org_id AND id = f.id;
    RETURN v_id;
END;
$$;
-- +goose StatementEnd

CREATE TABLE mcp_oauth_clients (
    org_id                     uuid        NOT NULL REFERENCES orgs (id) ON DELETE CASCADE,
    id                         uuid        NOT NULL DEFAULT uuidv7(),
    -- The authorization server. Client state is kept per issuer: a changed issuer needs a new client.
    issuer                     text        NOT NULL CHECK (issuer ~ '^https?://[^[:space:]]+$' AND length(issuer) <= 2048),
    -- `admin`: entered by an org admin, written by koinon-api. `dcr`: registered by koinon-gateway (RFC 7591).
    source                     text        NOT NULL CHECK (source IN ('admin', 'dcr')),
    client_id                  text        NOT NULL CHECK (length(client_id) BETWEEN 1 AND 2048),
    -- The client authentication of the first slices (A6.5).
    token_endpoint_auth_method text        NOT NULL CHECK (token_endpoint_auth_method IN ('none', 'client_secret_basic', 'client_secret_post')),
    -- The client secret, an envelope v2 sealed to the gateway key (A6.3). A public client has none.
    client_secret              jsonb       CHECK (jsonb_typeof(client_secret) = 'object'),
    client_secret_expires_at   timestamptz,
    -- What a DCR registration returns for RFC 7592: the registration access token (an envelope v2) and the
    -- client configuration URI. The first slices do not use them.
    registration_access_token  jsonb       CHECK (jsonb_typeof(registration_access_token) = 'object'),
    registration_client_uri    text        CHECK (registration_client_uri ~ '^https?://[^[:space:]]+$' AND length(registration_client_uri) <= 2048),
    created_by                 uuid        REFERENCES users (id) ON DELETE SET NULL,
    created_at                 timestamptz NOT NULL DEFAULT now(),
    updated_at                 timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (org_id, id),
    CONSTRAINT mcp_oauth_clients_one_per_issuer UNIQUE (org_id, issuer),
    CONSTRAINT mcp_oauth_clients_public_no_secret CHECK (token_endpoint_auth_method <> 'none' OR client_secret IS NULL),
    CONSTRAINT mcp_oauth_clients_dcr_only CHECK (source = 'dcr' OR (registration_access_token IS NULL AND registration_client_uri IS NULL))
);

CREATE TRIGGER mcp_oauth_clients_set_updated_at BEFORE UPDATE ON mcp_oauth_clients
    FOR EACH ROW EXECUTE FUNCTION set_updated_at();

CREATE TRIGGER mcp_oauth_clients_key_check BEFORE INSERT OR UPDATE OF client_secret, registration_access_token ON mcp_oauth_clients
    FOR EACH ROW EXECUTE FUNCTION gateway_sealed_columns_key_check('client_secret', 'registration_access_token');

-- koinon-gateway writes only the registrations it makes by DCR, and koinon-api only the clients an admin entered
-- (A1.4). koinon-api may delete either (a deleted server, a changed issuer).
-- +goose StatementBegin
CREATE FUNCTION mcp_oauth_clients_writer_guard() RETURNS trigger
    LANGUAGE plpgsql SET search_path = pg_catalog, public AS $$
DECLARE
    w text := mcp_sign_in_writer(TG_RELID);
BEGIN
    IF w = 'gateway' AND (NEW.source <> 'dcr' OR (TG_OP = 'UPDATE' AND OLD.source <> 'dcr')) THEN
        RAISE EXCEPTION 'koinon-gateway writes only the clients it registers by DCR (ADR 0096 A1.4)'
            USING ERRCODE = 'insufficient_privilege';
    END IF;
    IF w = 'api' AND (NEW.source <> 'admin' OR (TG_OP = 'UPDATE' AND OLD.source <> 'admin')) THEN
        RAISE EXCEPTION 'koinon-api writes only the clients that an admin entered (ADR 0096 A1.4)'
            USING ERRCODE = 'insufficient_privilege';
    END IF;
    RETURN NEW;
END;
$$;
-- +goose StatementEnd

CREATE TRIGGER mcp_oauth_clients_writer_guard BEFORE INSERT OR UPDATE ON mcp_oauth_clients
    FOR EACH ROW EXECUTE FUNCTION mcp_oauth_clients_writer_guard();

-- The key-admin Job counts the envelopes that still name a key before it retires the key (ADR 0097 12.4). Each
-- token, client secret and registration access token counts once.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION gateway_recipient_key_in_use(p_key_id text) RETURNS bigint
    LANGUAGE sql STABLE SECURITY DEFINER SET search_path = pg_catalog, public AS $$
    SELECT (SELECT count(*) FROM mcp_servers
            WHERE credential ->> 'fmt' = '2' AND credential ->> 'recipient_key_id' = p_key_id)
         + (SELECT count(*) FROM gateway_sealed_envelopes WHERE recipient_key_id = p_key_id)
         + (SELECT count(*) FROM mcp_sign_ins WHERE access_token ->> 'recipient_key_id' = p_key_id)
         + (SELECT count(*) FROM mcp_sign_ins WHERE refresh_token ->> 'recipient_key_id' = p_key_id)
         + (SELECT count(*) FROM mcp_oauth_clients WHERE client_secret ->> 'recipient_key_id' = p_key_id)
         + (SELECT count(*) FROM mcp_oauth_clients WHERE registration_access_token ->> 'recipient_key_id' = p_key_id)
$$;
-- +goose StatementEnd

-- The store function is the gateway's only, and the key-check trigger runs only as a trigger. The grants of
-- koinon_app are in migrations.go (see the header).
REVOKE EXECUTE ON FUNCTION mcp_sign_in_store(uuid, uuid, uuid, text, text, jsonb, jsonb, timestamptz, text[]) FROM PUBLIC;
REVOKE EXECUTE ON FUNCTION gateway_sealed_columns_key_check() FROM PUBLIC;

-- +goose Down

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION gateway_recipient_key_in_use(p_key_id text) RETURNS bigint
    LANGUAGE sql STABLE SECURITY DEFINER SET search_path = pg_catalog, public AS $$
    SELECT (SELECT count(*) FROM mcp_servers
            WHERE credential ->> 'fmt' = '2' AND credential ->> 'recipient_key_id' = p_key_id)
         + (SELECT count(*) FROM gateway_sealed_envelopes WHERE recipient_key_id = p_key_id)
$$;
-- +goose StatementEnd
DROP TABLE mcp_oauth_clients;
DROP FUNCTION mcp_oauth_clients_writer_guard();
DROP FUNCTION mcp_sign_in_store(uuid, uuid, uuid, text, text, jsonb, jsonb, timestamptz, text[]);
DROP TABLE mcp_sign_in_flows;
DROP TABLE mcp_sign_ins;
DROP FUNCTION mcp_sign_ins_status_guard();
DROP FUNCTION gateway_sealed_columns_key_check();
DROP FUNCTION mcp_sign_in_writer(regclass);
