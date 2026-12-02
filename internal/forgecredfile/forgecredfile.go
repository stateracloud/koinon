// SPDX-License-Identifier: Apache-2.0

// Package forgecredfile names the sealed credential of an agent's forge token and the binding of its
// envelope (#1086 part C, ADR 0097 decision 12, slice 1d of #1610). It holds no key and opens nothing:
// the reconciler seals the token and stores the envelope, the gateway fetches and opens it, and neither
// may drift from the other. The package keeps its old name; no file is written any more.
//
// A forge credential is named by the State as (org ID, credential ID, hash):
//
//	credential ID  forge-<agent ID>        one for each agent, the same for every seal of its token
//	hash           sha256:<hex>            of the envelope bytes, so a new seal is a new name
//
// The ID carries the agent ID because the binding of the envelope names it. The name is not trusted: a
// wrong org or agent ID makes the envelope fail to open, and the gateway also checks that the agent ID is
// the agent of the route that names the credential.
package forgecredfile

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/stateracloud/koinon/internal/secretstore"
)

// The table and the column of the binding. No column stores the token: the reconciler mints it from the
// forge connection and seals it at once. The names only make the binding differ from every stored secret.
const (
	AgentsTable = "agents"
	TokenColumn = "forge_token"
)

// IDPrefix starts the credential ID of every forge credential.
const IDPrefix = "forge-"

// Binding is the AAD binding of an agent's forge token.
func Binding(org, agent string) secretstore.Binding {
	return secretstore.Binding{OrgID: org, Table: AgentsTable, RowID: agent, Column: TokenColumn}
}

// ID is the credential ID of an agent's forge token.
func ID(agent pgtype.UUID) string { return IDPrefix + agent.String() }

// ParseID reads the agent ID from a forge credential ID. It reports false for any other ID.
func ParseID(id string) (agent string, ok bool) {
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

// Hash is the hash that names an envelope: "sha256:" and the hex of its bytes.
func Hash(envelope []byte) string {
	sum := sha256.Sum256(envelope)
	return "sha256:" + hex.EncodeToString(sum[:])
}
