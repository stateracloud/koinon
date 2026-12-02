// SPDX-License-Identifier: Apache-2.0

// Package stateclient is the gateway copy's side of the State stream (ADR 0097 decision 2.1, issue
// 279 slice 3). It opens StreamState on koinon-api, applies the model half and the MCP half of each
// revision through the half's own apply call, and acknowledges each half once that half is applied.
//
// The model after xDS (Envoy's aggregated discovery service): versioned full snapshots, the client
// acks what it applied, and a reconnect starts from the newest snapshot. It differs in three ways:
// one install-wide revision number for both halves (the ack names the half), no NACK (a half that
// fails to apply is not acked, and the failure is logged and counted), and no nonce (the copy id,
// unique per process incarnation, plays that part).
package stateclient

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	mrand "math/rand/v2"
	"net/http"
	"sync"
	"time"
	"unicode/utf8"

	connect "connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/stateracloud/koinon/internal/gateway"
	"github.com/stateracloud/koinon/internal/gateway/staterev"
	gwv1 "github.com/stateracloud/koinon/internal/gen/koinon/gateway/v1alpha1"
	"github.com/stateracloud/koinon/internal/gen/koinon/gateway/v1alpha1/gatewayv1alpha1connect"
)

// Defaults of Config.
const (
	DefaultMinBackoff   = time.Second
	DefaultMaxBackoff   = 30 * time.Second
	DefaultApplyTimeout = 2 * time.Minute
	// DefaultStaleAfter is how long a half may go without applying a revision it received, and how long the
	// copy may go without a State stream session, before Stale reports it (#1347, #1610). A copy that
	// cannot apply a revision keeps serving its old one: it accepts keys that were revoked. It is shorter
	// than staterev.LagBound, after which the reconciler drops a lagging copy from the served set, so the
	// copy leaves the Service first (the timing order of ADR 0132 decision 6).
	DefaultStaleAfter = staterev.CopyStaleAfter
	ackAttempts       = 3
	// maxBase leaves room in stateserver.MaxCopyIDLen (253) for "-" and the 16-digit boot nonce.
	maxBase = 236
)

// NewCopyID returns a copy id for this process incarnation: base (for example the pod UID) and a
// random boot nonce. Call it once per process start; a copy must never reuse an id after a restart
// (acks are recorded under it).
func NewCopyID(base string) (string, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("stateclient: boot nonce: %w", err)
	}
	if base == "" {
		base = "gateway"
	}
	if len(base) > maxBase {
		cut := maxBase
		for cut > 0 && !utf8.RuneStart(base[cut]) { // never split a multi-byte rune
			cut--
		}
		base = base[:cut]
	}
	return base + "-" + hex.EncodeToString(b[:]), nil
}

// Config configures a Client.
type Config struct {
	// URL is the base URL of the koinon-api listener that serves the stream.
	URL string
	// Token returns the gateway's bearer token. It is called for each request, so a rotated token
	// is picked up without a restart.
	Token func() (string, error)
	// HTTP is the client to use; it must have no overall timeout (the stream is long-lived).
	HTTP *http.Client
	// CopyID is this process incarnation's id (NewCopyID).
	CopyID string
	// Model and MCP apply the two halves. A copy that serves one path only leaves the other nil, and
	// then does not ack that half.
	Model gateway.ModelPathGateway
	MCP   gateway.MCPGateway
	// Egress applies the org egress routes of each revision (#1086 part B); nil when the copy has no
	// egress listener. It is not a half: it has no ack, because nothing waits for it. A failed apply
	// is logged and counted, and the egress gateway then serves the platform routes alone.
	Egress EgressApplier

	// MinBackoff and MaxBackoff bound the wait between connection attempts (defaults above).
	MinBackoff, MaxBackoff time.Duration
	// ApplyTimeout bounds one apply call (default DefaultApplyTimeout).
	ApplyTimeout time.Duration
	// StaleAfter is how long a half may go without applying a received revision, or the copy without a
	// State stream session, before Stale reports it (default DefaultStaleAfter). Now is the clock (default
	// time.Now); a test sets it.
	StaleAfter time.Duration
	Now        func() time.Time
	Metrics    *Metrics
	Log        *slog.Logger
}

// EgressApplier installs the org egress routes of a revision and the credentials they name
// (egress.StateRoutes).
type EgressApplier interface {
	ApplyEgress(ctx context.Context, e gateway.EgressState) error
}

// Client keeps one gateway copy in step with the State stream.
type Client struct {
	cfg Config
	log *slog.Logger
	api gatewayv1alpha1connect.GatewayStateServiceClient

	// applied is the revision each half last applied successfully, acked the last one acked, so a
	// reconnect that replays the same revision neither re-applies it nor loses a failed ack.
	applied map[gwv1.Half]int64
	acked   map[gwv1.Half]int64

	// mu guards what the health listener reads. failing is when each half received a revision that it has
	// not applied, with no successful apply since: a newer revision does not restart the clock. open says
	// a State stream session is open (it carried a revision); downSince is when the last session ended, or
	// when the client started, before its first session.
	mu        sync.Mutex
	failing   map[gwv1.Half]time.Time
	open      bool
	downSince time.Time
}

// Stale returns an error when the copy may serve an old revision, so its /readyz must fail (#1347, #1610,
// ADR 0132 decision 6). There are two conditions, each with the bound StaleAfter:
//   - a half has not applied the newest revision it received (the apply failed or still runs). The clock
//     starts when the half receives a revision it has not applied, and only a successful apply stops it.
//   - the copy has no State stream session, so it cannot learn of a newer revision. The clock starts when
//     the last session ended, or when the client started.
//
// A stored ack is not a condition: only the reconciler uses it (staterev.ServedCopies). A copy that applied
// the newest revision but cannot store the ack still serves that revision. Stale returns nil inside the bound.
func (c *Client) Stale() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.cfg.Now()
	for h, since := range c.failing {
		if d := now.Sub(since); d >= c.cfg.StaleAfter {
			return fmt.Errorf("the %s half has not applied a received State revision for %s", halfLabel(h), d.Round(time.Second))
		}
	}
	if d := now.Sub(c.downSince); !c.open && d >= c.cfg.StaleAfter {
		return fmt.Errorf("no State stream session for %s", d.Round(time.Second))
	}
	return nil
}

// setOpen records that a State stream session opened (it carried a revision) or ended.
func (c *Client) setOpen(open bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.open && !open {
		c.downSince = c.cfg.Now()
	}
	c.open = open
}

func (c *Client) setFailing(h gwv1.Half, failed bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !failed {
		delete(c.failing, h)
		return
	}
	if _, ok := c.failing[h]; !ok {
		c.failing[h] = c.cfg.Now()
	}
}

// New returns a Client.
func New(cfg Config) (*Client, error) {
	switch {
	case cfg.URL == "":
		return nil, errors.New("stateclient: a URL is required")
	case cfg.Token == nil:
		return nil, errors.New("stateclient: a token source is required")
	case cfg.CopyID == "" || len(cfg.CopyID) > 253:
		return nil, errors.New("stateclient: the copy id must be 1 to 253 characters (see NewCopyID)")
	case cfg.Model == nil && cfg.MCP == nil:
		return nil, errors.New("stateclient: at least one half must be served")
	}
	if cfg.HTTP == nil {
		cfg.HTTP = &http.Client{}
	}
	if cfg.MinBackoff <= 0 {
		cfg.MinBackoff = DefaultMinBackoff
	}
	if cfg.MaxBackoff < cfg.MinBackoff {
		cfg.MaxBackoff = max(DefaultMaxBackoff, cfg.MinBackoff)
	}
	if cfg.ApplyTimeout <= 0 {
		cfg.ApplyTimeout = DefaultApplyTimeout
	}
	if cfg.StaleAfter <= 0 {
		cfg.StaleAfter = DefaultStaleAfter
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Metrics == nil {
		cfg.Metrics = NewMetrics(nil)
	}
	log := cfg.Log
	if log == nil {
		log = slog.Default()
	}
	hc := *cfg.HTTP
	base := hc.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	hc.Transport = bearer{base: base, token: cfg.Token}
	return &Client{
		cfg: cfg, log: log,
		api:     gatewayv1alpha1connect.NewGatewayStateServiceClient(connect.NewClient(connecthttp.NewTransport(&hc, cfg.URL))),
		applied: map[gwv1.Half]int64{}, acked: map[gwv1.Half]int64{},
		failing: map[gwv1.Half]time.Time{}, downSince: cfg.Now(),
	}, nil
}

type bearer struct {
	base  http.RoundTripper
	token func() (string, error)
}

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	tok, err := b.token()
	if err != nil {
		return nil, err
	}
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+tok)
	return b.base.RoundTrip(r)
}

// Run follows the stream until ctx ends, reconnecting with backoff (and jitter) after any failure.
// On each connect the server sends the newest revision as a full snapshot, so a reconnect needs no
// state of its own. It returns ctx's error.
func (c *Client) Run(ctx context.Context) error {
	c.mu.Lock()
	if !c.open {
		c.downSince = c.cfg.Now() // the clock of "no session" starts here, before the first session
	}
	c.mu.Unlock()
	backoff := c.cfg.MinBackoff
	for ctx.Err() == nil {
		n, handled, err := c.session(ctx)
		if ctx.Err() != nil {
			break
		}
		c.log.Warn("gateway State stream ended; reconnecting", "err", err, "revisions", n, "retry_in", backoff)
		if handled {
			// The stream worked and every revision it carried applied. An ack that was not stored is
			// retried by this reconnect at the minimum interval: a growing backoff would hold the copy
			// without a session for longer than StaleAfter, and /readyz would fail for a copy that serves
			// the newest revision. A database that is down fails the connect itself, which backs off.
			backoff = c.cfg.MinBackoff
		}
		select {
		case <-ctx.Done():
		case <-time.After(backoff/2 + mrand.N(backoff/2+1)): //nolint:gosec // jitter, not a secret
		}
		backoff = min(backoff*2, c.cfg.MaxBackoff)
	}
	return ctx.Err()
}

// session runs one connection and returns how many revisions it received, whether the session
// ended with every received revision applied (only then does Run reset its backoff; a persistent apply
// failure must keep growing it), and why it ended. The session counts as open for Stale from its first
// revision to its end: the server sends the newest revision at connect, so a session that carries none
// never reached it.
func (c *Client) session(ctx context.Context) (int, bool, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	req := &gwv1.StreamStateRequest{CopyId: c.cfg.CopyID}
	if c.cfg.Model != nil {
		req.Halves = append(req.Halves, gwv1.Half_HALF_MODEL)
	}
	if c.cfg.MCP != nil {
		req.Halves = append(req.Halves, gwv1.Half_HALF_MCP)
	}
	stream, err := c.api.StreamState(ctx, req)
	if err != nil {
		c.cfg.Metrics.Connects.WithLabelValues(connectFailed).Inc()
		return 0, false, err
	}
	defer func() { _ = stream.Close() }()
	n := 0
	for {
		u, err := stream.Receive()
		if errors.Is(err, io.EOF) {
			return n, n > 0, errors.New("the server closed the stream")
		}
		if err != nil {
			if n == 0 {
				c.cfg.Metrics.Connects.WithLabelValues(connectFailed).Inc()
			}
			return n, n > 0, err
		}
		if n == 0 {
			c.cfg.Metrics.Connects.WithLabelValues(connectEstablished).Inc()
			c.setOpen(true)
			defer c.setOpen(false)
		}
		n++
		if applyErr, ackErr := c.handle(ctx, u); applyErr != nil || ackErr != nil {
			// A failed apply or an ack that could not be stored: reconnecting replays the newest
			// revision, which is applied again (idempotent) or skipped, and acked again.
			return n, applyErr == nil, errors.Join(applyErr, ackErr)
		}
	}
}

// handle applies both halves of u and acks each one that applied. The halves are independent: one
// failing to apply does not hold back the other. It returns the failed applies and the acks that were
// not stored apart; either ends the session, so that Run reconnects and the replayed newest revision
// retries the half. The org egress routes go first: the reconciler reads an ack of the MCP half as "this
// copy serves the revision's forge credentials" too (#1086 part C2), so a run's first clone never meets
// the routes of an older revision.
func (c *Client) handle(ctx context.Context, u *gwv1.StateUpdate) (applyErr, ackErr error) {
	state := staterev.FromProto(u)
	if c.cfg.Egress != nil {
		c.egress(ctx, u.GetRevision(), state.EgressState)
	}
	if c.cfg.Model != nil {
		ap, ak := c.half(ctx, u.GetRevision(), gwv1.Half_HALF_MODEL, func(ctx context.Context) error {
			_, err := c.cfg.Model.ApplyModel(ctx, state.ModelConfig())
			return err
		})
		applyErr, ackErr = errors.Join(applyErr, ap), errors.Join(ackErr, ak)
	}
	if c.cfg.MCP != nil {
		ap, ak := c.half(ctx, u.GetRevision(), gwv1.Half_HALF_MCP, func(ctx context.Context) error {
			_, err := c.cfg.MCP.ApplyMCP(ctx, state.MCPConfig())
			return err
		})
		applyErr, ackErr = errors.Join(applyErr, ap), errors.Join(ackErr, ak)
	}
	return applyErr, ackErr
}

// egress applies the org egress routes of every revision, also a replayed one: the apply is cheap
// and idempotent. A failure does not end the session, because a replay carries the same routes.
func (c *Client) egress(ctx context.Context, rev int64, e gateway.EgressState) {
	actx, cancel := context.WithTimeout(ctx, c.cfg.ApplyTimeout)
	defer cancel()
	if err := c.cfg.Egress.ApplyEgress(actx, e); err != nil {
		c.cfg.Metrics.Applied.WithLabelValues(halfEgress, resultFailed).Inc()
		// A route fault serves the platform routes alone; a bad actor row is skipped and the other actors stay.
		c.log.Error("the org egress routes or actors of a State revision had a fault; a route fault serves the platform routes alone, and bad actor rows are skipped while the other actors are served",
			"revision", rev, "routes", len(e.EgressRoutes), "credentials", len(e.EgressCredentials), "actors", len(e.EgressActors), "err", err)
		return
	}
	c.cfg.Metrics.Applied.WithLabelValues(halfEgress, resultOK).Inc()
}

// half applies one half of revision rev and acks it. applyErr is a failed apply: the half still serves an
// older revision, and Stale counts from the receipt of rev. ackErr is an ack that was not stored: the half
// serves rev, so it is not stale, and only the reconciler waits for the ack (ADR 0132 decision 6).
func (c *Client) half(ctx context.Context, rev int64, h gwv1.Half, apply func(context.Context) error) (applyErr, ackErr error) {
	name := halfLabel(h)
	// Skipped only for the very revision already applied. A lower number (a restored database) is
	// applied again, because the copy must follow the stream, not remember the highest.
	if got, ok := c.applied[h]; !ok || got != rev {
		// The half lags from the receipt of a revision it has not applied until an apply succeeds: /readyz
		// fails once that takes StaleAfter. A clock that already runs (an older revision) goes on.
		c.setFailing(h, true)
		actx, cancel := context.WithTimeout(ctx, c.cfg.ApplyTimeout)
		err := apply(actx)
		cancel()
		var rejected *gateway.RejectedError
		switch {
		case err == nil:
		case errors.As(err, &rejected):
			// The gateway serves everything but the rejected objects: the half is live, so it is acked
			// (the reconciler reports each rejection on its org).
			c.log.Warn("gateway rejected objects of a State revision", "half", name, "revision", rev, "err", err)
		default:
			c.cfg.Metrics.Applied.WithLabelValues(name, resultFailed).Inc()
			c.log.Error("applying a State revision failed; not acked", "half", name, "revision", rev, "err", err)
			delete(c.applied, h)
			// The clock set above goes on. End the session: Run reconnects with backoff and the server replays the newest
			// revision, which applies this half again (the other half is skipped as applied).
			return fmt.Errorf("apply %s revision %d: %w", name, rev, err), nil
		}
		c.cfg.Metrics.Applied.WithLabelValues(name, resultOK).Inc()
		c.applied[h] = rev
	}
	c.setFailing(h, false) // the half serves rev: it is current, whether or not the ack is stored
	if got, ok := c.acked[h]; ok && got == rev {
		return nil, nil
	}
	var err error
	for attempt := 1; attempt <= ackAttempts; attempt++ {
		_, err = c.api.AckRevision(ctx, &gwv1.AckRevisionRequest{CopyId: c.cfg.CopyID, Revision: rev, Half: h})
		if err == nil {
			c.acked[h] = rev
			return nil, nil
		}
		if ctx.Err() != nil {
			break
		}
		switch connect.CodeOf(err) {
		case connect.CodeFailedPrecondition, connect.CodeInvalidArgument, connect.CodeUnauthenticated:
			// Waiting cannot make these succeed (a pruned revision, a bad request, a bad token):
			// end the session so Run reconnects and gets the newest revision.
			attempt = ackAttempts
		}
		if attempt == ackAttempts {
			break
		}
		select {
		case <-ctx.Done():
		case <-time.After(time.Duration(attempt) * 100 * time.Millisecond):
		}
	}
	c.cfg.Metrics.AckFailures.WithLabelValues(name).Inc()
	return nil, fmt.Errorf("ack %s revision %d: %w", name, rev, err)
}

const (
	connectEstablished = "established"
	connectFailed      = "failed"
	resultOK           = "ok"
	resultFailed       = "failed"
	halfEgress         = "egress"
)

func halfLabel(h gwv1.Half) string {
	if h == gwv1.Half_HALF_MCP {
		return "mcp"
	}
	return "model"
}

// Metrics are the client's metrics. Labels are fixed sets: never the copy, an org or an agent.
type Metrics struct {
	Connects    *prometheus.CounterVec
	Applied     *prometheus.CounterVec
	AckFailures *prometheus.CounterVec
}

// NewMetrics creates the metrics and registers them with reg (nil: not registered).
func NewMetrics(reg prometheus.Registerer) *Metrics {
	m := &Metrics{
		Connects: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "koinon_gateway_state_connects_total",
			Help: "State stream connection attempts by result (established, failed).",
		}, []string{"result"}),
		Applied: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "koinon_gateway_state_revisions_applied_total",
			Help: "State revisions applied by half (model, mcp, egress) and result (ok, failed).",
		}, []string{"half", "result"}),
		AckFailures: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "koinon_gateway_state_ack_failures_total",
			Help: "State acks that could not be recorded after retries, by half.",
		}, []string{"half"}),
	}
	for _, r := range []string{connectEstablished, connectFailed} {
		m.Connects.WithLabelValues(r)
	}
	for _, h := range []string{"model", "mcp"} {
		m.AckFailures.WithLabelValues(h)
	}
	for _, h := range []string{"model", "mcp", halfEgress} {
		for _, r := range []string{resultOK, resultFailed} {
			m.Applied.WithLabelValues(h, r)
		}
	}
	if reg != nil {
		reg.MustRegister(m.Connects, m.Applied, m.AckFailures)
	}
	return m
}
