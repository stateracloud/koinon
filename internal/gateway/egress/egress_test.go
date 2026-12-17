// SPDX-License-Identifier: Apache-2.0

package egress_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/stateracloud/koinon/internal/catalog"
	"github.com/stateracloud/koinon/internal/faketls"
	"github.com/stateracloud/koinon/internal/forgecredfile"
	"github.com/stateracloud/koinon/internal/gateway"
	"github.com/stateracloud/koinon/internal/gateway/actortoken"
	"github.com/stateracloud/koinon/internal/gateway/credentialroute"
	"github.com/stateracloud/koinon/internal/gateway/credfetch"
	"github.com/stateracloud/koinon/internal/gateway/credkind"
	"github.com/stateracloud/koinon/internal/gateway/egress"
	"github.com/stateracloud/koinon/internal/gateway/route"
	"github.com/stateracloud/koinon/internal/restorehold"
	"github.com/stateracloud/koinon/internal/secretstore"
	"github.com/stateracloud/koinon/internal/testing/fakeactor"
)

// seen is what the fake upstream received.
type seen struct {
	Host, Method, URI string
	Header            http.Header
}

var _ = Describe("egress routes (behaviour: allow, deny, token)", func() {
	const (
		forgeHost = "git.example.test"
		regHost   = "registry.example.test"
		issuer    = "koinon-test"
	)
	var (
		upstream *httptest.Server
		port     int
		mu       sync.Mutex
		got      []seen
		minter   *fakeactor.Minter
		otherMnt *fakeactor.Minter
		ver      *fakeactor.Table
		gw       *egress.Gateway
		gwSrv    *httptest.Server
		reg      *prometheus.Registry
		metrics  *egress.Metrics
		logs     *bytes.Buffer
		acme     = actortoken.Actor{Org: "acme", Agent: "builder", Run: "run-1"}
		answer   func(w http.ResponseWriter, r *http.Request)
	)

	routes := func() []route.Route {
		return []route.Route{
			{
				Name: "acme-forge", Class: route.ClassForge, Org: "acme", Host: forgeHost, Port: port,
				Methods: []string{"GET", "POST"}, PathPrefixes: []string{"/acme/app.git"}, QueryKeys: []string{"service"},
			},
			{
				Name: "acme-forge-cred", Class: route.ClassForge, Org: "acme", Host: forgeHost, Port: port,
				Methods: []string{"GET"}, PathPrefixes: []string{"/acme/private.git"}, Credential: "forge-acme",
			},
			{
				Name: "registry", Class: route.ClassRegistry, Host: regHost, Port: port,
				Methods: []string{"GET", "HEAD"}, PathPrefixes: []string{"/"},
			},
			{
				Name: "npm", Class: route.ClassRegistry, Host: route.NPMRegistryHost,
				Methods: []string{"GET", "HEAD"}, PathPrefixes: []string{"/"},
			},
		}
	}

	token := func(m *fakeactor.Minter, a actortoken.Actor) string {
		t, err := m.Mint(a, 0)
		Expect(err).NotTo(HaveOccurred())
		return t
	}

	do := func(method, path, tok string, hdr http.Header) *http.Response {
		req, err := http.NewRequestWithContext(context.Background(), method, gwSrv.URL+path, nil)
		Expect(err).NotTo(HaveOccurred())
		for k, v := range hdr {
			req.Header[k] = v
		}
		if tok != "" {
			req.Header.Set(route.TokenHeader, tok)
		}
		resp, err := gwSrv.Client().Do(req)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(resp.Body.Close)
		return resp
	}

	authority := func(host string) string { return host + ":" + strconv.Itoa(port) }

	count := func(class, reason string) float64 {
		return testutil.ToFloat64(metrics.Requests.WithLabelValues(class, reason))
	}

	upstreamCalls := func() []seen {
		mu.Lock()
		defer mu.Unlock()
		return append([]seen(nil), got...)
	}

	BeforeEach(func() {
		got = nil
		answer = func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "upstream body") }
		set, err := faketls.Make("egress-test-ca", []string{forgeHost, regHost, route.NPMRegistryHost})
		Expect(err).NotTo(HaveOccurred())
		cert, err := tls.X509KeyPair(set.Cert, set.Key)
		Expect(err).NotTo(HaveOccurred())
		roots := x509.NewCertPool()
		Expect(roots.AppendCertsFromPEM(set.CA)).To(BeTrue())

		upstream = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			got = append(got, seen{Host: r.Host, Method: r.Method, URI: r.RequestURI, Header: r.Header.Clone()})
			mu.Unlock()
			answer(w, r)
		}))
		upstream.TLS = &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}
		upstream.StartTLS()
		DeferCleanup(upstream.Close)
		port = upstream.Listener.Addr().(*net.TCPAddr).Port

		ver = fakeactor.NewTable()
		minter = ver.Minter()
		otherMnt = ver.Foreign()

		reg = prometheus.NewRegistry()
		metrics = egress.NewMetrics(reg)
		logs = &bytes.Buffer{}
		addr := upstream.Listener.Addr().String()
		gw, err = egress.New(egress.Options{
			Identifier: ver,
			// Every route host resolves to the fake upstream.
			Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, network, addr)
			},
			RootCAs: roots,
			Metrics: metrics,
			Log:     slog.New(slog.NewJSONHandler(logs, nil)),
		})
		Expect(err).NotTo(HaveOccurred())
		table, err := route.Compile(routes())
		Expect(err).NotTo(HaveOccurred())
		gw.Apply(table)
		gwSrv = httptest.NewServer(gw.Handler())
		DeferCleanup(gwSrv.Close)
	})

	Context("allow", func() {
		It("sends the metadata path of a scoped npm package to the npm registry as the client wrote it (issue #1996)", func() {
			// npm and yarn write "%2f", pnpm writes "%2F"; the tarball path has a literal slash.
			for _, p := range []string{"/@acme%2fleft-pad", "/@acme%2Fleft-pad", "/@acme/left-pad/-/left-pad-1.0.0.tgz"} {
				resp := do("GET", "/egress/"+route.NPMRegistryHost+p, token(minter, acme), nil)
				Expect(resp.StatusCode).To(Equal(http.StatusOK), p)
			}
			calls := upstreamCalls()
			Expect(calls).To(HaveLen(3))
			Expect(calls[0].URI).To(Equal("/@acme%2fleft-pad"))
			Expect(calls[1].URI).To(Equal("/@acme%2Fleft-pad"))
			Expect(calls[2].URI).To(Equal("/@acme/left-pad/-/left-pad-1.0.0.tgz"))
			Expect(calls[0].Host).To(Equal(route.NPMRegistryHost))
		})

		It("forwards an allowed forge request to the exact host over HTTPS, with path and query", func() {
			resp := do("GET", "/egress/"+authority(forgeHost)+"/acme/app.git/info/refs?service=git-upload-pack", token(minter, acme), nil)
			Expect(resp.StatusCode).To(Equal(http.StatusOK))
			b, _ := io.ReadAll(resp.Body)
			Expect(string(b)).To(Equal("upstream body"))
			calls := upstreamCalls()
			Expect(calls).To(HaveLen(1))
			Expect(calls[0].Host).To(Equal(authority(forgeHost)))
			Expect(calls[0].URI).To(Equal("/acme/app.git/info/refs?service=git-upload-pack"))
			Expect(count("forge", "allowed")).To(Equal(1.0))
		})

		It("serves a platform registry route to any org", func() {
			other := actortoken.Actor{Org: "globex", Agent: "a"}
			resp := do("HEAD", "/egress/"+authority(regHost)+"/left-pad/-/left-pad-1.3.0.tgz", token(minter, other), nil)
			Expect(resp.StatusCode).To(Equal(http.StatusOK))
			Expect(count("registry", "allowed")).To(Equal(1.0))
		})

		It("never sends the actor token or the guest's credentials upstream", func() {
			hdr := http.Header{
				"Authorization":       {"Bearer koinon_test_not-a-real-token"},
				"Cookie":              {"session=koinon_test_not-a-real-token"},
				"Proxy-Authorization": {"Basic koinon_test_not-a-real-token"},
				"Forwarded":           {"for=10.0.0.1"},
				"X-Forwarded-For":     {"10.0.0.1"},
				"User-Agent":          {"git/2.47"},
			}
			tok := token(minter, acme)
			resp := do("GET", "/egress/"+authority(forgeHost)+"/acme/app.git/info/refs", tok, hdr)
			Expect(resp.StatusCode).To(Equal(http.StatusOK))
			h := upstreamCalls()[0].Header
			for _, k := range []string{route.TokenHeader, "Authorization", "Cookie", "Proxy-Authorization", "Forwarded", "X-Forwarded-For"} {
				Expect(h.Values(k)).To(BeEmpty(), k)
			}
			Expect(h.Get("User-Agent")).To(Equal("git/2.47"))
			Expect(logs.String()).NotTo(ContainSubstring(tok))
			Expect(logs.String()).NotTo(ContainSubstring("koinon_test_not-a-real-token"))
		})

		// Issue #1086, ADR 0120 amendment of 2026-12-01: on the egress rule both headers carry a real JWT. The
		// token header wins, and neither header goes upstream.
		It("takes the actor token header over a real JWT in Authorization, and sends neither upstream", func() {
			tok := token(minter, acme)
			other := token(minter, actortoken.Actor{Org: "globex", Agent: "builder", Run: "run-9"})
			resp := do("GET", "/egress/"+authority(forgeHost)+"/acme/app.git/info/refs", tok,
				http.Header{"Authorization": {"Bearer " + other}})
			Expect(resp.StatusCode).To(Equal(http.StatusOK), "globex has no route here: the Authorization JWT was not the identity")
			Expect(upstreamCalls()).To(HaveLen(1))
			h := upstreamCalls()[0].Header
			for _, k := range []string{route.TokenHeader, "Authorization"} {
				Expect(h.Values(k)).To(BeEmpty(), k)
			}
			for _, v := range h {
				Expect(v).NotTo(ContainElement(ContainSubstring(tok)))
				Expect(v).NotTo(ContainElement(ContainSubstring(other)))
			}
		})

		It("rewrites a redirect to the gateway form and does not follow it", func() {
			answer = func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Location", "https://CDN.example.test/blob/x?sig=1")
				w.WriteHeader(http.StatusFound)
			}
			client := *gwSrv.Client()
			client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
			req, err := http.NewRequestWithContext(context.Background(), "GET", gwSrv.URL+"/egress/"+authority(regHost)+"/pkg", nil)
			Expect(err).NotTo(HaveOccurred())
			req.Header.Set(route.TokenHeader, token(minter, acme))
			resp, err := client.Do(req)
			Expect(err).NotTo(HaveOccurred())
			defer func() { _ = resp.Body.Close() }()
			Expect(resp.StatusCode).To(Equal(http.StatusFound))
			Expect(resp.Header.Get("Location")).To(Equal("/egress/cdn.example.test/blob/x?sig=1"))
			Expect(upstreamCalls()).To(HaveLen(1))
		})

		It("rewrites a host-relative redirect to the same upstream", func() {
			answer = func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Location", "/pkg/next")
				w.WriteHeader(http.StatusMovedPermanently)
			}
			client := *gwSrv.Client()
			client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
			req, err := http.NewRequestWithContext(context.Background(), "GET", gwSrv.URL+"/egress/"+authority(regHost)+"/pkg", nil)
			Expect(err).NotTo(HaveOccurred())
			req.Header.Set(route.TokenHeader, token(minter, acme))
			resp, err := client.Do(req)
			Expect(err).NotTo(HaveOccurred())
			defer func() { _ = resp.Body.Close() }()
			Expect(resp.Header.Get("Location")).To(Equal("/egress/" + authority(regHost) + "/pkg/next"))
		})

		It("drops a redirect to plain HTTP", func() {
			answer = func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Location", "http://registry.example.test/pkg")
				w.WriteHeader(http.StatusFound)
			}
			client := *gwSrv.Client()
			client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
			req, err := http.NewRequestWithContext(context.Background(), "GET", gwSrv.URL+"/egress/"+authority(regHost)+"/pkg", nil)
			Expect(err).NotTo(HaveOccurred())
			req.Header.Set(route.TokenHeader, token(minter, acme))
			resp, err := client.Do(req)
			Expect(err).NotTo(HaveOccurred())
			defer func() { _ = resp.Body.Close() }()
			Expect(resp.Header.Get("Location")).To(BeEmpty())
		})
	})

	Context("token", func() {
		DescribeTable("refuses with 401 and reaches no upstream",
			func(tok func() string, reason string) {
				resp := do("GET", "/egress/"+authority(forgeHost)+"/acme/app.git/info/refs", tok(), nil)
				Expect(resp.StatusCode).To(Equal(http.StatusUnauthorized))
				Expect(resp.Header.Get(egress.RefusalHeader)).To(Equal(reason))
				Expect(upstreamCalls()).To(BeEmpty())
				Expect(count("none", reason)).To(Equal(1.0))
			},
			Entry("no token", func() string { return "" }, "no_token"),
			Entry("a token that the verifier does not know", func() string { return token(otherMnt, acme) }, "bad_token"),
			Entry("garbage", func() string { return "not.a.token" }, "bad_token"),
		)

		// Issue #1086: npm, pip and uv send the actor token as the bearer of Authorization, where the egress
		// layer puts it. The gateway never sends that header upstream (see "never sends the actor token").
		It("takes a token from the Authorization bearer when the actor token header is absent", func() {
			resp := do("GET", "/egress/"+authority(forgeHost)+"/acme/app.git/info/refs", "",
				http.Header{"Authorization": {"Bearer " + token(minter, acme)}})
			Expect(resp.StatusCode).To(Equal(http.StatusOK))
			Expect(upstreamCalls()).To(HaveLen(1))
			Expect(upstreamCalls()[0].Header.Get("Authorization")).To(BeEmpty(), "the token never goes upstream")
		})

		It("refuses a bad token in the Authorization bearer", func() {
			resp := do("GET", "/egress/"+authority(forgeHost)+"/acme/app.git/info/refs", "",
				http.Header{"Authorization": {"Bearer not.a.token"}})
			Expect(resp.StatusCode).To(Equal(http.StatusUnauthorized))
			Expect(upstreamCalls()).To(BeEmpty())
		})

		It("refuses two Authorization values when the actor token header is absent: it chooses neither", func() {
			tok := token(minter, acme)
			resp := do("GET", "/egress/"+authority(forgeHost)+"/acme/app.git/info/refs", "",
				http.Header{"Authorization": {"Bearer " + tok, "Bearer " + tok}})
			Expect(resp.StatusCode).To(Equal(http.StatusUnauthorized))
			Expect(resp.Header.Get(egress.RefusalHeader)).To(Equal("bad_token"))
			Expect(upstreamCalls()).To(BeEmpty())
		})
	})

	Context("deny", func() {
		DescribeTable("refuses and reaches no upstream",
			func(method, path string, status int, reason string) {
				// The entries are built before the upstream port is known.
				path = strings.ReplaceAll(path, "PORT", strconv.Itoa(port))
				resp := do(method, path, token(minter, acme), nil)
				Expect(resp.StatusCode).To(Equal(status))
				Expect(resp.Header.Get(egress.RefusalHeader)).To(Equal(reason))
				Expect(upstreamCalls()).To(BeEmpty())
			},
			Entry("a host with no route", "GET", "/egress/evil.example.test/x", http.StatusForbidden, "no_route"),
			Entry("the right host on another port", "GET", "/egress/"+forgeHost+":1/acme/app.git", http.StatusForbidden, "no_route"),
			Entry("a method the route does not allow", "DELETE", "/egress/git.example.test:PORT/acme/app.git", http.StatusForbidden, "method_not_allowed"),
			Entry("a path outside the route", "GET", "/egress/git.example.test:PORT/acme/other.git", http.StatusForbidden, "path_not_allowed"),
			Entry("a path that only shares a prefix", "GET", "/egress/git.example.test:PORT/acme/app.gitx", http.StatusForbidden, "path_not_allowed"),
			Entry("a query key the route does not allow", "GET", "/egress/git.example.test:PORT/acme/app.git?ref=x", http.StatusForbidden, "query_not_allowed"),
			Entry("a dot segment", "GET", "/egress/git.example.test:PORT/acme/app.git/../other.git", http.StatusBadRequest, "bad_request"),
			Entry("an encoded slash", "GET", "/egress/git.example.test:PORT/acme/app.git%2f..%2fother.git", http.StatusBadRequest, "bad_request"),
			Entry("a scoped npm name on another registry", "GET", "/egress/registry.example.test:PORT/@acme%2fleft-pad", http.StatusBadRequest, "bad_request"),
			Entry("a scoped npm name on a forge", "GET", "/egress/git.example.test:PORT/@acme%2fleft-pad", http.StatusBadRequest, "bad_request"),
			Entry("encoded dot segments on the npm registry", "GET", "/egress/registry.npmjs.org/@acme%2f..%2f..%2fx", http.StatusBadRequest, "bad_request"),
			Entry("a dot segment on the npm registry", "GET", "/egress/registry.npmjs.org/@acme/left-pad/../x", http.StatusBadRequest, "bad_request"),
			Entry("a backslash on the npm registry", "GET", "/egress/registry.npmjs.org/@acme%2fleft%5cpad", http.StatusBadRequest, "bad_request"),
			Entry("an escaped slash after a scoped npm name", "GET", "/egress/registry.npmjs.org/@acme%2fleft-pad%2f1.0.0", http.StatusBadRequest, "bad_request"),
			Entry("an escape in the authority", "GET", "/egress/git%2eexample.test:PORT/acme/app.git", http.StatusBadRequest, "bad_request"),
			Entry("userinfo in the authority", "GET", "/egress/x@git.example.test:PORT/acme/app.git", http.StatusBadRequest, "bad_request"),
			Entry("no authority", "GET", "/egress//acme/app.git", http.StatusBadRequest, "bad_request"),
			Entry("a path outside the egress prefix", "GET", "/mcp", http.StatusBadRequest, "bad_request"),
		)

		It("names the tool that asks for a host when the host has no route, and says nothing about other routes", func() {
			resp := do("GET", "/egress/evil.example.test/x", token(minter, acme), nil)
			Expect(resp.Header.Get(egress.RefusalHeader)).To(Equal("no_route"))
			b, _ := io.ReadAll(resp.Body)
			Expect(string(b)).To(ContainSubstring("environment_request"))
			Expect(string(b)).NotTo(ContainSubstring("evil.example.test"))
			// Another reason has no hint: the agent's request would not help.
			resp = do("DELETE", "/egress/git.example.test:"+strconv.Itoa(port)+"/acme/app.git", token(minter, acme), nil)
			b, _ = io.ReadAll(resp.Body)
			Expect(string(b)).NotTo(ContainSubstring("environment_request"))
		})

		It("rewrites the absolute links of a package index page to the gateway form (ADR 0129 decision 7)", func() {
			page := `<a href="https://files.pythonhosted.org/packages/ab/tiny-1.0-py3-none-any.whl#sha256=00">tiny</a>` +
				`<a href="https://Mirror.Example.test:8443/x/y.tar.gz">y</a>`
			answer = func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/vnd.pypi.simple.v1+html")
				w.Header().Set("Content-Encoding", "gzip")
				zw := gzip.NewWriter(w)
				_, _ = io.WriteString(zw, page)
				_ = zw.Close()
			}
			resp := do("GET", "/egress/"+authority(regHost)+"/simple/tiny/", token(minter, acme), http.Header{"Accept-Encoding": {"gzip"}})
			Expect(resp.StatusCode).To(Equal(http.StatusOK))
			b, err := io.ReadAll(resp.Body)
			Expect(err).NotTo(HaveOccurred())
			Expect(string(b)).To(Equal(`<a href="/egress/files.pythonhosted.org/packages/ab/tiny-1.0-py3-none-any.whl#sha256=00">tiny</a>` +
				`<a href="/egress/mirror.example.test:8443/x/y.tar.gz">y</a>`))
			Expect(resp.Header.Get("Content-Length")).To(Equal(strconv.Itoa(len(b))))
		})

		It("leaves a page outside /simple/ and a package file as they are", func() {
			const body = `see https://files.pythonhosted.org/packages/x`
			answer = func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/html")
				_, _ = io.WriteString(w, body)
			}
			for _, p := range []string{"/docs/", "/packages/x.whl"} {
				resp := do("GET", "/egress/"+authority(regHost)+p, token(minter, acme), nil)
				b, _ := io.ReadAll(resp.Body)
				Expect(string(b)).To(Equal(body), p)
			}
		})

		It("refuses another org's route", func() {
			resp := do("GET", "/egress/"+authority(forgeHost)+"/acme/app.git/info/refs",
				token(minter, actortoken.Actor{Org: "globex", Agent: "a"}), nil)
			Expect(resp.StatusCode).To(Equal(http.StatusForbidden))
			// On the wire it looks like a host with no route, so a guest cannot learn the hosts of
			// other orgs. The metric and the log keep the true reason.
			Expect(resp.Header.Get(egress.RefusalHeader)).To(Equal("no_route"))
			b, _ := io.ReadAll(resp.Body)
			Expect(string(b)).NotTo(ContainSubstring("org_mismatch"))
			Expect(count("none", "org_mismatch")).To(Equal(1.0))
			Expect(logs.String()).To(ContainSubstring(`"result":"org_mismatch"`))
			Expect(upstreamCalls()).To(BeEmpty())
		})

		It("counts one result for a request whose upstream fails", func() {
			upstream.Close()
			resp := do("GET", "/egress/"+authority(regHost)+"/pkg", token(minter, acme), nil)
			Expect(resp.StatusCode).To(Equal(http.StatusBadGateway))
			// The closed upstream refuses the connection (issue #1785).
			Expect(count("registry", "upstream_refused")).To(Equal(1.0))
			Expect(count("registry", "allowed")).To(Equal(0.0))
			// The audit line names the actor of the failed request.
			Expect(logs.String()).To(ContainSubstring(`"result":"upstream_refused"`))
			Expect(logs.String()).To(ContainSubstring(`"org":"acme"`))
			Expect(logs.String()).To(ContainSubstring(`"run":"run-1"`))
		})

		It("removes a refusal header that the upstream sends", func() {
			answer = func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set(egress.RefusalHeader, "no_route")
				_, _ = io.WriteString(w, "upstream body")
			}
			resp := do("GET", "/egress/"+authority(regHost)+"/pkg", token(minter, acme), nil)
			Expect(resp.StatusCode).To(Equal(http.StatusOK))
			Expect(resp.Header.Values(egress.RefusalHeader)).To(BeEmpty())
		})

		It("writes no host to the log for a caller without a valid token", func() {
			resp := do("GET", "/egress/attacker-text.example.test/x", "", nil)
			Expect(resp.StatusCode).To(Equal(http.StatusUnauthorized))
			Expect(logs.String()).To(ContainSubstring(`"result":"no_token"`))
			Expect(logs.String()).NotTo(ContainSubstring("attacker-text"))
		})

		It("closes a route whose credential is not in the State", func() {
			resp := do("GET", "/egress/"+authority(forgeHost)+"/acme/private.git/info/refs", token(minter, acme), nil)
			Expect(resp.StatusCode).To(Equal(http.StatusServiceUnavailable))
			Expect(resp.Header.Get(egress.RefusalHeader)).To(Equal("credential_unavailable"))
			Expect(upstreamCalls()).To(BeEmpty())
			Expect(count("forge", "credential_unavailable")).To(Equal(1.0))
		})

		It("refuses every request with no table", func() {
			gw.Apply(nil)
			resp := do("GET", "/egress/"+authority(regHost)+"/pkg", token(minter, acme), nil)
			Expect(resp.StatusCode).To(Equal(http.StatusServiceUnavailable))
			Expect(resp.Header.Get(egress.RefusalHeader)).To(Equal("no_table"))
			Expect(upstreamCalls()).To(BeEmpty())
		})

		It("refuses a protocol upgrade", func() {
			resp := do("GET", "/egress/"+authority(regHost)+"/pkg", token(minter, acme),
				http.Header{"Connection": {"Upgrade"}, "Upgrade": {"websocket"}})
			Expect(resp.StatusCode).To(Equal(http.StatusBadRequest))
			Expect(upstreamCalls()).To(BeEmpty())
		})

		It("refuses new requests while it drains", func() {
			gw.Drain()
			resp := do("GET", "/egress/"+authority(regHost)+"/pkg", token(minter, acme), nil)
			Expect(resp.StatusCode).To(Equal(http.StatusServiceUnavailable))
			Expect(resp.Header.Get(egress.RefusalHeader)).To(Equal("draining"))
		})

		It("refuses every request while the install is held, before the token check, and logs no body or path (#1390)", func() {
			held, err := egress.New(egress.Options{
				Identifier: ver, Metrics: metrics, Log: slog.New(slog.NewJSONHandler(logs, nil)), Held: true,
				Dial: func(context.Context, string, string) (net.Conn, error) {
					defer GinkgoRecover()
					Fail("a held gateway dials no upstream")
					return nil, errors.New("held")
				},
			})
			Expect(err).NotTo(HaveOccurred())
			table, err := route.Compile(routes())
			Expect(err).NotTo(HaveOccurred())
			held.Apply(table)
			srv := httptest.NewServer(held.Handler())
			DeferCleanup(srv.Close)

			send := func(method, path, tok, body string) (int, string, string) {
				req, err := http.NewRequestWithContext(context.Background(), method, srv.URL+path, strings.NewReader(body))
				Expect(err).NotTo(HaveOccurred())
				if tok != "" {
					req.Header.Set(route.TokenHeader, tok)
				}
				resp, err := srv.Client().Do(req)
				Expect(err).NotTo(HaveOccurred())
				defer func() { _ = resp.Body.Close() }()
				b, err := io.ReadAll(resp.Body)
				Expect(err).NotTo(HaveOccurred())
				return resp.StatusCode, resp.Header.Get(egress.RefusalHeader), string(b)
			}
			// An allowed request with a valid token, a request with no token and one with no route: all held.
			for _, c := range []struct{ method, path, tok string }{
				{"POST", "/egress/" + authority(forgeHost) + "/acme/app.git/git-upload-pack?service=git-upload-pack", token(minter, acme)},
				{"GET", "/egress/" + authority(regHost) + "/held-path-marker", ""},
				{"GET", "/egress/evil.example.test/x", token(minter, acme)},
			} {
				code, reason, body := send(c.method, c.path, c.tok, "held-body-marker")
				Expect(code).To(Equal(http.StatusServiceUnavailable), c.path)
				Expect(reason).To(Equal("held"), c.path)
				Expect(body).To(ContainSubstring(restorehold.Message), c.path)
			}
			Expect(upstreamCalls()).To(BeEmpty())
			Expect(count("none", "held")).To(Equal(3.0))
			Expect(logs.String()).To(ContainSubstring(`"result":"held"`))
			Expect(logs.String()).NotTo(ContainSubstring("held-body-marker"))
			Expect(logs.String()).NotTo(ContainSubstring("held-path-marker"))
			Expect(logs.String()).NotTo(ContainSubstring(forgeHost))

			// The suite's gateway, which is not held, serves the same allowed request with the same table.
			resp := do("GET", "/egress/"+authority(regHost)+"/pkg", token(minter, acme), nil)
			Expect(resp.StatusCode).To(Equal(http.StatusOK))
			Expect(upstreamCalls()).To(HaveLen(1))
		})

		It("does not reach an internal address through an allowed host name", func() {
			policy := catalog.URLPolicy{
				Namespace: "koinon",
				Resolver: func(context.Context, string) ([]netip.Addr, error) {
					return []netip.Addr{netip.MustParseAddr("169.254.169.254")}, nil
				},
			}
			strict, err := egress.New(egress.Options{
				Identifier: ver, Dial: policy.GatewayDialContext(&net.Dialer{Timeout: time.Second}), Metrics: egress.NewMetrics(nil),
			})
			Expect(err).NotTo(HaveOccurred())
			table, err := route.Compile(routes())
			Expect(err).NotTo(HaveOccurred())
			strict.Apply(table)
			srv := httptest.NewServer(strict.Handler())
			defer srv.Close()
			req, err := http.NewRequestWithContext(context.Background(), "GET", srv.URL+"/egress/"+authority(regHost)+"/pkg", nil)
			Expect(err).NotTo(HaveOccurred())
			req.Header.Set(route.TokenHeader, token(minter, acme))
			resp, err := srv.Client().Do(req)
			Expect(err).NotTo(HaveOccurred())
			defer func() { _ = resp.Body.Close() }()
			Expect(resp.StatusCode).To(Equal(http.StatusBadGateway))
			Expect(resp.Header.Get(egress.RefusalHeader)).To(Equal("upstream_policy"))
			Expect(upstreamCalls()).To(BeEmpty())
		})
	})

	It("refuses a platform-allowed internal host through a host pattern route (ADR 0129 decision 2)", func() {
		resolve := func(context.Context, string) ([]netip.Addr, error) {
			return []netip.Addr{netip.MustParseAddr("10.0.0.5")}, nil
		}
		const internal = "forge.corp.example"
		var exactDials atomic.Int32
		allowed := catalog.URLPolicy{Namespace: "koinon", AllowedHosts: []string{internal}, Resolver: resolve}
		exactDial := allowed.GatewayDialContext(&net.Dialer{Timeout: time.Second})
		eg, err := egress.New(egress.Options{
			Identifier: ver, Metrics: egress.NewMetrics(nil),
			Dial: func(ctx context.Context, network, addr string) (net.Conn, error) {
				exactDials.Add(1)
				return exactDial(ctx, network, addr)
			},
			PatternDial: catalog.URLPolicy{Namespace: "koinon", Resolver: resolve}.GatewayDialContext(&net.Dialer{Timeout: time.Second}),
		})
		Expect(err).NotTo(HaveOccurred())
		table, err := route.Compile([]route.Route{{
			Name: "org/acme/agent/builder/env-0", Class: route.ClassRegistry, Org: "acme", Agent: "builder", HostPattern: "*",
			Methods: []string{"GET", "HEAD"}, PathPrefixes: []string{"/"}, AnyQuery: true,
		}})
		Expect(err).NotTo(HaveOccurred())
		eg.Apply(table)
		srv := httptest.NewServer(eg.Handler())
		defer srv.Close()
		req, err := http.NewRequestWithContext(context.Background(), "GET", srv.URL+"/egress/"+internal+":443/x", nil)
		Expect(err).NotTo(HaveOccurred())
		req.Header.Set(route.TokenHeader, token(minter, acme))
		resp, err := srv.Client().Do(req)
		Expect(err).NotTo(HaveOccurred())
		defer func() { _ = resp.Body.Close() }()
		Expect(resp.StatusCode).To(Equal(http.StatusBadGateway))
		Expect(resp.Header.Get(egress.RefusalHeader)).To(Equal("upstream_error"))
		Expect(exactDials.Load()).To(BeZero(), "the pattern request never uses the dialer with the allowed hosts")
	})

	Context("org routes from the State stream (#1086 part B)", func() {
		agentRoute := func(name string, deny bool) route.Route {
			r := route.Route{
				Name: "org/acme/agent/builder/" + name, Class: route.ClassForge, Org: "acme", Agent: "builder",
				Host: forgeHost, Port: port, Methods: []string{"GET", "POST"}, Paths: []string{"/acme/new.git/**"},
				AnyQuery: true, Credential: "org/acme/agent/builder/codehost",
			}
			if deny {
				r.Methods, r.Paths, r.AnyQuery, r.Credential, r.Deny = []string{"POST"}, []string{"/**/git-receive-pack"}, false, "", true
			}
			return r
		}
		platform := func() *route.Table {
			t, err := route.Compile([]route.Route{routes()[2]})
			Expect(err).NotTo(HaveOccurred())
			return t
		}

		It("merges the org routes with the platform routes", func() {
			st := egress.StateRoutes{Gateway: gw, Platform: platform()}
			Expect(st.ApplyEgress(context.Background(), gateway.EgressState{EgressRoutes: []route.Route{agentRoute("forge-0", false), agentRoute("forge-1", true)}})).To(Succeed())
			// A route whose credential is not in the State is enforced and refused.
			resp := do("GET", "/egress/"+authority(forgeHost)+"/acme/new.git/info/refs?service=git-upload-pack", token(minter, acme), nil)
			Expect(resp.StatusCode).To(Equal(http.StatusServiceUnavailable))
			Expect(resp.Header.Get(egress.RefusalHeader)).To(Equal("credential_unavailable"))
			// The deny route refuses a push before any allow.
			resp = do("POST", "/egress/"+authority(forgeHost)+"/acme/new.git/git-receive-pack", token(minter, acme), nil)
			Expect(resp.Header.Get(egress.RefusalHeader)).To(Equal("denied"))
			Expect(resp.StatusCode).To(Equal(http.StatusForbidden))
			// Another agent of the org gets no route; the platform route still serves.
			other := actortoken.Actor{Org: "acme", Agent: "reviewer", Run: "run-2"}
			resp = do("GET", "/egress/"+authority(forgeHost)+"/acme/new.git/info/refs", token(minter, other), nil)
			Expect(resp.StatusCode).To(Equal(http.StatusForbidden))
			Expect(resp.Header.Get(egress.RefusalHeader)).To(Equal("no_route"))
			resp = do("GET", "/egress/"+authority(regHost)+"/left-pad", token(minter, other), nil)
			Expect(resp.StatusCode).To(Equal(http.StatusOK))
			Expect(upstreamCalls()).To(HaveLen(1))
		})

		DescribeTable("serves the platform routes alone when the org routes are bad",
			func(mut func(r *route.Route)) {
				st := egress.StateRoutes{Gateway: gw, Platform: platform()}
				r := agentRoute("forge-0", false)
				r.Credential = ""
				mut(&r)
				Expect(st.ApplyEgress(context.Background(), gateway.EgressState{EgressRoutes: []route.Route{r}})).NotTo(Succeed())
				resp := do("GET", "/egress/"+authority(forgeHost)+"/acme/new.git/info/refs", token(minter, acme), nil)
				Expect(resp.StatusCode).To(Equal(http.StatusForbidden))
				// The routes of the test's own table are gone too: the platform table alone serves.
				resp = do("GET", "/egress/"+authority(forgeHost)+"/acme/app.git/info/refs", token(minter, acme), nil)
				Expect(resp.StatusCode).To(Equal(http.StatusForbidden))
				resp = do("GET", "/egress/"+authority(regHost)+"/left-pad", token(minter, acme), nil)
				Expect(resp.StatusCode).To(Equal(http.StatusOK))
			},
			Entry("no org", func(r *route.Route) { r.Org, r.Agent = "", "" }),
			Entry("a platform-style name", func(r *route.Route) { r.Name = "registry" }),
			Entry("a bad path pattern", func(r *route.Route) { r.Paths = []string{"bad"} }),
			Entry("a wildcard host", func(r *route.Route) { r.Host = "*.example.test" }),
		)

		It("refuses every request with no platform file and bad org routes", func() {
			st := egress.StateRoutes{Gateway: gw}
			r := agentRoute("forge-0", false)
			r.Org = ""
			Expect(st.ApplyEgress(context.Background(), gateway.EgressState{EgressRoutes: []route.Route{r}})).NotTo(Succeed())
			resp := do("GET", "/egress/"+authority(regHost)+"/left-pad", token(minter, acme), nil)
			Expect(resp.StatusCode).To(Equal(http.StatusServiceUnavailable))
			Expect(resp.Header.Get(egress.RefusalHeader)).To(Equal("no_table"))
		})

		It("refuses two org routes with the same credential in two orgs", func() {
			a := agentRoute("forge-0", false)
			b := agentRoute("forge-0", false)
			b.Name, b.Org = "org/globex/agent/builder/forge-0", "globex"
			_, err := egress.Merge(platform(), []route.Route{a, b})
			Expect(err).To(MatchError(ContainSubstring("two orgs")))
		})
	})

	Context("credentials (#1086 part C)", func() {
		const value = "koinon_test_not-a-real-token"
		var (
			opener *fakeOpener
			st     egress.StateRoutes
			cred   route.Credential
		)
		credRoute := func() route.Route {
			return route.Route{
				Name: "org/acme/agent/builder/forge-0", Class: route.ClassForge, Org: "acme", Agent: "builder",
				Host: forgeHost, Port: port, Methods: []string{"GET"}, Paths: []string{"/acme/new.git/**"},
				AnyQuery: true, Credential: "org/acme/agent/builder/codehost",
			}
		}
		plainRoute := func() route.Route {
			r := credRoute()
			r.Name, r.Paths, r.Credential = "org/acme/agent/builder/forge-1", []string{"/acme/open.git/**"}, ""
			return r
		}
		path := func(p string) string { return "/egress/" + authority(forgeHost) + p }
		basic := "Basic " + base64.StdEncoding.EncodeToString([]byte("x-access-token:"+value))
		var scrubbed []string
		var kinds []credkind.Kind

		BeforeEach(func() {
			opener = &fakeOpener{values: map[string]string{"forge-builder": value}}
			scrubbed = nil
			kinds = nil
			addr := upstream.Listener.Addr().String()
			var err error
			gw, err = egress.New(egress.Options{
				Identifier: ver,
				Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
					return (&net.Dialer{}).DialContext(ctx, network, addr)
				},
				RootCAs: rootsOf(upstream), Metrics: metrics, Log: slog.New(slog.NewJSONHandler(logs, nil)),
				Credentials: opener,
				Scrub: func(k credkind.Kind, _ string, v ...string) {
					kinds = append(kinds, k)
					scrubbed = append(scrubbed, v...)
				},
			})
			Expect(err).NotTo(HaveOccurred())
			gwSrv = httptest.NewServer(gw.Handler())
			DeferCleanup(gwSrv.Close)
			st = egress.StateRoutes{Gateway: gw}
			cred = route.Credential{
				Name: "org/acme/agent/builder/codehost", Org: "acme", Agent: "builder",
				OrgID: "org-1", ID: "forge-builder", Hash: "sha256:0000000000000000000000000000000000000000000000000000000000000000", Scheme: route.SchemeBasic, User: "x-access-token",
			}
		})

		apply := func(c ...route.Credential) {
			Expect(st.ApplyEgress(context.Background(), gateway.EgressState{
				EgressRoutes: []route.Route{credRoute(), plainRoute()}, EgressCredentials: c,
			})).To(Succeed())
		}

		It("attaches the credential on the route that names it, and only there", func() {
			apply(cred)
			resp := do("GET", path("/acme/new.git/info/refs?service=git-upload-pack"), token(minter, acme),
				http.Header{"Authorization": {"Bearer koinon_test_guest-value"}})
			Expect(resp.StatusCode).To(Equal(http.StatusOK))
			resp = do("GET", path("/acme/open.git/info/refs"), token(minter, acme), nil)
			Expect(resp.StatusCode).To(Equal(http.StatusOK))
			calls := upstreamCalls()
			Expect(calls).To(HaveLen(2))
			Expect(calls[0].Header.Values("Authorization")).To(Equal([]string{basic}))
			Expect(calls[1].Header.Values("Authorization")).To(BeEmpty())
			Expect(count("forge", "allowed")).To(Equal(2.0))
			Expect(scrubbed).To(ContainElements(value, basic))
			// The scrub reads the rule of the kind from the one list (#1221): a Basic route names its kind.
			Expect(kinds).To(HaveEach(credkind.EgressBasic))
			Expect(logs.String()).NotTo(ContainSubstring(value))
		})

		It("sends a bearer credential as a bearer token", func() {
			cred.Scheme, cred.User = route.SchemeBearer, ""
			apply(cred)
			resp := do("GET", path("/acme/new.git/x"), token(minter, acme), nil)
			Expect(resp.StatusCode).To(Equal(http.StatusOK))
			Expect(upstreamCalls()[0].Header.Get("Authorization")).To(Equal("Bearer " + value))
			Expect(scrubbed).To(ContainElements(value, "Bearer "+value))
			Expect(kinds).NotTo(BeEmpty())
			Expect(kinds).To(HaveEach(credkind.EgressBearer))
		})

		It("never serves the credential to another agent of the org", func() {
			apply(cred)
			other := actortoken.Actor{Org: "acme", Agent: "reviewer"}
			resp := do("GET", path("/acme/new.git/info/refs"), token(minter, other), nil)
			Expect(resp.StatusCode).To(Equal(http.StatusForbidden))
			Expect(upstreamCalls()).To(BeEmpty())
			Expect(opener.calls).To(BeZero())
		})

		DescribeTable("refuses the route with credential_unavailable and reaches no upstream",
			func(setup func()) {
				setup()
				resp := do("GET", path("/acme/new.git/info/refs"), token(minter, acme), nil)
				Expect(resp.StatusCode).To(Equal(http.StatusServiceUnavailable))
				Expect(resp.Header.Get(egress.RefusalHeader)).To(Equal("credential_unavailable"))
				Expect(upstreamCalls()).To(BeEmpty())
				Expect(count("forge", "credential_unavailable")).To(Equal(1.0))
				Expect(logs.String()).NotTo(ContainSubstring(value))
			},
			Entry("no credential in the State", func() { apply() }),
			Entry("an envelope that is not held", func() {
				cred.ID = "forge-missing"
				apply(cred)
			}),
			Entry("a value too short to scrub", func() {
				opener.values[cred.ID] = "short"
				apply(cred)
			}),
		)

		It("refuses a credential of another agent at apply, and serves the platform routes alone", func() {
			cred.Agent = "reviewer"
			err := st.ApplyEgress(context.Background(), gateway.EgressState{
				EgressRoutes: []route.Route{credRoute()}, EgressCredentials: []route.Credential{cred},
			})
			Expect(err).To(MatchError(ContainSubstring("serves its own agent only")))
			resp := do("GET", path("/acme/new.git/info/refs"), token(minter, acme), nil)
			Expect(resp.StatusCode).To(Equal(http.StatusServiceUnavailable))
			Expect(resp.Header.Get(egress.RefusalHeader)).To(Equal("no_table"))
		})

		It("serves a request whose revision is replaced and whose envelope is dropped while it runs, with the newer revision (#1404)", func() {
			// The code-host binding changes during a run. The request matches the routes of revision A; before it
			// reads its envelope, the copy installs revision B and drops the envelope of A (credfetch.Store.Activate).
			const (
				orgID   = "0b9f1a2c-1111-4c2d-8e3f-000000000001"
				agentID = "0b9f1a2c-2222-4c2d-8e3f-000000000002"
			)
			gk, err := secretstore.GenerateRecipientKey(secretstore.DefaultRecipientSuite())
			Expect(err).NotTo(HaveOccurred())
			envs := map[gateway.SealedRef][]byte{}
			seal := func(value string) route.Credential {
				env, err := secretstore.SealV2(gk.Public(), forgecredfile.Binding(orgID, agentID), []byte(value))
				Expect(err).NotTo(HaveOccurred())
				raw, err := json.Marshal(env)
				Expect(err).NotTo(HaveOccurred())
				c := route.Credential{
					Name: "org/acme/agent/" + agentID + "/codehost", Org: "acme", Agent: agentID, Scheme: route.SchemeBasic,
					User: "x-access-token", OrgID: orgID, ID: forgecredfile.IDPrefix + agentID, Hash: forgecredfile.Hash(raw),
				}
				envs[c.Ref()] = raw
				return c
			}
			credA, credB := seal(value+"-before"), seal(value+"-after")
			r := credRoute()
			r.Name, r.Agent, r.Credential = "org/acme/agent/"+agentID+"/forge-0", agentID, credA.Name
			revision := func(c route.Credential) gateway.EgressState {
				return gateway.EgressState{EgressRoutes: []route.Route{r}, EgressCredentials: []route.Credential{c}}
			}
			store := credfetch.New(credfetch.Config{
				Fetcher: mapFetcher(envs), Verify: func(gateway.SealedRef, []byte) gateway.FaultReason { return "" },
			})
			ctx := context.Background()
			store.Sync(ctx, []gateway.SealedRef{credA.Ref()})
			Expect(st.ApplyEgress(ctx, revision(credA))).To(Succeed())
			store.Activate([]gateway.SealedRef{credA.Ref()})

			var swapped atomic.Bool
			gw.SetCredentials(egress.SealedCredentials{
				Keys: secretstore.NewRecipientKeyring(gk),
				Envelopes: swapSource{store: store, before: func() {
					defer GinkgoRecover()
					if swapped.Swap(true) {
						return
					}
					// What the State client does for revision B: fetch, install, then drop what no revision names.
					store.Sync(ctx, []gateway.SealedRef{credB.Ref()})
					Expect(st.ApplyEgress(ctx, revision(credB))).To(Succeed())
					store.Activate([]gateway.SealedRef{credB.Ref()})
					_, held := store.Envelope(credA.Ref())
					Expect(held).To(BeFalse(), "the envelope of revision A is gone")
				}},
			})
			builder := actortoken.Actor{Org: "acme", Agent: agentID, Run: "run-1"}
			resp := do("GET", path("/acme/new.git/info/refs?service=git-upload-pack"), token(minter, builder), nil)
			Expect(swapped.Load()).To(BeTrue())
			Expect(resp.Header.Get(egress.RefusalHeader)).To(BeEmpty())
			Expect(resp.StatusCode).To(Equal(http.StatusOK))
			Expect(upstreamCalls()).To(HaveLen(1))
			Expect(upstreamCalls()[0].Header.Get("Authorization")).To(Equal(
				"Basic "+base64.StdEncoding.EncodeToString([]byte("x-access-token:"+value+"-after"))),
				"the request is served with the credential of the revision that is installed")
		})

		It("decides a request at most 3 times when the credential set changes on every read, then refuses it (#1404)", func() {
			// Each read of the credential fails, and before it the copy installs a newer set. Without a cap the
			// request is decided again for ever; the hook stops the changes after 10 reads so the spec ends.
			delete(opener.values, cred.ID)
			apply(cred)
			var reads atomic.Int32
			gw.SetCredentials(hookOpener{next: opener, before: func() {
				defer GinkgoRecover()
				if reads.Add(1) <= 10 {
					apply(cred)
				}
			}})
			resp := do("GET", path("/acme/new.git/info/refs"), token(minter, acme), nil)
			Expect(resp.Header.Get(egress.RefusalHeader)).To(Equal(string(egress.ReasonNoCredential)))
			Expect(reads.Load()).To(Equal(int32(3)), "the request is decided 3 times")
			Expect(upstreamCalls()).To(BeEmpty())
		})

		It("masks the credential in the response headers and the body, also across reads", func() {
			apply(cred)
			answer = func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("X-Echo", "token="+value)
				w.Header().Set("X-Auth", basic)
				fl := w.(http.Flusher)
				_, _ = io.WriteString(w, "a "+value[:10])
				fl.Flush()
				_, _ = io.WriteString(w, value[10:]+" b "+strings.Repeat("x", 70000)+value+" end")
			}
			resp := do("GET", path("/acme/new.git/x"), token(minter, acme), nil)
			Expect(resp.StatusCode).To(Equal(http.StatusOK))
			b, err := io.ReadAll(resp.Body)
			Expect(err).NotTo(HaveOccurred())
			Expect(string(b)).NotTo(ContainSubstring(value))
			Expect(string(b)).To(HavePrefix("a " + strings.Repeat("*", len(value)) + " b "))
			Expect(string(b)).To(HaveSuffix(strings.Repeat("*", len(value)) + " end"))
			Expect(resp.Header.Get("X-Echo")).To(Equal("token=" + strings.Repeat("*", len(value))))
			Expect(resp.Header.Get("X-Auth")).NotTo(ContainSubstring(basic[6:]))
		})

		It("asks for a body it can scan, and refuses an encoded one", func() {
			apply(cred)
			answer = func(w http.ResponseWriter, r *http.Request) {
				// The transport asks for gzip itself; a guest value never reaches the upstream.
				Expect(r.Header.Get("Accept-Encoding")).To(Equal("gzip"))
				w.Header().Set("Content-Encoding", "br")
				_, _ = io.WriteString(w, "opaque")
			}
			resp := do("GET", path("/acme/new.git/x"), token(minter, acme), http.Header{"Accept-Encoding": {"br"}})
			Expect(resp.StatusCode).To(Equal(http.StatusBadGateway))
			Expect(count("forge", "upstream_error")).To(Equal(1.0))
			Expect(count("forge", "allowed")).To(Equal(0.0))
		})

		It("decodes a gzip body and masks it", func() {
			apply(cred)
			answer = func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Encoding", "gzip")
				zw := gzip.NewWriter(w)
				_, _ = io.WriteString(zw, "echo "+value)
				_ = zw.Close()
			}
			resp := do("GET", path("/acme/new.git/x"), token(minter, acme), nil)
			Expect(resp.StatusCode).To(Equal(http.StatusOK))
			b, _ := io.ReadAll(resp.Body)
			Expect(string(b)).To(Equal("echo " + strings.Repeat("*", len(value))))
		})

		It("masks the credential in a trailer, whose value arrives after the body", func() {
			apply(cred)
			answer = func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Trailer", "X-Echo-Trailer")
				_, _ = io.WriteString(w, "body")
				w.Header().Set("X-Echo-Trailer", "token="+value)
			}
			resp := do("GET", path("/acme/new.git/x"), token(minter, acme), nil)
			Expect(resp.StatusCode).To(Equal(http.StatusOK))
			b, err := io.ReadAll(resp.Body)
			Expect(err).NotTo(HaveOccurred())
			Expect(string(b)).To(Equal("body"))
			Expect(resp.Trailer.Get("X-Echo-Trailer")).To(Equal("token=" + strings.Repeat("*", len(value))))
		})

		It("masks the credential in a trailer the upstream did not declare", func() {
			apply(cred)
			answer = func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, "body")
				w.(http.Flusher).Flush()
				w.Header().Set(http.TrailerPrefix+"X-Late", "token="+value)
			}
			resp := do("GET", path("/acme/new.git/x"), token(minter, acme), nil)
			Expect(resp.StatusCode).To(Equal(http.StatusOK))
			_, err := io.ReadAll(resp.Body)
			Expect(err).NotTo(HaveOccurred())
			Expect(resp.Trailer.Get("X-Late")).To(Equal("token=" + strings.Repeat("*", len(value))))
		})

		It("passes a response with no body, whatever its Content-Encoding says", func() {
			apply(cred)
			answer = func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Encoding", "br")
				w.WriteHeader(http.StatusNotModified)
			}
			resp := do("GET", path("/acme/new.git/x"), token(minter, acme), nil)
			Expect(resp.StatusCode).To(Equal(http.StatusNotModified))
			Expect(count("forge", "upstream_error")).To(Equal(0.0))
		})

		It("keeps the credential set and the table together: a new revision drops the old credential", func() {
			apply(cred)
			apply()
			resp := do("GET", path("/acme/new.git/x"), token(minter, acme), nil)
			Expect(resp.Header.Get(egress.RefusalHeader)).To(Equal("credential_unavailable"))
		})
	})

	It("needs a dialer", func() {
		_, err := egress.New(egress.Options{})
		Expect(err).To(HaveOccurred())
	})

	It("registers every class and reason series with fixed labels only", func() {
		mfs, err := reg.Gather()
		Expect(err).NotTo(HaveOccurred())
		Expect(mfs).To(HaveLen(1))
		for _, m := range mfs[0].GetMetric() {
			Expect(m.GetLabel()).To(HaveLen(2))
			for _, l := range m.GetLabel() {
				Expect(l.GetName()).To(BeElementOf("class", "reason"))
			}
		}
	})
})

// fakeOpener returns a fixed value per file.
type fakeOpener struct {
	mu     sync.Mutex
	values map[string]string
	calls  int
}

func (f *fakeOpener) Open(c route.Credential) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	v, ok := f.values[c.ID]
	if !ok {
		return "", &egress.OpenError{Reason: "open", Err: errors.New("not fetched")}
	}
	return v, nil
}

// hookOpener is an egress.CredentialOpener that runs before on each Open, before it opens with next.
type hookOpener struct {
	next   egress.CredentialOpener
	before func()
}

func (h hookOpener) Open(c route.Credential) (string, error) {
	h.before()
	return h.next.Open(c)
}

// mapFetcher is a credfetch.Fetcher that answers from the map.
type mapFetcher map[gateway.SealedRef][]byte

func (m mapFetcher) Fetch(_ context.Context, refs []gateway.SealedRef) (map[gateway.SealedRef]credentialroute.FetchResult, error) {
	out := map[gateway.SealedRef]credentialroute.FetchResult{}
	for _, r := range refs {
		if b, ok := m[r]; ok {
			out[r] = credentialroute.FetchResult{Envelope: b}
		} else {
			out[r] = credentialroute.FetchResult{Err: credentialroute.ErrNotFound}
		}
	}
	return out, nil
}

// swapSource is an egress.EnvelopeSource over a credfetch.Store that runs before once, before it reads: the
// moment between the route match of a request and the read of its envelope.
type swapSource struct {
	store  *credfetch.Store
	before func()
}

func (s swapSource) Envelope(ref route.SealedRef) ([]byte, bool) {
	s.before()
	return s.store.Envelope(ref)
}

// rootsOf trusts the CA of the test upstream.
func rootsOf(s *httptest.Server) *x509.CertPool {
	p := x509.NewCertPool()
	p.AddCert(s.Certificate())
	return p
}
