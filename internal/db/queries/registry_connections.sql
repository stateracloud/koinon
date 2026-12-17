-- SPDX-License-Identifier: Apache-2.0
--
-- Registry connections: the private package registries of an org, and the grants of the org's agents (ADR 0139
-- decision 9, issue #2005). login is an envelope v2 sealed to the gateway key (internal/registryconn); no query
-- opens it. The admin reads (ListRegistryConnections, GetRegistryConnection) never select it: only the reconciler,
-- which puts the ciphertext in the gateway State, reads it (ListGrantedRegistryConnections).
--
-- Every query on an org-owned table takes @org_id and filters on it (TestQueriesAreOrgScoped).

-- name: CreateRegistryConnection :one
INSERT INTO registry_connections (org_id, id, name, host, port, path_prefixes, formats, download_hosts, go_hosts,
                                  placeholders, login_scheme, login_user, login, created_by)
VALUES (@org_id, @id, @name, @host, @port, @path_prefixes, @formats, @download_hosts, @go_hosts,
        @placeholders, @login_scheme, @login_user, @login, sqlc.narg(created_by))
RETURNING org_id, id, name, host, port, path_prefixes, formats, download_hosts, go_hosts, placeholders,
          login_scheme, login_user, created_by, created_at, updated_at;

-- name: GetRegistryConnection :one
SELECT org_id, id, name, host, port, path_prefixes, formats, download_hosts, go_hosts, placeholders,
       login_scheme, login_user, created_by, created_at, updated_at
FROM registry_connections
WHERE org_id = @org_id AND id = @id;

-- name: ListRegistryConnections :many
SELECT org_id, id, name, host, port, path_prefixes, formats, download_hosts, go_hosts, placeholders,
       login_scheme, login_user, created_by, created_at, updated_at
FROM registry_connections
WHERE org_id = @org_id
ORDER BY name, id;

-- name: UpdateRegistryConnection :one
-- login is written only when @set_login is true: an admin who changes the paths does not enter the login again.
-- A change of the scheme needs a new login (the service checks it).
UPDATE registry_connections
SET name = @name, host = @host, port = @port, path_prefixes = @path_prefixes, formats = @formats,
    download_hosts = @download_hosts, go_hosts = @go_hosts, placeholders = @placeholders,
    login_scheme = @login_scheme, login_user = @login_user,
    login = CASE WHEN @set_login::boolean THEN @login::jsonb ELSE login END
WHERE org_id = @org_id AND id = @id
RETURNING org_id, id, name, host, port, path_prefixes, formats, download_hosts, go_hosts, placeholders,
          login_scheme, login_user, created_by, created_at, updated_at;

-- name: DeleteRegistryConnection :execrows
-- The grants go with it (ON DELETE CASCADE).
DELETE FROM registry_connections
WHERE org_id = @org_id AND id = @id;

-- name: GrantRegistryConnection :execrows
-- The agent and the connection must both be of @org_id: the composite foreign keys refuse anything else. A second
-- grant of the same pair changes nothing.
INSERT INTO agent_registry_connections (org_id, agent_id, registry_connection_id, granted_by)
VALUES (@org_id, @agent_id, @registry_connection_id, sqlc.narg(granted_by))
ON CONFLICT DO NOTHING;

-- name: RevokeRegistryConnection :execrows
DELETE FROM agent_registry_connections
WHERE org_id = @org_id AND agent_id = @agent_id AND registry_connection_id = @registry_connection_id;

-- name: ListRegistryConnectionGrants :many
-- The agents that have a grant of one connection.
SELECT agent_id, granted_at
FROM agent_registry_connections
WHERE org_id = @org_id AND registry_connection_id = @registry_connection_id
ORDER BY agent_id;

-- name: ListAgentRegistryConnectionIDs :many
-- The connections of one agent, by ID (the agent's class reads whether the list is empty, ADR 0139 decision 6).
SELECT registry_connection_id
FROM agent_registry_connections
WHERE org_id = @org_id AND agent_id = @agent_id
ORDER BY registry_connection_id;

-- name: ListGrantedRegistryConnections :many
-- The reconciler: each grant of the org with its connection and the sealed login, for the gateway State. The login
-- is ciphertext that only the gateway key opens; login_key_id is the gateway key that the envelope names (the
-- key check trigger keeps it a v2 envelope sealed to an active or retiring key), so the reconciler never parses it.
SELECT g.agent_id, c.id, c.name, c.host, c.port, c.path_prefixes, c.formats, c.download_hosts, c.go_hosts,
       c.placeholders, c.login_scheme, c.login_user, c.login,
       COALESCE(c.login ->> 'recipient_key_id', '')::text AS login_key_id
FROM agent_registry_connections g
JOIN registry_connections c ON c.org_id = g.org_id AND c.id = g.registry_connection_id
WHERE g.org_id = @org_id
ORDER BY g.agent_id, c.id;
