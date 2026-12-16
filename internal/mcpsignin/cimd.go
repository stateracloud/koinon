// SPDX-License-Identifier: Apache-2.0

package mcpsignin

import (
	"encoding/json"
	"net/http"
	"net/url"
)

// The paths of Koinon's OAuth client under the public URL of the install.
const (
	// CIMDPath is where koinon-api serves its client ID metadata document. The document's URL is the client
	// ID (ADR 0096 section 3, "Client identity").
	CIMDPath = "/oauth/client-metadata.json"
	// CallbackPath is the redirect URI of every sign-in. The sign-in flow serves it (slice 3b of #237).
	CallbackPath = "/oauth/callback"
	// ClientJWKSPath is where koinon-api serves the public keys of the client assertions of private_key_jwt: the
	// jwks_uri of such a client (ADR 0096, amendment of 2026-12-14 for #1806, item 3).
	ClientJWKSPath = "/oauth/client-jwks.json"
)

// ClientName is the name that an authorization server shows on its consent page.
const ClientName = "Koinon"

// ClientMetadata is a client ID metadata document (the MCP specification, "Client ID Metadata Documents").
type ClientMetadata struct {
	ClientID                string   `json:"client_id"`
	ClientName              string   `json:"client_name"`
	ClientURI               string   `json:"client_uri"`
	RedirectURIs            []string `json:"redirect_uris"`
	GrantTypes              []string `json:"grant_types"`
	ResponseTypes           []string `json:"response_types"`
	TokenEndpointAuthMethod string   `json:"token_endpoint_auth_method"`
}

// CIMD is the client ID metadata document of an install that browsers reach at publicURL (the chart value
// publicUrl). Only the origin of publicURL counts, as for the other URLs that koinon-api builds from it. It is
// false when publicURL is not an HTTPS URL: the client ID must be an HTTPS URL, so such an install has no CIMD
// client (ADR 0096, amendment of 2026-12-09, A5.4).
//
// The client is public: it authenticates with PKCE and no secret (token_endpoint_auth_method none, A6.5).
func CIMD(publicURL string) (ClientMetadata, bool) {
	u, err := url.Parse(publicURL)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil {
		return ClientMetadata{}, false
	}
	origin := "https://" + u.Host
	return ClientMetadata{
		ClientID:                origin + CIMDPath,
		ClientName:              ClientName,
		ClientURI:               origin,
		RedirectURIs:            []string{origin + CallbackPath},
		GrantTypes:              []string{"authorization_code", "refresh_token"},
		ResponseTypes:           []string{"code"},
		TokenEndpointAuthMethod: AuthNone,
	}, true
}

// ClientJWKSURL is the jwks_uri of the install's private_key_jwt clients, under the origin of publicURL, or ""
// when publicURL is not an https URL: an authorization server reads keys only from an https URL.
func ClientJWKSURL(publicURL string) string {
	doc, ok := CIMD(publicURL)
	if !ok {
		return ""
	}
	return doc.ClientURI + ClientJWKSPath
}

// CIMDClientID is the client ID of the install's CIMD client, or "" when it has none.
func CIMDClientID(publicURL string) string {
	doc, _ := CIMD(publicURL)
	return doc.ClientID
}

// CIMDHandler serves the client ID metadata document of the install at publicURL. Without a CIMD client it
// answers 404, so the path never falls through to the web UI. The document holds no secret.
func CIMDHandler(publicURL string) http.Handler {
	doc, ok := CIMD(publicURL)
	body, _ := json.Marshal(doc)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "public, max-age=300")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		_, _ = w.Write(body)
	})
}

// MountCIMD serves CIMDHandler on GET CIMDPath of mux.
func MountCIMD(publicURL string) func(*http.ServeMux) {
	return func(mux *http.ServeMux) { mux.Handle("GET "+CIMDPath, CIMDHandler(publicURL)) }
}
