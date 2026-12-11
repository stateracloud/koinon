// SPDX-License-Identifier: Apache-2.0

// Package mcpsignin owns the storage of MCP sign-ins: OAuth sign-ins to remote MCP servers (ADR 0096,
// amendment of 2026-12-09). The tables are mcp_sign_ins, mcp_sign_in_flows and mcp_oauth_clients
// (migration 00135). koinon-api discovers the authorization server of a server, picks the client identity and
// keeps the clients that admins enter (slice 2 of issue #237). Flows runs the browser part of a sign-in in
// koinon-api, and Gateway redeems the code and registers a client by DCR in koinon-gateway (slice 3b, #1799).
package mcpsignin

import "github.com/stateracloud/koinon/internal/sealed"

// The tables and the sealed columns of this package. Each name is part of the AAD binding of the
// envelopes in it.
const (
	SignInsTable                  = "mcp_sign_ins"
	AccessTokenColumn             = "access_token"
	RefreshTokenColumn            = "refresh_token"
	FlowsTable                    = "mcp_sign_in_flows"
	CodeVerifierColumn            = "code_verifier"
	ClientsTable                  = "mcp_oauth_clients"
	ClientSecretColumn            = "client_secret"
	RegistrationAccessTokenColumn = "registration_access_token"
)

// SealedColumns declares the columns of this package that hold envelopes (ADR 0131).
//
// The tokens, the client secrets and the registration access tokens are sealed to the gateway key
// (envelope v2) and koinon-api's role cannot read them (ADR 0096 A1.1, A1.4, A6.3), so they are
// GatewayOnly: no KEK command reads them. The re-seal Job of a gateway key rotation moves them
// (gatewaykeys.Resealer), and a gateway key that one of them names cannot retire (gateway_recipient_key_in_use
// counts them). The PKCE verifier of a pending flow is sealed under the KEK (A6.1). When keys forget loses its KEK, the flow expires at
// once and the person starts the sign-in again (A1.7).
func SealedColumns() []sealed.Column {
	return []sealed.Column{
		{Table: SignInsTable, Column: AccessTokenColumn, GatewayOnly: true},
		{Table: SignInsTable, Column: RefreshTokenColumn, GatewayOnly: true},
		{Table: FlowsTable, Column: CodeVerifierColumn, Lost: sealed.Lost{Mark: "expires_at = now()", Summary: "mcpSignInFlows"}, Secrets: sealed.WholeSecret},
		{Table: ClientsTable, Column: ClientSecretColumn, GatewayOnly: true},
		{Table: ClientsTable, Column: RegistrationAccessTokenColumn, GatewayOnly: true},
	}
}
