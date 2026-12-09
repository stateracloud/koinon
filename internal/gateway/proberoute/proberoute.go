// SPDX-License-Identifier: Apache-2.0

// Package proberoute is the egress probe route of Koinon's own gateway (issue #1787, ADR 0097 amendment of
// 2026-12-09). koinon-api tests a code host as an agent reaches it: through koinon-gateway, on the
// upstream leg of the egress routes (egress.Gateway.Probe). The connection test in koinon-api cannot see
// that path itself, because the gateway pod has its own network, NetworkPolicy and URL policy.
//
// The route is on the main listener of koinon-gateway. The NetworkPolicy of that listener admits Koinon's own
// pods (koinon-api among them) and, on Substrate, atenet-egress, which sends the agents' MCP calls. The probe
// key is the fence between them: a request from atenet-egress carries an actor JWT, never the probe key, so
// the route answers it 401. The egress listener keeps its one caller (ADR 0120 item 8). Handler is the
// gateway's side and Client is koinon-api's side.
//
// The design rules:
//
//   - A platform probe key authenticates the caller. The ensure-secrets Job makes it. koinon-api mounts the
//     key, and the gateway mounts only its hash ("sha256:<hex>", the form of gateway.Key.Hash). The gateway
//     compares the hashes in constant time.
//   - The request names an exact host, a port and the connection's CA bundle. It never carries a
//     credential, and the probe sends none.
//   - The answer is a fixed reason, an HTTP status and one flag. It never holds the body of the host, an
//     address or an error text.
//   - The request body has a size limit, and a held or draining gateway refuses the probe.
package proberoute

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/stateracloud/koinon/internal/codehost"
	"github.com/stateracloud/koinon/internal/gateway"
	"github.com/stateracloud/koinon/internal/gateway/egress"
	"github.com/stateracloud/koinon/internal/gateway/route"
)

const (
	// Path is where the gateway serves the route on its main listener.
	Path = "/internal/egress-probe"
	// MaxBodyBytes bounds one request: the CA bundle (codehost.MaxCABundleBytes) and the JSON around it.
	MaxBodyBytes = codehost.MaxCABundleBytes + 4<<10
	// DefaultTimeout bounds one request of the Client: the probe's own bound and a margin.
	DefaultTimeout = egress.ProbeTimeout + 5*time.Second
	// minKeyLength is the shortest key the Client sends. The ensure-secrets Job makes 64 hex characters.
	minKeyLength = 32
)

// ReasonUnauthorized is the reason of a request without the probe key, or with another key.
const ReasonUnauthorized = "unauthorized"

// Request is the body of a probe request.
type Request struct {
	// Host is the exact host of the code host: no pattern, port, path or IP literal.
	Host string `json:"host"`
	// Port is the port of the code host; 0 is 443.
	Port int `json:"port,omitempty"`
	// CABundle is the PEM CA bundle of the code-host connection; "" for none.
	CABundle string `json:"caBundle,omitempty"`
}

// Response is the answer of a probe.
type Response struct {
	// Reason is a fixed reason of egress.Gateway.Probe, or ReasonUnauthorized.
	Reason string `json:"reason"`
	// Status is the HTTP status of the host when Reason is egress.ReasonReached.
	Status int `json:"status,omitempty"`
	// Internal is egress.ProbeResult.Internal.
	Internal bool `json:"internal,omitempty"`
}

// ProbeFunc runs one probe (egress.Gateway.Probe).
type ProbeFunc func(ctx context.Context, t egress.ProbeTarget) egress.ProbeResult

// HandlerConfig configures the gateway's side of the route.
type HandlerConfig struct {
	// Probe runs the probe. Required.
	Probe ProbeFunc
	// KeyHash returns the hash of the probe key, "sha256:<hex>". It is asked on each request, so a new key
	// needs no restart. Required: the route is never served open.
	KeyHash func() (string, error)
	Log     *slog.Logger
}

// NewHandler returns the gateway's side of the route. It serves POST Path only.
func NewHandler(cfg HandlerConfig) (http.Handler, error) {
	switch {
	case cfg.Probe == nil:
		return nil, errors.New("proberoute: a probe function is required")
	case cfg.KeyHash == nil:
		return nil, errors.New("proberoute: the hash of the probe key is required: the route is never served open")
	}
	if cfg.Log == nil {
		cfg.Log = slog.New(slog.DiscardHandler)
	}
	return handler(cfg), nil
}

type handler HandlerConfig

func (h handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// The key comes first, before the method: a caller without it learns nothing about the route, gets no
	// answer about any host, and its body is not read.
	if !h.authorized(r.Header) {
		writeJSON(w, http.StatusUnauthorized, Response{Reason: ReasonUnauthorized})
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "koinon-gateway: the egress probe takes POST", http.StatusMethodNotAllowed)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, MaxBodyBytes))
	if err != nil {
		var mb *http.MaxBytesError
		if errors.As(err, &mb) {
			http.Error(w, fmt.Sprintf("koinon-gateway: the egress probe request is larger than %d bytes", MaxBodyBytes), http.StatusRequestEntityTooLarge)
			return
		}
		http.Error(w, "koinon-gateway: the egress probe request could not be read", http.StatusBadRequest)
		return
	}
	var req Request
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil || dec.More() {
		writeJSON(w, http.StatusBadRequest, Response{Reason: string(route.ReasonBadRequest)})
		return
	}
	t := egress.ProbeTarget{Host: req.Host, Port: req.Port, CABundle: req.CABundle}
	if err := egress.ValidProbeTarget(t); err != nil {
		// The text names the rule; the host is the caller's own input.
		writeJSON(w, http.StatusBadRequest, Response{Reason: string(route.ReasonBadRequest)})
		return
	}
	res := h.Probe(r.Context(), t)
	status := http.StatusOK
	switch res.Reason {
	case egress.ReasonHeld, egress.ReasonDraining:
		status = http.StatusServiceUnavailable
	case route.ReasonBadRequest:
		status = http.StatusBadRequest
	}
	writeJSON(w, status, Response{Reason: string(res.Reason), Status: res.Status, Internal: res.Internal})
}

// authorized reports whether the request carries exactly one bearer key whose hash is the hash of the
// probe key. The hashes are compared in constant time. A hash that cannot be read refuses every request.
func (h handler) authorized(hd http.Header) bool {
	v := hd.Values("Authorization")
	if len(v) != 1 {
		return false
	}
	key, ok := strings.CutPrefix(v[0], "Bearer ")
	if !ok || key == "" {
		return false
	}
	want, err := h.KeyHash()
	if err != nil {
		h.Log.Warn("egress probe: the hash of the probe key cannot be read; every probe is refused", "err", err)
		return false
	}
	got := gateway.HashKey(key)
	return subtle.ConstantTimeCompare([]byte(got), []byte(want)) == 1
}

func writeJSON(w http.ResponseWriter, status int, v Response) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// ReadKeyHash reads the hash of the probe key from file. The hash must be "sha256:" and 64 lower-case hex
// characters. An error names the file, never its content.
func ReadKeyHash(file string) (string, error) {
	b, err := os.ReadFile(file) //nolint:gosec // the path is the operator's flag
	if err != nil {
		return "", fmt.Errorf("read the hash of the egress probe key: %w", err)
	}
	h := strings.TrimSpace(string(b))
	hex, ok := strings.CutPrefix(h, "sha256:")
	if !ok || len(hex) != 64 || strings.Trim(hex, "0123456789abcdef") != "" {
		return "", fmt.Errorf("the file %s does not hold the hash of the egress probe key (sha256:<64 hex characters>)", file)
	}
	return h, nil
}

// ReadKey reads the probe key from file. The key must be at least 32 characters with no white space. An
// error names the file, never its content.
func ReadKey(file string) (string, error) {
	b, err := os.ReadFile(file) //nolint:gosec // the path is the operator's flag
	if err != nil {
		return "", fmt.Errorf("read the egress probe key: %w", err)
	}
	k := strings.TrimSpace(string(b))
	if len(k) < minKeyLength || strings.ContainsAny(k, " \t\r\n") {
		return "", fmt.Errorf("the file %s does not hold an egress probe key of at least %d characters", file, minKeyLength)
	}
	return k, nil
}

// ClientConfig configures a Client.
type ClientConfig struct {
	// URL is the route on the main listener of koinon-gateway, for example
	// http://koinon-mcp-gateway.koinon.svc.cluster.local:8080/internal/egress-probe.
	URL string
	// KeyFile holds the probe key. It is read on each request, so a new key needs no restart.
	KeyFile string
	// HTTP is the base client; nil is a plain one.
	HTTP *http.Client
	// Timeout bounds one request (DefaultTimeout when <= 0).
	Timeout time.Duration
}

// Client is koinon-api's side of the route.
type Client struct {
	url     string
	keyFile string
	hc      *http.Client
}

// NewClient returns a Client. It reads the key file once, so a missing or bad key fails at start.
func NewClient(cfg ClientConfig) (*Client, error) {
	u, err := url.Parse(cfg.URL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("proberoute: the probe URL must be an http(s) URL with a host and no user, query or fragment")
	}
	if cfg.KeyFile == "" {
		return nil, errors.New("proberoute: the probe key file is required")
	}
	if _, err := ReadKey(cfg.KeyFile); err != nil {
		return nil, err
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = DefaultTimeout
	}
	hc := &http.Client{}
	if cfg.HTTP != nil {
		c := *cfg.HTTP
		hc = &c
	}
	hc.Timeout = cfg.Timeout
	// The key goes to koinon-gateway only: never follow a redirect to another host.
	hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &Client{url: cfg.URL, keyFile: cfg.KeyFile, hc: hc}, nil
}

// UnavailableError is a probe that koinon-gateway did not run: it could not be reached, it is held or
// draining, it refused the key or the request, or it failed. Why is a short, fixed text for the person: it
// never holds the key, an address or a URL. Err is the cause for the log, when there is one.
type UnavailableError struct {
	// Status is the HTTP status of the gateway's answer; 0 when the gateway did not answer.
	Status int
	Why    string
	Err    error
}

func (e *UnavailableError) Error() string {
	if e.Err != nil {
		return "koinon-gateway did not run the probe: " + e.Why + ": " + e.Err.Error()
	}
	return "koinon-gateway did not run the probe: " + e.Why
}

func (e *UnavailableError) Unwrap() error { return e.Err }

// Probe asks koinon-gateway to probe req. Every error is an *UnavailableError.
func (c *Client) Probe(ctx context.Context, req Request) (Response, error) {
	key, err := ReadKey(c.keyFile)
	if err != nil {
		return Response{}, &UnavailableError{Why: "koinon-api cannot read its probe key", Err: err}
	}
	b, err := json.Marshal(req)
	if err != nil {
		return Response{}, &UnavailableError{Why: "the request could not be encoded"}
	}
	hr, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url, bytes.NewReader(b))
	if err != nil {
		return Response{}, &UnavailableError{Why: "the request could not be made"}
	}
	hr.Header.Set("Content-Type", "application/json")
	hr.Header.Set("Authorization", "Bearer "+key)
	resp, err := c.hc.Do(hr)
	if err != nil {
		// The error of net/http names the URL and the cause; the key is in a header, which it never quotes.
		return Response{}, &UnavailableError{Why: "koinon-gateway did not answer", Err: err}
	}
	defer func() { _ = resp.Body.Close() }()
	var out Response
	decodeErr := json.NewDecoder(io.LimitReader(resp.Body, 4<<10)).Decode(&out)
	switch {
	case resp.StatusCode == http.StatusOK && decodeErr == nil && out.Reason != "":
		return out, nil
	case out.Reason != "":
		return Response{}, &UnavailableError{Status: resp.StatusCode, Why: fmt.Sprintf("koinon-gateway answered %d (%s)", resp.StatusCode, out.Reason)}
	default:
		return Response{}, &UnavailableError{Status: resp.StatusCode, Why: fmt.Sprintf("koinon-gateway answered %d", resp.StatusCode)}
	}
}
