// SPDX-License-Identifier: Apache-2.0

// Package egress serves the forge and registry L7 routes of Koinon's gateway (ADR 0097 step 2 as
// amended by ADR 0119 D1 and D11, ADR 0120 section 2). The gateway binary serves the route table of
// package route (#1086 part A). The org routes come from the State stream (part B), and the credential
// of a route is a sealed file that only the gateway key opens (part C).
//
// A guest never names the gateway as an HTTP proxy, and the gateway never terminates TLS for a host
// it does not own. The guest addresses the gateway by name, and the path names the upstream:
//
//	<gateway>/egress/<host>[:<port>]/<path>?<query>
//
// The gateway sends the request to https://<host>[:<port>]/<path>?<query> when the actor token is
// valid and a route allows the host, method, path and query. Git and the package managers take such a
// base URL (git's url.<base>.insteadOf, npm's registry, pip's index-url), so the guest needs no CA
// of Koinon's and no proxy setting, and the gateway holds no key that can sign for another host.
//
// What the handler guarantees:
//
//   - Default deny. No table, no token, a bad or repeated token, the guest's placeholder, an actor that
//     Koinon's record does not hold, an identity check that cannot run, or no route refuses the request.
//     There is no audit-only mode. A held install (ADR 0107, Options.Held) refuses every request before any check.
//   - The upstream leg is HTTPS only, to the exact host and port of the route, through the dialer the
//     caller gives (the URL policy of package catalog in the binary: no loopback, link-local,
//     metadata or private address unless the platform allowed the host).
//   - The upstream's certificate is verified with the platform roots (the system roots and
//     --egress-ca-file). An exact route of an org can add the CA bundle of its code-host connection
//     (route.Route.CABundle, issue #1786); a host pattern route never takes one.
//   - The actor token, Authorization, Cookie, Proxy-* and Forwarded headers of the guest never reach
//     the upstream. The gateway alone attaches a credential, and only to the route that names it: the
//     credential's org and agent are the route's, the route matched the actor's token, and the value
//     goes to the route's own host over HTTPS. A route whose credential cannot be read is refused
//     (credential_unavailable); it is never served without it.
//   - The credential never comes back to the guest: on a credentialed route the gateway asks the
//     upstream for an uncompressed body, refuses an encoded one, and masks the value (and its basic
//     form) in the response headers and the body.
//   - The gateway does not follow redirects. A redirect to an https URL comes back rewritten to the
//     gateway form, so the guest's next request passes the gate again.
//   - Logs and metrics never hold the token, a credential, the path or the query. Metric labels are
//     the fixed route class and reason (ADR 0023).
package egress

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/stateracloud/koinon/internal/catalog"
	"github.com/stateracloud/koinon/internal/codehost"
	"github.com/stateracloud/koinon/internal/gateway/credkind"
	"github.com/stateracloud/koinon/internal/gateway/route"
	"github.com/stateracloud/koinon/internal/restorehold"
)

// PathPrefix is where the egress routes are served. The segment after it is the upstream authority.
const PathPrefix = "/egress/"

// RefusalHeader names the reason of a refusal on the response, so an agent can say why a fetch
// failed. The value is a fixed reason, never request data.
const RefusalHeader = "Koinon-Egress-Refusal"

// NoRouteTool is the MCP tool an agent calls to ask for a host that has no route (ADR 0129 decision 4). It is
// the name the agent sees: the target "environment" and the tool "request" joined by an underscore.
const NoRouteTool = "environment_request"

// Reasons that the handler adds to the ones of package route. The set is fixed (ADR 0023).
const (
	// ReasonNoCredential: the route names a credential and the gateway cannot read it.
	ReasonNoCredential route.Reason = "credential_unavailable" //nolint:gosec // a refusal reason, not a credential
	// ReasonUpstream: the upstream could not be reached or failed before it answered, for a cause that no
	// reason below names. A host pattern route gives it for every upstream failure (UpstreamReason).
	ReasonUpstream route.Reason = "upstream_error"
	// ReasonUpstreamPolicy: the URL policy of the gateway refused the host by name, or refused every address
	// that the host resolves to. The platform setting egress.allowedInternalHosts can allow it.
	ReasonUpstreamPolicy route.Reason = "upstream_policy"
	// ReasonUpstreamDNS: the DNS lookup of the host answered that the name does not exist.
	ReasonUpstreamDNS route.Reason = "upstream_dns"
	// ReasonUpstreamDNSTemporary: the DNS lookup of the host did not answer (a timeout or SERVFAIL).
	ReasonUpstreamDNSTemporary route.Reason = "upstream_dns_temporary"
	// ReasonUpstreamConnectTimeout: the connection to an allowed address timed out. For an internal address,
	// a NetworkPolicy of the gateway pod is a likely cause.
	ReasonUpstreamConnectTimeout route.Reason = "upstream_connect_timeout"
	// ReasonUpstreamRefused: the allowed address refused the connection.
	ReasonUpstreamRefused route.Reason = "upstream_refused"
	// ReasonUpstreamTLS: the gateway could not verify the certificate of the upstream.
	ReasonUpstreamTLS route.Reason = "upstream_tls"
	// ReasonDraining: the gateway stops and takes no new request.
	ReasonDraining route.Reason = "draining"
	// ReasonHeld: the install is held for restore (ADR 0107): a held gateway is ready but deny-all.
	ReasonHeld route.Reason = "held"
	// ReasonCABundle: the route carries a CA bundle that does not parse (codehost.ParseCABundle), so the
	// gateway cannot verify its upstream. Only the routes that name that bundle are refused (issue #1786).
	ReasonCABundle route.Reason = "ca_bundle_unavailable"
)

// reasons is every reason the metric can carry, so each series exists from the start.
var reasons = append(route.Reasons(),
	ReasonNoCredential, ReasonUpstream, ReasonDraining, ReasonHeld, ReasonCABundle,
	ReasonUpstreamPolicy, ReasonUpstreamDNS, ReasonUpstreamDNSTemporary,
	ReasonUpstreamConnectTimeout, ReasonUpstreamRefused, ReasonUpstreamTLS,
)

// UpstreamReason maps an error of the upstream leg to a fixed reason. The dialer of package catalog gives
// the class of a refusal or a lookup failure (catalog.DialError). A connect timeout, a refused connection
// and a certificate that the gateway cannot verify come from the net and crypto/tls packages, so any
// dialer gives them. Every other error, and nil, is ReasonUpstream.
//
// The reason is for the operator and for an exact route. A host pattern route sends ReasonUpstream to the
// guest whatever the reason is (wireReason).
func UpstreamReason(err error) route.Reason {
	// A canceled request is the caller's, not the upstream's: it has no reason of its own.
	if err == nil || errors.Is(err, context.Canceled) {
		return ReasonUpstream
	}
	var de *catalog.DialError
	if errors.As(err, &de) {
		switch de.Failure {
		case catalog.DialPolicy:
			return ReasonUpstreamPolicy
		case catalog.DialLookup:
			return ReasonUpstreamDNS
		case catalog.DialLookupTemporary:
			return ReasonUpstreamDNSTemporary
		}
	}
	// EHOSTUNREACH and ENETUNREACH stay ReasonUpstream for now. The connection test (#1787) decides whether
	// they need a reason of their own.
	if errors.Is(err, syscall.ECONNREFUSED) {
		return ReasonUpstreamRefused
	}
	var oe *net.OpError
	if errors.As(err, &oe) && oe.Op == "dial" && oe.Timeout() {
		return ReasonUpstreamConnectTimeout
	}
	var ve *tls.CertificateVerificationError
	if errors.As(err, &ve) {
		return ReasonUpstreamTLS
	}
	return ReasonUpstream
}

// wireReason is the reason that the guest gets for an upstream failure on route r. Only an exact route
// sends the detailed reason. A host pattern route, such as "*", sends ReasonUpstream: with the detailed
// reason, an agent could find which names resolve to internal addresses (design of issue #1589, D5).
func wireReason(r route.Route, reason route.Reason) route.Reason {
	if r.HostPattern != "" {
		return ReasonUpstream
	}
	return reason
}

// classNone labels a request that matched no route.
const classNone = "none"

// Metrics are the counters of the egress routes.
type Metrics struct {
	Requests *prometheus.CounterVec
}

// NewMetrics registers the egress metrics on reg (nil registers nothing).
func NewMetrics(reg prometheus.Registerer) *Metrics {
	m := &Metrics{Requests: prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "koinon_gateway_egress_requests_total",
		Help: "Forge and registry route requests by route class and result reason.",
	}, []string{"class", "reason"})}
	for _, c := range []string{string(route.ClassForge), string(route.ClassRegistry), classNone} {
		for _, r := range reasons {
			m.Requests.WithLabelValues(c, string(r))
		}
	}
	if reg != nil {
		reg.MustRegister(m.Requests)
	}
	return m
}

func (m *Metrics) count(class route.Class, r route.Reason) {
	if m == nil {
		return
	}
	c := string(class)
	if c == "" {
		c = classNone
	}
	m.Requests.WithLabelValues(c, string(r)).Inc()
}

// Options configure a Gateway.
type Options struct {
	// Identifier finds the actor of each request's actor token: the Substrate identifier
	// (ADR 0120, amendment for issue #1386, item 4). Nil refuses every request.
	Identifier route.Identifier
	// Dial opens the upstream connection. It is required: the binary passes the dialer of the URL
	// policy, so an allowed host that resolves to an internal address is still refused.
	Dial func(ctx context.Context, network, addr string) (net.Conn, error)
	// PatternDial opens the upstream connection of a request that only a host pattern route allowed
	// (ADR 0129 decision 2). The binary passes the dialer of a URL policy with no allowed internal hosts:
	// a pattern such as "*" must not reach an in-cluster or on-prem host that the platform allowed for
	// an exact route. Nil means Dial. A pattern request uses its own transport, so no pooled connection
	// of an exact route serves it.
	PatternDial func(ctx context.Context, network, addr string) (net.Conn, error)
	// RootCAs are the platform roots that verify every upstream: the system roots and --egress-ca-file in
	// the binary. Nil means the system roots. A route with a CA bundle (route.Route.CABundle, the bundle of
	// the org's code-host connection) is verified with these roots plus its bundle (issue #1786).
	RootCAs *x509.CertPool
	// ResponseHeaderTimeout bounds the wait for the upstream's response headers. Zero means 60 s.
	ResponseHeaderTimeout time.Duration
	Metrics               *Metrics
	// Log gets one line per request. The binary passes the scrubbed logger.
	Log *slog.Logger
	// Credentials opens the credentials that routes name. Nil refuses every credentialed route until
	// SetCredentials.
	Credentials CredentialOpener
	// Scrub, when set, gets each credential value and its kind before it is sent, so the scrubbed logger
	// masks it (org is the route's org). The binary passes the Record of the gateway's credential scrub,
	// which reads the rule of the kind from the one list (credkind, #1221).
	Scrub func(kind credkind.Kind, org string, values ...string)
	// Held refuses every request with ReasonHeld, whatever routes are applied (ADR 0107, issue #1390).
	// It is read at start, as --restore-hold: a release is a rollout. It must not change after New.
	Held bool
}

// state is one installed set: the route table, the credentials its routes name and the transports of
// the CA bundles its routes carry. All change together, so a request never pairs a route with the
// credential or the roots of another set: serve reads the set once and decides the route, the credential
// and the transport from it.
type state struct {
	table *route.Table
	creds map[string]route.Credential
	// cas is the transport of each route that carries a CA bundle, by route name.
	cas map[string]http.RoundTripper
}

// Gateway serves the egress routes. The zero value is not usable; call New.
type Gateway struct {
	opts     Options
	state    atomic.Pointer[state]
	opener   atomic.Pointer[CredentialOpener]
	draining atomic.Bool
	proxy    *httputil.ReverseProxy
	// newTransport makes an upstream transport with the given dialer and roots.
	newTransport func(dial func(ctx context.Context, network, addr string) (net.Conn, error), roots *x509.CertPool) *http.Transport
	// caMu orders the installs of sets. caCache holds one transport per CA bundle (key: the hex sha256 of
	// the bundle), and only for the bundles that the installed set names, so it never grows past the set.
	caMu    sync.Mutex
	caCache map[string]*http.Transport
}

// New returns a Gateway with no route table: it refuses every request until Apply.
func New(opts Options) (*Gateway, error) {
	if opts.Dial == nil {
		return nil, errors.New("egress: a dialer is required")
	}
	if opts.Log == nil {
		opts.Log = slog.New(slog.DiscardHandler)
	}
	if opts.ResponseHeaderTimeout <= 0 {
		opts.ResponseHeaderTimeout = 60 * time.Second
	}
	g := &Gateway{opts: opts}
	if opts.Credentials != nil {
		g.SetCredentials(opts.Credentials)
	}
	g.newTransport = func(dial func(ctx context.Context, network, addr string) (net.Conn, error), roots *x509.CertPool) *http.Transport {
		return &http.Transport{
			// Never an environment proxy: the route names the host the gateway connects to.
			Proxy:                 nil,
			DialContext:           dial,
			TLSClientConfig:       &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots},
			ForceAttemptHTTP2:     true,
			TLSHandshakeTimeout:   10 * time.Second,
			ResponseHeaderTimeout: opts.ResponseHeaderTimeout,
			ExpectContinueTimeout: time.Second,
			IdleConnTimeout:       90 * time.Second,
			MaxIdleConns:          256,
			// Go's default of 2 idle connections per host is too small for a forge or registry that many
			// sandboxes share (ADR 0097 step 2 design notes).
			MaxIdleConnsPerHost: 32,
		}
	}
	t := g.newTransport(opts.Dial, opts.RootCAs)
	var pt http.RoundTripper = t
	if opts.PatternDial != nil {
		pt = g.newTransport(opts.PatternDial, opts.RootCAs)
	}
	g.proxy = &httputil.ReverseProxy{
		Rewrite:        g.rewrite,
		Transport:      routeTransport{exact: t, pattern: pt},
		ModifyResponse: g.modifyResponse,
		ErrorHandler:   g.upstreamError,
		ErrorLog:       slog.NewLogLogger(opts.Log.Handler(), slog.LevelWarn),
		// Stream as the upstream sends: a git fetch or a package download can be large.
		FlushInterval: -1,
	}
	return g, nil
}

// routeTransport picks the transport of a request: the strict transport for a request that a host pattern
// route allowed, the transport of the route's CA bundle for a route that carries one, and else the
// transport with the platform roots.
type routeTransport struct{ exact, pattern http.RoundTripper }

// errNoCATransport fails a route with a CA bundle that has no transport in its set. install never makes
// such a set; the check keeps the route closed if one ever exists.
var errNoCATransport = errors.New("egress: the route's CA bundle has no transport")

func (p routeTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	t, _ := r.Context().Value(targetKey{}).(target)
	switch {
	case t.route.HostPattern != "":
		return p.pattern.RoundTrip(r)
	case t.ca != nil:
		return t.ca.RoundTrip(r)
	case t.route.CABundle != "":
		if r.Body != nil {
			_ = r.Body.Close()
		}
		return nil, errNoCATransport
	}
	return p.exact.RoundTrip(r)
}

// Apply installs the route table with no credentials. Nil removes it, and then every request is
// refused. A route whose CA bundle does not parse is refused (ReasonCABundle); the fault is logged.
func (g *Gateway) Apply(t *route.Table) {
	if err := g.install(t, nil); err != nil {
		g.opts.Log.Error("egress: routes with a CA bundle that does not parse are refused", "err", err)
	}
}

// ApplyWithCredentials installs the route table and the credentials its routes name in one step, with a
// transport for each CA bundle that its routes carry. It always installs the set. A route whose CA bundle
// does not parse gets no transport and is refused with ReasonCABundle; the other routes are served. The
// error names each such route and the cause, never the bundle.
func (g *Gateway) ApplyWithCredentials(t *route.Table, creds map[string]route.Credential) error {
	return g.install(t, creds)
}

// install makes the transports of the CA bundles of t and stores the set. A transport is kept from the
// set before when its bundle is the same (one transport per bundle hash). The transports of the bundles
// that t no longer names are dropped: CloseIdleConnections closes only their idle connections, and a
// request in flight keeps its transport and its connection, which closes after IdleConnTimeout once the
// request ends. A bundle that does not parse gives its routes no transport (serve refuses them); the
// returned error names those routes and a prefix of the bundle hash, never the bundle.
func (g *Gateway) install(t *route.Table, creds map[string]route.Credential) error {
	g.caMu.Lock()
	defer g.caMu.Unlock()
	next := map[string]*http.Transport{}
	bad := map[string]error{}   // bundle hash -> the parse error
	keys := map[string]string{} // bundle -> the hex sha256: each distinct bundle is hashed one time
	var byRoute map[string]http.RoundTripper
	var faults []error
	for _, r := range t.Routes() {
		if r.CABundle == "" {
			continue
		}
		key, ok := keys[r.CABundle]
		if !ok {
			sum := sha256.Sum256([]byte(r.CABundle))
			key = hex.EncodeToString(sum[:])
			keys[r.CABundle] = key
		}
		tr, ok := next[key]
		if !ok && bad[key] == nil {
			if tr, ok = g.caCache[key]; !ok {
				roots, err := g.caRoots(r.CABundle)
				if err != nil {
					bad[key] = err
				} else {
					tr, ok = g.newTransport(g.opts.Dial, roots), true
				}
			}
			if ok {
				next[key] = tr
			}
		}
		if err := bad[key]; err != nil {
			faults = append(faults, fmt.Errorf("egress: route %q: the CA bundle sha256:%s: %w", r.Name, key[:12], err))
			continue
		}
		if byRoute == nil {
			byRoute = map[string]http.RoundTripper{}
		}
		byRoute[r.Name] = tr
	}
	g.state.Store(&state{table: t, creds: creds, cas: byRoute})
	for key, tr := range g.caCache {
		if _, ok := next[key]; !ok {
			tr.CloseIdleConnections()
		}
	}
	g.caCache = next
	return errors.Join(faults...)
}

// caRoots returns the platform roots (Options.RootCAs, or the system roots) plus the certificates of
// bundle. The bundle is untrusted input: codehost.ParseCABundle, the parse that koinon-api and the
// reconciler apply too, checks its size and parses each certificate.
func (g *Gateway) caRoots(bundle string) (*x509.CertPool, error) {
	certs, err := codehost.ParseCABundle(bundle)
	if err != nil {
		return nil, err
	}
	var pool *x509.CertPool
	if g.opts.RootCAs != nil {
		pool = g.opts.RootCAs.Clone()
	} else if sys, err := x509.SystemCertPool(); err == nil && sys != nil {
		pool = sys
	} else {
		pool = x509.NewCertPool()
	}
	for _, c := range certs {
		pool.AddCert(c)
	}
	return pool, nil
}

// SetCredentials sets the opener of the credentials. The binary calls it once the gateway keys load;
// until then every credentialed route is refused.
func (g *Gateway) SetCredentials(o CredentialOpener) {
	if o == nil {
		g.opener.Store(nil)
		return
	}
	g.opener.Store(&o)
}

// Drain makes the gateway refuse new requests. Requests in flight finish.
func (g *Gateway) Drain() { g.draining.Store(true) }

// Handler returns the HTTP handler of the egress routes. It serves PathPrefix only.
func (g *Gateway) Handler() http.Handler { return http.HandlerFunc(g.serve) }

// target is the upstream of an allowed request, kept on the request context for Rewrite.
type target struct {
	authority string // host or host:port as the route matched it, lower case
	path      string // the escaped path the gate checked
	rawQuery  string
	route     route.Route
	decision  route.Decision
	cred      attached          // empty for a route without a credential
	ca        http.RoundTripper // the transport of the route's CA bundle; nil for a route without one
}

type targetKey struct{}

func (g *Gateway) serve(w http.ResponseWriter, r *http.Request) {
	if g.opts.Held {
		// Before the token check and the route match: a held install sends nothing out.
		g.refuse(w, r, route.Decision{Reason: ReasonHeld}, "")
		return
	}
	if g.draining.Load() {
		g.refuse(w, r, route.Decision{Reason: ReasonDraining}, "")
		return
	}
	authority, path, ok := split(r)
	if ok {
		// The gate checks the escaped path; rewrite sends it decoded too. A path that does not decode is
		// refused here, so rewrite never sends a request without its path.
		_, err := url.PathUnescape(path)
		ok = err == nil
	}
	if !ok {
		g.refuse(w, r, route.Decision{Reason: route.ReasonBadRequest}, "")
		return
	}
	tok, repeated := route.TokenOf(r.Header)
	req := route.Request{
		// The upstream leg is always HTTPS: the gateway dials nothing else.
		Scheme:        "https",
		Token:         tok,
		RepeatedToken: repeated,
		Authority:     authority,
		Method:        r.Method,
		Path:          path,
		RawQuery:      r.URL.RawQuery,
	}
	var (
		d    route.Decision
		cred attached
		ca   http.RoundTripper
	)
	// The route and its credential come from one installed set. The credential store drops an envelope only
	// after the copy installed a newer set that does not name it (stateclient: Activate and Serve run after
	// the apply). So when the envelope of a set is gone and a newer set is installed, the request is decided
	// again with the newer set, as a request that comes after the install. A credential that is missing while
	// the set did not change is refused. A request is decided at most maxDecisions times: a set that changes on
	// every read does not hold the request in the loop, and the last missing credential is refused.
	// The transport of the route's CA bundle comes from the same set as the route and the credential, in the
	// same round (issue #1786). A route whose bundle has no transport in its set is refused: its bundle did
	// not parse, which a newer set of the same revision does not change.
	for st, round := g.state.Load(), 1; ; round++ {
		if st == nil {
			st = &state{}
		}
		d = route.NewGate(g.opts.Identifier, st.table).Check(req)
		if !d.Allowed {
			g.refuse(w, r, d, authority)
			return
		}
		ca = nil
		if d.Route.CABundle != "" {
			if ca = st.cas[d.Route.Name]; ca == nil {
				d.Allowed, d.Reason = false, ReasonCABundle
				g.refuse(w, r, d, authority)
				return
			}
		}
		if d.Route.Credential == "" {
			break
		}
		var err error
		if cred, err = g.credential(st, d); err == nil {
			break
		}
		if next := g.state.Load(); next != nil && next != st && round < maxDecisions {
			st = next
			continue
		}
		// The error names a file or a fixed reason, never the value.
		reason := "read"
		var oe *OpenError
		if errors.As(err, &oe) {
			reason = oe.Reason
		}
		g.opts.Log.Warn("egress credential unavailable", "route", d.Route.Name, "class", string(d.Route.Class), "kind", reason)
		d.Allowed, d.Reason = false, ReasonNoCredential
		g.refuse(w, r, d, authority)
		return
	}
	// The upstream is the route's host and port, not the guest's text: the gate's decision and the dial
	// target come from one source. The log line and the count come with the response (modifyResponse)
	// or the failure (upstreamError), so each request counts one result.
	port := d.Route.Port
	if port == 0 {
		port = 443
	}
	t := target{authority: canonicalAuthority(d.Route.Host, port), path: path, rawQuery: r.URL.RawQuery, route: d.Route, decision: d, cred: cred, ca: ca}
	g.proxy.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), targetKey{}, t)))
}

// maxDecisions is how many times serve decides one request when the credential set is replaced while the
// request reads its credential. After that the request is refused with ReasonNoCredential.
const maxDecisions = 3

// errNoCredential: the set names no credential for the route, or one of another org or agent, or the
// gateway has no opener yet.
var errNoCredential = errors.New("egress: the route has no credential in the set")

// credential reads the credential that the allowed route d names in the set st. It fails closed: a
// credential that is not in the set, that belongs to another org or agent, or that cannot be opened is an
// error, and the caller refuses the route.
func (g *Gateway) credential(st *state, d route.Decision) (attached, error) {
	c, ok := st.creds[d.Route.Credential]
	op := g.opener.Load()
	if !ok || op == nil || c.Org != d.Route.Org || c.Agent != d.Route.Agent || d.Route.Agent == "" {
		return attached{}, errNoCredential
	}
	v, err := (*op).Open(c)
	if err != nil {
		return attached{}, err
	}
	a, err := attach(c, v)
	if err != nil {
		return attached{}, err
	}
	if g.opts.Scrub != nil {
		g.opts.Scrub(a.kind, c.Org, v, a.header)
	}
	return a, nil
}

// split reads the upstream authority and the escaped upstream path from a request to the gateway. It
// refuses a request that asks for a protocol switch or a tunnel, and an authority with an escape.
func split(r *http.Request) (authority, path string, ok bool) {
	if r.Method == http.MethodConnect || r.Header.Get("Upgrade") != "" {
		return "", "", false
	}
	rest, found := strings.CutPrefix(r.URL.EscapedPath(), PathPrefix)
	if !found {
		return "", "", false
	}
	authority, p, slash := strings.Cut(rest, "/")
	if authority == "" || strings.ContainsAny(authority, "%") {
		return "", "", false
	}
	path = "/"
	if slash {
		path = "/" + p
	}
	return strings.ToLower(authority), path, true
}

// hostPort splits an authority that the gate accepted.
func hostPort(authority string) (string, int) {
	host, ps, err := net.SplitHostPort(authority)
	if err != nil {
		return strings.TrimSuffix(authority, "."), 443
	}
	p, _ := strconv.Atoi(ps)
	return strings.TrimSuffix(host, "."), p
}

func canonicalAuthority(host string, port int) string {
	if port == 443 {
		return host
	}
	return net.JoinHostPort(host, strconv.Itoa(port))
}

// guestOnly are request headers of the guest that never go upstream. httputil.ReverseProxy removes
// the hop-by-hop headers and, with Rewrite, the Forwarded and X-Forwarded-* headers itself.
var guestOnly = []string{route.TokenHeader, "Authorization", "Cookie", "Proxy-Authorization", "Proxy-Connection", "X-Real-Ip"}

func (g *Gateway) rewrite(pr *httputil.ProxyRequest) {
	t, _ := pr.In.Context().Value(targetKey{}).(target)
	out := pr.Out
	out.URL = &url.URL{Scheme: "https", Host: t.authority, RawQuery: t.rawQuery}
	// The path goes as the gate checked it: decoded into Path, escaped form in RawPath.
	if p, err := url.PathUnescape(t.path); err == nil {
		out.URL.Path = p
		out.URL.RawPath = t.path
	}
	out.Host = t.authority
	for _, h := range guestOnly {
		out.Header.Del(h)
	}
	if isIndexPath(pr.In.Method, t.path) {
		// The gateway rewrites the links of an index page (indexlinks.go), so it needs the plain body: the
		// transport asks for gzip itself and decodes it.
		out.Header.Del("Accept-Encoding")
	}
	if t.cred.header != "" {
		out.Header.Set("Authorization", t.cred.header)
		// No Accept-Encoding of the guest: the transport then asks for gzip itself and decodes it, so
		// the gateway sees, and scrubs, the plain body.
		out.Header.Del("Accept-Encoding")
	}
	// The guest's User-Agent stays (registries use it); nothing names the gateway or the actor.
}

// modifyResponse logs and counts the allowed request, removes a refusal header the upstream sent (only
// the gateway says why it refused), and rewrites a redirect so the guest follows it through the gateway
// again. The gateway never follows it itself: the gate decides on the next request.
func (g *Gateway) modifyResponse(resp *http.Response) error {
	t, _ := resp.Request.Context().Value(targetKey{}).(target)
	if t.cred.header != "" {
		if err := g.scrubResponse(resp, t); err != nil {
			return err
		}
	}
	g.log(resp.Request, t.decision, t.route.Host, resp.StatusCode)
	g.opts.Metrics.count(t.route.Class, route.ReasonAllowed)
	resp.Header.Del(RefusalHeader)
	if isIndexPath(resp.Request.Method, t.path) {
		if _, err := rewriteIndexLinks(resp); err != nil {
			return err
		}
	}
	loc := resp.Header.Get("Location")
	if loc == "" || resp.StatusCode < 300 || resp.StatusCode > 399 {
		return nil
	}
	u, err := url.Parse(loc)
	if err != nil {
		resp.Header.Del("Location")
		return nil
	}
	switch {
	case u.Scheme == "https" && u.Host != "" && u.User == nil:
		resp.Header.Set("Location", gatewayForm(strings.ToLower(u.Host), u))
	case u.Scheme == "" && u.Host == "" && strings.HasPrefix(u.Path, "/"):
		resp.Header.Set("Location", gatewayForm(t.authority, u))
	case u.Scheme == "" && u.Host == "":
		// A relative reference resolves against the gateway form of the request, which is right.
	default:
		// A redirect to http, to userinfo or to another scheme is not followed through the gateway.
		resp.Header.Del("Location")
	}
	return nil
}

// errEncoded refuses a response of a credentialed route that the gateway cannot scan.
var errEncoded = errors.New("egress: a credentialed route answered with an encoded body")

// scrubResponse masks the credential in the response of a credentialed route. A body with a
// Content-Encoding the transport did not decode cannot be scanned, so it is refused: the gateway asked
// for none it cannot read.
func (g *Gateway) scrubResponse(resp *http.Response, t target) error {
	if ce := resp.Header.Get("Content-Encoding"); ce != "" && !strings.EqualFold(ce, "identity") && hasBody(resp) {
		_ = resp.Body.Close()
		return errEncoded
	}
	hit := maskHeader(resp.Header, t.cred.needles)
	if maskHeader(resp.Trailer, t.cred.needles) {
		hit = true
	}
	onHit := func() {
		g.opts.Log.Warn("egress response held the credential; masked", "route", t.route.Name, "class", string(t.route.Class))
	}
	if hit {
		onHit()
	}
	resp.Body = newScrubBody(resp.Body, t.cred.needles, func() http.Header { return resp.Trailer }, onHit)
	return nil
}

// hasBody reports whether a response can carry a body. A HEAD answer, 1xx, 204 and 304 never do, so
// their Content-Encoding header describes no bytes the gateway must scan.
func hasBody(resp *http.Response) bool {
	if resp.Request != nil && resp.Request.Method == http.MethodHead {
		return false
	}
	c := resp.StatusCode
	return c >= 200 && c != http.StatusNoContent && c != http.StatusNotModified
}

func gatewayForm(authority string, u *url.URL) string {
	host, port := hostPort(authority)
	s := PathPrefix + canonicalAuthority(host, port) + u.EscapedPath()
	if u.RawQuery != "" {
		s += "?" + u.RawQuery
	}
	return s
}

func (g *Gateway) upstreamError(w http.ResponseWriter, r *http.Request, err error) {
	t, _ := r.Context().Value(targetKey{}).(target)
	// The log and the metric keep the true reason; the guest gets wireReason.
	why := UpstreamReason(err)
	g.opts.Metrics.count(t.route.Class, why)
	// The request line names the actor for a failed upstream too, so the audit shows who tried.
	d := t.decision
	d.Allowed, d.Reason = false, why
	g.log(r, d, t.route.Host, http.StatusBadGateway)
	reason := "upstream"
	if errors.Is(err, context.Canceled) {
		reason = "canceled"
	}
	if errors.Is(err, errEncoded) {
		reason = "encoded"
	}
	// The error can name the upstream address. The credential goes in a header, which no transport
	// error quotes; the text is masked all the same.
	msg := []byte(err.Error())
	mask(msg, t.cred.needles)
	g.opts.Log.Warn("egress upstream failed", "route", t.route.Name, "class", string(t.route.Class), "kind", reason, "err", string(msg))
	w.Header().Set(RefusalHeader, string(wireReason(t.route, why)))
	http.Error(w, "koinon-gateway: the upstream could not be reached", http.StatusBadGateway)
}

func (g *Gateway) refuse(w http.ResponseWriter, r *http.Request, d route.Decision, authority string) {
	status := http.StatusForbidden
	switch d.Reason {
	case route.ReasonNoToken, route.ReasonBadToken:
		status = http.StatusUnauthorized
	case route.ReasonBadRequest:
		status = http.StatusBadRequest
	case route.ReasonNoTable, route.ReasonIdentityUnavailable, ReasonNoCredential, ReasonDraining, ReasonHeld, ReasonCABundle:
		status = http.StatusServiceUnavailable
	}
	g.opts.Metrics.count(d.Route.Class, d.Reason)
	// The host goes to the log only for a verified actor, so a caller without a token cannot write text
	// into the gateway's log.
	host := ""
	if d.Actor.Org != "" {
		host, _ = hostPort(authority)
	}
	g.log(r, d, host, status)
	// The guest never learns that another org has a route to the host: org_mismatch is no_route on the
	// wire. The log and the metric keep the true reason.
	wire := d.Reason
	if wire == route.ReasonOrgMismatch {
		wire = route.ReasonNoRoute
	}
	w.Header().Set(RefusalHeader, string(wire))
	msg := "koinon-gateway: egress refused: " + string(wire)
	if wire == ReasonHeld {
		msg += ": " + restorehold.Message
	}
	if wire == route.ReasonNoRoute {
		// The agent can ask for the host itself (ADR 0129 decision 4). The text names the tool and no
		// host, so a refusal tells the agent nothing about other routes.
		msg += ": no route for this host; ask for network access with the tool " + NoRouteTool
	}
	http.Error(w, msg, status)
}

// log writes one line per request: who, which route, the host and the result. Never the token, the
// path or the query: they can hold data the agent sends out.
func (g *Gateway) log(r *http.Request, d route.Decision, host string, status int) {
	g.opts.Log.Info("egress request",
		"result", string(d.Reason), "status", status, "method", r.Method, "host", host,
		"route", d.Route.Name, "class", string(d.Route.Class), "token_reason", d.TokenReason,
		"org", d.Actor.Org, "agent", d.Actor.Agent, "run", d.Actor.Run)
}
