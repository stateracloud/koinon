// SPDX-License-Identifier: Apache-2.0

// Package passportkeys owns the passport signing keys (ADR 0073, amendment of 2026-12-10, P1; migration 00139):
// the table passport_signing_keys and its sealed column.
//
// koinon-gateway makes each key pair (P-256) and seals the private key to its own gateway key ([Gateway]). No
// other process of Koinon ever holds a private passport key (P1.1). koinon-api reads the public keys of the
// published keys ([Table]): it serves them as the JWK set (P3.5), and its verifier reads them (P3.6).
//
// koinon-gateway reads the table every 10 seconds and runs the rotation ([Keeper], P1.5, P1.7); koinon-api runs the
// emergency rotation ([RevokeAll], P1.9). The gateway signs passports in a later slice of #1746.
package passportkeys

import (
	"github.com/stateracloud/koinon/internal/sealed"
	"github.com/stateracloud/koinon/internal/secretstore"
)

// The table, its key column and its sealed column. Each name is part of the AAD binding of the envelopes.
const (
	KeysTable      = "passport_signing_keys"
	KidColumn      = "kid"
	EnvelopeColumn = "envelope"
)

// The states of a key (P1.6). The JWK set holds the keys in Next, Current and Previous; only Current signs.
const (
	Next     = "next"
	Current  = "current"
	Previous = "previous"
	Retired  = "retired"
	Revoked  = "revoked"
)

// Purpose is what the keys of a row sign (ADR 0096, amendment of 2026-12-14 for #1806). Each purpose has its own
// current and next key; a key never changes its purpose.
type Purpose string

const (
	// PurposePassport keys sign passports (ADR 0073). The JWK set at /.well-known/jwks.json holds only them.
	PurposePassport Purpose = "passport"
	// PurposeClientAssertion keys sign the client assertions of private_key_jwt (RFC 7523). They are published
	// only for the OAuth clients that use them.
	PurposeClientAssertion Purpose = "client_assertion"
)

// envelopeColumn is the declaration of the private key envelope.
var envelopeColumn = sealed.Column{Table: KeysTable, Column: EnvelopeColumn, Key: KidColumn, GatewayOnly: true, Install: true}

// SealedColumns declares the column of this package that holds envelopes (ADR 0131).
//
// The private key is sealed to the gateway key (envelope v2), and koinon-api's role cannot read it (P1.3), so the
// column is GatewayOnly: no KEK command reads it. A key belongs to the install, not to an org, so it is an
// Install column: its binding names the org sealed.PlatformName and the row by its kid (P1.2). A gateway key
// rotation does not re-seal it: the gateway makes a new key sealed to the new gateway key ([Gateway.Rotate],
// P1.7). A gateway key that one of them names cannot retire, because gateway_recipient_key_in_use counts them.
func SealedColumns() []sealed.Column {
	return []sealed.Column{envelopeColumn}
}

// Binding is the AAD binding of the envelope of the key kid: the org sealed.PlatformName, the table, the row (the
// kid) and the column. So an envelope opens only in its own key row (P1.2).
func Binding(kid string) secretstore.Binding {
	return envelopeColumn.Binding(sealed.PlatformName, kid)
}
