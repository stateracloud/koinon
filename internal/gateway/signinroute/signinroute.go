// SPDX-License-Identifier: Apache-2.0

// Package signinroute is the sign-in listener of koinon-gateway: the internal call from koinon-api to the
// gateway for MCP sign-in (issue #1798, slice 3a of #237; ADR 0096, amendment of 2026-12-09 A6.4 and
// amendment of 2026-12-10). koinon-api runs the browser part of a sign-in; the gateway redeems the code,
// registers a client and revokes tokens, because only the gateway can open them. Handler is the gateway's
// side and Client is koinon-api's side.
//
// The design rules:
//
//   - The listener has its own port. A NetworkPolicy admits ingress to that port from koinon-api pods
//     only: no sandbox, no atenet-egress and no other pod reaches it.
//   - The sign-in key authenticates the caller (package platformkey). It is its own key: the egress probe
//     key does not open this listener. koinon-api mounts the key, and the gateway mounts only its hash.
//   - The key check comes first, on every path and method. A caller without the key gets 401 and learns
//     nothing else: not whether the install is held, not which calls exist. Its body is not read.
//   - Then a held install answers 503 held and a draining gateway 503 draining, as on the other internal
//     routes. Then the path, the method and the body limit.
//   - The calls behind the check run in a Backend: the code exchange and the registration (slice 3b, issue
//     #1799). The revocation comes in slice 7 and answers 501 until then. Without a Backend every call
//     answers 501.
//   - No request or answer of a call holds a token or a client secret: the gateway seals them to its own
//     key, so koinon-api never holds one (ADR 0096 A6.3). The types below have no field for one.
package signinroute

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"sync/atomic"
	"time"

	"github.com/stateracloud/koinon/internal/gateway/platformkey"
)

// The calls of the listener.
const (
	// PathRedeem redeems an authorization code of a pending flow (slice 3b).
	PathRedeem = "/sign-in/redeem"
	// PathRegister registers a client at an authorization server by DCR (slice 3b).
	PathRegister = "/sign-in/register"
	// PathRevoke revokes the tokens of a sign-in (slice 7, #1803).
	PathRevoke = "/sign-in/revoke"
	// PathDeregister deletes a DCR client at its authorization server (RFC 7592, #1856).
	PathDeregister = "/sign-in/deregister"
)

// Paths are the calls of the listener.
func Paths() []string { return []string{PathRedeem, PathRegister, PathRevoke, PathDeregister} }

const (
	// MaxBodyBytes bounds one request. A call names a pending flow or a sign-in, and carries at most an
	// authorization code and a PKCE verifier.
	MaxBodyBytes = 16 << 10
	// DefaultTimeout bounds one call of the Client: the gateway's own request to an authorization server
	// and a margin.
	DefaultTimeout = 30 * time.Second
	// DefaultRevokeTimeout bounds a revocation call: the gateway reads the metadata of the authorization server and
	// sends two RFC 7009 requests (ADR 0096, amendment of 2026-12-14 for #1803).
	DefaultRevokeTimeout = 90 * time.Second
	// maxResponseBytes bounds the answer that the Client reads.
	maxResponseBytes = 64 << 10
)

// The reasons of an answer that is not 200. The set is fixed.
const (
	ReasonUnauthorized   = "unauthorized"
	ReasonHeld           = "held"
	ReasonDraining       = "draining"
	ReasonNotFound       = "not_found"
	ReasonMethod         = "method_not_allowed"
	ReasonTooLarge       = "too_large"
	ReasonBadRequest     = "bad_request"
	ReasonNotImplemented = "not_implemented"
	// ReasonFailed is an error of the backend that is not a Refusal. Its text stays in the gateway.
	ReasonFailed = "failed"

	// The reasons of a Refusal of the backend.

	// ReasonFlowNotFound: the pending flow does not exist or has expired. The person starts again.
	ReasonFlowNotFound = "flow_not_found"
	// ReasonRevoked: the sign-in of the server is revoked; it takes no new tokens until it is deleted.
	ReasonRevoked = "revoked"
	// ReasonAuthServer: the authorization server failed or refused the request (discovery, the token
	// request or the registration).
	ReasonAuthServer = "authorization_server"
	// ReasonNoClient: Koinon has no client at the authorization server, or the server takes none of the
	// client authentication methods that Koinon uses.
	ReasonNoClient = "no_client"
	// ReasonNoGatewayKey: no gateway key is active, so nothing can be sealed.
	ReasonNoGatewayKey = "no_gateway_key"
	// ReasonClientKeyRefused: the token endpoint refused the client assertion of an RSA key with invalid_client.
	// The answer names the key by the x5t#S256 of its certificate (Response.Key), which is public (#1964).
	ReasonClientKeyRefused = "client_key_refused"
)

// Response is the answer of a refused call.
type Response struct {
	Reason string `json:"reason"`
	// Key is the x5t#S256 of an RSA client-assertion key, with ReasonClientKeyRefused only.
	Key string `json:"key,omitempty"`
}

// RedeemRequest is the code exchange (ADR 0096 A6.2): the org and the pending flow, and the code and the PKCE
// verifier of its callback. The gateway reads every other input of the token request from the flow row of that org.
type RedeemRequest struct {
	OrgID        string `json:"orgId"`
	FlowID       string `json:"flowId"`
	Code         string `json:"code"`
	CodeVerifier string `json:"codeVerifier"`
}

// RedeemResponse names the stored sign-in. It never holds a token.
type RedeemResponse struct {
	SignInID string `json:"signInId"`
}

// RegisterRequest asks the gateway to register a client by DCR (RFC 7591, ADR 0096 A6.3) for the org and the
// pending flow of the start that asks. The gateway reads the issuer and the redirect URI from the flow row of that
// org, as for a redemption. It stores a new client only while that flow exists, and with the audit event of the
// person who started it.
type RegisterRequest struct {
	OrgID  string `json:"orgId"`
	FlowID string `json:"flowId"`
}

// RegisterResponse is the org's client at the issuer: the one that the gateway registered, or the one that
// the org already had. It never holds the client secret or the registration access token.
type RegisterResponse struct {
	// ClientRowID is the ID of the row in mcp_oauth_clients.
	ClientRowID string `json:"clientRowId"`
	ClientID    string `json:"clientId"`
	// AuthMethod is the client authentication of the token requests.
	AuthMethod string `json:"authMethod"`
	// Created says the gateway registered the client in this call.
	Created bool `json:"created"`
}

// RevokeRequest asks the gateway to revoke the tokens of a sign-in at its authorization server (RFC 7009, ADR 0096
// A4.1). koinon-api sets the status of the row to `revoked` first; the gateway revokes only a `revoked` row.
type RevokeRequest struct {
	OrgID    string `json:"orgId"`
	SignInID string `json:"signInId"`
}

// The results of a revocation (ADR 0096 A4.3). Every result but RevokeConfirmed is a failed revocation, by its
// reason class. The answer never holds a token or a text of the authorization server.
const (
	// RevokeConfirmed: the authorization server answered 200 to the request for each token that the row held, or
	// the row held no token.
	RevokeConfirmed = "revoked"
	// RevokeNoEndpoint: the metadata of the authorization server names no revocation_endpoint.
	RevokeNoEndpoint = "no_endpoint"
	// RevokeUnreachable: the metadata or the revocation endpoint could not be reached, or the tokens could not be
	// opened or sent.
	RevokeUnreachable = "unreachable"
	// RevokeErrorResponse: the authorization server answered a revocation request with an error.
	RevokeErrorResponse = "error_response"
)

// RevokeResponse is the result of a revocation, one of the Revoke* values.
type RevokeResponse struct {
	Result string `json:"result"`
}

// DeregisterRequest names a client that the gateway registered by DCR, by its row (ADR 0096, amendment of
// 2026-12-16 for #1856).
type DeregisterRequest struct {
	OrgID       string `json:"orgId"`
	ClientRowID string `json:"clientRowId"`
}

// The results of a deregistration. The answer never holds a token or a text of the authorization server.
const (
	// DeregisterDeleted: the client configuration endpoint answered the RFC 7592 delete with 204 or 200.
	DeregisterDeleted = "deleted"
	// DeregisterNotOffered: the authorization server gave no registration access token or no client
	// configuration endpoint at the registration, so the client cannot be deleted there.
	DeregisterNotOffered = "not_offered"
	// DeregisterUnreachable: the client configuration endpoint could not be reached, or the registration access
	// token could not be opened or sent.
	DeregisterUnreachable = "unreachable"
	// DeregisterErrorResponse: the client configuration endpoint answered the delete with another status.
	DeregisterErrorResponse = "error_response"
)

// DeregisterResponse is the result of a deregistration, one of the Deregister* values.
type DeregisterResponse struct {
	Result string `json:"result"`
}

// Backend runs the calls behind the check. The gateway's is mcpsignin.Gateway.
type Backend interface {
	Redeem(ctx context.Context, in RedeemRequest) (RedeemResponse, error)
	Register(ctx context.Context, in RegisterRequest) (RegisterResponse, error)
	Revoke(ctx context.Context, in RevokeRequest) (RevokeResponse, error)
	Deregister(ctx context.Context, in DeregisterRequest) (DeregisterResponse, error)
}

// Refusal is an error of a Backend that the listener answers with Status and Reason, one of the fixed
// reasons above. Every other error of a Backend is 500 failed.
type Refusal struct {
	Status int
	Reason string
	// Key is the x5t#S256 of the refused RSA client-assertion key, with ReasonClientKeyRefused only.
	Key string
}

func (r *Refusal) Error() string { return fmt.Sprintf("the sign-in call was refused (%s)", r.Reason) }

// key names the sign-in key in errors.
const key platformkey.Key = "sign-in key"

// ReadKeyHash reads the hash of the sign-in key from file ("sha256:" and 64 lower-case hex characters).
// An error names the file, never its content.
func ReadKeyHash(file string) (string, error) { return key.ReadHash(file) }

// ReadKey reads the sign-in key from file. An error names the file, never its content.
func ReadKey(file string) (string, error) { return key.Read(file) }

// HandlerConfig configures the gateway's side.
type HandlerConfig struct {
	// KeyHash returns the hash of the sign-in key, "sha256:<hex>". It is asked on each request, so a new key
	// needs no restart. Required: the listener is never served open.
	KeyHash func() (string, error)
	// Held refuses every call of a caller with the key (ADR 0107): a held gateway is deny-all.
	Held bool
	// Backend runs the calls. Without one, every call answers 501.
	Backend Backend
	Log     *slog.Logger
}

// Handler is the gateway's side of the listener. Serve it as it is, never under another mux: it checks
// the key before it looks at the path.
type Handler struct {
	cfg      HandlerConfig
	draining atomic.Bool
}

// NewHandler returns the gateway's side of the listener.
func NewHandler(cfg HandlerConfig) (*Handler, error) {
	if cfg.KeyHash == nil {
		return nil, errors.New("signinroute: the hash of the sign-in key is required: the listener is never served open")
	}
	if cfg.Log == nil {
		cfg.Log = slog.New(slog.DiscardHandler)
	}
	return &Handler{cfg: cfg}, nil
}

// Drain makes the listener refuse new calls with 503 draining. Calls in flight finish.
func (h *Handler) Drain() { h.draining.Store(true) }

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !h.authorized(r.Header) {
		writeJSON(w, http.StatusUnauthorized, ReasonUnauthorized)
		return
	}
	switch {
	case h.cfg.Held:
		writeJSON(w, http.StatusServiceUnavailable, ReasonHeld)
		return
	case h.draining.Load():
		writeJSON(w, http.StatusServiceUnavailable, ReasonDraining)
		return
	case !slices.Contains(Paths(), r.URL.Path):
		writeJSON(w, http.StatusNotFound, ReasonNotFound)
		return
	case r.Method != http.MethodPost:
		w.Header().Set("Allow", http.MethodPost)
		writeJSON(w, http.StatusMethodNotAllowed, ReasonMethod)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, MaxBodyBytes))
	if err != nil {
		if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
			writeJSON(w, http.StatusRequestEntityTooLarge, ReasonTooLarge)
			return
		}
		writeJSON(w, http.StatusBadRequest, ReasonBadRequest)
		return
	}
	if h.cfg.Backend == nil {
		writeJSON(w, http.StatusNotImplemented, ReasonNotImplemented)
		return
	}
	var out any
	switch r.URL.Path {
	case PathRedeem:
		var in RedeemRequest
		if !decodeStrict(body, &in) {
			writeJSON(w, http.StatusBadRequest, ReasonBadRequest)
			return
		}
		out, err = h.cfg.Backend.Redeem(r.Context(), in)
	case PathRegister:
		var in RegisterRequest
		if !decodeStrict(body, &in) {
			writeJSON(w, http.StatusBadRequest, ReasonBadRequest)
			return
		}
		out, err = h.cfg.Backend.Register(r.Context(), in)
	case PathRevoke:
		var in RevokeRequest
		if !decodeStrict(body, &in) {
			writeJSON(w, http.StatusBadRequest, ReasonBadRequest)
			return
		}
		out, err = h.cfg.Backend.Revoke(r.Context(), in)
	case PathDeregister:
		var in DeregisterRequest
		if !decodeStrict(body, &in) {
			writeJSON(w, http.StatusBadRequest, ReasonBadRequest)
			return
		}
		out, err = h.cfg.Backend.Deregister(r.Context(), in)
	}
	if err != nil {
		if ref, ok := errors.AsType[*Refusal](err); ok {
			writeAnswer(w, ref.Status, Response{Reason: ref.Reason, Key: ref.Key})
			return
		}
		// The text of the error can name what an authorization server sent; it stays out of the answer and
		// the log. The backend logs the class of a failure itself.
		h.cfg.Log.Warn("sign-in listener: a sign-in call failed", "call", r.URL.Path)
		writeJSON(w, http.StatusInternalServerError, ReasonFailed)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(out)
}

// decodeStrict decodes exactly one JSON object of the call's type, with no unknown field.
func decodeStrict(body []byte, v any) bool {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return false
	}
	_, err := dec.Token()
	return errors.Is(err, io.EOF)
}

// authorized reports whether the request carries the sign-in key. The header is checked first, so a request
// without a key reads no file. A hash that cannot be read refuses every request.
func (h *Handler) authorized(hd http.Header) bool {
	k, ok := platformkey.Bearer(hd)
	if !ok {
		return false
	}
	want, err := h.cfg.KeyHash()
	if err != nil {
		h.cfg.Log.Warn("sign-in listener: the hash of the sign-in key cannot be read; every sign-in call is refused", "err", err)
		return false
	}
	return platformkey.Matches(k, want)
}

func writeJSON(w http.ResponseWriter, status int, reason string) {
	writeAnswer(w, status, Response{Reason: reason})
}

func writeAnswer(w http.ResponseWriter, status int, r Response) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(r)
}

// ClientConfig configures a Client.
type ClientConfig struct {
	// URL is the base URL of the sign-in listener, with no path, for example
	// http://koinon-mcp-gateway.koinon.svc.cluster.local:8082.
	URL string
	// KeyFile holds the sign-in key. It is read on each call, so a new key needs no restart.
	KeyFile string
	// HTTP is the base client; nil is a plain one.
	HTTP *http.Client
	// Timeout bounds one call (DefaultTimeout when <= 0).
	Timeout time.Duration
	// RevokeTimeout bounds one revocation call (DefaultRevokeTimeout when <= 0).
	RevokeTimeout time.Duration
}

// Client is koinon-api's side of the listener.
type Client struct {
	base    string
	keyFile string
	hc      *http.Client
	// revokeHC is the client of the revocation call, with its longer time limit.
	revokeHC *http.Client
}

// NewClient returns a Client. It reads the key file once, so a missing or bad key fails at start.
func NewClient(cfg ClientConfig) (*Client, error) {
	if !platformkey.ValidURL(cfg.URL) {
		return nil, errors.New("signinroute: the sign-in URL must be an http(s) URL with a host and no user, query or fragment")
	}
	if u, _ := url.Parse(cfg.URL); u.Path != "" && u.Path != "/" {
		return nil, errors.New("signinroute: the sign-in URL is the base URL of the listener, with no path")
	}
	if cfg.KeyFile == "" {
		return nil, errors.New("signinroute: the sign-in key file is required")
	}
	if _, err := ReadKey(cfg.KeyFile); err != nil {
		return nil, err
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = DefaultTimeout
	}
	if cfg.RevokeTimeout <= 0 {
		cfg.RevokeTimeout = DefaultRevokeTimeout
	}
	u, _ := url.Parse(cfg.URL)
	u.Path = ""
	return &Client{
		base: u.String(), keyFile: cfg.KeyFile, hc: platformkey.HTTPClient(cfg.HTTP, cfg.Timeout),
		revokeHC: platformkey.HTTPClient(cfg.HTTP, cfg.RevokeTimeout),
	}, nil
}

// CallError is a call that the gateway did not answer with 200. Reason is the gateway's reason, when it gave
// one. It never holds the key.
type CallError struct {
	// Status is the HTTP status of the answer; 0 when the gateway did not answer.
	Status int
	Reason string
	// Key is the Key of the answer (Response.Key), with ReasonClientKeyRefused only.
	Key string
	Err error
}

func (e *CallError) Error() string {
	switch {
	case e.Status == 0:
		return fmt.Sprintf("koinon-gateway did not answer the sign-in call: %v", e.Err)
	case e.Reason != "":
		return fmt.Sprintf("koinon-gateway answered the sign-in call with %d (%s)", e.Status, e.Reason)
	default:
		return fmt.Sprintf("koinon-gateway answered the sign-in call with %d", e.Status)
	}
}

func (e *CallError) Unwrap() error { return e.Err }

// Call sends in as JSON to the call at path, one of Paths(), with the sign-in key. On 200 it decodes the
// answer into out when out is not nil. Every other result is a *CallError. A path that is not one of Paths()
// is refused before anything is sent, so the key goes to the sign-in calls only.
func (c *Client) Call(ctx context.Context, path string, in, out any) error {
	if !slices.Contains(Paths(), path) {
		return &CallError{Err: fmt.Errorf("%q is not a sign-in call", path)}
	}
	k, err := ReadKey(c.keyFile)
	if err != nil {
		return &CallError{Err: err}
	}
	b, err := json.Marshal(in)
	if err != nil {
		return &CallError{Err: errors.New("the request could not be encoded")}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+path, bytes.NewReader(b)) //nolint:gosec // G704: the configured listener and one of Paths()
	if err != nil {
		return &CallError{Err: errors.New("the request could not be made")}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+k)
	hc := c.hc
	if path == PathRevoke {
		hc = c.revokeHC
	}
	resp, err := hc.Do(req) //nolint:gosec // G704: the configured listener and one of Paths()
	if err != nil {
		// The error of net/http names the URL and the cause; the key is in a header, which it never quotes.
		return &CallError{Err: err}
	}
	defer func() { _ = resp.Body.Close() }()
	body := io.LimitReader(resp.Body, maxResponseBytes)
	if resp.StatusCode != http.StatusOK {
		var r Response
		_ = json.NewDecoder(body).Decode(&r)
		return &CallError{Status: resp.StatusCode, Reason: r.Reason, Key: r.Key}
	}
	if out == nil {
		return nil
	}
	if err := json.NewDecoder(body).Decode(out); err != nil {
		return &CallError{Status: resp.StatusCode, Err: errors.New("the answer could not be decoded")}
	}
	return nil
}

// Redeem asks the gateway to exchange the code of a pending flow and to store the sign-in (ADR 0096 A6.2).
func (c *Client) Redeem(ctx context.Context, in RedeemRequest) (RedeemResponse, error) {
	var out RedeemResponse
	err := c.Call(ctx, PathRedeem, in, &out)
	return out, err
}

// Register asks the gateway for the org's client at an authorization server, registered by DCR when the org
// has none (ADR 0096 A6.3).
func (c *Client) Register(ctx context.Context, in RegisterRequest) (RegisterResponse, error) {
	var out RegisterResponse
	err := c.Call(ctx, PathRegister, in, &out)
	return out, err
}

// Revoke asks the gateway to revoke the tokens of a `revoked` sign-in at its authorization server (ADR 0096 A4.1).
func (c *Client) Revoke(ctx context.Context, in RevokeRequest) (RevokeResponse, error) {
	var out RevokeResponse
	err := c.Call(ctx, PathRevoke, in, &out)
	return out, err
}

// Deregister asks the gateway to delete a DCR client at its authorization server (RFC 7592).
func (c *Client) Deregister(ctx context.Context, in DeregisterRequest) (DeregisterResponse, error) {
	var out DeregisterResponse
	err := c.Call(ctx, PathDeregister, in, &out)
	return out, err
}
