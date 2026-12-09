// SPDX-License-Identifier: Apache-2.0

package egress_test

import (
	"bytes"
	"context"
	"crypto/x509"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"strconv"
	"syscall"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/stateracloud/koinon/internal/catalog"
	"github.com/stateracloud/koinon/internal/gateway/actortoken"
	"github.com/stateracloud/koinon/internal/gateway/egress"
	"github.com/stateracloud/koinon/internal/gateway/route"
	"github.com/stateracloud/koinon/internal/testing/fakeactor"
)

// The upstream failure reasons (issue #1785). Each upstream is deterministic: a TLS server whose CA the
// gateway does not hold, a port with no listener, the URL policy dialer of package catalog with a fake
// resolver, and a connect seam that fails the dial to one address as a timeout, before any packet.
var _ = Describe("egress upstream failure reasons (issue #1785)", func() {
	const (
		tlsHost      = "tls.example.test"
		refusedHost  = "refused.example.test"
		timeoutHost  = "timeout.example.test"
		deniedHost   = "denied.example.test"
		missingHost  = "nxdomain.example.test"
		servfailHost = "servfail.example.test"
		// refusedDNS gets REFUSED from the DNS server: the Go resolver sets no flag (errServerMisbehaving).
		refusedDNS = "refused-dns.example.test"
		// blackhole is the internal address whose connect times out (the seam).
		blackhole = "10.0.0.5"
	)
	var (
		minter  *fakeactor.Minter
		metrics *egress.Metrics
		logs    *bytes.Buffer
		gwSrv   *httptest.Server
		// exact is an agent with exact routes to every host; wild has only the host pattern route "*".
		exact = actortoken.Actor{Org: "acme", Agent: "builder", Run: "run-1"}
		wild  = actortoken.Actor{Org: "acme", Agent: "wild", Run: "run-2"}
	)

	BeforeEach(func() {
		// The upstream's certificate comes from the CA of httptest, which the gateway's roots do not hold.
		upstream := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
			Fail("no request reaches the upstream: the gateway cannot verify it")
		}))
		DeferCleanup(upstream.Close)
		// A port with no listener refuses the connection.
		l, err := net.Listen("tcp", "127.0.0.1:0")
		Expect(err).NotTo(HaveOccurred())
		closedPort := l.Addr().(*net.TCPAddr).Port
		Expect(l.Close()).To(Succeed())

		loopback := []netip.Addr{netip.MustParseAddr("127.0.0.1")}
		answers := map[string][]netip.Addr{
			tlsHost + ".":     loopback,
			refusedHost + ".": loopback,
			timeoutHost + ".": {netip.MustParseAddr(blackhole)},
			deniedHost + ".":  {netip.MustParseAddr("169.254.169.254")},
		}
		lookupErrs := map[string]error{
			missingHost + ".":  &net.DNSError{Err: "no such host", Name: missingHost, IsNotFound: true},
			servfailHost + ".": &net.DNSError{Err: "server misbehaving", Name: servfailHost, IsTemporary: true},
			refusedDNS + ".":   &net.DNSError{Err: "server misbehaving", Name: refusedDNS},
		}
		policy := catalog.URLPolicy{
			Namespace: "koinon", AllowedHosts: []string{"127.0.0.1", blackhole},
			Resolver: func(_ context.Context, h string) ([]netip.Addr, error) {
				if err := lookupErrs[h]; err != nil {
					return nil, err
				}
				return answers[h], nil
			},
		}
		policyDial := policy.GatewayDialContext(&net.Dialer{
			ControlContext: func(_ context.Context, _, address string, _ syscall.RawConn) error {
				if host, _, _ := net.SplitHostPort(address); host == blackhole {
					return os.ErrDeadlineExceeded
				}
				return nil
			},
		})
		// Every route is on port 443; the dial goes to the port of the test upstream.
		ports := map[string]int{tlsHost: upstream.Listener.Addr().(*net.TCPAddr).Port, refusedHost: closedPort}
		dial := func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(addr)
			Expect(err).NotTo(HaveOccurred())
			if p, ok := ports[host]; ok {
				port = strconv.Itoa(p)
			}
			return policyDial(ctx, network, net.JoinHostPort(host, port))
		}

		ver := fakeactor.NewTable()
		minter = ver.Minter()
		metrics = egress.NewMetrics(prometheus.NewRegistry())
		logs = &bytes.Buffer{}
		gw, err := egress.New(egress.Options{
			Identifier: ver, Dial: dial, PatternDial: dial, RootCAs: x509.NewCertPool(),
			Metrics: metrics, Log: slog.New(slog.NewJSONHandler(logs, nil)),
		})
		Expect(err).NotTo(HaveOccurred())
		var routes []route.Route
		for _, h := range []string{tlsHost, refusedHost, timeoutHost, deniedHost, missingHost, servfailHost, refusedDNS} {
			routes = append(routes, route.Route{
				Name: "exact-" + h, Class: route.ClassForge, Org: exact.Org, Agent: exact.Agent, Host: h,
				Methods: []string{"GET"}, PathPrefixes: []string{"/"},
			})
		}
		routes = append(routes, route.Route{
			Name: "wild", Class: route.ClassRegistry, Org: wild.Org, Agent: wild.Agent, HostPattern: "*",
			Methods: []string{"GET"}, PathPrefixes: []string{"/"},
		})
		table, err := route.Compile(routes)
		Expect(err).NotTo(HaveOccurred())
		gw.Apply(table)
		gwSrv = httptest.NewServer(gw.Handler())
		DeferCleanup(gwSrv.Close)
	})

	get := func(ctx context.Context, a actortoken.Actor, host string) *http.Response {
		tok, err := minter.Mint(a, 0)
		Expect(err).NotTo(HaveOccurred())
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, gwSrv.URL+egress.PathPrefix+host+"/info/refs", nil)
		Expect(err).NotTo(HaveOccurred())
		req.Header.Set(route.TokenHeader, tok)
		resp, err := gwSrv.Client().Do(req)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(resp.Body.Close)
		return resp
	}
	count := func(class route.Class, reason route.Reason) float64 {
		return testutil.ToFloat64(metrics.Requests.WithLabelValues(string(class), string(reason)))
	}

	reasons := []TableEntry{
		Entry("an unknown CA", tlsHost, egress.ReasonUpstreamTLS),
		Entry("a refused connection", refusedHost, egress.ReasonUpstreamRefused),
		Entry("a connect timeout to an allowed internal address", timeoutHost, egress.ReasonUpstreamConnectTimeout),
		Entry("a URL policy refusal", deniedHost, egress.ReasonUpstreamPolicy),
		Entry("a name that does not exist", missingHost, egress.ReasonUpstreamDNS),
		Entry("a DNS lookup that did not answer", servfailHost, egress.ReasonUpstreamDNSTemporary),
		Entry("a DNS server that refused the query", refusedDNS, egress.ReasonUpstreamDNSTemporary),
	}

	DescribeTable("an exact route sends the reason of the failure in its 502",
		func(ctx SpecContext, host string, want route.Reason) {
			resp := get(ctx, exact, host)
			Expect(resp.StatusCode).To(Equal(http.StatusBadGateway))
			Expect(resp.Header.Get(egress.RefusalHeader)).To(Equal(string(want)))
			Expect(count(route.ClassForge, want)).To(Equal(1.0))
			Expect(count(route.ClassForge, egress.ReasonUpstream)).To(BeZero())
			Expect(logs.String()).To(ContainSubstring(`"result":"` + string(want) + `"`))
		},
		reasons,
	)

	DescribeTable("a host pattern route sends upstream_error, so an agent cannot map the internal names; the metric keeps the reason",
		func(ctx SpecContext, host string, want route.Reason) {
			resp := get(ctx, wild, host)
			Expect(resp.StatusCode).To(Equal(http.StatusBadGateway))
			Expect(resp.Header.Get(egress.RefusalHeader)).To(Equal(string(egress.ReasonUpstream)))
			Expect(count(route.ClassRegistry, want)).To(Equal(1.0))
			Expect(logs.String()).To(ContainSubstring(`"result":"` + string(want) + `"`))
		},
		reasons,
	)

	It("has a series for each reason from the start (ADR 0023)", func() {
		reg := prometheus.NewRegistry()
		egress.NewMetrics(reg)
		families, err := reg.Gather()
		Expect(err).NotTo(HaveOccurred())
		var series []string
		for _, f := range families {
			for _, m := range f.GetMetric() {
				labels := map[string]string{}
				for _, l := range m.GetLabel() {
					labels[l.GetName()] = l.GetValue()
				}
				series = append(series, labels["class"]+"/"+labels["reason"])
			}
		}
		for _, r := range []route.Reason{
			egress.ReasonUpstreamPolicy, egress.ReasonUpstreamDNS, egress.ReasonUpstreamDNSTemporary,
			egress.ReasonUpstreamConnectTimeout, egress.ReasonUpstreamRefused, egress.ReasonUpstreamTLS,
		} {
			for _, c := range []string{string(route.ClassForge), string(route.ClassRegistry), "none"} {
				Expect(series).To(ContainElement(c + "/" + string(r)))
			}
		}
	})

	DescribeTable("UpstreamReason maps an error of the upstream leg to one fixed reason",
		func(err error, want route.Reason) {
			Expect(egress.UpstreamReason(err)).To(Equal(want))
		},
		Entry("a policy dial error", &catalog.DialError{Failure: catalog.DialPolicy, Err: errors.New("x")}, egress.ReasonUpstreamPolicy),
		Entry("a lookup dial error", &catalog.DialError{Failure: catalog.DialLookup, Err: errors.New("x")}, egress.ReasonUpstreamDNS),
		Entry("a temporary lookup dial error", &catalog.DialError{Failure: catalog.DialLookupTemporary, Err: errors.New("x")}, egress.ReasonUpstreamDNSTemporary),
		Entry("a connect dial error of another kind", &catalog.DialError{Failure: catalog.DialConnect, Err: errors.New("x")}, egress.ReasonUpstream),
		Entry("a canceled request", context.Canceled, egress.ReasonUpstream),
		Entry("a cancel during the lookup", &catalog.DialError{Failure: catalog.DialCanceled, Err: context.Canceled}, egress.ReasonUpstream),
		Entry("a timeout that is not a dial", &net.OpError{Op: "read", Err: os.ErrDeadlineExceeded}, egress.ReasonUpstream),
		Entry("any other error", errors.New("koinon-test: other"), egress.ReasonUpstream),
		Entry("no error", nil, egress.ReasonUpstream),
	)
})
