// SPDX-License-Identifier: Apache-2.0

package egress_test

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/catalog"
	"github.com/stateracloud/koinon/internal/faketls"
	"github.com/stateracloud/koinon/internal/gateway/egress"
	"github.com/stateracloud/koinon/internal/gateway/route"
	"github.com/stateracloud/koinon/internal/testing/fakeactor"
)

// The egress probe (issue #1787): one GET / through the dialer, the URL policy and the TLS roots of the exact
// routes. The upstreams are deterministic: a TLS server that a private CA signs, a port with no listener,
// the URL policy dialer of package catalog with a fake resolver, and a connect seam that fails the dial to
// one internal address as a timeout, before any packet.
var _ = Describe("egress probe (issue #1787)", func() {
	const (
		forgeHost   = "git.corp.example.test"
		refusedHost = "refused.example.test"
		timeoutHost = "timeout.example.test"
		deniedHost  = "denied.example.test"
		missingHost = "nxdomain.example.test"
		blackhole   = "10.0.0.5"
		// bodyMarker is in the body of every answer of the upstream: it must never leave the probe.
		bodyMarker = "koinon-test-upstream-body-not-for-the-probe"
	)
	var (
		private    faketls.Set
		forgePort  int
		closedPort int
		gw         *egress.Gateway
		logs       *bytes.Buffer
		dials      atomic.Int32
		mu         sync.Mutex
		seen       []*http.Request
		newGateway func(held bool) *egress.Gateway
	)

	BeforeEach(func() {
		var err error
		private, err = faketls.Make("koinon-test private forge CA", []string{forgeHost})
		Expect(err).NotTo(HaveOccurred())
		cert, err := tls.X509KeyPair(private.Cert, private.Key)
		Expect(err).NotTo(HaveOccurred())
		seen = nil
		upstream := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			seen = append(seen, r.Clone(context.Background()))
			mu.Unlock()
			// A redirect to another path of the same host: the probe must not follow it.
			if r.URL.Path == "/" {
				w.Header().Set("Location", "/user/login")
				w.WriteHeader(http.StatusFound)
			}
			_, _ = io.WriteString(w, strings.Repeat(bodyMarker, 1000))
		}))
		upstream.TLS = &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}
		upstream.StartTLS()
		DeferCleanup(upstream.Close)
		forgePort = upstream.Listener.Addr().(*net.TCPAddr).Port
		l, err := net.Listen("tcp", "127.0.0.1:0")
		Expect(err).NotTo(HaveOccurred())
		closedPort = l.Addr().(*net.TCPAddr).Port
		Expect(l.Close()).To(Succeed())

		loopback := []netip.Addr{netip.MustParseAddr("127.0.0.1")}
		answers := map[string][]netip.Addr{
			forgeHost + ".":   loopback,
			refusedHost + ".": loopback,
			timeoutHost + ".": {netip.MustParseAddr(blackhole)},
			deniedHost + ".":  {netip.MustParseAddr("169.254.169.254")},
		}
		policy := catalog.URLPolicy{
			Namespace: "koinon", AllowedHosts: []string{"127.0.0.1", blackhole},
			Resolver: func(_ context.Context, h string) ([]netip.Addr, error) {
				if h == missingHost+"." {
					return nil, &net.DNSError{Err: "no such host", Name: missingHost, IsNotFound: true}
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
		dials.Store(0)
		dial := func(ctx context.Context, network, addr string) (net.Conn, error) {
			dials.Add(1)
			return policyDial(ctx, network, addr)
		}
		newGateway = func(held bool) *egress.Gateway {
			logs = &bytes.Buffer{}
			g, err := egress.New(egress.Options{
				Identifier: fakeactor.NewTable(), Dial: dial,
				// The platform roots: they do not hold the private CA.
				RootCAs: x509.NewCertPool(),
				Log:     slog.New(slog.NewJSONHandler(logs, nil)), Held: held,
			})
			Expect(err).NotTo(HaveOccurred())
			return g
		}
		gw = newGateway(false)
	})

	probe := func(ctx context.Context, t egress.ProbeTarget) egress.ProbeResult {
		return gw.Probe(ctx, t)
	}

	It("reaches the host with the connection's CA bundle, takes any status as an answer and follows no redirect", func(ctx SpecContext) {
		res := probe(ctx, egress.ProbeTarget{Host: forgeHost, Port: forgePort, CABundle: string(private.CA)})
		Expect(res).To(Equal(egress.ProbeResult{Reason: egress.ReasonReached, Status: http.StatusFound}))
		mu.Lock()
		defer mu.Unlock()
		Expect(seen).To(HaveLen(1), "one request: the redirect is not followed")
		r := seen[0]
		Expect(r.Method).To(Equal(http.MethodGet))
		Expect(r.URL.Path).To(Equal("/"))
		Expect(r.Host).To(Equal(net.JoinHostPort(forgeHost, strconv.Itoa(forgePort))))
		// No credential, no actor token and no header of a guest.
		Expect(r.Header.Values("Authorization")).To(BeEmpty())
		Expect(r.Header.Values(route.TokenHeader)).To(BeEmpty())
		Expect(r.Header.Values("Cookie")).To(BeEmpty())
		Expect(r.Header.Get("User-Agent")).To(Equal("koinon-gateway-probe"))
	})

	It("never returns or logs the body of the answer", func(ctx SpecContext) {
		res := probe(ctx, egress.ProbeTarget{Host: forgeHost, Port: forgePort, CABundle: string(private.CA)})
		Expect(res.Reason).To(Equal(egress.ReasonReached))
		Expect(logs.String()).To(ContainSubstring(`"msg":"egress probe"`))
		Expect(logs.String()).NotTo(ContainSubstring(bodyMarker))
	})

	DescribeTable("gives the fixed reason of the upstream leg, and whether the address is internal",
		func(ctx SpecContext, host string, port func() int, want egress.ProbeResult) {
			Expect(probe(ctx, egress.ProbeTarget{Host: host, Port: port()})).To(Equal(want))
		},
		Entry("a host that the URL policy refuses", deniedHost, func() int { return 443 },
			egress.ProbeResult{Reason: egress.ReasonUpstreamPolicy, Internal: true}),
		Entry("a connect timeout to an allowed internal address (no packet is sent)", timeoutHost, func() int { return 443 },
			egress.ProbeResult{Reason: egress.ReasonUpstreamConnectTimeout, Internal: true}),
		Entry("a refused connection to an allowed internal address", refusedHost, func() int { return closedPort },
			egress.ProbeResult{Reason: egress.ReasonUpstreamRefused, Internal: true}),
		Entry("a name that does not exist", missingHost, func() int { return 443 },
			egress.ProbeResult{Reason: egress.ReasonUpstreamDNS}),
		Entry("a certificate that the platform roots do not verify, with no CA bundle", forgeHost, func() int { return forgePort },
			egress.ProbeResult{Reason: egress.ReasonUpstreamTLS}),
	)

	It("refuses a CA bundle that does not parse, before any dial", func(ctx SpecContext) {
		res := probe(ctx, egress.ProbeTarget{Host: forgeHost, Port: forgePort, CABundle: "koinon-test-not-a-real-ca"})
		Expect(res).To(Equal(egress.ProbeResult{Reason: egress.ReasonCABundle}))
		Expect(dials.Load()).To(BeZero())
	})

	DescribeTable("takes an exact host only, before any dial",
		func(ctx SpecContext, t egress.ProbeTarget) {
			Expect(probe(ctx, t)).To(Equal(egress.ProbeResult{Reason: route.ReasonBadRequest}))
			Expect(dials.Load()).To(BeZero())
		},
		Entry("a pattern", egress.ProbeTarget{Host: "*.example.test"}),
		Entry("a path", egress.ProbeTarget{Host: "git.example.test/acme"}),
		Entry("a port in the host", egress.ProbeTarget{Host: "git.example.test:443"}),
		Entry("userinfo", egress.ProbeTarget{Host: "user@git.example.test"}),
		Entry("an IP literal", egress.ProbeTarget{Host: "10.0.0.5"}),
		Entry("upper case", egress.ProbeTarget{Host: "Git.Example.test"}),
		Entry("a name that is not fully qualified", egress.ProbeTarget{Host: "gitea"}),
		Entry("no host", egress.ProbeTarget{}),
		Entry("a port out of range", egress.ProbeTarget{Host: "git.example.test", Port: 70000}),
	)

	It("is refused by a held install, before any dial", func(ctx SpecContext) {
		gw = newGateway(true)
		Expect(probe(ctx, egress.ProbeTarget{Host: forgeHost, Port: forgePort, CABundle: string(private.CA)})).
			To(Equal(egress.ProbeResult{Reason: egress.ReasonHeld}))
		Expect(dials.Load()).To(BeZero())
	})

	It("is refused by a draining gateway, before any dial", func(ctx SpecContext) {
		gw.Drain()
		Expect(probe(ctx, egress.ProbeTarget{Host: forgeHost, Port: forgePort, CABundle: string(private.CA)})).
			To(Equal(egress.ProbeResult{Reason: egress.ReasonDraining}))
		Expect(dials.Load()).To(BeZero())
	})

	It("dials again for each probe: a pooled connection never answers for the network", func(ctx SpecContext) {
		t := egress.ProbeTarget{Host: forgeHost, Port: forgePort, CABundle: string(private.CA)}
		Expect(probe(ctx, t).Reason).To(Equal(egress.ReasonReached))
		Expect(probe(ctx, t).Reason).To(Equal(egress.ReasonReached))
		Expect(dials.Load()).To(Equal(int32(2)))
	})
})
