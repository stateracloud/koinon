// SPDX-License-Identifier: Apache-2.0

package mcpsignin

import (
	"errors"
	"slices"

	"github.com/modelcontextprotocol/go-sdk/oauthex"

	"github.com/stateracloud/koinon/internal/jws"
)

// The client authentication methods (ADR 0096 A6.5; private_key_jwt: the amendment of 2026-12-14 for #1806).
const (
	AuthNone              = "none"
	AuthClientSecretBasic = "client_secret_basic"
	AuthClientSecretPost  = "client_secret_post"
	// AuthPrivateKeyJWT signs a client assertion with a client assertion key of the gateway (RFC 7523). The
	// client has no secret.
	AuthPrivateKeyJWT = "private_key_jwt"
)

// The audiences of the client assertions of private_key_jwt (mcp_oauth_clients.assertion_audience; ADR 0096,
// amendment of 2026-12-14, item 4). A DCR client always uses AudienceIssuer; an admin-entered client may use
// AudienceTokenEndpoint.
const (
	// AudienceIssuer sends the issuer as the aud, as one string, with the typ client-authentication+jwt (RFC
	// 7523 as updated, OpenID Connect Core, FAPI 2.0).
	AudienceIssuer = "issuer"
	// AudienceTokenEndpoint sends the token endpoint URL as the aud, with no typ, for servers that want that. The
	// token endpoint must have the origin of the issuer.
	AudienceTokenEndpoint = "token_endpoint"
)

// AssertionAlg is the algorithm of the client assertions of an EC key: of a DCR client, and of an admin-entered
// client with AssertionKeyEC (ADR 0096, amendment of 2026-12-14, item 4). An RSA key signs with the algorithm of
// AssertionAlgFor.
const AssertionAlg = jws.AlgES256

// The key types of the client assertions of a private_key_jwt client (mcp_oauth_clients.assertion_key; ADR 0096,
// amendment of 2026-12-15 for #1931). A DCR client always has AssertionKeyEC.
const (
	// AssertionKeyEC signs with ES256. The default.
	AssertionKeyEC = "ec"
	// AssertionKeyRSA signs with PS256, or with RS256 when the authorization server lists RS256 and not PS256, for an
	// authorization server that takes an uploaded RSA key or certificate (Auth0, Microsoft Entra ID).
	AssertionKeyRSA = "rsa"
)

// secretMethod says the client authentication method sends a client secret.
func secretMethod(method string) bool {
	return method == AuthClientSecretBasic || method == AuthClientSecretPost
}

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
// can use for the client (none with PKCE, the client secret, or private_key_jwt with ES256).
var ErrNoClientAuth = errors.New("the authorization server accepts none of the client authentication methods that Koinon can use for the client " +
	"(none with PKCE, client_secret_basic, client_secret_post, or private_key_jwt with ES256)")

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
	// The secret of an admin-entered client was cleared with a lost gateway key (ADR 0097, amendment of 2026-12-17):
	// the admin enters it again. A method with no secret does not need it.
	if stored != nil && stored.SecretLostAt != nil && stored.HasSecret() {
		return ClientChoice{}, ErrClientSecretLost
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
// private_key_jwt client uses only that, when the authorization server accepts it and an algorithm of the key type
// of the client (#1806, #1931). A client
// with a secret sends it with the method that the admin chose, when the authorization server accepts it; else
// with client_secret_basic, or with client_secret_post when the server lists only that (A6.5; the amendment of
// 2026-12-10 for #1827).
func storedChoice(as *oauthex.AuthServerMeta, c *Client) (ClientChoice, error) {
	choice := ClientChoice{Kind: ClientStored, ClientID: c.ClientID}
	switch {
	case c.AuthMethod == AuthPrivateKeyJWT && accepts(as, AuthPrivateKeyJWT):
		// The server takes private_key_jwt; without an algorithm of the key, the message names that cause.
		if _, err := AssertionAlgFor(as, c.AssertionKey); err != nil {
			return ClientChoice{}, err
		}
		choice.AuthMethod = AuthPrivateKeyJWT
	case c.AuthMethod == AuthPrivateKeyJWT:
		return ClientChoice{}, ErrNoClientAuth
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

// acceptsAssertion says the authorization server accepts private_key_jwt with an EC key (AssertionAlg), as a DCR
// client signs. A server that lists no signing algorithms limits none (RFC 8414 section 2 gives no default).
func acceptsAssertion(as *oauthex.AuthServerMeta) bool {
	_, err := AssertionAlgFor(as, AssertionKeyEC)
	return accepts(as, AuthPrivateKeyJWT) && err == nil
}
