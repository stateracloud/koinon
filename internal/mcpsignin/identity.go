// SPDX-License-Identifier: Apache-2.0

package mcpsignin

import (
	"errors"
	"slices"

	"github.com/modelcontextprotocol/go-sdk/oauthex"
)

// The client authentication methods of the first slices (ADR 0096, amendment of 2026-12-09, A6.5).
// private_key_jwt comes later, in its own issue.
const (
	AuthNone              = "none"
	AuthClientSecretBasic = "client_secret_basic"
	AuthClientSecretPost  = "client_secret_post"
)

// The sources of a stored client (mcp_oauth_clients.source).
const (
	SourceAdmin = "admin"
	SourceDCR   = "dcr"
)

// ClientKind is how Koinon identifies itself to an authorization server.
type ClientKind string

// The kinds of client identity, in the order of the MCP specification ("Client Registration").
const (
	// ClientStored is a client that the org already has for the issuer: one that an admin entered or, after
	// CIMD, one that the gateway registered by DCR.
	ClientStored ClientKind = "stored"
	// ClientCIMD is the install's client ID metadata document.
	ClientCIMD ClientKind = "cimd"
	// ClientRegister means the gateway registers a client by DCR first (slice 3b of #237).
	ClientRegister ClientKind = "register"
)

// ErrNoClientIdentity: Koinon has no way to identify itself to the authorization server. An admin can enter
// a client for its issuer.
var ErrNoClientIdentity = errors.New("this authorization server offers no client identity that this install can use: " +
	"no client ID metadata document support that it can use, and no dynamic client registration; enter a client for its issuer")

// ErrNoClientAuth: the authorization server accepts none of the client authentication methods that Koinon
// uses now (none with PKCE, or the client secret).
var ErrNoClientAuth = errors.New("the authorization server accepts none of the client authentication methods that Koinon uses " +
	"(none with PKCE, client_secret_basic or client_secret_post)")

// ErrClientIssuer: the stored client belongs to another issuer. A client is never used at another
// authorization server.
var ErrClientIssuer = errors.New("the stored client belongs to another authorization server")

// ClientChoice is the client identity of a sign-in at one authorization server.
type ClientChoice struct {
	Kind ClientKind
	// ClientID is the client ID: the stored client's, or the CIMD URL. Empty for ClientRegister.
	ClientID string
	// AuthMethod is the client authentication of the token requests. Empty for ClientRegister: the
	// registration decides it.
	AuthMethod string
}

// ChooseClient picks the client identity for the authorization server as. stored is the org's client for
// that issuer, or nil. cimdClientID is the install's CIMD client ID, or "" when it has none (see CIMD).
func ChooseClient(as *oauthex.AuthServerMeta, stored *Client, cimdClientID string) (ClientChoice, error) {
	if stored != nil && stored.Issuer != as.Issuer {
		return ClientChoice{}, ErrClientIssuer
	}
	if stored != nil && stored.Source == SourceAdmin {
		return storedChoice(as, stored)
	}
	if as.ClientIDMetadataDocumentSupported && cimdClientID != "" && accepts(as, AuthNone) {
		return ClientChoice{Kind: ClientCIMD, ClientID: cimdClientID, AuthMethod: AuthNone}, nil
	}
	if stored != nil {
		return storedChoice(as, stored)
	}
	if as.RegistrationEndpoint != "" {
		return ClientChoice{Kind: ClientRegister}, nil
	}
	return ClientChoice{}, ErrNoClientIdentity
}

// storedChoice is the stored client c with the authentication that as accepts. A public client uses none. A
// confidential client sends its secret with the method that the admin chose, when the authorization server
// accepts it; else with client_secret_basic, or with client_secret_post when the server lists only that (A6.5;
// the amendment of 2026-12-10 for #1827).
func storedChoice(as *oauthex.AuthServerMeta, c *Client) (ClientChoice, error) {
	choice := ClientChoice{Kind: ClientStored, ClientID: c.ClientID}
	switch {
	case !c.Confidential() && accepts(as, AuthNone):
		choice.AuthMethod = AuthNone
	case !c.Confidential():
		return ClientChoice{}, ErrNoClientAuth
	case c.AuthMethod == AuthClientSecretPost && accepts(as, AuthClientSecretPost):
		choice.AuthMethod = AuthClientSecretPost
	case accepts(as, AuthClientSecretBasic):
		choice.AuthMethod = AuthClientSecretBasic
	case accepts(as, AuthClientSecretPost):
		choice.AuthMethod = AuthClientSecretPost
	default:
		return ClientChoice{}, ErrNoClientAuth
	}
	return choice, nil
}

// accepts says the authorization server accepts the client authentication method. A server that lists no
// methods limits none. This deviates from RFC 8414 section 2, whose default for an omitted
// token_endpoint_auth_methods_supported is client_secret_basic only: a server that omits the list may still
// take a public client (none), and its token endpoint refuses a method that it does not take. ADR 0096, the
// amendment of 2026-12-10 for #1797, item 10, records the choice.
func accepts(as *oauthex.AuthServerMeta, method string) bool {
	return len(as.TokenEndpointAuthMethodsSupported) == 0 || slices.Contains(as.TokenEndpointAuthMethodsSupported, method)
}
