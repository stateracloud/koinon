// SPDX-License-Identifier: Apache-2.0

// Package fakeoauth is a fake OAuth authorization server and the resource-server side of a fake MCP server that
// asks each user to sign in (ADR 0096; the stage A e2e of issue #1805). The authorization server serves RFC 8414
// metadata for a path issuer (<base>/as), RFC 7591 registration of a public client, an authorize endpoint that
// approves at once and puts iss in the redirect (RFC 9207), a token endpoint with S256 PKCE, RFC 8707 resource and
// refresh token rotation, and RFC 7009 revocation. The resource server answers 401 with the RFC 9728 metadata, checks
// that a bearer token is valid and was issued for its own resource, and answers 403 insufficient_scope (RFC 6750
// section 3.1) to a call of a tool that needs a scope the token does not have.
//
// It holds its state in memory: one replica. Every token is random and starts with "koinon_test_not-a-real-", so a
// scan and a reader know it is fake. A control endpoint lets a test set the lifetime of the tokens, make the
// authorization server issue tokens for another resource, and read what happened (Stats).
package fakeoauth

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"
)

// Paths of the fake.
const (
	// IssuerPath is the path of the issuer: <base>/as.
	IssuerPath = "/as"
	// ControlPath is the control endpoint of a test: GET gives Stats, POST sets a Control.
	ControlPath = "/_fake/oauth"
	// ReadScope is the scope that a sign-in asks for; WriteScope is the scope that WriteTool needs.
	ReadScope  = "files:read"
	WriteScope = "files:write"
	// WriteTool is the tool whose call needs WriteScope.
	WriteTool = "write_item"
)

// Control is what a test sets. A zero field keeps its value.
type Control struct {
	// CodeExpiresIn and RefreshExpiresIn are the lifetimes in seconds of an access token from the code grant and
	// from the refresh grant. Defaults: 3600 each.
	CodeExpiresIn    int `json:"codeExpiresIn,omitempty"`
	RefreshExpiresIn int `json:"refreshExpiresIn,omitempty"`
	// TokenResource, when set, is the resource that new tokens are issued for instead of the resource of the
	// request: the resource server refuses them. "-" clears it.
	TokenResource string `json:"tokenResource,omitempty"`
	// Scope, when set, is the scope of new tokens instead of the scope of the request. "-" clears it.
	Scope string `json:"scope,omitempty"`
	// Reset clears the stats.
	Reset bool `json:"reset,omitempty"`
	// ExpireAccess ends every access token that the server gave: the next call with one gets a 401, and the
	// client refreshes. The refresh tokens stay.
	ExpireAccess bool `json:"expireAccess,omitempty"`
}

// Stats is what the fake saw.
type Stats struct {
	Registrations int `json:"registrations"`
	CodeGrants    int `json:"codeGrants"`
	// Refreshes counts the refresh grants that gave tokens; RefusedRefreshes those refused (a refresh token used
	// twice, or revoked).
	Refreshes        int `json:"refreshes"`
	RefusedRefreshes int `json:"refusedRefreshes"`
	Revocations      int `json:"revocations"`
	// Unauthorized and InsufficientScope count the answers of the resource server.
	Unauthorized      int `json:"unauthorized"`
	InsufficientScope int `json:"insufficientScope"`
	// Calls counts the requests that the resource server let through.
	Calls int `json:"calls"`
}

type pendingCode struct {
	clientID, redirectURI, challenge, resource, scope string
	expires                                           time.Time
}

type token struct {
	resource, scope string
	expires         time.Time
	revoked         bool
}

type refresh struct {
	clientID, resource, scope string
	used, revoked             bool
}

// Server is the fake. Base is the scheme and host that it names in its metadata (for example
// https://fakemcp.koinon-e2e-fakes.svc:8080); empty takes them from each request, which suits an httptest server.
type Server struct {
	Base string

	mu       sync.Mutex
	ctl      Control
	clients  map[string][]string // client ID: its registered redirect URIs
	codes    map[string]pendingCode
	tokens   map[string]*token
	refreshs map[string]*refresh
	stats    Stats
	now      func() time.Time
}

// New returns a fake with the default lifetimes.
func New(base string) *Server {
	return &Server{
		Base: strings.TrimRight(base, "/"), ctl: Control{CodeExpiresIn: 3600, RefreshExpiresIn: 3600},
		clients: map[string][]string{}, codes: map[string]pendingCode{}, tokens: map[string]*token{}, refreshs: map[string]*refresh{},
		now: time.Now,
	}
}

func (s *Server) base(r *http.Request) string {
	if s.Base != "" {
		return s.Base
	}
	scheme := "https"
	if r.TLS == nil {
		scheme = "http"
	}
	return scheme + "://" + r.Host
}

// Issuer is the issuer of the authorization server for r.
func (s *Server) Issuer(r *http.Request) string { return s.base(r) + IssuerPath }

// Mount adds the authorization server, the protected resource metadata of the resource at resourcePath, and the
// control endpoint to mux. The resource itself is Protect.
func (s *Server) Mount(mux *http.ServeMux, resourcePath string) {
	mux.HandleFunc("GET /.well-known/oauth-protected-resource"+resourcePath, func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{
			"resource": s.base(r) + resourcePath, "authorization_servers": []string{s.Issuer(r)},
			"scopes_supported": []string{ReadScope, WriteScope}, "bearer_methods_supported": []string{"header"},
		})
	})
	mux.HandleFunc("GET /.well-known/oauth-authorization-server"+IssuerPath, func(w http.ResponseWriter, r *http.Request) {
		iss := s.Issuer(r)
		writeJSON(w, http.StatusOK, map[string]any{
			"issuer": iss, "authorization_endpoint": iss + "/authorize", "token_endpoint": iss + "/token",
			"registration_endpoint": iss + "/register", "revocation_endpoint": iss + "/revoke",
			"response_types_supported": []string{"code"}, "grant_types_supported": []string{"authorization_code", "refresh_token"},
			"code_challenge_methods_supported": []string{"S256"}, "token_endpoint_auth_methods_supported": []string{"none"},
			"scopes_supported": []string{ReadScope, WriteScope, "offline_access"}, "authorization_response_iss_parameter_supported": true,
		})
	})
	mux.HandleFunc("POST "+IssuerPath+"/register", s.register)
	mux.HandleFunc("GET "+IssuerPath+"/authorize", s.authorize)
	mux.HandleFunc("POST "+IssuerPath+"/token", s.token)
	mux.HandleFunc("POST "+IssuerPath+"/revoke", s.revoke)
	mux.HandleFunc(ControlPath, s.control)
}

func (s *Server) register(w http.ResponseWriter, r *http.Request) {
	var in struct {
		RedirectURIs []string `json:"redirect_uris"`
	}
	if json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&in) != nil || len(in.RedirectURIs) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_client_metadata"})
		return
	}
	id := random("client")
	s.mu.Lock()
	s.clients[id] = in.RedirectURIs
	s.stats.Registrations++
	s.mu.Unlock()
	writeJSON(w, http.StatusCreated, map[string]any{
		"client_id": id, "redirect_uris": in.RedirectURIs, "token_endpoint_auth_method": "none",
		"grant_types": []string{"authorization_code", "refresh_token"}, "response_types": []string{"code"},
	})
}

// authorize approves at once: no person is asked. It answers with the redirect that a browser would follow.
func (s *Server) authorize(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	s.mu.Lock()
	registered := s.clients[q.Get("client_id")]
	s.mu.Unlock()
	// Only a redirect URI that the client registered, exactly (RFC 6749 section 3.1.2.3).
	i := slices.Index(registered, q.Get("redirect_uri"))
	var redirect *url.URL
	var err error
	if i >= 0 {
		redirect, err = url.Parse(registered[i])
	}
	switch {
	case i < 0 || err != nil || redirect.Scheme == "":
		http.Error(w, "unknown client or redirect", http.StatusBadRequest)
		return
	case q.Get("response_type") != "code" || q.Get("code_challenge_method") != "S256" || q.Get("code_challenge") == "" || q.Get("resource") == "":
		http.Error(w, "the request needs response_type code, S256 PKCE and a resource", http.StatusBadRequest)
		return
	}
	code := random("code")
	s.mu.Lock()
	s.codes[code] = pendingCode{
		clientID: q.Get("client_id"), redirectURI: q.Get("redirect_uri"), challenge: q.Get("code_challenge"),
		resource: q.Get("resource"), scope: q.Get("scope"), expires: s.now().Add(5 * time.Minute),
	}
	s.mu.Unlock()
	back := redirect.Query()
	back.Set("code", code)
	back.Set("state", q.Get("state"))
	back.Set("iss", s.Issuer(r))
	redirect.RawQuery = back.Encode()
	http.Redirect(w, r, redirect.String(), http.StatusFound)
}

func (s *Server) token(w http.ResponseWriter, r *http.Request) {
	if r.ParseForm() != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_request"})
		return
	}
	f := r.PostForm
	s.mu.Lock()
	defer s.mu.Unlock()
	switch f.Get("grant_type") {
	case "authorization_code":
		c, ok := s.codes[f.Get("code")]
		delete(s.codes, f.Get("code")) // a code is used once
		sum := sha256.Sum256([]byte(f.Get("code_verifier")))
		switch {
		case !ok || s.now().After(c.expires) || c.clientID != f.Get("client_id") || c.redirectURI != f.Get("redirect_uri"):
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_grant"})
			return
		case base64.RawURLEncoding.EncodeToString(sum[:]) != c.challenge:
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_grant", "error_description": "PKCE"})
			return
		case f.Get("resource") != c.resource:
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_target"})
			return
		}
		s.stats.CodeGrants++
		writeJSON(w, http.StatusOK, s.issueLocked(c.clientID, c.resource, c.scope, s.ctl.CodeExpiresIn))
	case "refresh_token":
		old, ok := s.refreshs[f.Get("refresh_token")]
		if !ok || old.used || old.revoked || old.clientID != f.Get("client_id") {
			s.stats.RefusedRefreshes++
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_grant"})
			return
		}
		old.used = true // rotation: the old refresh token is spent
		s.stats.Refreshes++
		resource := old.resource
		if v := f.Get("resource"); v != "" {
			resource = v
		}
		writeJSON(w, http.StatusOK, s.issueLocked(old.clientID, resource, old.scope, s.ctl.RefreshExpiresIn))
	default:
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "unsupported_grant_type"})
	}
}

// issueLocked makes an access token and a refresh token. s.mu is held.
func (s *Server) issueLocked(clientID, resource, scope string, expiresIn int) map[string]any {
	if s.ctl.TokenResource != "" {
		resource = s.ctl.TokenResource
	}
	if s.ctl.Scope != "" {
		scope = s.ctl.Scope
	}
	access, ref := random("access"), random("refresh")
	s.tokens[access] = &token{resource: resource, scope: scope, expires: s.now().Add(time.Duration(expiresIn) * time.Second)}
	s.refreshs[ref] = &refresh{clientID: clientID, resource: resource, scope: scope}
	return map[string]any{"access_token": access, "token_type": "Bearer", "expires_in": expiresIn, "refresh_token": ref, "scope": scope}
}

func (s *Server) revoke(w http.ResponseWriter, r *http.Request) {
	if r.ParseForm() != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	t := r.PostForm.Get("token")
	s.mu.Lock()
	if a, ok := s.tokens[t]; ok {
		a.revoked = true
	}
	if rt, ok := s.refreshs[t]; ok {
		rt.revoked = true
	}
	s.stats.Revocations++
	s.mu.Unlock()
	w.WriteHeader(http.StatusOK) // RFC 7009: 200 also for a token that the server does not know
}

func (s *Server) control(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if r.Method == http.MethodPost {
		var c Control
		if json.NewDecoder(io.LimitReader(r.Body, 4<<10)).Decode(&c) != nil {
			http.Error(w, "bad control", http.StatusBadRequest)
			return
		}
		if c.CodeExpiresIn > 0 {
			s.ctl.CodeExpiresIn = c.CodeExpiresIn
		}
		if c.RefreshExpiresIn > 0 {
			s.ctl.RefreshExpiresIn = c.RefreshExpiresIn
		}
		s.ctl.TokenResource = setOrClear(s.ctl.TokenResource, c.TokenResource)
		s.ctl.Scope = setOrClear(s.ctl.Scope, c.Scope)
		if c.Reset {
			s.stats = Stats{}
		}
		if c.ExpireAccess {
			for _, t := range s.tokens {
				t.expires = s.now()
			}
		}
	}
	writeJSON(w, http.StatusOK, s.stats)
}

func setOrClear(cur, v string) string {
	switch v {
	case "":
		return cur
	case "-":
		return ""
	}
	return v
}

// Protect is the resource server in front of next, for the resource at resourcePath. A request needs a bearer token
// that the authorization server issued for <base><resourcePath>, that is not expired or revoked; a tools/call of
// WriteTool also needs WriteScope.
func (s *Server) Protect(resourcePath string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		meta := s.base(r) + "/.well-known/oauth-protected-resource" + resourcePath
		bearer, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		s.mu.Lock()
		t := s.tokens[bearer]
		valid := ok && t != nil && !t.revoked && s.now().Before(t.expires) && t.resource == s.base(r)+resourcePath
		if !valid {
			s.stats.Unauthorized++
			s.mu.Unlock()
			w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+meta+`", scope="`+ReadScope+`"`)
			http.Error(w, "sign in", http.StatusUnauthorized)
			return
		}
		scope := t.scope
		s.mu.Unlock()
		if r.Body != nil && r.Method == http.MethodPost {
			body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
			if err != nil {
				http.Error(w, "body", http.StatusBadRequest)
				return
			}
			r.Body = io.NopCloser(strings.NewReader(string(body)))
			if callsTool(body, WriteTool) && !hasScope(scope, WriteScope) {
				s.mu.Lock()
				s.stats.InsufficientScope++
				s.mu.Unlock()
				w.Header().Set("WWW-Authenticate", `Bearer error="insufficient_scope", scope="`+ReadScope+" "+WriteScope+`", resource_metadata="`+meta+`"`)
				http.Error(w, "more scope", http.StatusForbidden)
				return
			}
		}
		s.mu.Lock()
		s.stats.Calls++
		s.mu.Unlock()
		next.ServeHTTP(w, r)
	})
}

// callsTool says that body is a JSON-RPC tools/call of tool.
func callsTool(body []byte, tool string) bool {
	var m struct {
		Method string `json:"method"`
		Params struct {
			Name string `json:"name"`
		} `json:"params"`
	}
	return json.Unmarshal(body, &m) == nil && m.Method == "tools/call" && m.Params.Name == tool
}

func hasScope(scope, want string) bool {
	for _, s := range strings.Fields(scope) {
		if s == want {
			return true
		}
	}
	return false
}

// random is a fake value that says so: koinon_test_not-a-real-<kind>-<hex>.
func random(kind string) string {
	b := make([]byte, 12)
	if _, err := rand.Read(b); err != nil {
		panic("fakeoauth: read random bytes: " + err.Error())
	}
	return "koinon_test_not-a-real-" + kind + "-" + hex.EncodeToString(b)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
