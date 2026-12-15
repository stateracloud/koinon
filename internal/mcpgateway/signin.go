// SPDX-License-Identifier: Apache-2.0

package mcpgateway

import (
	"context"
	"errors"
	"strings"

	"github.com/stateracloud/koinon/internal/gateway"
	"github.com/stateracloud/koinon/internal/gateway/credkind"
)

// CredentialSignIn is the kind of an MCP sign-in token (ADR 0096). The scrub removes it by value, with the refresh
// token of the same sign-in.
var CredentialSignIn = credkind.MCPSignIn

// ReasonAuthorizationRequired is the fixed reason of a call whose target needs a sign-in that cannot be used: the
// sign-in is not `active`, the server URL changed, the token expired and cannot be refreshed, or the server refused
// the token after a refresh. A person must sign in again (ADR 0096 decision 2.2, check 3). The run parks on it in a
// later slice. It is the start of the text that the agent gets, and the verdict of the audit row.
const ReasonAuthorizationRequired = "authorization_required"

// SignInError is a sign-in that the gateway cannot use for a call. No upstream request is sent with it. Detail is
// one of the fixed details below: it names no token, no org and no server.
type SignInError struct {
	Detail string
}

func (e *SignInError) Error() string {
	return ReasonAuthorizationRequired + ": " + e.Detail
}

// The fixed details of a [SignInError]. They are texts, not credentials.
const (
	SignInNotActive     = "the sign-in is not active"
	SignInURLChanged    = "the URL of the MCP server changed after the sign-in"
	SignInExpired       = "the access token expired and the sign-in has no refresh token"
	SignInGrantEnded    = "the authorization server ended the grant of the sign-in"
	SignInRefreshFailed = "the sign-in could not be refreshed"
	SignInClientChanged = "the OAuth client of the sign-in is not the client of the org any more"
	SignInUnreadable    = "the tokens of the sign-in cannot be opened"
	SignInNoToken       = "the sign-in holds no access token"
	SignInRefused       = "the MCP server refused the token after a refresh"
	SignInNoOther       = "the MCP server refused the token, and the sign-in gives no other"
)

// signInDetails are the fixed details, which [signInErrorOf] finds in a text.
var signInDetails = []string{
	SignInNotActive, SignInURLChanged, SignInExpired, SignInGrantEnded, SignInRefreshFailed, SignInClientChanged,
	SignInUnreadable, SignInNoToken, SignInRefused, SignInNoOther,
}

// ErrNoSignIn means the server has no sign-in: the target gets no credential, as a server that needs none.
var ErrNoSignIn = errors.New("mcpgateway: the server has no sign-in")

// SignInToken is the opened token of a sign-in, for one upstream request. Version is the refresh version of the row
// that holds it (ADR 0096 A1.5). Refresh is recorded by the scrub and never sent.
type SignInToken struct {
	Access, Refresh string
	Version         int64
	// KeyID is the gateway key that opened the token, a name only.
	KeyID string
}

// SignInTokens gives the token of the sign-in of an org's server (ADR 0096 A1.5, A1.6). org and server are the
// UUIDs of the target ([gateway.MCPTarget.OrgID], [gateway.MCPTarget.ServerID]) and resource is the target's URL:
// a sign-in whose stored resource differs gives no token. Token reads the sign-in for each upstream request and
// refreshes it when due. Unauthorized runs after the server answered 401 to rejected: it gives a newer token that
// another copy stored, or refreshes once. Both return [ErrNoSignIn] when the server has no sign-in, and a
// [*SignInError] when it has one that cannot be used.
type SignInTokens interface {
	Token(ctx context.Context, org, server, resource string) (SignInToken, error)
	Unauthorized(ctx context.Context, org, server, resource string, rejected SignInToken) (SignInToken, error)
}

// SignInCredentials is the CredentialSource of koinon-gateway: a target with a static credential gets it from
// Static, and an org's server with no static credential gets the token of its sign-in, when it has one (ADR 0096
// A1.5). The token goes as a bearer token in Authorization, to its own target only: the source is asked per target
// and per request, so a fan-out sends each server its own token or none.
type SignInCredentials struct {
	Static  CredentialSource
	SignIns SignInTokens
}

var _ CredentialSource = SignInCredentials{}

// Credential implements CredentialSource.
func (c SignInCredentials) Credential(ctx context.Context, t gateway.MCPTarget, agent gateway.AgentRef) (Credential, error) {
	if !c.signInTarget(t) {
		if c.Static == nil {
			return Credential{Kind: CredentialNone}, nil
		}
		return c.Static.Credential(ctx, t, agent)
	}
	tok, err := c.SignIns.Token(ctx, t.OrgID, t.ServerID, t.URL)
	return signInCredential(tok, err)
}

// unauthorized implements [unauthorizedSource].
func (c SignInCredentials) unauthorized(ctx context.Context, t gateway.MCPTarget, _ gateway.AgentRef, used Credential) (Credential, error) {
	if !c.signInTarget(t) || used.Kind != CredentialSignIn {
		return Credential{}, errNoRetry
	}
	tok, err := c.SignIns.Unauthorized(ctx, t.OrgID, t.ServerID, t.URL, used.signIn)
	return signInCredential(tok, err)
}

// signInTarget says t is an org's server that may have a sign-in: it has the IDs of the server and no static
// credential. A platform, ask or built-in target has no IDs.
func (c SignInCredentials) signInTarget(t gateway.MCPTarget) bool {
	return c.SignIns != nil && t.OrgID != "" && t.ServerID != "" && t.CredentialFile == "" && t.Builtin == "" && !t.Ask
}

func signInCredential(tok SignInToken, err error) (Credential, error) {
	switch {
	case errors.Is(err, ErrNoSignIn):
		return Credential{Kind: CredentialNone}, nil
	case err != nil:
		return Credential{}, err
	case strings.TrimSpace(tok.Access) == "":
		return Credential{}, &SignInError{Detail: SignInNoToken}
	}
	c := Credential{
		Kind: CredentialSignIn, Header: "Authorization", Value: "Bearer " + tok.Access, RecipientKeyID: tok.KeyID,
		signIn: tok,
	}
	if tok.Refresh != "" {
		c.scrubAlso = []string{tok.Refresh}
	}
	return c, nil
}

// unauthorizedSource is a source that can give a new credential after the target answered 401 to used. A source
// that cannot returns errNoRetry, and the 401 goes to the caller.
type unauthorizedSource interface {
	unauthorized(ctx context.Context, t gateway.MCPTarget, agent gateway.AgentRef, used Credential) (Credential, error)
}

var errNoRetry = errors.New("mcpgateway: no new credential after a 401")
