// SPDX-License-Identifier: Apache-2.0

package mcpsignin

import (
	"errors"
	"net/url"
	"slices"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/oauthex"
)

// ErrAuthorizationURL: the authorization server names an authorization URL that Koinon does not send a browser
// to. Only an https URL with a host, and with no user information or fragment, passes (ADR 0096 A7, row
// "Malicious authorization_endpoint").
var ErrAuthorizationURL = errors.New("the authorization server names an authorization URL that is not a plain https URL; Koinon does not open it")

// CheckAuthorizationURL checks an authorization URL before a browser goes to it (the MCP security best practices,
// "OAuth Authorization URL Validation"). It refuses every scheme but https, so javascript:, data:, file: and
// vbscript: never reach the UI, and a URL with no host, with user information or with a fragment (RFC 6749
// section 3.1 forbids one).
func CheckAuthorizationURL(s string) error {
	u, err := url.Parse(s)
	switch {
	case err != nil, u.Scheme != "https", u.Host == "", u.Hostname() == "", u.User != nil, u.Fragment != "", u.RawFragment != "",
		u.Opaque != "", strings.ContainsAny(s, " \t\r\n\\"):
		return ErrAuthorizationURL
	}
	return nil
}

// authorizationRequest is what the authorization URL of a sign-in carries (RFC 6749 section 4.1.1, RFC 7636, RFC
// 8707).
type authorizationRequest struct {
	ClientID, RedirectURI, State, Challenge, Resource string
	Scopes                                            []string
}

// authorizationURL is the URL that the browser of the person goes to. The endpoint comes only from the metadata
// of the checked issuer (Discover), never from the MCP server. It keeps a query of the endpoint (RFC 6749 section
// 3.1) and refuses one that already holds a parameter of the request, so no parameter is sent twice.
func authorizationURL(meta *oauthex.AuthServerMeta, in authorizationRequest) (string, error) {
	if err := CheckAuthorizationURL(meta.AuthorizationEndpoint); err != nil {
		return "", err
	}
	// response_types_supported is REQUIRED (RFC 8414 section 2): a list that is missing or has no "code" is refused.
	if !slices.Contains(meta.ResponseTypesSupported, "code") {
		return "", ErrNoCodeFlow
	}
	u, _ := url.Parse(meta.AuthorizationEndpoint)
	q := u.Query()
	params := url.Values{
		"response_type":         {"code"},
		"client_id":             {in.ClientID},
		"redirect_uri":          {in.RedirectURI},
		"state":                 {in.State},
		"code_challenge":        {in.Challenge},
		"code_challenge_method": {"S256"},
		"resource":              {in.Resource},
	}
	if len(in.Scopes) > 0 {
		params.Set("scope", strings.Join(in.Scopes, " "))
	}
	for k, v := range params {
		if q.Has(k) {
			return "", ErrAuthorizationURL
		}
		q[k] = v
	}
	u.RawQuery = q.Encode()
	out := u.String()
	if err := CheckAuthorizationURL(out); err != nil {
		return "", err
	}
	return out, nil
}

// ErrNoCodeFlow: the authorization server does not offer the authorization code flow.
var ErrNoCodeFlow = errors.New("the authorization server does not offer the authorization code flow")
