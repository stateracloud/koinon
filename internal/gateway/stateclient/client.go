// SPDX-License-Identifier: Apache-2.0

// Package stateclient is the gateway copy's side of the State service (ADR 0097 decision 2.1, issue 279
// slice 3, ADR 0132 decision 6). It opens StreamState on koinon-api and applies the model half and the MCP
// half of each revision through the half's own apply call. Every 2 s it also calls Report, the unary call
// that stores its acks and returns the newest revision, and keeps a freshness lease from it.
//
// The model after xDS (Envoy's aggregated discovery service): versioned full snapshots, and a reconnect
// starts from the newest snapshot. It differs in four ways: one install-wide revision number for both
// halves, no NACK of a whole revision (a half that fails to apply is not reported as applied, and the failure
// is logged and counted; a credential that the copy cannot use is a fault in the list of its half, as in the
// error_detail of xDS, and the copy serves every other credential), no nonce (the copy id, unique per process incarnation, plays that part), and the confirmation
// is a lease: "current" is a comparison of versions (the revision the copy applied against the newest one
// the server read), and time only measures the age of the last positive proof, as in Kubernetes Node Leases
// and client-go leader election. A copy with no recent proof is not ready (it fails closed).
package stateclient

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	mrand "math/rand/v2"
	"net/http"
	"slices"
	"sync"
	"time"
	"unicode/utf8"

	connect "connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/stateracloud/koinon/internal/gateway"
	"github.com/stateracloud/koinon/internal/gateway/route"
	"github.com/stateracloud/koinon/internal/gateway/staterev"
	gwv1 "github.com/stateracloud/koinon/internal/gen/koinon/gateway/v1alpha1"
	"github.com/stateracloud/koinon/internal/gen/koinon/gateway/v1alpha1/gatewayv1alpha1connect"
)

// Defaults of Config.
const (
	DefaultMinBackoff = time.Second
	// DefaultMaxBackoff caps the wait between stream connections. The stream only pushes revisions fast, so a
	// long wait costs latency, not correctness; 5 s keeps the recovery after an outage short.
	DefaultMaxBackoff   = 5 * time.Second
	DefaultApplyTimeout = 2 * time.Minute
	// DefaultFreshFor is S: how long after the send of a confirming Report the copy stays ready. It is
	// shorter than staterev.LagBound by the margins of the one inequality in staterev (ADR 0132 decision 6):
	// a copy that cannot prove it is current leaves the Service before the reconciler drops it.
	DefaultFreshFor = staterev.CopyFreshFor
	// DefaultReportInterval is how often the copy calls Report.
	DefaultReportInterval = staterev.ReportInterval
	// DefaultReportTimeout bounds one Report call. The lease counts from the send, so a slow call only
	// shortens the time that a success leaves.
	DefaultReportTimeout = 2 * time.Second
	// DefaultLeaveTimeout bounds the last Report (leaving set) that a copy makes when Run's ctx ends. A failed
	// or slow call delays shutdown by this much at most; the copy then leaves the live set when its last
	// Report ages out (staterev.LiveCopyMaxAge), as a crashed copy does.
	DefaultLeaveTimeout = time.Second
	// restartAfter is the number of Reports in a row that see a revision the stream never delivered
	// before the copy restarts the stream (a silent stream, or a lost wake-up).
	restartAfter = 2
	// maxBase leaves room in stateserver.MaxCopyIDLen (253) for "-" and the 16-digit boot nonce.
	maxBase = 236
	// kickFloor is the shortest wait after a Report that a changed fault list started.
	kickFloor = 250 * time.Millisecond
)

// NewCopyID returns a copy id for this process incarnation: base and a random boot nonce of 16 hex
// characters. base is the pod UID: koinon-api accepts a copy id only when it is "<UID of the calling
// pod>-<16 hex>" (podauth.BindCopy, issue 1623). Call it once per process start; a copy must never reuse
// an id after a restart (acks are recorded under it).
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
	// Token returns the gateway pod's projected ServiceAccount token. It is called for each request, so a refreshed token
	// is picked up without a restart.
	Token func() (string, error)
	// HTTP is the client to use; it must have no overall timeout (the stream is long-lived).
	HTTP *http.Client
	// CopyID is this process incarnation's id (NewCopyID).
	CopyID string
	// Model and MCP apply the two halves. A copy that serves one path only leaves the other nil, and
	// then does not report that half.
	Model gateway.ModelPathGateway
	MCP   gateway.MCPGateway
	// Egress applies the org egress routes of each revision (#1086 part B); nil when the copy has no
	// egress listener. It is not a half: it has no ack, because nothing waits for it. A failed apply
	// is logged and counted, and the egress gateway then serves the platform routes alone.
	Egress EgressApplier
	// Credentials fetches the sealed credentials that each revision names (slice 1d of #1610) before the copy
	// applies the revision, and lists the ones it cannot use as the faults of the MCP half (the forge
	// credentials ride on that half). Nil: the copy serves no sealed credential.
	Credentials CredentialSyncer

	// MinBackoff and MaxBackoff bound the wait between connection attempts (defaults above).
	MinBackoff, MaxBackoff time.Duration
	// ApplyTimeout bounds one apply call (default DefaultApplyTimeout).
	ApplyTimeout time.Duration
	// FreshFor is S, the lease (default DefaultFreshFor). ReportInterval and ReportTimeout set the cadence
	// and the bound of the Report call; LeaveTimeout bounds the last Report at shutdown (default
	// DefaultLeaveTimeout). Now is the clock (default time.Now; its readings must carry the monotonic
	// clock); a test sets it.
	FreshFor       time.Duration
	ReportInterval time.Duration
	ReportTimeout  time.Duration
	LeaveTimeout   time.Duration
	Now            func() time.Time
	Metrics        *Metrics
	Log            *slog.Logger
}

// CredentialSyncer keeps the sealed credentials that the State names (credfetch.Store).
type CredentialSyncer interface {
	// Sync fetches, checks and opens the envelope of each ref that is not held. It never fails: a credential
	// that cannot be had becomes a fault, and the rest is served.
	Sync(ctx context.Context, refs []gateway.SealedRef)
	// Activate records refs as the credentials of the revision that the copy has applied: the fault list
	// (gateway.FaultSource) describes them from now on, and an envelope that no longer counts goes. The client
	// calls it under its lock, together with the record of the applied revision, so a Report never pairs a
	// revision with the fault list of another. It must not block.
	Activate(refs []gateway.SealedRef)
	// Serve records refs as the credentials that the installed egress routes name: their envelopes stay while
	// those routes are served, whatever the MCP half does. The client calls it right after the egress apply. It
	// must not block.
	Serve(refs []gateway.SealedRef)
	gateway.FaultSource
}

// EgressApplier installs the org egress routes of a revision and the credentials they name
// (egress.StateRoutes).
type EgressApplier interface {
	ApplyEgress(ctx context.Context, e gateway.EgressState) error
}

// Client keeps one gateway copy in step with the State stream and renews its freshness lease.
type Client struct {
	cfg Config
	log *slog.Logger
	api gatewayv1alpha1connect.GatewayStateServiceClient

	// mu guards what the report loop and the health listener read. applied is the revision each half last
	// applied successfully (a reconnect that replays the same revision does not apply it again). received
	// is the newest revision the stream delivered, and behind counts the Reports in a row that saw a newer
	// one. confirmedAt is the SEND time of the newest Report that saw the copy current (the copy's own
	// monotonic clock). restart ends the open stream session.
	mu          sync.Mutex
	applied     map[gwv1.Half]int64
	received    int64
	behind      int
	confirmed   bool
	confirmedAt time.Time
	restart     context.CancelFunc
	// faults keeps the last credential fault list of each half and the generation that the copy raised for
	// each change of it (slice 1c of #1610). kick wakes the report loop when a list changed.
	faults map[gwv1.Half]*faultState
	kick   chan struct{}
}

// faultState is the last list that a half reported, and its generation.
type faultState struct {
	generation int64
	list       []gateway.CredentialFault
}

// Current returns nil while the copy proved that it is current, and an error otherwise, so its /readyz
// fails (#1347, #1610, ADR 0132 decision 6). The proof is a Report that the copy sent less than FreshFor ago,
// whose answer named the newest revision that the copy had applied for every half it serves. Nothing else
// decides: not the stream, not a stored ack, not the time since the last revision. A copy that never had a
// confirmation is not current.
func (c *Client) Current() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.confirmed {
		return errors.New("no State report confirmed that the copy is current yet")
	}
	if d := c.cfg.Now().Sub(c.confirmedAt); d >= c.cfg.FreshFor {
		return fmt.Errorf("the last State report that confirmed the copy is current was sent %s ago", d.Round(time.Second))
	}
	return nil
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
	if cfg.FreshFor <= 0 {
		cfg.FreshFor = DefaultFreshFor
	}
	if cfg.ReportInterval <= 0 {
		cfg.ReportInterval = DefaultReportInterval
	}
	if cfg.ReportTimeout <= 0 {
		cfg.ReportTimeout = DefaultReportTimeout
	}
	if cfg.LeaveTimeout <= 0 {
		cfg.LeaveTimeout = DefaultLeaveTimeout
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
		applied: map[gwv1.Half]int64{},
		faults:  map[gwv1.Half]*faultState{},
		kick:    make(chan struct{}, 1),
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

// Run follows the stream and renews the lease until ctx ends. The stream reconnects with backoff (and
// jitter) after any failure; on each connect the server sends the newest revision as a full snapshot, so a
// reconnect needs no state of its own. When ctx ends it sends the last Report (leaving set, at most
// LeaveTimeout) so the copy leaves the live set at once. It returns ctx's error.
//
// The first Report ends (it succeeds, fails or times out after ReportTimeout) before the stream opens (#1775):
// koinon-api gives a sealed credential only to a copy whose Report row says which halves it serves, so the first
// fetch of a new copy finds its row. A first Report that fails delays the stream by ReportTimeout at most, and
// the fetch again within credfetch.Store.Sync covers a fetch that comes before the row all the same.
func (c *Client) Run(ctx context.Context) error {
	var wg sync.WaitGroup
	reported := make(chan struct{})
	wg.Add(1)
	go func() { defer wg.Done(); c.reportLoop(ctx, reported) }()
	defer wg.Wait()
	select {
	case <-reported:
	case <-ctx.Done():
		return ctx.Err()
	}
	backoff := c.cfg.MinBackoff
	for ctx.Err() == nil {
		n, handled, err := c.session(ctx)
		if ctx.Err() != nil {
			break
		}
		c.log.Warn("gateway State stream ended; reconnecting", "err", err, "revisions", n, "retry_in", backoff)
		if handled {
			// The stream worked and every revision it carried applied: the next failure starts from the
			// minimum again. A persistent apply failure keeps growing the wait.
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

// reportLoop calls Report every ReportInterval. It never waits for an apply: a hung apply only means that
// no Report confirms, so the copy goes unready when the lease runs out. When ctx ends it makes the last
// Report (leave); a Report in flight is cancelled first, so no Report touches the row after it. It closes
// reported when the first Report ended.
func (c *Client) reportLoop(ctx context.Context, reported chan<- struct{}) {
	defer c.leave(ctx)
	first := true
	for ctx.Err() == nil {
		c.Report(ctx)
		if first {
			close(reported)
			first = false
		}
		wait := c.cfg.ReportInterval
		select {
		case <-ctx.Done():
		case <-time.After(wait):
		case <-c.kick:
			// A fault list changed: the next Report is the new acknowledgement. The floor keeps a flapping
			// fault from sending a Report for each flap.
			select {
			case <-ctx.Done():
			case <-time.After(kickFloor):
			}
		}
	}
}

// FaultsChanged tells the client that the credential fault list of a half may have changed, so it sends a new
// acknowledgement at once and not at the next Report. It never blocks and may be called from any goroutine.
func (c *Client) FaultsChanged() {
	select {
	case c.kick <- struct{}{}:
	default:
	}
}

// faultSource returns the fault source of half h, nil when the gateway of that half does not find faults.
func (c *Client) faultSource(h gwv1.Half) gateway.FaultSource {
	var g any
	switch h {
	case gwv1.Half_HALF_MODEL:
		if c.cfg.Model != nil {
			g = c.cfg.Model
		}
	case gwv1.Half_HALF_MCP:
		if c.cfg.MCP != nil {
			g = c.cfg.MCP
		}
	}
	fs, _ := g.(gateway.FaultSource)
	if h == gwv1.Half_HALF_MCP && c.cfg.Credentials != nil && c.cfg.MCP != nil {
		// The forge credentials ride on the MCP half: a copy acks them with it.
		if fs == nil {
			return c.cfg.Credentials
		}
		return joinFaults{fs, c.cfg.Credentials}
	}
	return fs
}

// joinFaults is the fault list of two sources.
type joinFaults []gateway.FaultSource

func (j joinFaults) Faults() []gateway.CredentialFault {
	var out []gateway.CredentialFault
	for _, f := range j {
		out = append(out, f.Faults()...)
	}
	return out
}

// faultLists reads the fault list of each half that has a source and returns the lists to send. A list is
// sent with each Report once its generation is above 0 (the full list, never a delta, so a Report that was
// lost costs nothing). The generation grows only when the list differs from the last one. The caller holds mu.
func (c *Client) faultLists(applied map[gwv1.Half]int64) []*gwv1.HalfFaults {
	var out []*gwv1.HalfFaults
	for _, h := range c.halves() {
		fs := c.faultSource(h)
		if fs == nil {
			continue
		}
		list := canonicalFaults(c.validFaults(h, fs.Faults()))
		if len(list) > staterev.MaxFaults {
			// The server drops a longer list. The first MaxFaults of the sorted list is stable, so the list does not flap.
			list = list[:staterev.MaxFaults]
		}
		st := c.faults[h]
		if st == nil {
			st = &faultState{}
			c.faults[h] = st
		}
		if !slices.Equal(list, st.list) && (st.generation > 0 || len(list) > 0) {
			// An empty first list is no change: no fault was ever reported.
			st.generation++
		}
		st.list = list
		if st.generation == 0 {
			continue
		}
		out = append(out, &gwv1.HalfFaults{Half: h, Generation: st.generation, Revision: applied[h], Faults: staterev.FaultsToProto(list)})
	}
	return out
}

// validFaults keeps the faults that the server takes (staterev.ValidateFault). The server refuses a list
// with one bad entry, so a bad entry is dropped here and logged, and the other faults still reach the store.
func (c *Client) validFaults(h gwv1.Half, in []gateway.CredentialFault) []gateway.CredentialFault {
	out := make([]gateway.CredentialFault, 0, len(in))
	for _, f := range in {
		if err := staterev.ValidateFault(f); err != nil {
			c.log.Warn("gateway dropped a credential fault that the server would refuse", "half", h.String(),
				"credential_id_len", len(f.ID), "hash_len", len(f.Hash), "reason", string(f.Reason), "err", err)
			continue
		}
		out = append(out, f)
	}
	return out
}

// canonicalFaults sorts a fault list and removes a repeated entry, so two lists with the same faults in
// another order are one list. It returns a copy.
func canonicalFaults(in []gateway.CredentialFault) []gateway.CredentialFault {
	out := slices.Clone(in)
	slices.SortFunc(out, func(a, b gateway.CredentialFault) int {
		return cmp.Or(cmp.Compare(a.ID, b.ID), cmp.Compare(a.Hash, b.Hash), cmp.Compare(a.Reason, b.Reason))
	})
	return slices.Compact(out)
}

// leave makes one Report with leaving set, bounded by LeaveTimeout, so that koinon-api removes the copy from
// the live set at once and no gated start waits for an ack this copy will never send (ADR 0132 decision 6).
// A failure only costs time: the copy then leaves the live set when its last Report ages out.
func (c *Client) leave(ctx context.Context) {
	lctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), c.cfg.LeaveTimeout)
	defer cancel()
	req := &gwv1.ReportRequest{CopyId: c.cfg.CopyID, ServesMcp: c.cfg.MCP != nil, NoModel: c.cfg.Model == nil, Leaving: true}
	if _, err := c.api.Report(lctx, req); err != nil {
		c.cfg.Metrics.Reports.WithLabelValues(resultFailed).Inc()
		c.log.Warn("gateway State leaving report failed; the copy leaves the live set when its last report ages out", "err", err)
		return
	}
	c.cfg.Metrics.Reports.WithLabelValues(resultOK).Inc()
}

// Report makes one Report call and renews the lease when the answer says that the copy is current. The
// lease counts from the time that the request was SENT: whatever the server read, it read after that
// moment, and a delayed answer must not extend the lease. A copy is current when it applied the newest
// revision for every half it serves; a restored database may hold a lower number, which is not current
// until the copy applied it. Two Reports in a row that see a revision the stream never delivered end the
// stream session, so the reconnect brings the newest snapshot.
func (c *Client) Report(ctx context.Context) {
	req := &gwv1.ReportRequest{CopyId: c.cfg.CopyID, ServesMcp: c.cfg.MCP != nil, NoModel: c.cfg.Model == nil}
	c.mu.Lock()
	sent := c.cfg.Now()
	applied := map[gwv1.Half]int64{}
	for _, h := range c.halves() {
		if rev, ok := c.applied[h]; ok {
			applied[h] = rev
			req.Applied = append(req.Applied, &gwv1.HalfApplied{Half: h, Revision: rev})
		}
	}
	req.Faults = c.faultLists(applied)
	c.mu.Unlock()
	rctx, cancel := context.WithTimeout(ctx, c.cfg.ReportTimeout)
	resp, err := c.api.Report(rctx, req)
	cancel()
	if err != nil {
		if ctx.Err() == nil {
			c.cfg.Metrics.Reports.WithLabelValues(resultFailed).Inc()
			c.log.Warn("gateway State report failed; the lease is not renewed", "err", err)
		}
		return
	}
	c.cfg.Metrics.Reports.WithLabelValues(resultOK).Inc()
	if !resp.GetAcksStored() {
		c.cfg.Metrics.AckFailures.Inc()
	}
	latest := resp.GetLatestRevision()
	current := latest > 0
	for _, h := range c.halves() {
		if applied[h] != latest {
			current = false
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if current {
		if !c.confirmed || sent.After(c.confirmedAt) {
			c.confirmed, c.confirmedAt = true, sent
		}
	}
	if latest > 0 && latest != c.received && !current {
		if c.behind++; c.behind >= restartAfter && c.restart != nil {
			c.log.Warn("gateway State reports see a revision the stream never delivered; restarting the stream", "latest", latest, "received", c.received)
			c.restart()
			c.behind = 0
		}
		return
	}
	c.behind = 0
}

func (c *Client) halves() []gwv1.Half {
	var hs []gwv1.Half
	if c.cfg.Model != nil {
		hs = append(hs, gwv1.Half_HALF_MODEL)
	}
	if c.cfg.MCP != nil {
		hs = append(hs, gwv1.Half_HALF_MCP)
	}
	return hs
}

// session runs one connection and returns how many revisions it received, whether the session
// ended with every received revision applied (only then does Run reset its backoff; a persistent apply
// failure must keep growing it), and why it ended.
func (c *Client) session(ctx context.Context) (int, bool, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	c.mu.Lock()
	c.restart, c.behind = cancel, 0
	c.mu.Unlock()
	req := &gwv1.StreamStateRequest{CopyId: c.cfg.CopyID, Halves: c.halves()}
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
		}
		n++
		c.delivered(u.GetRevision())
		if err := c.handle(ctx, u); err != nil {
			// A failed apply: reconnecting replays the newest revision, which is applied again (the half
			// that applied is skipped).
			return n, false, err
		}
	}
}

// delivered records that the stream delivered rev. A delivery proves the stream is not silent: it clears the
// miss streak, so a Report answer that the delivery overtook cannot count as a second miss and end the
// session (which would cancel the apply of rev).
func (c *Client) delivered(rev int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.received, c.behind = rev, 0
}

// handle applies both halves of u. The halves are independent: one failing to apply does not hold back the
// other. A failure ends the session, so that Run reconnects and the replayed newest revision retries the
// half. The org egress routes go first: the reconciler reads an ack of the MCP half as "this copy serves the
// revision's forge credentials" too (#1086 part C2), so a run's first clone never meets the routes of an
// older revision.
func (c *Client) handle(ctx context.Context, u *gwv1.StateUpdate) error {
	// A route that names a CA bundle that the message does not hold stays in the revision, closed (staterev.Decode);
	// the rest of the revision is applied. The egress half counts the fault as a failed apply (c.egress).
	state, decodeErr := staterev.Decode(u)
	refs := credentialRefs(state.EgressCredentials)
	// activate makes the credentials of this revision the ones whose faults the acks carry. It runs under mu.
	var activate func()
	if c.cfg.Credentials != nil {
		// The sealed credentials first: the routes of the revision then find the envelopes they name, and the
		// copy acks the revision only after it fetched and opened them. A credential that cannot be had is a
		// fault in the ack, not a failure of the revision. The envelopes of the served routes stay until Serve and
		// activate no longer name them, so those routes keep working while this revision is fetched.
		c.syncCredentials(ctx, refs)
		if err := ctx.Err(); err != nil {
			// The session ended during the fetch (a stream restart or a stop). A fetch cut short says nothing
			// about the credentials, so nothing of the revision is applied: the routes must not go out without the
			// envelopes they name. The reconnect delivers the newest revision again.
			return err
		}
		activate = func() { c.cfg.Credentials.Activate(refs) }
	}
	if c.cfg.Egress != nil {
		c.egress(ctx, u.GetRevision(), state.EgressState, decodeErr)
		if c.cfg.Credentials != nil {
			// The routes of this revision are installed now (or, after a route fault, the platform routes alone,
			// which name no credential). The envelopes of this revision stay, and the ones that only the routes
			// before named can go: egress.Gateway decides a request that still holds those routes again with these.
			c.cfg.Credentials.Serve(refs)
		}
	}
	if activate != nil && c.cfg.MCP == nil {
		// No MCP half carries the faults: the routes of this revision are active now, so the envelopes that
		// only older revisions named can go.
		c.mu.Lock()
		activate()
		c.mu.Unlock()
		activate = nil
	}
	var err error
	if c.cfg.Model != nil {
		err = errors.Join(err, c.half(ctx, u.GetRevision(), gwv1.Half_HALF_MODEL, nil, func(ctx context.Context) error {
			_, err := c.cfg.Model.ApplyModel(ctx, state.ModelConfig())
			return err
		}))
	}
	if c.cfg.MCP != nil {
		// The forge credentials ride on the MCP half: its ack and its fault list change together.
		err = errors.Join(err, c.half(ctx, u.GetRevision(), gwv1.Half_HALF_MCP, activate, func(ctx context.Context) error {
			_, err := c.cfg.MCP.ApplyMCP(ctx, state.MCPConfig())
			return err
		}))
	}
	return err
}

// credentialRefs names the sealed envelopes of creds.
func credentialRefs(creds []route.Credential) []gateway.SealedRef {
	refs := make([]gateway.SealedRef, 0, len(creds))
	for _, cr := range creds {
		if cr.ID != "" {
			refs = append(refs, cr.Ref())
		}
	}
	return refs
}

// syncCredentials fetches the credentials that a revision names, within the apply timeout.
func (c *Client) syncCredentials(ctx context.Context, refs []gateway.SealedRef) {
	actx, cancel := context.WithTimeout(ctx, c.cfg.ApplyTimeout)
	defer cancel()
	c.cfg.Credentials.Sync(actx, refs)
}

// egress applies the org egress routes of every revision, also a replayed one: the apply is cheap
// and idempotent. A failure does not end the session, because a replay carries the same routes. decodeErr is
// the fault of staterev.Decode (a CA bundle that the message does not hold): the set is applied with the
// routes that name the bundle closed, and the apply counts as failed, as for a bundle that does not parse.
func (c *Client) egress(ctx context.Context, rev int64, e gateway.EgressState, decodeErr error) {
	actx, cancel := context.WithTimeout(ctx, c.cfg.ApplyTimeout)
	defer cancel()
	if err := errors.Join(decodeErr, c.cfg.Egress.ApplyEgress(actx, e)); err != nil {
		c.cfg.Metrics.Applied.WithLabelValues(halfEgress, resultFailed).Inc()
		// A route fault serves the platform routes alone; a CA bundle that does not parse or that the revision
		// does not hold closes only the routes that name it (issue #1786); a bad actor row is skipped and the
		// other actors stay.
		c.log.Error("the org egress routes or actors of a State revision had a fault; a route fault serves the platform routes alone, a CA bundle fault closes only the routes that name the bundle, and bad actor rows are skipped while the other actors are served",
			"revision", rev, "routes", len(e.EgressRoutes), "credentials", len(e.EgressCredentials), "actors", len(e.EgressActors), "err", err)
		return
	}
	c.cfg.Metrics.Applied.WithLabelValues(halfEgress, resultOK).Inc()
}

// half applies one half of revision rev. A failed apply leaves the half unreported: it still serves an
// older revision, so no Report can confirm the copy until an apply succeeds. onApplied, when set, runs under
// mu in the same step that records rev as applied, so a Report sees both or neither.
func (c *Client) half(ctx context.Context, rev int64, h gwv1.Half, onApplied func(), apply func(context.Context) error) error {
	name := halfLabel(h)
	// Skipped only for the very revision already applied. A lower number (a restored database) is
	// applied again, because the copy must follow the stream, not remember the highest.
	c.mu.Lock()
	got, ok := c.applied[h]
	if ok && got == rev {
		if onApplied != nil {
			onApplied()
		}
		c.mu.Unlock()
		return nil
	}
	c.mu.Unlock()
	actx, cancel := context.WithTimeout(ctx, c.cfg.ApplyTimeout)
	err := apply(actx)
	cancel()
	var rejected *gateway.RejectedError
	switch {
	case err == nil:
	case errors.As(err, &rejected):
		// The gateway serves everything but the rejected objects: the half is live, so it counts as applied
		// (the reconciler reports each rejection on its org).
		c.log.Warn("gateway rejected objects of a State revision", "half", name, "revision", rev, "err", err)
	default:
		c.cfg.Metrics.Applied.WithLabelValues(name, resultFailed).Inc()
		c.log.Error("applying a State revision failed; not reported", "half", name, "revision", rev, "err", err)
		c.mu.Lock()
		delete(c.applied, h)
		c.mu.Unlock()
		return fmt.Errorf("apply %s revision %d: %w", name, rev, err)
	}
	c.cfg.Metrics.Applied.WithLabelValues(name, resultOK).Inc()
	c.mu.Lock()
	c.applied[h] = rev
	if onApplied != nil {
		onApplied()
	}
	c.mu.Unlock()
	return nil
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
	Connects *prometheus.CounterVec
	Applied  *prometheus.CounterVec
	Reports  *prometheus.CounterVec
	// AckFailures counts Reports that answered with an ack that the server could not store.
	AckFailures prometheus.Counter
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
		Reports: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "koinon_gateway_state_reports_total",
			Help: "State Report calls by result (ok, failed). A failed call does not renew the readiness lease.",
		}, []string{"result"}),
		AckFailures: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "koinon_gateway_state_ack_failures_total",
			Help: "State Report answers that said an ack could not be stored.",
		}),
	}
	for _, r := range []string{connectEstablished, connectFailed} {
		m.Connects.WithLabelValues(r)
	}
	for _, r := range []string{resultOK, resultFailed} {
		m.Reports.WithLabelValues(r)
	}
	for _, h := range []string{"model", "mcp", halfEgress} {
		for _, r := range []string{resultOK, resultFailed} {
			m.Applied.WithLabelValues(h, r)
		}
	}
	if reg != nil {
		reg.MustRegister(m.Connects, m.Applied, m.Reports, m.AckFailures)
	}
	return m
}
