// SPDX-License-Identifier: Apache-2.0

// Package registryconn owns the registry connections of an org (ADR 0139 decision 9, issue #2005): a private
// package registry, such as Artifactory, at one host and port, and the grants that give it to agents. The tables
// are registry_connections and agent_registry_connections (migration 00163).
//
// The login is sealed to the gateway key when an admin enters it (envelope v2, ADR 0097 decision 12): Store seals
// it with the public key alone, so koinon-api and koinon-reconciler never hold it in clear text. No read of an
// admin returns it, and no audit record or log names it. The reconciler puts a reference to the login in the gateway
// State as a credential of its own kind (gateway.KindRegistry): the org ID, the ID and login_hash, never the
// envelope. A gateway copy will read the envelope from registry_connections with its own role (slice 5), and only it
// can open it.
//
// Nothing uses a connection for a request yet: slice 5 of #1998 adds the login to requests.
package registryconn

import (
	"strings"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/stateracloud/koinon/internal/sealed"
	"github.com/stateracloud/koinon/internal/secretstore"
)

// The table and the sealed column. Both names are part of the AAD binding of every login envelope.
const (
	Table       = "registry_connections"
	LoginColumn = "login"
)

// SealedColumns declares the column of this package that holds envelopes (ADR 0131). The login is sealed to the
// gateway key only (envelope v2), so it is GatewayOnly: no KEK command reads it, the re-seal Job of a gateway key
// rotation moves it, and gateway_recipient_key_in_use counts it.
func SealedColumns() []sealed.Column {
	return []sealed.Column{{Table: Table, Column: LoginColumn, GatewayOnly: true}}
}

// Binding is the AAD binding of the login of connection conn of org org. An envelope copied into another row,
// column or org does not open.
func Binding(org, conn string) secretstore.Binding {
	return secretstore.Binding{OrgID: org, Table: Table, RowID: conn, Column: LoginColumn}
}

// IDPrefix starts the credential ID of a login in the gateway State. The prefix names the kind, so the opener of
// another kind (the forge opener reads "forge-") never takes a login for its own credential.
const IDPrefix = "registry-"

// ID is the credential ID of the login of connection conn in the gateway State.
func ID(conn pgtype.UUID) string { return IDPrefix + conn.String() }

// ParseID returns the connection ID of a credential ID that ID made; ok is false for any other ID.
func ParseID(id string) (conn string, ok bool) {
	rest, found := strings.CutPrefix(id, IDPrefix)
	if !found {
		return "", false
	}
	var u pgtype.UUID
	if u.Scan(rest) != nil || !u.Valid || u.String() != rest {
		return "", false
	}
	return rest, true
}

// CredentialName is the name of the login of connection conn for one agent in the gateway State. Each agent with a
// grant gets its own credential (a credential serves one agent, route.CheckCredentials); all of them name the one
// envelope of the connection.
func CredentialName(org, agent, conn string) string {
	return "org/" + org + "/agent/" + agent + "/registry/" + conn
}
