// SPDX-License-Identifier: Apache-2.0

// Package migrations embeds the goose SQL migrations. File names are
// zero-padded (NNNNN_name.sql) so goose and sqlc read them in the same order.
package migrations

import (
	"context"
	"database/sql"
	"embed"
	"fmt"
	"strings"
)

// FS holds every migration file.
//
//go:embed *.sql
var FS embed.FS

// InstallAuditWriterRole is the NOLOGIN group role that may insert into the install audit chain
// (ADR 0100 decision 1.1a). The chart creates it; the migrate role has no CREATEROLE.
const InstallAuditWriterRole = "koinon_install_audit_writer"

// Execer is what GrantInstallAuditWriter needs of *sql.DB, *sql.Conn and *sql.Tx.
type Execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// CheckInstallAuditWriter reports whether the role InstallAuditWriterRole exists (nil when it does).
// It needs no table, so "koinon-api migrate --require-install-writer" runs it before the
// migrations: a failed Job leaves the schema as it was. The migration does not check koinon-api's
// membership: it connects as another role, often another identity (workload identity, a pooler), and
// cannot know koinon-api's login; koinon-api checks its own (audit.InstallWriterCheck, ADR 0100
// decision 1.1a, maintainer decision 2026-11-07).
func CheckInstallAuditWriter(ctx context.Context, db Execer) error {
	var exists bool
	if err := db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = $1)`, InstallAuditWriterRole).Scan(&exists); err != nil {
		return err
	}
	if !exists {
		return fmt.Errorf("the role %s does not exist", InstallAuditWriterRole)
	}
	return nil
}

// GrantInstallAuditWriter gives InstallAuditWriterRole its privileges on the install audit tables
// and reports whether it did: false when the role or the tables (migrations 00066, 00068) do not exist yet.
// It runs as the table owner after the goose migrations on every migrate, and alone in "koinon-api
// migrate --grants-only", and is idempotent. It is not part of migration 00066 because on a Helm
// upgrade of a CloudNativePG cluster the migrate hook runs before the updated Cluster (which adds the
// role as a managed role) reaches the API server: a migration that needs the role would abort the
// upgrade before the role can appear. So the chart's post-upgrade hook (and Argo CD PostSync hook)
// runs --grants-only, which waits for the role and then grants (ADR 0100 decision 1.1a).
func GrantInstallAuditWriter(ctx context.Context, db Execer) (bool, error) {
	var exists bool
	if err := db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = $1)
		AND to_regclass('install_audit_events') IS NOT NULL
		AND to_regclass('install_audit_chain_head') IS NOT NULL
		AND to_regclass('install_audit_anchor_heads') IS NOT NULL`, InstallAuditWriterRole).Scan(&exists); err != nil {
		return false, err
	}
	if !exists {
		return false, nil
	}
	for _, stmt := range []string{
		`GRANT INSERT ON install_audit_events TO ` + InstallAuditWriterRole,
		`GRANT SELECT ON install_audit_events, install_audit_chain_head TO ` + InstallAuditWriterRole,
		// The anchors' heads (migration 00068, ADR 0100 decision 4.1).
		`GRANT INSERT, SELECT ON install_audit_anchor_heads TO ` + InstallAuditWriterRole,
	} {
		if _, err := db.ExecContext(ctx, stmt); err != nil {
			return false, err
		}
	}
	return true, nil
}

// GatewayRole is the NOLOGIN group role of koinon-gateway's database login (ADR 0097 decision 5,
// #278). It is the gateway's only database privilege: it reads what the leak guard decides on,
// writes the guard's own state and inserts the call log, and nothing else. It cannot read a
// provider key, a secret or an approval. On mcp_servers and connections it holds column-level grants
// that leave out the sealed credential columns (mcp_servers.credential, connections.secret_envelope):
// the gateway is the only process that may later hold the key to open them (ADR 0097 decision 5), so
// it needs no read of them, and a column added later is not readable until it is named here. The
// chart creates the role and makes the gateway's login a member (S4b of #278). The grant runs on every
// migrate and in --grants-only without waiting for the role, so a role that appears later gets its
// grants at the next run; until then the gateway refuses every org call (fail closed). The migrate
// role has no CREATEROLE.
const GatewayRole = "koinon_gateway"

// GatewayMCPServerColumns are the columns of mcp_servers the gateway may read: every column except the
// sealed `credential`. The guard's query GetServedMCPServerForGuard selects exactly these; specs in
// internal/mcpguard keep the query, the row conversion and the database equal to it.
var GatewayMCPServerColumns = []string{
	"org_id", "id", "name", "url", "transport", "credential_header", "credential_prefix", "source",
	"managed_by_secret", "declared_version", "removed_at", "disabled_reason", "health", "health_reason",
	"health_checked_at", "health_since", "consecutive_failures", "tools_synced_at", "created_by",
	"created_at", "updated_at", "kind", "exposes_untrusted_input", "exposes_private_data",
	"code_host_connection_id", "credential_lost_at", "admin_disabled_at", "admin_disabled_by",
	"admin_disabled_note", "admin_disabled_under_by", "admin_disabled_under_note", "ca_bundle",
	"insecure_skip_verify", "show_unreviewed_tools", "unreviewed_tools_capped_at", "sign_in_required",
	"passport",
}

// GatewayConnectionColumns are the columns of connections the gateway may read. The guard joins
// connections to the code-host scope (ListOrgCodeHostRepos) and reads only these four: it never reads
// the sealed secret_envelope, the secret's name or the connection's config.
var GatewayConnectionColumns = []string{"org_id", "id", "removed_at", "secret_fingerprint"}

// GatewaySignInRefreshColumns are the columns of mcp_sign_ins the gateway may UPDATE: the refresh columns of ADR
// 0096 A1.4 (the token envelopes, the expiry, the granted scopes, the status, the last refresh, the last error, the
// refresh version and the refresh lease). It never writes the owner, the server, the issuer, the resource or the
// signer. A trigger limits the status it may set (mcp_sign_ins_status_guard, migration 00135).
var GatewaySignInRefreshColumns = []string{
	"access_token", "refresh_token", "expires_at", "scopes", "status", "refreshed_at", "last_error",
	"refresh_version", "lease_holder", "lease_until",
}

// GatewaySignInFlowColumns are the columns of mcp_sign_in_flows the gateway may read: the inputs of the token
// request (ADR 0096 A1.4, A6.2), never the PKCE verifier, the state or the person.
var GatewaySignInFlowColumns = []string{
	"org_id", "id", "mcp_server_id", "issuer", "resource", "redirect_uri", "scopes", "expires_at",
}

// GatewayOAuthClientUpdateColumns are the columns of mcp_oauth_clients the gateway may UPDATE, on the rows it
// registered by DCR (a trigger refuses the others). It never changes the issuer or the source of a row.
var GatewayOAuthClientUpdateColumns = []string{
	"client_id", "token_endpoint_auth_method", "client_secret", "client_secret_expires_at",
	"registration_access_token", "registration_client_uri",
}

// SignInStoreFunction is the signature of the function that stores a redeemed MCP sign-in (ADR 0096 A1.4; the
// client ID is the last argument since #1800). Only GatewayRole may call it.
const SignInStoreFunction = "mcp_sign_in_store(uuid, uuid, uuid, uuid, text, text, jsonb, jsonb, timestamptz, text[], text)"

// DCRClientStoreFunction is the signature of the function that stores a client that the gateway registered by DCR
// (ADR 0096 A6.3, migration 00138). Only GatewayRole may call it.
const DCRClientStoreFunction = "mcp_oauth_client_store_dcr(uuid, uuid, uuid, text, text, text, jsonb, timestamptz, jsonb, text)"

// gatewayGrants are the privileges of GatewayRole. Each line names why the gateway needs it.
var gatewayGrants = []string{
	// The guard identifies the server and reads the code-host connection's scope (mcpguard,
	// orgsettings.LeakGuardOf), by named columns: the sealed credential columns are not among them.
	`GRANT SELECT (` + strings.Join(GatewayMCPServerColumns, ", ") + `) ON mcp_servers TO ` + GatewayRole,
	`GRANT SELECT (` + strings.Join(GatewayConnectionColumns, ", ") + `) ON connections TO ` + GatewayRole,
	// The guard identifies the caller, reads the tool declarations, the org's leak-guard settings and the
	// code-host scope (mcpguard, orgsettings.LeakGuardOf).
	`GRANT SELECT ON orgs, agents, mcp_tools, runs, agent_sandboxes,
		org_settings, org_fetch_trusted_hosts, org_code_host_repos, org_code_host_readings TO ` + GatewayRole,
	// The guard reads the fetch hosts that an agent's active version declares (#1894), and no other
	// column of the version.
	`GRANT SELECT (org_id, id, fetch_hosts) ON agent_versions TO ` + GatewayRole,
	// The guard's own state: sessions, fingerprints, open calls, the feed, the decision record.
	`GRANT SELECT, INSERT, UPDATE, DELETE ON leak_guard_sessions, leak_guard_fingerprints, leak_guard_runs, leak_guard_open_calls, leak_guard_decisions TO ` + GatewayRole,
	// The call log: insert only.
	`GRANT INSERT ON mcp_call_log TO ` + GatewayRole,
	// The per-run idempotency records of MCP writes (#1899): the gateway's own state, which it starts, finishes,
	// reads and prunes.
	`GRANT SELECT, INSERT, UPDATE, DELETE ON mcp_write_records TO ` + GatewayRole,
	// The gateway's own key (ADR 0097 12.3): the public rows it checks its private key against, the
	// install ID that binds a KMS-wrapped key, and its report that it loaded a key. The report is an
	// insert and a refresh of one column.
	`GRANT SELECT ON gateway_recipient_keys, install_identity, kek_bound_only TO ` + GatewayRole,
	`GRANT SELECT, INSERT ON gateway_recipient_key_loads TO ` + GatewayRole,
	`GRANT UPDATE (loaded_at) ON gateway_recipient_key_loads TO ` + GatewayRole,
	// MCP sign-ins (ADR 0096 A1.4): the gateway reads a sign-in for the upstream call and refreshes it. It stores a
	// redeemed sign-in only through the store function, which takes the org, the owner and the server from the
	// pending flow. It has no INSERT and no DELETE on the sign-ins.
	`GRANT SELECT ON mcp_sign_ins TO ` + GatewayRole,
	`GRANT UPDATE (` + strings.Join(GatewaySignInRefreshColumns, ", ") + `) ON mcp_sign_ins TO ` + GatewayRole,
	`GRANT EXECUTE ON FUNCTION ` + SignInStoreFunction + ` TO ` + GatewayRole,
	// The inputs of the token request from the pending flow, not its PKCE verifier (A6.2).
	`GRANT SELECT (` + strings.Join(GatewaySignInFlowColumns, ", ") + `) ON mcp_sign_in_flows TO ` + GatewayRole,
	// The client identity of an issuer, and the registrations the gateway makes by DCR (A6.3). It adds a
	// registration only through the store function, which writes its audit event in the same transaction.
	`GRANT SELECT ON mcp_oauth_clients TO ` + GatewayRole,
	`GRANT EXECUTE ON FUNCTION ` + DCRClientStoreFunction + ` TO ` + GatewayRole,
	`GRANT UPDATE (` + strings.Join(GatewayOAuthClientUpdateColumns, ", ") + `) ON mcp_oauth_clients TO ` + GatewayRole,
	// The passport signing keys (ADR 0073 P1.3, P1.5): the gateway reads its keys, the envelope too, and adds a key
	// or changes a state only through the store and rotate functions. It has no INSERT, UPDATE or DELETE on the table.
	`GRANT SELECT ON passport_signing_keys TO ` + GatewayRole,
	`GRANT EXECUTE ON FUNCTION ` + PassportKeyStoreFunction + ` TO ` + GatewayRole,
	`GRANT EXECUTE ON FUNCTION ` + PassportKeyRotateFunction + ` TO ` + GatewayRole,
	// The registry connections and their grants (ADR 0139 decision 9, migration 00163): a gateway copy reads the
	// sealed login that the State names, by org, ID and login_hash, and opens it with the gateway key. It writes
	// nothing.
	`GRANT SELECT ON registry_connections, agent_registry_connections TO ` + GatewayRole,
}

// PassportKeyStoreFunction is the store function of the passport signing keys (migration 00139), with its
// argument types: only GatewayRole may execute it (ADR 0073 P1.3).
const PassportKeyStoreFunction = `passport_signing_key_store(text, jsonb, jsonb, text)`

// PassportKeyRotateFunction is the rotate function of the signing keys of one purpose and algorithm (ADR 0096,
// amendments for #1806 and #1931), with its argument types: only GatewayRole may execute it (ADR 0073 P1.3, P1.7).
const PassportKeyRotateFunction = `passport_signing_key_rotate(text, text, text, jsonb, jsonb, bytea, text)`

// PassportKeyNextDueFunction gives the earliest time at which the next key of a purpose and an algorithm becomes
// current (issue #1964). koinon-api runs it for the OAuth clients page; it gives a time, never an envelope column.
const PassportKeyNextDueFunction = `passport_signing_key_next_due(text, text)`

// GatewayKeyAdminRole is the NOLOGIN group role of the gateway key-admin Job's login (ADR 0097 12.3,
// 12.4). It is the only role that may INSERT a public key or move its state. It has no read of the
// sealed credential column: it asks gateway_recipient_key_in_use for a count.
const GatewayKeyAdminRole = "koinon_gateway_key_admin"

// GatewayResealRole is the NOLOGIN group role of the re-seal Job's login (ADR 0097 12.4). Its grant is
// the one the compare-and-swap needs: SELECT on org_id, id and the sealed columns and UPDATE of the sealed
// columns of mcp_servers, mcp_sign_ins and mcp_oauth_clients, and the public rows to find the active key.
// Nothing else.
const GatewayResealRole = "koinon_gateway_reseal"

var gatewayKeyAdminGrants = []string{
	// Insert a pending key, move its state, read the gateway's reports, and bind the wrapped key to the
	// install (the install ID and the bound-only marker are read by the wrapper).
	`GRANT SELECT, INSERT ON gateway_recipient_keys TO ` + GatewayKeyAdminRole,
	`GRANT UPDATE (state, activated_at, retiring_at, retired_at) ON gateway_recipient_keys TO ` + GatewayKeyAdminRole,
	`GRANT SELECT ON gateway_recipient_key_loads, install_identity, kek_bound_only TO ` + GatewayKeyAdminRole,
	`GRANT EXECUTE ON FUNCTION gateway_recipient_key_in_use(text) TO ` + GatewayKeyAdminRole,
	// The counts of keys status: what names a key, by kind (migration 00136), never a value.
	`GRANT EXECUTE ON FUNCTION gateway_recipient_key_usage(text) TO ` + GatewayKeyAdminRole,
	// The forget of a lost gateway key (ADR 0097, amendment of 2026-12-17): one definer function makes every change.
	`GRANT EXECUTE ON FUNCTION gateway_recipient_key_forget(text, text) TO ` + GatewayKeyAdminRole,
}

var gatewayResealGrants = []string{
	`GRANT SELECT ON gateway_recipient_keys, install_identity, kek_bound_only TO ` + GatewayResealRole,
	`GRANT SELECT (org_id, id, credential) ON mcp_servers TO ` + GatewayResealRole,
	`GRANT UPDATE (credential) ON mcp_servers TO ` + GatewayResealRole,
	// The sealed columns of the MCP sign-ins and of the OAuth clients (ADR 0096 A1.4, A1.7).
	`GRANT SELECT (org_id, id, access_token, refresh_token) ON mcp_sign_ins TO ` + GatewayResealRole,
	`GRANT UPDATE (access_token, refresh_token) ON mcp_sign_ins TO ` + GatewayResealRole,
	`GRANT SELECT (org_id, id, client_secret, registration_access_token) ON mcp_oauth_clients TO ` + GatewayResealRole,
	`GRANT UPDATE (client_secret, registration_access_token) ON mcp_oauth_clients TO ` + GatewayResealRole,
	// The sealed login of a registry connection (ADR 0139 decision 9, migration 00163).
	`GRANT SELECT (org_id, id, login) ON registry_connections TO ` + GatewayResealRole,
	`GRANT UPDATE (login) ON registry_connections TO ` + GatewayResealRole,
}

// GrantGatewayKeyRoles gives GatewayKeyAdminRole and GatewayResealRole their privileges and returns the
// roles it granted. A role that does not exist is skipped (the chart creates them only with the gateway key
// switch), so the next migrate or --grants-only run grants it once it does. When the shared application role
// (AppRole) exists, it also narrows that role again on the gateway key tables and on the MCP sign-in tables
// (grantAppMCPSignIns).
func GrantGatewayKeyRoles(ctx context.Context, db Execer) ([]string, error) {
	var granted []string
	// The shared application role keeps SELECT only. Default privileges may have given it more after the
	// migration ran (the role can appear later), so close it again on every run.
	var appExists bool
	if err := db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'koinon_app')`).Scan(&appExists); err != nil {
		return granted, err
	}
	if appExists {
		for _, stmt := range []string{
			`REVOKE INSERT, UPDATE, DELETE, TRUNCATE ON gateway_recipient_keys FROM koinon_app`,
			`REVOKE INSERT, UPDATE, DELETE, TRUNCATE ON gateway_recipient_key_loads FROM koinon_app`,
			`REVOKE EXECUTE ON FUNCTION gateway_recipient_key_in_use(text) FROM koinon_app`,
			`REVOKE EXECUTE ON FUNCTION gateway_recipient_key_usage(text) FROM koinon_app`,
			`REVOKE EXECUTE ON FUNCTION gateway_recipient_key_forget(text, text) FROM koinon_app`,
		} {
			if _, err := db.ExecContext(ctx, stmt); err != nil {
				return granted, err
			}
		}
		if err := grantAppMCPSignIns(ctx, db); err != nil {
			return granted, err
		}
		if err := grantAppPassportKeys(ctx, db); err != nil {
			return granted, err
		}
		if err := grantAppRegistryConnections(ctx, db); err != nil {
			return granted, err
		}
	}
	for _, r := range []struct {
		role   string
		grants []string
	}{{GatewayKeyAdminRole, gatewayKeyAdminGrants}, {GatewayResealRole, gatewayResealGrants}} {
		var exists bool
		if err := db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = $1)`, r.role).Scan(&exists); err != nil {
			return granted, err
		}
		if !exists {
			continue
		}
		for _, stmt := range r.grants {
			if _, err := db.ExecContext(ctx, stmt); err != nil {
				return granted, err
			}
		}
		granted = append(granted, r.role)
	}
	return granted, nil
}

// AppSignInColumns are the columns of mcp_sign_ins the shared application role (koinon-api) may read: every
// column but the two token envelopes (ADR 0096 A1.4). It updates only the status, to `revoked` (a trigger
// limits the value), and deletes a row. It never inserts a sign-in.
var AppSignInColumns = []string{
	"org_id", "id", "owner_kind", "owner_id", "mcp_server_id", "issuer", "resource", "signed_in_by", "signed_in_at",
	"expires_at", "scopes", "status", "refreshed_at", "last_error", "refresh_version", "lease_holder", "lease_until",
	"created_at", "updated_at", "has_refresh_token", "client_id",
}

// AppSignInFlowUpdateColumns are the columns of a pending flow the shared application role may UPDATE: the
// key commands rewrap the verifier, keys forget expires the flow of a lost verifier, and the callback claims the
// flow (claimed_at, migration 00138). It never changes the org, the server, the issuer or the resource of a flow,
// which the gateway uses for the token request.
var AppSignInFlowUpdateColumns = []string{"code_verifier", "expires_at", "claimed_at"}

// AppOAuthClientColumns are the columns of mcp_oauth_clients the shared application role may read: never the
// client secret or the registration access token.
var AppOAuthClientColumns = []string{
	"org_id", "id", "issuer", "source", "client_id", "token_endpoint_auth_method", "assertion_audience",
	"assertion_key", "client_secret_expires_at", "registration_client_uri", "created_by", "created_at", "updated_at",
	"secret_lost_at",
}

// AppOAuthClientInsertColumns and AppOAuthClientUpdateColumns are what koinon-api writes of an admin-entered
// client (a trigger refuses its write to a DCR row). The secret is sealed to the gateway key.
var (
	AppOAuthClientInsertColumns = []string{
		"org_id", "id", "issuer", "source", "client_id", "token_endpoint_auth_method", "assertion_audience", "assertion_key",
		"client_secret", "client_secret_expires_at", "created_by",
	}
	AppOAuthClientUpdateColumns = []string{
		"client_id", "token_endpoint_auth_method", "assertion_audience", "assertion_key", "client_secret",
		"client_secret_expires_at",
	}
)

// appColumnGrant is one privilege of the shared application role on one table. all grants it on the whole
// table; otherwise cols are the only columns that may have it.
type appColumnGrant struct {
	table, priv string
	all         bool
	cols        []string
}

var appMCPSignInGrants = []appColumnGrant{
	{table: "mcp_sign_ins", priv: "SELECT", cols: AppSignInColumns},
	{table: "mcp_sign_ins", priv: "INSERT"},
	{table: "mcp_sign_ins", priv: "UPDATE", cols: []string{"status"}},
	{table: "mcp_sign_ins", priv: "DELETE", all: true},
	{table: "mcp_sign_in_flows", priv: "SELECT", all: true},
	{table: "mcp_sign_in_flows", priv: "INSERT", all: true},
	{table: "mcp_sign_in_flows", priv: "UPDATE", cols: AppSignInFlowUpdateColumns},
	{table: "mcp_sign_in_flows", priv: "DELETE", all: true},
	{table: "mcp_oauth_clients", priv: "SELECT", cols: AppOAuthClientColumns},
	{table: "mcp_oauth_clients", priv: "INSERT", cols: AppOAuthClientInsertColumns},
	{table: "mcp_oauth_clients", priv: "UPDATE", cols: AppOAuthClientUpdateColumns},
	{table: "mcp_oauth_clients", priv: "DELETE", all: true},
	// The audit events of stored sign-ins and DCR clients (migration 00138): koinon-api writes each event and
	// deletes its row. Only the store functions add a row.
	{table: "mcp_sign_in_pending_audits", priv: "SELECT", all: true},
	{table: "mcp_sign_in_pending_audits", priv: "DELETE", all: true},
	{table: "mcp_sign_in_pending_audits", priv: "INSERT"},
	{table: "mcp_sign_in_pending_audits", priv: "UPDATE"},
}

// grantAppMCPSignIns gives the shared application role its privileges on the MCP sign-in tables (ADR 0096
// A1.4). It is the only place that sets them: migration 00135 grants that role nothing. Default privileges give
// the role DML on every new table, so this narrows each privilege to its columns again on every migrate.
func grantAppMCPSignIns(ctx context.Context, db Execer) error {
	return narrowApp(ctx, db, []string{
		`REVOKE TRUNCATE, REFERENCES, TRIGGER ON mcp_sign_ins, mcp_sign_in_flows, mcp_oauth_clients, mcp_sign_in_pending_audits FROM ` + AppRole,
		`REVOKE EXECUTE ON FUNCTION ` + SignInStoreFunction + ` FROM ` + AppRole,
		`REVOKE EXECUTE ON FUNCTION ` + DCRClientStoreFunction + ` FROM ` + AppRole,
	}, appMCPSignInGrants)
}

// AppPassportKeyColumns are the columns of passport_signing_keys the shared application role may read: every
// column but the envelope (ADR 0073 P1.3). koinon-api serves the JWK set from them and its verifier reads them
// (P3.5, P3.6).
var AppPassportKeyColumns = []string{
	"kid", "alg", "public_jwk", "state", "created_at", "current_at", "previous_at", "retired_at", "revoked_at", "updated_at",
	"purpose", "x509_certificate",
}

var appPassportKeyGrants = []appColumnGrant{
	{table: "passport_signing_keys", priv: "SELECT", cols: AppPassportKeyColumns},
	{table: "passport_signing_keys", priv: "INSERT"},
	// The emergency rotation sets keys to revoked (P1.9); a trigger refuses any other state.
	{table: "passport_signing_keys", priv: "UPDATE", cols: []string{"state"}},
}

// grantAppPassportKeys gives the shared application role its privileges on the passport signing keys (ADR 0073
// P1.3): SELECT of the public columns, UPDATE of the state column and EXECUTE of the next-key time function
// (PassportKeyNextDueFunction), and nothing else. It is the only place that
// sets them: migration 00139 grants that role nothing, and default privileges give it DML on the table, so this
// narrows it again on every migrate. koinon-api, the reconciler and koinon-agentd share the role, so none of them
// can add a key, read an envelope or run the store or rotate function.
func grantAppPassportKeys(ctx context.Context, db Execer) error {
	return narrowApp(ctx, db, []string{
		`REVOKE DELETE, TRUNCATE, REFERENCES, TRIGGER ON passport_signing_keys FROM ` + AppRole,
		`REVOKE EXECUTE ON FUNCTION ` + PassportKeyStoreFunction + ` FROM ` + AppRole,
		`REVOKE EXECUTE ON FUNCTION ` + PassportKeyRotateFunction + ` FROM ` + AppRole,
		`GRANT EXECUTE ON FUNCTION ` + PassportKeyNextDueFunction + ` TO ` + AppRole,
	}, appPassportKeyGrants)
}

// AppRegistryConnectionColumns are the columns of registry_connections the shared application role may read:
// every column but the sealed login (ADR 0139 decision 9, as ADR 0096 A1.4 for the sign-in tokens). login_hash
// names the stored envelope for the gateway State.
var AppRegistryConnectionColumns = []string{
	"org_id", "id", "name", "host", "port", "path_prefixes", "formats", "download_hosts", "go_hosts", "placeholders",
	"login_scheme", "login_user", "login_hash", "login_lost_at", "created_by", "created_at", "updated_at",
}

// AppRegistryConnectionUpdateColumns are the columns of registry_connections the shared application role may
// UPDATE: what an admin changes, the sealed login among them. It writes the login and never reads it.
var AppRegistryConnectionUpdateColumns = []string{
	"name", "host", "port", "path_prefixes", "formats", "download_hosts", "go_hosts", "placeholders", "login_scheme",
	"login_user", "login",
}

var appRegistryConnectionGrants = []appColumnGrant{
	{table: "registry_connections", priv: "SELECT", cols: AppRegistryConnectionColumns},
	{table: "registry_connections", priv: "INSERT", all: true},
	{table: "registry_connections", priv: "UPDATE", cols: AppRegistryConnectionUpdateColumns},
	{table: "registry_connections", priv: "DELETE", all: true},
	{table: "agent_registry_connections", priv: "SELECT", all: true},
	{table: "agent_registry_connections", priv: "INSERT", all: true},
	{table: "agent_registry_connections", priv: "DELETE", all: true},
}

// grantAppRegistryConnections gives the shared application role its privileges on the registry connections
// (migration 00163). It is the only place that sets them: default privileges give the role DML on each new
// table, so this narrows it again on every migrate. koinon-api and the reconciler share the role, so neither can
// read a sealed login.
func grantAppRegistryConnections(ctx context.Context, db Execer) error {
	return narrowApp(ctx, db, []string{
		`REVOKE TRUNCATE, REFERENCES, TRIGGER ON registry_connections, agent_registry_connections FROM ` + AppRole,
		`REVOKE UPDATE ON agent_registry_connections FROM ` + AppRole,
		`REVOKE EXECUTE ON FUNCTION registry_connections_login_hash() FROM ` + AppRole,
		`REVOKE EXECUTE ON FUNCTION registry_connections_login_follows() FROM ` + AppRole,
	}, appRegistryConnectionGrants)
}

// narrowApp runs the statements stmts, then sets each privilege of grants on the shared application role. A
// whole-table grant is revoked only when it is there: a revoke also removes the column grants, and a running
// koinon-api must not lose them on every migrate. A column added later gets no privilege until it is named in
// grants.
func narrowApp(ctx context.Context, db Execer, stmts []string, grants []appColumnGrant) error {
	for _, stmt := range stmts {
		if _, err := db.ExecContext(ctx, stmt); err != nil {
			return err
		}
	}
	for _, g := range grants {
		if g.all {
			if _, err := db.ExecContext(ctx, `GRANT `+g.priv+` ON `+g.table+` TO `+AppRole); err != nil {
				return err
			}
			continue
		}
		var wide bool
		if err := db.QueryRowContext(ctx, `SELECT has_table_privilege($1, $2, $3)`, AppRole, g.table, g.priv).Scan(&wide); err != nil {
			return err
		}
		if wide {
			if _, err := db.ExecContext(ctx, `REVOKE `+g.priv+` ON `+g.table+` FROM `+AppRole); err != nil {
				return err
			}
		}
		var list string
		if err := db.QueryRowContext(ctx, `SELECT coalesce(string_agg(column_name::text, ',' ORDER BY ordinal_position), '')
			FROM information_schema.columns WHERE table_schema = current_schema() AND table_name = $1`, g.table).Scan(&list); err != nil {
			return err
		}
		allowed := map[string]bool{}
		for _, c := range g.cols {
			allowed[c] = true
		}
		var others []string
		for c := range strings.SplitSeq(list, ",") {
			if c != "" && !allowed[c] {
				others = append(others, c)
			}
		}
		if len(others) > 0 {
			if _, err := db.ExecContext(ctx, `REVOKE `+g.priv+` (`+strings.Join(others, ", ")+`) ON `+g.table+` FROM `+AppRole); err != nil {
				return err
			}
		}
		if len(g.cols) > 0 {
			if _, err := db.ExecContext(ctx, `GRANT `+g.priv+` (`+strings.Join(g.cols, ", ")+`) ON `+g.table+` TO `+AppRole); err != nil {
				return err
			}
		}
	}
	return nil
}

// AppRole is the shared application role of koinon-api, koinon-reconciler and koinon-agentd (the chart's CNPG
// bootstrap creates it, ADR 0003). It holds DML on new tables by default privileges.
const AppRole = "koinon_app"

// GrantGateway gives GatewayRole its privileges and reports whether it did: false when the role does
// not exist yet. Like GrantInstallAuditWriter it runs as the table owner after the goose migrations on
// every migrate and in "migrate --grants-only", and is idempotent: on a Helm upgrade of a
// CloudNativePG cluster the role may appear only after the migrate hook.
func GrantGateway(ctx context.Context, db Execer) (bool, error) {
	var exists bool
	if err := db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = $1)`, GatewayRole).Scan(&exists); err != nil {
		return false, err
	}
	if !exists {
		return false, nil
	}
	// An earlier version granted whole-table SELECT on mcp_servers and connections. Drop it, so a database
	// that has it ends with the column grants and nothing wider. Only when it is there: a revoke also
	// removes the column grants, and a running gateway must not lose them on every migrate.
	for _, table := range []string{"mcp_servers", "connections"} {
		var wide bool
		if err := db.QueryRowContext(ctx, `SELECT has_table_privilege($1, $2, 'SELECT')`, GatewayRole, table).Scan(&wide); err != nil {
			return false, err
		}
		if wide {
			if _, err := db.ExecContext(ctx, `REVOKE SELECT ON `+table+` FROM `+GatewayRole); err != nil {
				return false, err
			}
		}
	}
	// An earlier version let the gateway INSERT a DCR client itself. It stores one through the store function
	// now (migration 00138), so the INSERT goes.
	var insert bool
	if err := db.QueryRowContext(ctx, `SELECT has_table_privilege($1, 'mcp_oauth_clients', 'INSERT')`, GatewayRole).Scan(&insert); err != nil {
		return false, err
	}
	if insert {
		if _, err := db.ExecContext(ctx, `REVOKE INSERT ON mcp_oauth_clients FROM `+GatewayRole); err != nil {
			return false, err
		}
	}
	for _, stmt := range gatewayGrants {
		if _, err := db.ExecContext(ctx, stmt); err != nil {
			return false, err
		}
	}
	return true, nil
}
