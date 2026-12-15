// SPDX-License-Identifier: Apache-2.0

package fakeoauth_test

import (
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/catalog"
	"github.com/stateracloud/koinon/internal/mcpsignin"
	"github.com/stateracloud/koinon/internal/testing/fakeoauth"
)

// The fake meets the checks of Koinon's discovery (internal/mcpsignin), and acts as the stage A e2e needs it to
// (issue #1805): PKCE, refresh token rotation, insufficient_scope, a token for another resource, revocation.
var _ = Describe("the fake OAuth server", func() {
	var (
		fake   *fakeoauth.Server
		srv    *httptest.Server
		client *http.Client
		res    string
	)
	BeforeEach(func() {
		fake = fakeoauth.New("")
		mux := http.NewServeMux()
		fake.Mount(mux, "/oauth-mcp")
		mux.Handle("/oauth-mcp", fake.Protect("/oauth-mcp", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, "ok")
		})))
		srv = httptest.NewTLSServer(mux)
		DeferCleanup(srv.Close)
		client = srv.Client()
		client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		res = srv.URL + "/oauth-mcp"
	})
	discover := func(ctx SpecContext) mcpsignin.Discovery {
		GinkgoHelper()
		roots := x509.NewCertPool()
		roots.AddCert(srv.Certificate())
		u, _ := url.Parse(srv.URL)
		d, err := mcpsignin.NewDiscoverer(catalog.URLPolicy{AllowedHosts: []string{u.Host}}, &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}).
			DiscoverServer(ctx, res)
		Expect(err).NotTo(HaveOccurred())
		return d
	}
	form := func(path string, v url.Values) (int, map[string]any) {
		GinkgoHelper()
		resp, err := client.PostForm(srv.URL+path, v)
		Expect(err).NotTo(HaveOccurred())
		defer func() { _ = resp.Body.Close() }()
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return resp.StatusCode, out
	}
	// signIn registers a client, authorizes and redeems the code, as Koinon does. It returns the client ID and the
	// token answer.
	signIn := func(resource string) (string, map[string]any) {
		GinkgoHelper()
		resp, err := client.Post(srv.URL+"/as/register", "application/json", strings.NewReader(`{"redirect_uris":["https://koinon.example.test/oauth/callback"]}`))
		Expect(err).NotTo(HaveOccurred())
		var reg struct {
			ClientID string `json:"client_id"`
		}
		Expect(json.NewDecoder(resp.Body).Decode(&reg)).To(Succeed())
		_ = resp.Body.Close()
		verifier := "koinon_test_not-a-real-verifier-0123456789abcdefghijklmnop"
		sum := sha256.Sum256([]byte(verifier))
		q := url.Values{
			"response_type": {"code"}, "client_id": {reg.ClientID}, "redirect_uri": {"https://koinon.example.test/oauth/callback"},
			"state": {"s1"}, "code_challenge": {base64.RawURLEncoding.EncodeToString(sum[:])}, "code_challenge_method": {"S256"},
			"resource": {resource}, "scope": {fakeoauth.ReadScope},
		}
		resp, err = client.Get(srv.URL + "/as/authorize?" + q.Encode())
		Expect(err).NotTo(HaveOccurred())
		_ = resp.Body.Close()
		Expect(resp.StatusCode).To(Equal(http.StatusFound))
		back, err := url.Parse(resp.Header.Get("Location"))
		Expect(err).NotTo(HaveOccurred())
		Expect(back.Query().Get("iss")).To(Equal(srv.URL+"/as"), "RFC 9207: the issuer in the redirect")
		Expect(back.Query().Get("state")).To(Equal("s1"))
		redeem := url.Values{
			"grant_type": {"authorization_code"}, "code": {back.Query().Get("code")}, "client_id": {reg.ClientID},
			"redirect_uri": {"https://koinon.example.test/oauth/callback"}, "resource": {resource},
		}
		code, out := form("/as/token", url.Values{
			"grant_type": {"authorization_code"}, "code": {back.Query().Get("code")},
			"client_id": {reg.ClientID}, "redirect_uri": {"https://koinon.example.test/oauth/callback"}, "resource": {resource},
			"code_verifier": {"koinon_test_not-a-real-verifier-wrong"},
		})
		Expect(code).To(Equal(http.StatusBadRequest), "a wrong verifier is refused: PKCE")
		Expect(out["error"]).To(Equal("invalid_grant"))
		// The code was spent by the refused try: a new authorization gives a new one.
		resp, err = client.Get(srv.URL + "/as/authorize?" + q.Encode())
		Expect(err).NotTo(HaveOccurred())
		_ = resp.Body.Close()
		back, _ = url.Parse(resp.Header.Get("Location"))
		redeem.Set("code", back.Query().Get("code"))
		redeem.Set("code_verifier", verifier)
		code, out = form("/as/token", redeem)
		Expect(code).To(Equal(http.StatusOK))
		return reg.ClientID, out
	}
	call := func(access, body string) *http.Response {
		GinkgoHelper()
		req, _ := http.NewRequest(http.MethodPost, res, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+access)
		resp, err := client.Do(req)
		Expect(err).NotTo(HaveOccurred())
		_ = resp.Body.Close()
		return resp
	}

	It("passes the discovery of Koinon: the resource metadata, the issuer and the endpoints", func(ctx SpecContext) {
		d := discover(ctx)
		Expect(d.Issuer).To(Equal(srv.URL + "/as"))
		Expect(d.Resource).To(Equal(res))
		Expect(d.Scopes).To(ContainElement(fakeoauth.ReadScope))
	})

	It("gives a token for its resource, rotates the refresh token, asks for more scope, and refuses a token for another resource", func() {
		clientID, tok := signIn(res)
		access := tok["access_token"].(string)
		Expect(access).To(HavePrefix("koinon_test_not-a-real-access-"))
		Expect(call(access, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`).StatusCode).To(Equal(http.StatusOK))
		Expect(call("koinon_test_not-a-real-access-unknown", `{}`).StatusCode).To(Equal(http.StatusUnauthorized))

		By("the control ends every access token: the next call gets a 401")
		resp0, err := client.Post(srv.URL+fakeoauth.ControlPath, "application/json", strings.NewReader(`{"expireAccess":true}`))
		Expect(err).NotTo(HaveOccurred())
		_ = resp0.Body.Close()
		Expect(call(access, `{}`).StatusCode).To(Equal(http.StatusUnauthorized))
		clientID, tok = signIn(res)
		access = tok["access_token"].(string)

		By("a call of the write tool with a read token gets insufficient_scope")
		resp := call(access, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"write_item"}}`)
		Expect(resp.StatusCode).To(Equal(http.StatusForbidden))
		Expect(resp.Header.Get("WWW-Authenticate")).To(ContainSubstring(`error="insufficient_scope"`))

		By("a refresh rotates the refresh token: the old one is refused")
		old := tok["refresh_token"].(string)
		code, next := form("/as/token", url.Values{"grant_type": {"refresh_token"}, "refresh_token": {old}, "client_id": {clientID}, "resource": {res}})
		Expect(code).To(Equal(http.StatusOK))
		Expect(next["refresh_token"]).NotTo(Equal(old))
		code, _ = form("/as/token", url.Values{"grant_type": {"refresh_token"}, "refresh_token": {old}, "client_id": {clientID}})
		Expect(code).To(Equal(http.StatusBadRequest))

		By("a token for another resource is refused by the resource server")
		_, other := signIn(srv.URL + "/other-mcp")
		Expect(call(other["access_token"].(string), `{}`).StatusCode).To(Equal(http.StatusUnauthorized))

		By("a revoked token is refused")
		Expect(form("/as/revoke", url.Values{"token": {next["access_token"].(string)}})).To(Equal(http.StatusOK))
		Expect(call(next["access_token"].(string), `{}`).StatusCode).To(Equal(http.StatusUnauthorized))
	})
})
