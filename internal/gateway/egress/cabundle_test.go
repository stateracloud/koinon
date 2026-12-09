// SPDX-License-Identifier: Apache-2.0

package egress_test

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/stateracloud/koinon/internal/codehost"
	"github.com/stateracloud/koinon/internal/faketls"
	"github.com/stateracloud/koinon/internal/gateway"
	"github.com/stateracloud/koinon/internal/gateway/actortoken"
	"github.com/stateracloud/koinon/internal/gateway/egress"
	"github.com/stateracloud/koinon/internal/gateway/route"
	"github.com/stateracloud/koinon/internal/gateway/staterev"
	"github.com/stateracloud/koinon/internal/testing/fakeactor"
)

// A code host that a private CA signs, with the CA bundle of its connection on the forge route (issue
// #1786, ADR 0062 decision 3 as amended on 2026-12-09). The platform roots of the gateway do not hold
// the private CA, so only the bundle on the route makes the request pass.
var _ = Describe("egress routes with the CA bundle of a connection (issue #1786)", func() {
	const (
		forgeHost = "git.corp.example.test"
		refsPath  = "/acme/app.git/info/refs?service=git-upload-pack"
		refsBody  = "001e# service=git-upload-pack\n0000"
	)
	var (
		private faketls.Set
		other   faketls.Set
		gw      *egress.Gateway
		gwSrv   *httptest.Server
		minter  *fakeactor.Minter
		logs    *bytes.Buffer
		ver     *fakeactor.Table
		dial    func(ctx context.Context, network, addr string) (net.Conn, error)
		builder = actortoken.Actor{Org: "acme", Agent: "builder", Run: "run-1"}
		helper  = actortoken.Actor{Org: "acme", Agent: "helper", Run: "run-2"}
	)

	BeforeEach(func() {
		var err error
		private, err = faketls.Make("koinon-test private forge CA", []string{forgeHost})
		Expect(err).NotTo(HaveOccurred())
		other, err = faketls.Make("koinon-test other CA", []string{"other.example.test"})
		Expect(err).NotTo(HaveOccurred())
		cert, err := tls.X509KeyPair(private.Cert, private.Key)
		Expect(err).NotTo(HaveOccurred())
		upstream := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/acme/app.git/info/refs" {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "application/x-git-upload-pack-advertisement")
			_, _ = io.WriteString(w, refsBody)
		}))
		upstream.TLS = &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}
		upstream.StartTLS()
		DeferCleanup(upstream.Close)
		addr := upstream.Listener.Addr().String()

		ver = fakeactor.NewTable()
		minter = ver.Minter()
		// Every route host resolves to the fake code host.
		dial = func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, addr)
		}
		logs = &bytes.Buffer{}
		gw, err = egress.New(egress.Options{
			Identifier: ver,
			Dial:       dial,
			// The platform roots (the system roots and --egress-ca-file): they do not hold the private CA.
			RootCAs: x509.NewCertPool(),
			Metrics: egress.NewMetrics(prometheus.NewRegistry()),
			Log:     slog.New(slog.NewJSONHandler(logs, nil)),
		})
		Expect(err).NotTo(HaveOccurred())
		gwSrv = httptest.NewServer(gw.Handler())
		DeferCleanup(gwSrv.Close)
	})

	forge := func(a actortoken.Actor, bundle string) route.Route {
		return route.Route{
			Name: "org/" + a.Org + "/agent/" + a.Agent + "/forge-0-0", Class: route.ClassForge, Org: a.Org, Agent: a.Agent,
			Host: forgeHost, Methods: []string{"GET"}, Paths: []string{"/**"}, AnyQuery: true, CABundle: bundle,
		}
	}
	// apply installs the org routes the way a State revision does.
	apply := func(ctx context.Context, routes ...route.Route) error {
		return egress.StateRoutes{Gateway: gw}.ApplyEgress(ctx, gateway.EgressState{EgressRoutes: routes})
	}
	infoRefs := func(ctx context.Context, a actortoken.Actor) *http.Response {
		tok, err := minter.Mint(a, 0)
		Expect(err).NotTo(HaveOccurred())
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, gwSrv.URL+egress.PathPrefix+forgeHost+refsPath, nil)
		Expect(err).NotTo(HaveOccurred())
		req.Header.Set(route.TokenHeader, tok)
		resp, err := gwSrv.Client().Do(req)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(resp.Body.Close)
		return resp
	}
	expectRefs := func(resp *http.Response) {
		GinkgoHelper()
		Expect(resp.StatusCode).To(Equal(http.StatusOK))
		b, err := io.ReadAll(resp.Body)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(b)).To(Equal(refsBody))
	}
	expectTLS := func(resp *http.Response) {
		GinkgoHelper()
		Expect(resp.StatusCode).To(Equal(http.StatusBadGateway))
		Expect(resp.Header.Get(egress.RefusalHeader)).To(Equal(string(egress.ReasonUpstreamTLS)))
	}

	It("serves a git info/refs request to a host that a private CA signs when the route carries the connection's CA bundle", func(ctx SpecContext) {
		Expect(apply(ctx, forge(builder, string(private.CA)))).To(Succeed())
		expectRefs(infoRefs(ctx, builder))
	})

	It("refuses the same request with 502 upstream_tls when the route carries no CA bundle", func(ctx SpecContext) {
		Expect(apply(ctx, forge(builder, ""))).To(Succeed())
		expectTLS(infoRefs(ctx, builder))
	})

	It("refuses the request with 502 upstream_tls when the route carries the bundle of another CA", func(ctx SpecContext) {
		Expect(apply(ctx, forge(builder, string(other.CA)))).To(Succeed())
		expectTLS(infoRefs(ctx, builder))
	})

	It("verifies a route with the bundle of its own route only: an agent without the bundle is refused", func(ctx SpecContext) {
		b := forge(builder, string(private.CA))
		h := forge(helper, "")
		Expect(apply(ctx, b, h)).To(Succeed())
		expectRefs(infoRefs(ctx, builder))
		expectTLS(infoRefs(ctx, helper))
	})

	It("follows a new set: a bundle that is added, removed and added again changes the next request", func(ctx SpecContext) {
		Expect(apply(ctx, forge(builder, string(private.CA)))).To(Succeed())
		expectRefs(infoRefs(ctx, builder))
		Expect(apply(ctx, forge(builder, ""))).To(Succeed())
		expectTLS(infoRefs(ctx, builder))
		Expect(apply(ctx, forge(builder, string(private.CA)))).To(Succeed())
		expectRefs(infoRefs(ctx, builder))
	})

	It("keeps one transport per bundle, and only for the bundles that the installed set names", func(ctx SpecContext) {
		Expect(apply(ctx, forge(builder, string(private.CA)), forge(helper, string(private.CA)))).To(Succeed())
		Expect(egress.CATransports(gw)).To(Equal(1), "two routes with one bundle share a transport")
		Expect(apply(ctx, forge(builder, string(private.CA)), forge(helper, string(other.CA)))).To(Succeed())
		Expect(egress.CATransports(gw)).To(Equal(2))
		Expect(apply(ctx, forge(builder, ""))).To(Succeed())
		Expect(egress.CATransports(gw)).To(BeZero(), "a bundle that no route names is dropped")
	})

	block := func(typ string, b []byte) string { return string(pem.EncodeToMemory(&pem.Block{Type: typ, Bytes: b})) }

	DescribeTable("closes only the routes that name a bundle that does not parse; the other routes and orgs keep being served",
		func(ctx SpecContext, bad func() string, msg string) {
			zeta := actortoken.Actor{Org: "zeta", Agent: "builder", Run: "run-3"}
			err := apply(ctx, forge(builder, bad()), forge(helper, string(private.CA)), forge(zeta, string(private.CA)))
			Expect(err).To(MatchError(ContainSubstring(msg)), "the fault names the cause")
			Expect(err).To(MatchError(ContainSubstring(`route "org/acme/agent/builder/forge-0-0"`)))
			Expect(err.Error()).NotTo(ContainSubstring("koinon-test-not"), "the fault never quotes the bundle")
			Expect(logs.String()).NotTo(ContainSubstring("koinon-test-not"))
			resp := infoRefs(ctx, builder)
			Expect(resp.StatusCode).To(Equal(http.StatusServiceUnavailable))
			Expect(resp.Header.Get(egress.RefusalHeader)).To(Equal(string(egress.ReasonCABundle)))
			expectRefs(infoRefs(ctx, helper))
			expectRefs(infoRefs(ctx, zeta))
		},
		Entry("text with no PEM block", func() string { return "koinon-test-not-a-cert" }, "no PEM certificate"),
		Entry("a block that is not a certificate", func() string {
			return block("PRIVATE KEY", []byte("koinon-test-not-a-real-key"))
		}, `a "PRIVATE KEY" block`),
		Entry("a CERTIFICATE block that does not parse", func() string {
			return block("CERTIFICATE", []byte("koinon-test-not-a-cert"))
		}, "certificate 1 does not parse"),
		Entry("a bundle over the size bound", func() string {
			return string(private.CA) + strings.Repeat("\n", codehost.MaxCABundleBytes) + "koinon-test-not-padding"
		}, "larger than 256 KiB"),
	)

	It("verifies a host that the platform roots sign on a route that carries an unrelated bundle: the bundle adds to the roots", func(ctx SpecContext) {
		platform := x509.NewCertPool()
		Expect(platform.AppendCertsFromPEM(private.CA)).To(BeTrue())
		pgw, err := egress.New(egress.Options{
			Identifier: ver, Dial: dial, RootCAs: platform,
			Metrics: egress.NewMetrics(prometheus.NewRegistry()), Log: slog.New(slog.DiscardHandler),
		})
		Expect(err).NotTo(HaveOccurred())
		gw = pgw
		gwSrv = httptest.NewServer(pgw.Handler())
		DeferCleanup(gwSrv.Close)
		Expect(apply(ctx, forge(builder, string(other.CA)))).To(Succeed())
		expectRefs(infoRefs(ctx, builder))
	})

	It("takes the transport of the newer set when a request is decided again (#1404 loop)", func(ctx SpecContext) {
		// Set A carries a bundle that does not verify the host. The first credential read installs set B, whose
		// bundle verifies it, and fails, so the request is decided again with B. While the gate decides it with B,
		// set C (the bundle of A again) is installed. The request must use the transport of B: the set that
		// gave its route and its credential.
		const value = "koinon_test_not-a-real-token"
		cred := route.Credential{
			Name: "org/acme/agent/builder/codehost", Org: "acme", Agent: "builder", OrgID: "org-1", ID: "forge-builder",
			Hash: "sha256:0000000000000000000000000000000000000000000000000000000000000000", Scheme: route.SchemeBasic, User: "x-access-token",
		}
		set := func(bundle string) gateway.EgressState {
			r := forge(builder, bundle)
			r.Credential = cred.Name
			return gateway.EgressState{EgressRoutes: []route.Route{r}, EgressCredentials: []route.Credential{cred}}
		}
		var cgw *egress.Gateway
		install := func(bundle string) {
			defer GinkgoRecover()
			Expect(egress.StateRoutes{Gateway: cgw}.ApplyEgress(ctx, set(bundle))).To(Succeed())
		}
		opener := &fakeOpener{values: map[string]string{}}
		var reads, identifies atomic.Int32
		var err error
		cgw, err = egress.New(egress.Options{
			Identifier: hookIdentifier{next: ver, on: func() {
				if identifies.Add(1) == 2 {
					install(string(other.CA)) // set C, while the gate decides the request with B
				}
			}},
			Dial: dial, RootCAs: x509.NewCertPool(),
			Metrics: egress.NewMetrics(prometheus.NewRegistry()), Log: slog.New(slog.DiscardHandler),
			Credentials: hookOpener{next: opener, before: func() {
				if reads.Add(1) == 1 {
					install(string(private.CA)) // set B; this read still fails
					return
				}
				opener.mu.Lock()
				opener.values[cred.ID] = value
				opener.mu.Unlock()
			}},
		})
		Expect(err).NotTo(HaveOccurred())
		gw = cgw
		gwSrv = httptest.NewServer(cgw.Handler())
		DeferCleanup(gwSrv.Close)
		install(string(other.CA)) // set A
		resp := infoRefs(ctx, builder)
		Expect(reads.Load()).To(Equal(int32(2)), "the request is decided again one time")
		Expect(identifies.Load()).To(Equal(int32(2)))
		expectRefs(resp)
	})

	It("closes an exact route whose CA bundle the State message does not hold; a host pattern of the agent does not serve its host", func(ctx SpecContext) {
		// The platform roots hold the private CA, so the "*" route of the agent could serve the forge host.
		platform := x509.NewCertPool()
		Expect(platform.AppendCertsFromPEM(private.CA)).To(BeTrue())
		pgw, err := egress.New(egress.Options{
			Identifier: ver, Dial: dial, RootCAs: platform,
			Metrics: egress.NewMetrics(prometheus.NewRegistry()), Log: slog.New(slog.DiscardHandler),
		})
		Expect(err).NotTo(HaveOccurred())
		gw = pgw
		gwSrv = httptest.NewServer(pgw.Handler())
		DeferCleanup(gwSrv.Close)
		var s gateway.State
		s.EgressRoutes = []route.Route{forge(builder, string(private.CA)), {
			Name: "org/acme/agent/builder/env-0", Class: route.ClassRegistry, Org: builder.Org, Agent: builder.Agent,
			HostPattern: "*", Methods: []string{"GET"}, PathPrefixes: []string{"/"}, AnyQuery: true,
		}}
		u := staterev.Snapshot(s)
		u.Egress.CaBundles = nil // the message does not hold the bundle that the forge route names
		back, err := staterev.Decode(u)
		Expect(err).To(MatchError(ContainSubstring(`egress route "org/acme/agent/builder/forge-0-0"`)))
		Expect(egress.StateRoutes{Gateway: pgw}.ApplyEgress(ctx, back.EgressState)).
			To(MatchError(ContainSubstring(`route "org/acme/agent/builder/forge-0-0"`)))
		resp := infoRefs(ctx, builder)
		Expect(resp.StatusCode).To(Equal(http.StatusServiceUnavailable))
		Expect(resp.Header.Get(egress.RefusalHeader)).To(Equal(string(egress.ReasonCABundle)))
	})
})

// hookIdentifier calls on before each identification.
type hookIdentifier struct {
	next route.Identifier
	on   func()
}

func (h hookIdentifier) Identify(token string) (actortoken.Actor, error) {
	h.on()
	return h.next.Identify(token)
}
