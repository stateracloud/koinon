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
//   - The calls behind the check come in later slices (the code exchange and registration in 3b, the
//     revocation in 7). Until then each call answers 501.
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
	// PathRevoke revokes the tokens of a sign-in (slice 7).
	PathRevoke = "/sign-in/revoke"
)

// Paths are the calls of the listener.
func Paths() []string { return []string{PathRedeem, PathRegister, PathRevoke} }

const (
	// MaxBodyBytes bounds one request. A call names a pending flow or a sign-in, and carries at most an
	// authorization code and a PKCE verifier.
	MaxBodyBytes = 16 << 10
	// DefaultTimeout bounds one call of the Client: the gateway's own request to an authorization server
	// and a margin.
	DefaultTimeout = 30 * time.Second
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
)

// Response is the answer of a refused call.
type Response struct {
	Reason string `json:"reason"`
}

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
	Log  *slog.Logger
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
	if _, err := io.ReadAll(http.MaxBytesReader(w, r.Body, MaxBodyBytes)); err != nil {
		if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
			writeJSON(w, http.StatusRequestEntityTooLarge, ReasonTooLarge)
			return
		}
		writeJSON(w, http.StatusBadRequest, ReasonBadRequest)
		return
	}
	// The calls come in slices 3b and 7 of #237.
	writeJSON(w, http.StatusNotImplemented, ReasonNotImplemented)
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
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(Response{Reason: reason})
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
}

// Client is koinon-api's side of the listener.
type Client struct {
	base    string
	keyFile string
	hc      *http.Client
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
	u, _ := url.Parse(cfg.URL)
	u.Path = ""
	return &Client{base: u.String(), keyFile: cfg.KeyFile, hc: platformkey.HTTPClient(cfg.HTTP, cfg.Timeout)}, nil
}

// CallError is a call that the gateway did not answer with 200. Reason is the gateway's reason, when it gave
// one. It never holds the key.
type CallError struct {
	// Status is the HTTP status of the answer; 0 when the gateway did not answer.
	Status int
	Reason string
	Err    error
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
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+path, bytes.NewReader(b))
	if err != nil {
		return &CallError{Err: errors.New("the request could not be made")}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+k)
	resp, err := c.hc.Do(req)
	if err != nil {
		// The error of net/http names the URL and the cause; the key is in a header, which it never quotes.
		return &CallError{Err: err}
	}
	defer func() { _ = resp.Body.Close() }()
	body := io.LimitReader(resp.Body, maxResponseBytes)
	if resp.StatusCode != http.StatusOK {
		var r Response
		_ = json.NewDecoder(body).Decode(&r)
		return &CallError{Status: resp.StatusCode, Reason: r.Reason}
	}
	if out == nil {
		return nil
	}
	if err := json.NewDecoder(body).Decode(out); err != nil {
		return &CallError{Status: resp.StatusCode, Err: errors.New("the answer could not be decoded")}
	}
	return nil
}
