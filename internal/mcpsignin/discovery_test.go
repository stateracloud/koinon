// SPDX-License-Identifier: Apache-2.0

package mcpsignin_test

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/catalog"
	"github.com/stateracloud/koinon/internal/mcpsignin"
)

// host is an HTTPS test server whose routes a spec sets, and which records the paths it was asked for.
type host struct {
	srv    *httptest.Server
	mu     sync.Mutex
	routes map[string]http.HandlerFunc
	hits   []string
}

func newHost() *host {
	h := &host{routes: map[string]http.HandlerFunc{}}
	h.srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.mu.Lock()
		h.hits = append(h.hits, r.URL.Path)
		route := h.routes[r.URL.Path]
		h.mu.Unlock()
		if route == nil {
			http.NotFound(w, r)
			return
		}
		route(w, r)
	}))
	DeferCleanup(h.srv.Close)
	return h
}

func (h *host) url(path string) string { return h.srv.URL + path }

func (h *host) hostport() string {
	u, _ := url.Parse(h.srv.URL)
	return u.Host
}

func (h *host) serveJSON(path string, v any) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.routes[path] = func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(v)
	}
}

func (h *host) redirect(path, to string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.routes[path] = func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, to, http.StatusFound) }
}

func (h *host) requested() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.hits...)
}

var _ = Describe("discovery of the authorization server of an MCP server", func() {
	var (
		mcp, as   *host
		allowed   []string
		discover  func(serverURL string, challenge ...string) (mcpsignin.Discovery, error)
		asMeta    func(issuer string) map[string]any
		serverURL string
	)
	BeforeEach(func() {
		mcp, as = newHost(), newHost()
		allowed = []string{mcp.hostport(), as.hostport()}
		serverURL = mcp.url("/mcp")
		discover = func(u string, challenge ...string) (mcpsignin.Discovery, error) {
			roots := x509.NewCertPool()
			roots.AddCert(mcp.srv.Certificate())
			roots.AddCert(as.srv.Certificate())
			d := mcpsignin.NewDiscoverer(catalog.URLPolicy{AllowedHosts: allowed}, &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12})
			return d.Discover(context.Background(), u, challenge)
		}
		asMeta = func(issuer string) map[string]any {
			return map[string]any{
				"issuer":                           issuer,
				"authorization_endpoint":           issuer + "/authorize",
				"token_endpoint":                   issuer + "/token",
				"response_types_supported":         []string{"code"},
				"code_challenge_methods_supported": []string{"S256"},
			}
		}
	})

	It("probes the server and finds the resource metadata that it names only in its 401 (#1827)", func() {
		issuer := as.url("/tenant")
		var probe struct {
			method, agent string
			auth          bool
		}
		mcp.mu.Lock()
		mcp.routes["/mcp"] = func(w http.ResponseWriter, r *http.Request) {
			probe.method, probe.agent, probe.auth = r.Method, r.UserAgent(), r.Header.Get("Authorization") != ""
			w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+mcp.url("/private/prm")+`", scope="read"`)
			w.WriteHeader(http.StatusUnauthorized)
		}
		mcp.mu.Unlock()
		mcp.serveJSON("/private/prm", map[string]any{"resource": serverURL, "authorization_servers": []string{issuer}})
		as.serveJSON("/.well-known/oauth-authorization-server/tenant", asMeta(issuer))

		roots := x509.NewCertPool()
		roots.AddCert(mcp.srv.Certificate())
		roots.AddCert(as.srv.Certificate())
		d := mcpsignin.NewDiscoverer(catalog.URLPolicy{AllowedHosts: allowed}, &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12})
		got, err := d.DiscoverServer(context.Background(), serverURL)
		Expect(err).NotTo(HaveOccurred())
		Expect(got.Issuer).To(Equal(issuer))
		Expect(got.Scopes).To(Equal([]string{"read"}))
		Expect(probe.method).To(Equal(http.MethodPost))
		Expect(probe.agent).To(Equal(mcpsignin.ProbeUserAgent))
		Expect(probe.auth).To(BeFalse(), "the probe carries no credential")
		Expect(mcp.requested()).To(Equal([]string{"/mcp", "/private/prm"}), "no well-known URL is read")

		By("a server that refuses the probe without a challenge is discovered at the well-known URLs")
		other := newHost()
		allowed = append(allowed, other.hostport())
		otherURL := other.url("/mcp")
		other.serveJSON("/.well-known/oauth-protected-resource/mcp", map[string]any{"resource": otherURL, "authorization_servers": []string{issuer}})
		roots.AddCert(other.srv.Certificate())
		d = mcpsignin.NewDiscoverer(catalog.URLPolicy{AllowedHosts: allowed}, &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12})
		got, err = d.DiscoverServer(context.Background(), otherURL)
		Expect(err).NotTo(HaveOccurred())
		Expect(got.Issuer).To(Equal(issuer))
		Expect(other.requested()).To(Equal([]string{"/mcp", "/.well-known/oauth-protected-resource/mcp"}))
	})

	It("reads the resource metadata named in the 401, then the metadata of its issuer", func() {
		issuer := as.url("/tenant")
		mcp.serveJSON("/prm", map[string]any{"resource": serverURL, "authorization_servers": []string{issuer}})
		as.serveJSON("/.well-known/oauth-authorization-server/tenant", asMeta(issuer))

		d, err := discover(serverURL, `Bearer resource_metadata="`+mcp.url("/prm")+`", scope="files:read files:write"`)
		Expect(err).NotTo(HaveOccurred())
		Expect(d.Resource).To(Equal(serverURL))
		Expect(d.Issuer).To(Equal(issuer))
		Expect(d.AuthServer.TokenEndpoint).To(Equal(issuer + "/token"))
		Expect(d.Scopes).To(Equal([]string{"files:read", "files:write"}))
		Expect(mcp.requested()).To(Equal([]string{"/prm"}), "the URL of the 401 is the only place the resource metadata is read from")
	})

	It("without a 401 URL, tries the well-known URLs in the order of the MCP specification", func() {
		issuer := as.url("")
		mcp.serveJSON("/.well-known/oauth-protected-resource", map[string]any{"resource": mcp.url(""), "authorization_servers": []string{issuer}})
		as.serveJSON("/.well-known/openid-configuration", asMeta(issuer))

		d, err := discover(serverURL)
		Expect(err).NotTo(HaveOccurred())
		Expect(d.Resource).To(Equal(mcp.url("")), "metadata at the root is for the origin (RFC 9728 section 3.3)")
		Expect(mcp.requested()).To(Equal([]string{"/.well-known/oauth-protected-resource/mcp", "/.well-known/oauth-protected-resource"}))
		Expect(as.requested()).To(Equal([]string{"/.well-known/oauth-authorization-server", "/.well-known/openid-configuration"}))
	})

	It("refuses authorization server metadata that names another issuer, and reads no other document", func() {
		issuer := as.url("")
		mcp.serveJSON("/.well-known/oauth-protected-resource/mcp", map[string]any{"resource": serverURL, "authorization_servers": []string{issuer}})
		as.serveJSON("/.well-known/oauth-authorization-server", asMeta("https://honest.example"))
		as.serveJSON("/.well-known/openid-configuration", asMeta(issuer))

		_, err := discover(serverURL)
		Expect(err).To(MatchError(mcpsignin.ErrIssuerMismatch))
		Expect(as.requested()).To(Equal([]string{"/.well-known/oauth-authorization-server"}))
	})

	It("follows no redirect of the resource metadata or of the authorization server metadata", func() {
		elsewhere := newHost()
		allowed = append(allowed, elsewhere.hostport())
		issuer := as.url("")
		elsewhere.serveJSON("/prm", map[string]any{"resource": serverURL, "authorization_servers": []string{issuer}})
		mcp.redirect("/prm", elsewhere.url("/prm"))
		_, err := discover(serverURL, `Bearer resource_metadata="`+mcp.url("/prm")+`"`)
		Expect(err).To(MatchError(mcpsignin.ErrRedirect))

		By("the authorization server metadata")
		mcp.serveJSON("/prm", map[string]any{"resource": serverURL, "authorization_servers": []string{issuer}})
		elsewhere.serveJSON("/.well-known/oauth-authorization-server", asMeta(issuer))
		as.redirect("/.well-known/oauth-authorization-server", elsewhere.url("/.well-known/oauth-authorization-server"))
		as.redirect("/.well-known/openid-configuration", elsewhere.url("/.well-known/oauth-authorization-server"))
		_, err = discover(serverURL, `Bearer resource_metadata="`+mcp.url("/prm")+`"`)
		Expect(err).To(MatchError(mcpsignin.ErrRedirect))
		Expect(elsewhere.requested()).To(BeEmpty())
	})

	It("dials no authorization server that the URL policy refuses", func() {
		allowed = []string{mcp.hostport()}
		issuer := as.url("")
		mcp.serveJSON("/.well-known/oauth-protected-resource/mcp", map[string]any{"resource": serverURL, "authorization_servers": []string{issuer}})
		as.serveJSON("/.well-known/oauth-authorization-server", asMeta(issuer))

		_, err := discover(serverURL)
		Expect(err).To(MatchError(mcpsignin.ErrNoAuthServerMetadata))
		Expect(as.requested()).To(BeEmpty())
	})

	It("dials no resource metadata URL of the 401 that the URL policy refuses (#1827)", func() {
		blocked := newHost()
		blocked.serveJSON("/prm", map[string]any{"resource": serverURL, "authorization_servers": []string{as.url("")}})
		as.serveJSON("/.well-known/oauth-authorization-server", asMeta(as.url("")))
		mcp.mu.Lock()
		mcp.routes["/mcp"] = func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+blocked.url("/prm")+`"`)
			w.WriteHeader(http.StatusUnauthorized)
		}
		mcp.mu.Unlock()

		roots := x509.NewCertPool()
		roots.AddCert(mcp.srv.Certificate())
		roots.AddCert(as.srv.Certificate())
		roots.AddCert(blocked.srv.Certificate())
		d := mcpsignin.NewDiscoverer(catalog.URLPolicy{AllowedHosts: allowed}, &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12})
		_, err := d.DiscoverServer(context.Background(), serverURL)
		Expect(err).To(MatchError(mcpsignin.ErrNoResourceMetadata))
		Expect(blocked.requested()).To(BeEmpty())
		Expect(mcp.requested()).To(Equal([]string{"/mcp"}), "no well-known URL is read in its place")
	})

	It("reads no resource metadata URL of the 401 that is not an https URL", func() {
		mcp.serveJSON("/prm", map[string]any{"resource": serverURL, "authorization_servers": []string{as.url("")}})
		_, err := discover(serverURL, `Bearer resource_metadata="`+strings.Replace(mcp.url("/prm"), "https:", "http:", 1)+`"`)
		Expect(err).To(MatchError(mcpsignin.ErrNotHTTPS))
		Expect(mcp.requested()).To(BeEmpty())
	})

	It("reads no metadata document larger than 1 MiB", func() {
		mcp.serveJSON("/.well-known/oauth-protected-resource/mcp", map[string]any{
			"resource": serverURL, "authorization_servers": []string{as.url("")}, "resource_name": strings.Repeat("x", 1<<20),
		})
		_, err := discover(serverURL)
		Expect(err).To(MatchError(mcpsignin.ErrNoResourceMetadata))
		Expect(as.requested()).To(BeEmpty())
	})

	DescribeTable("refuses metadata that Koinon cannot sign in with",
		func(prm func() map[string]any, meta func() map[string]any, want error) {
			mcp.serveJSON("/.well-known/oauth-protected-resource/mcp", prm())
			as.serveJSON("/.well-known/oauth-authorization-server", meta())
			_, err := discover(serverURL)
			Expect(err).To(MatchError(want))
		},
		Entry("resource metadata for another resource",
			func() map[string]any {
				return map[string]any{"resource": "https://other.example/mcp", "authorization_servers": []string{as.url("")}}
			},
			func() map[string]any { return asMeta(as.url("")) }, mcpsignin.ErrResourceMismatch),
		Entry("an issuer that is not an https URL",
			func() map[string]any {
				return map[string]any{"resource": serverURL, "authorization_servers": []string{strings.Replace(as.url(""), "https:", "http:", 1)}}
			},
			func() map[string]any { return asMeta(as.url("")) }, mcpsignin.ErrNotHTTPS),
		Entry("an authorization server without PKCE S256",
			func() map[string]any {
				return map[string]any{"resource": serverURL, "authorization_servers": []string{as.url("")}}
			},
			func() map[string]any {
				m := asMeta(as.url(""))
				m["code_challenge_methods_supported"] = []string{"plain"}
				return m
			}, mcpsignin.ErrNoPKCE),
		Entry("an issuer that differs only by a trailing slash",
			func() map[string]any {
				return map[string]any{"resource": serverURL, "authorization_servers": []string{as.url("")}}
			},
			func() map[string]any { return asMeta(as.url("") + "/") }, mcpsignin.ErrIssuerMismatch),
		Entry("an authorization endpoint that is not an https URL",
			func() map[string]any {
				return map[string]any{"resource": serverURL, "authorization_servers": []string{as.url("")}}
			},
			func() map[string]any {
				m := asMeta(as.url(""))
				m["authorization_endpoint"] = "http://as.example/authorize"
				return m
			}, mcpsignin.ErrNotHTTPS),
		Entry("a registration endpoint that is not an https URL",
			func() map[string]any {
				return map[string]any{"resource": serverURL, "authorization_servers": []string{as.url("")}}
			},
			func() map[string]any {
				m := asMeta(as.url(""))
				m["registration_endpoint"] = "http://as.example/register"
				return m
			}, mcpsignin.ErrNotHTTPS),
		Entry("a revocation endpoint that is not an https URL",
			func() map[string]any {
				return map[string]any{"resource": serverURL, "authorization_servers": []string{as.url("")}}
			},
			func() map[string]any {
				m := asMeta(as.url(""))
				m["revocation_endpoint"] = "http://as.example/revoke"
				return m
			}, mcpsignin.ErrNotHTTPS),
		Entry("a token endpoint that is not an https URL",
			func() map[string]any {
				return map[string]any{"resource": serverURL, "authorization_servers": []string{as.url("")}}
			},
			func() map[string]any {
				m := asMeta(as.url(""))
				m["token_endpoint"] = "http://as.example/token"
				return m
			}, mcpsignin.ErrNotHTTPS),
	)
})
