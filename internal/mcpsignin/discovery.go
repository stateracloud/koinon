// SPDX-License-Identifier: Apache-2.0

package mcpsignin

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/oauthex"

	"github.com/stateracloud/koinon/internal/catalog"
)

// The reasons of a failed discovery. Each is safe to show: none quotes what a server sent.
var (
	// ErrNotHTTPS: a URL of the discovery is not an HTTPS URL. OAuth sign-in needs HTTPS end to end.
	ErrNotHTTPS = errors.New("OAuth sign-in needs HTTPS: a URL of the server or of its authorization server is not an https URL")
	// ErrNoResourceMetadata: no protected resource metadata could be read (RFC 9728).
	ErrNoResourceMetadata = errors.New("the server publishes no usable protected resource metadata")
	// ErrResourceMismatch: the protected resource metadata names another resource (RFC 9728 section 3.3).
	ErrResourceMismatch = errors.New("the protected resource metadata names another resource than this server")
	// ErrNoAuthServer: the protected resource metadata names no authorization server.
	ErrNoAuthServer = errors.New("the protected resource metadata names no authorization server")
	// ErrNoAuthServerMetadata: no authorization server metadata could be read (RFC 8414).
	ErrNoAuthServerMetadata = errors.New("the authorization server publishes no usable metadata")
	// ErrIssuerMismatch: the metadata names another issuer than the one its URL was built from (RFC 8414
	// section 3.3). Koinon does not use it.
	ErrIssuerMismatch = errors.New("the authorization server metadata names another issuer than the one it was read for")
	// ErrNoPKCE: the authorization server does not list the PKCE method S256.
	ErrNoPKCE = errors.New("the authorization server does not support PKCE with S256")
)

// Discovery is what Koinon learned about the authorization of a remote MCP server.
type Discovery struct {
	// ServerURL is the URL of the MCP server that discovery started from.
	ServerURL string
	// Resource is the resource identifier of the protected resource metadata. It equals the identifier that
	// its URL was built from (RFC 9728 section 3.3).
	Resource string
	// ResourceMetadata is the protected resource metadata of the server.
	ResourceMetadata *oauthex.ProtectedResourceMetadata
	// Issuer is the issuer of the authorization server: the first one that the resource metadata names.
	Issuer string
	// AuthServer is the metadata of Issuer. Its issuer equals Issuer.
	AuthServer *oauthex.AuthServerMeta
	// Scopes are the scopes of the server's 401 challenge, if it named any.
	Scopes []string
}

// Discoverer finds the authorization server of a remote MCP server (ADR 0096 section 3, "Discovery", and the
// amendment of 2026-12-09, A5.3). Make one with NewDiscoverer.
type Discoverer struct {
	client *http.Client
}

// NewDiscoverer returns a Discoverer whose requests go through NewHTTPClient(policy, tlsConfig): the URL policy
// dialer, no proxy and no redirect.
func NewDiscoverer(policy catalog.URLPolicy, tlsConfig *tls.Config) Discoverer {
	return Discoverer{client: NewHTTPClient(policy, tlsConfig)}
}

// AuthServerMetadata reads and checks the metadata of issuer, as Discover does: the issuer match, PKCE with S256
// and https endpoints. The gateway reads the token, registration and revocation endpoints only from it (A6.2).
func (d Discoverer) AuthServerMetadata(ctx context.Context, issuer string) (*oauthex.AuthServerMeta, error) {
	if d.client == nil {
		return nil, errors.New("mcpsignin: a Discoverer is made with NewDiscoverer")
	}
	ctx, cancel := context.WithTimeout(ctx, DiscoveryTimeout)
	defer cancel()
	return d.authServerMetadata(ctx, issuer)
}

// DiscoveryTimeout bounds a whole discovery: up to two resource metadata reads and three authorization server
// metadata reads, each bounded by the client's own timeout.
const DiscoveryTimeout = 30 * time.Second

// Discover reads the protected resource metadata of the MCP server at serverURL, then the metadata of its
// authorization server. wwwAuthenticate are the WWW-Authenticate headers of the server's 401 answer, if there
// was one: their resource_metadata URL, when present, is the only place the resource metadata is read from.
// Without it, the well-known URLs of RFC 9728 are tried in the order of the MCP specification.
//
// A whole discovery takes at most DiscoveryTimeout.
func (d Discoverer) Discover(ctx context.Context, serverURL string, wwwAuthenticate []string) (Discovery, error) {
	if d.client == nil {
		return Discovery{}, errors.New("mcpsignin: a Discoverer is made with NewDiscoverer")
	}
	ctx, cancel := context.WithTimeout(ctx, DiscoveryTimeout)
	defer cancel()
	if !httpsURL(serverURL) {
		return Discovery{}, ErrNotHTTPS
	}
	out := Discovery{ServerURL: serverURL}
	var named string
	if challenges, err := oauthex.ParseWWWAuthenticate(wwwAuthenticate); err == nil {
		for _, c := range challenges {
			if c.Scheme != "bearer" {
				continue
			}
			named = c.Params["resource_metadata"]
			if s := strings.Fields(c.Params["scope"]); len(s) > 0 {
				out.Scopes = s
			}
			break
		}
	}
	var err error
	out.ResourceMetadata, err = d.resourceMetadata(ctx, serverURL, named)
	if err != nil {
		return Discovery{}, err
	}
	out.Resource = out.ResourceMetadata.Resource
	// RFC 9728 section 7.6 leaves the choice to the client: Koinon takes the first, so the choice does not
	// depend on which server answers first.
	out.Issuer = out.ResourceMetadata.AuthorizationServers[0]
	if out.AuthServer, err = d.authServerMetadata(ctx, out.Issuer); err != nil {
		return Discovery{}, err
	}
	return out, nil
}

// ProbeUserAgent is the User-Agent of the anonymous request of DiscoverServer.
const ProbeUserAgent = "koinon-sign-in-discovery"

// maxProbeBody is the most of a probe answer that is read; the rest is dropped.
const maxProbeBody = 64 << 10

// DiscoverServer discovers the authorization server of the MCP server at serverURL as a client does: it first
// sends one anonymous MCP initialize request, and passes the WWW-Authenticate headers of a 401 answer to
// Discover, so the resource metadata URL that the server names only in its 401 is read (RFC 9728 section 5.1;
// the MCP specification, "Protected Resource Metadata Discovery Requirements"). The request goes through the
// client of the Discoverer (the URL policy dialer, no proxy, no redirect), carries no credential and calls no
// tool. A probe that fails or gets no 401 leaves Discover to the well-known URLs. The whole call takes at most
// DiscoveryTimeout.
func (d Discoverer) DiscoverServer(ctx context.Context, serverURL string) (Discovery, error) {
	if d.client == nil {
		return Discovery{}, errors.New("mcpsignin: a Discoverer is made with NewDiscoverer")
	}
	ctx, cancel := context.WithTimeout(ctx, DiscoveryTimeout)
	defer cancel()
	if !httpsURL(serverURL) {
		return Discovery{}, ErrNotHTTPS
	}
	return d.Discover(ctx, serverURL, d.challenge(ctx, serverURL))
}

// challenge sends the anonymous initialize request of DiscoverServer and returns the WWW-Authenticate headers
// of a 401 answer, or nil.
func (d Discoverer) challenge(ctx context.Context, serverURL string) []string {
	body := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},` +
		`"clientInfo":{"name":"` + ProbeUserAgent + `","version":"0"}}}`
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, serverURL, strings.NewReader(body))
	if err != nil {
		return nil
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("User-Agent", ProbeUserAgent)
	resp, err := d.client.Do(req)
	if err != nil {
		return nil
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.CopyN(io.Discard, resp.Body, maxProbeBody)
	if resp.StatusCode != http.StatusUnauthorized {
		return nil
	}
	return resp.Header.Values("WWW-Authenticate")
}

// metadataURL is a URL to read metadata from, and the identifier that the metadata must name.
type metadataURL struct{ url, want string }

// resourceMetadata reads the protected resource metadata of serverURL: at the URL of the 401 when the server
// named one, else at the well-known URLs, path first and root second (RFC 9728 section 3.1; the MCP
// specification, "Protected Resource Metadata Discovery Requirements").
func (d Discoverer) resourceMetadata(ctx context.Context, serverURL, named string) (*oauthex.ProtectedResourceMetadata, error) {
	u, _ := url.Parse(serverURL)
	origin := u.Scheme + "://" + u.Host
	var tries []metadataURL
	switch path := strings.TrimSuffix(u.EscapedPath(), "/"); {
	case named != "":
		// RFC 9728 section 3.3: metadata from the URL of a 401 names the resource that was requested.
		tries = []metadataURL{{named, serverURL}}
	case path == "":
		tries = []metadataURL{{origin + "/.well-known/oauth-protected-resource", origin}}
	default:
		tries = []metadataURL{
			{origin + "/.well-known/oauth-protected-resource" + path, serverURL},
			{origin + "/.well-known/oauth-protected-resource", origin},
		}
	}
	var last error
	for _, t := range tries {
		var prm oauthex.ProtectedResourceMetadata
		if err := d.getJSON(ctx, t.url, &prm); err != nil {
			last = err
			continue
		}
		// A resource at the root may name itself with or without the trailing slash.
		if prm.Resource != t.want && (t.want != origin || prm.Resource != origin+"/") {
			return nil, ErrResourceMismatch
		}
		if len(prm.AuthorizationServers) == 0 {
			return nil, ErrNoAuthServer
		}
		return &prm, nil
	}
	return nil, joinReason(ErrNoResourceMetadata, last)
}

// authServerMetadata reads the metadata of issuer at the well-known URLs, in the order of the MCP
// specification ("Authorization Server Metadata Discovery"). The first document that is read decides: when its
// issuer is not issuer, Koinon refuses it and reads no other (RFC 8414 section 3.3).
func (d Discoverer) authServerMetadata(ctx context.Context, issuer string) (*oauthex.AuthServerMeta, error) {
	iu, err := url.Parse(issuer)
	if err != nil || !httpsURL(issuer) || iu.RawQuery != "" || iu.Fragment != "" {
		return nil, ErrNotHTTPS
	}
	origin := iu.Scheme + "://" + iu.Host
	var tries []string
	// RFC 8414 section 3.1: a terminating "/" of the issuer is removed before the suffix is inserted.
	if path := strings.TrimSuffix(iu.EscapedPath(), "/"); path == "" {
		tries = []string{origin + "/.well-known/oauth-authorization-server", origin + "/.well-known/openid-configuration"}
	} else {
		tries = []string{
			origin + "/.well-known/oauth-authorization-server" + path,
			origin + "/.well-known/openid-configuration" + path,
			origin + path + "/.well-known/openid-configuration",
		}
	}
	var last error
	for _, t := range tries {
		var meta oauthex.AuthServerMeta
		if err := d.getJSON(ctx, t, &meta); err != nil {
			last = err
			continue
		}
		// Identical, as the MCP specification asks: no normalisation, not even of a trailing slash.
		if meta.Issuer != issuer {
			return nil, ErrIssuerMismatch
		}
		if err := usable(&meta); err != nil {
			return nil, err
		}
		return &meta, nil
	}
	return nil, joinReason(ErrNoAuthServerMetadata, last)
}

// usable checks what the sign-in needs of the metadata: PKCE with S256, and endpoints that are HTTPS URLs.
func usable(meta *oauthex.AuthServerMeta) error {
	if !slices.Contains(meta.CodeChallengeMethodsSupported, "S256") {
		return ErrNoPKCE
	}
	for _, e := range []string{meta.AuthorizationEndpoint, meta.TokenEndpoint} {
		if !httpsURL(e) {
			return ErrNotHTTPS
		}
	}
	for _, e := range []string{meta.RegistrationEndpoint, meta.RevocationEndpoint} {
		if e != "" && !httpsURL(e) {
			return ErrNotHTTPS
		}
	}
	return nil
}

// maxMetadata is the most of a metadata document that Koinon reads.
const maxMetadata = 1 << 20

// errStatus is a metadata answer that is not 200.
var errStatus = errors.New("the metadata URL did not answer 200")

// getJSON reads the JSON document at u with the discovery client.
func (d Discoverer) getJSON(ctx context.Context, u string, v any) error {
	if !httpsURL(u) {
		return ErrNotHTTPS
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := d.client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return errStatus
	}
	if mt, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type")); err != nil || mt != "application/json" {
		return errors.New("the metadata is not application/json")
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxMetadata+1))
	if err != nil {
		return err
	}
	if len(body) > maxMetadata {
		return errors.New("the metadata is too large")
	}
	return json.Unmarshal(body, v)
}

// joinReason is err with the class of the last failed read. It does not quote the failure: its text can hold
// a URL or other text that a server sent.
func joinReason(err, last error) error {
	var dial *catalog.DialError
	switch {
	case errors.Is(last, ErrRedirect):
		return fmt.Errorf("%w: %w", err, ErrRedirect)
	case errors.Is(last, ErrNotHTTPS):
		return fmt.Errorf("%w: %w", err, ErrNotHTTPS)
	case errors.As(last, &dial) && dial.Failure == catalog.DialPolicy:
		return fmt.Errorf("%w: the address is not allowed by the egress policy", err)
	}
	return err
}

// HTTPSURL says s is an absolute https URL with a host and no user information: the only server URL that
// DiscoverServer sends a request to. A caller that counts the requests of a discovery asks it first (issue #1857).
func HTTPSURL(s string) bool { return httpsURL(s) }

// httpsURL says s is an absolute https URL with a host and no user information.
func httpsURL(s string) bool {
	u, err := url.Parse(s)
	return err == nil && u.Scheme == "https" && u.Host != "" && u.User == nil
}
