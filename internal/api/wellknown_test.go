// SPDX-License-Identifier: Apache-2.0

package api_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/api"
	"github.com/stateracloud/koinon/internal/auth"
	"github.com/stateracloud/koinon/internal/jws"
	"github.com/stateracloud/koinon/internal/passport"
	"github.com/stateracloud/koinon/internal/passport/passporttest"
	"github.com/stateracloud/koinon/internal/testing/racescale"
)

// The issuer's documents (ADR 0073, amendment of 2026-12-10, P3.4 and P3.5; issue #1844): a receiver finds the
// issuer and its keys without a session.
var _ = Describe("the passport issuer documents", func() {
	var (
		keys *passporttest.Keys
		jwk  jws.JWK
	)
	// serve builds the API handler as koinon-api does, with the auth service, and serves it. conns, when given,
	// records the state of each connection.
	serve := func(ctx context.Context, publicURL string, conns ...*connStates) *httptest.Server {
		GinkgoHelper()
		authSvc, err := auth.New(newPool(ctx), auth.Config{})
		Expect(err).NotTo(HaveOccurred())
		h, err := api.NewHandler(api.Options{Auth: authSvc, Mounts: []func(*http.ServeMux){api.MountPassportIssuer(passport.IssuerOf(publicURL), keys)}})
		Expect(err).NotTo(HaveOccurred())
		srv := httptest.NewUnstartedServer(h)
		if len(conns) > 0 {
			srv.Config.ConnState = conns[0].record
		}
		srv.Start()
		DeferCleanup(srv.Close)
		return srv
	}
	// fetch sends a request for the JWK set in the background. Its result is the status code, or the error of
	// a request that got no answer.
	fetch := func(ctx context.Context, srv *httptest.Server) <-chan fetched {
		out := make(chan fetched, 1)
		go func() {
			defer GinkgoRecover()
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/.well-known/jwks.json", nil)
			Expect(err).NotTo(HaveOccurred())
			res, err := srv.Client().Do(req)
			if err != nil {
				out <- fetched{Err: err}
				return
			}
			_, _ = io.Copy(io.Discard, res.Body)
			_ = res.Body.Close()
			out <- fetched{Code: res.StatusCode}
		}()
		return out
	}
	// get fetches path with no cookie and no token, and decodes a JSON body into out.
	get := func(ctx context.Context, srv *httptest.Server, path string, out any) *http.Response {
		GinkgoHelper()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+path, nil)
		Expect(err).NotTo(HaveOccurred())
		res, err := srv.Client().Do(req)
		Expect(err).NotTo(HaveOccurred())
		defer func() { _ = res.Body.Close() }()
		body, err := io.ReadAll(res.Body)
		Expect(err).NotTo(HaveOccurred())
		if out != nil && res.StatusCode == http.StatusOK {
			Expect(json.Unmarshal(body, out)).To(Succeed(), string(body))
		}
		return res
	}
	BeforeEach(func() {
		k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		Expect(err).NotTo(HaveOccurred())
		jwk, err = jws.PublicJWKOf(&k.PublicKey)
		Expect(err).NotTo(HaveOccurred())
		keys = passporttest.NewKeys(jwk)
	})

	It("serves the discovery document without a session, with the origin of the public URL as the issuer", func(ctx SpecContext) {
		srv := serve(ctx, "https://koinon.example.com/some/path/")
		var doc map[string]any
		res := get(ctx, srv, "/.well-known/openid-configuration", &doc)
		Expect(res.StatusCode).To(Equal(http.StatusOK))
		Expect(res.Header.Get("Content-Type")).To(Equal("application/json"))
		Expect(res.Header.Get("Cache-Control")).To(Equal("public, max-age=300"))
		Expect(doc).To(Equal(map[string]any{
			"issuer":                                "https://koinon.example.com",
			"jwks_uri":                              "https://koinon.example.com/.well-known/jwks.json",
			"response_types_supported":              []any{"id_token"},
			"subject_types_supported":               []any{"public", "pairwise"},
			"id_token_signing_alg_values_supported": []any{"ES256"},
		}))
	})

	It("serves the JWK set without a session, with public keys only", func(ctx SpecContext) {
		srv := serve(ctx, "https://koinon.example.com")
		var set struct {
			Keys []map[string]any `json:"keys"`
		}
		res := get(ctx, srv, "/.well-known/jwks.json", &set)
		Expect(res.StatusCode).To(Equal(http.StatusOK))
		Expect(res.Header.Get("Content-Type")).To(Equal("application/jwk-set+json"))
		Expect(res.Header.Get("Cache-Control")).To(Equal("public, max-age=300"))
		Expect(set.Keys).To(HaveLen(1))
		Expect(set.Keys[0]).To(Equal(map[string]any{
			"kty": "EC", "crv": "P-256", "x": jwk.X, "y": jwk.Y, "kid": jwk.Kid, "alg": "ES256", "use": "sig",
		}))
		for _, k := range set.Keys {
			Expect(k).NotTo(HaveKey("d"), "no key has a private member")
		}
	})

	It("serves an empty set before the first key, and refuses to guess when the keys do not read", func(ctx SpecContext) {
		keys.Set()
		srv := serve(ctx, "https://koinon.example.com")
		var set map[string]any
		Expect(get(ctx, srv, "/.well-known/jwks.json", &set).StatusCode).To(Equal(http.StatusOK))
		Expect(set).To(Equal(map[string]any{"keys": []any{}}))

		keys.Fail(errors.New("koinon_test_database_down"))
		srv = serve(ctx, "https://koinon.example.com")
		res := get(ctx, srv, "/.well-known/jwks.json", nil)
		Expect(res.StatusCode).To(Equal(http.StatusServiceUnavailable))
		Expect(res.Header.Get("Cache-Control")).To(Equal("no-store"))
	})

	It("reads the keys at most once in a short time, so the public path does not load the database", func(ctx SpecContext) {
		srv := serve(ctx, "https://koinon.example.com")
		for range 5 {
			Expect(get(ctx, srv, "/.well-known/jwks.json", nil).StatusCode).To(Equal(http.StatusOK))
		}
		Expect(keys.Reads()).To(Equal(1))
	})

	It("shares one read among the requests that wait for it, and keeps a failed read for a short time", func(ctx SpecContext) {
		srv := serve(ctx, "https://koinon.example.com")
		keys.Fail(errors.New("koinon_test_database_down"))
		keys.Block()
		const n = 5
		codes := make(chan int, n)
		for range n {
			go func() {
				defer GinkgoRecover()
				codes <- get(ctx, srv, "/.well-known/jwks.json", nil).StatusCode
			}()
		}
		Eventually(keys.Waiting).Should(Equal(1))
		Consistently(keys.Reads, "200ms").Should(Equal(1), "the other requests wait for the same read")
		keys.Unblock()
		for range n {
			Eventually(codes).Should(Receive(Equal(http.StatusServiceUnavailable)))
		}
		Expect(keys.Reads()).To(Equal(1))

		keys.Fail(nil)
		Expect(get(ctx, srv, "/.well-known/jwks.json", nil).StatusCode).To(Equal(http.StatusServiceUnavailable),
			"a failed read is kept for a short time")
		Expect(keys.Reads()).To(Equal(1))
		Eventually(func() int { return get(ctx, srv, "/.well-known/jwks.json", nil).StatusCode }).
			WithTimeout(racescale.D(3 * time.Second)).WithPolling(100 * time.Millisecond).Should(Equal(http.StatusOK))
		Expect(keys.Reads()).To(Equal(2))
	})

	It("lets a waiting request leave when its client leaves, and the read goes on", func(ctx SpecContext) {
		conns := &connStates{}
		srv := serve(ctx, "https://koinon.example.com", conns)
		keys.Block()
		first := fetch(ctx, srv)
		Eventually(keys.Waiting).WithTimeout(racescale.D(5 * time.Second)).Should(Equal(1))
		leaveCtx, leave := context.WithCancel(ctx)
		defer leave()
		waiter := fetch(leaveCtx, srv)
		Eventually(conns.active).WithTimeout(racescale.D(5*time.Second)).Should(Equal(2), "the waiter is in the handler")

		leave()
		Eventually(waiter).WithTimeout(racescale.D(5 * time.Second)).Should(Receive(HaveField("Err", MatchError(context.Canceled))))
		Eventually(conns.closed).WithTimeout(racescale.D(5*time.Second)).Should(Equal(1),
			"the handler of the waiter returns while the read still runs")
		Expect(keys.Waiting()).To(Equal(1), "the read goes on")

		keys.Unblock()
		Eventually(first).WithTimeout(racescale.D(5 * time.Second)).Should(Receive(Equal(fetched{Code: http.StatusOK})))
		Expect(keys.Reads()).To(Equal(1))
	})

	It("gives the others the result of a read whose first client left", func(ctx SpecContext) {
		conns := &connStates{}
		srv := serve(ctx, "https://koinon.example.com", conns)
		keys.Block()
		leaveCtx, leave := context.WithCancel(ctx)
		defer leave()
		first := fetch(leaveCtx, srv)
		Eventually(keys.Waiting).WithTimeout(racescale.D(5 * time.Second)).Should(Equal(1))
		const n = 3
		waiters := make([]<-chan fetched, n)
		for i := range waiters {
			waiters[i] = fetch(ctx, srv)
		}
		Eventually(conns.active).WithTimeout(racescale.D(5 * time.Second)).Should(Equal(n + 1))

		leave()
		Eventually(first).WithTimeout(racescale.D(5 * time.Second)).Should(Receive(HaveField("Err", MatchError(context.Canceled))))
		Consistently(keys.Waiting, "200ms").Should(Equal(1), "the read does not stop with the first client")
		keys.Unblock()
		for _, w := range waiters {
			Eventually(w).WithTimeout(racescale.D(5 * time.Second)).Should(Receive(Equal(fetched{Code: http.StatusOK})))
		}
		Expect(keys.Reads()).To(Equal(1))
	})

	It("releases the waiting requests with a failure when the read panics", func(ctx SpecContext) {
		conns := &connStates{}
		srv := serve(ctx, "https://koinon.example.com", conns)
		keys.Block()
		keys.Panic(true)
		first := fetch(ctx, srv)
		Eventually(keys.Waiting).WithTimeout(racescale.D(5 * time.Second)).Should(Equal(1))
		const n = 3
		waiters := make([]<-chan fetched, n)
		for i := range waiters {
			waiters[i] = fetch(ctx, srv)
		}
		Eventually(conns.active).WithTimeout(racescale.D(5 * time.Second)).Should(Equal(n + 1))

		keys.Unblock()
		Eventually(first).WithTimeout(racescale.D(5*time.Second)).Should(Receive(HaveField("Err", HaveOccurred())),
			"the server drops the request whose read panicked")
		for _, w := range waiters {
			Eventually(w).WithTimeout(racescale.D(5 * time.Second)).Should(Receive(Equal(fetched{Code: http.StatusServiceUnavailable})))
		}
		Expect(keys.Reads()).To(Equal(1))

		keys.Panic(false)
		Eventually(func() int { return get(ctx, srv, "/.well-known/jwks.json", nil).StatusCode }).
			WithTimeout(racescale.D(3*time.Second)).WithPolling(100*time.Millisecond).Should(Equal(http.StatusOK),
			"a later read serves again")
	})

	It("serves koinon-api's in-cluster URL as the issuer of an install with no public URL (ADR 0073 amendment 2026-12-14, D6)", func(ctx SpecContext) {
		srv := serve(ctx, "http://koinon-api.koinon.svc:8080")
		var doc map[string]any
		Expect(get(ctx, srv, "/.well-known/openid-configuration", &doc).StatusCode).To(Equal(http.StatusOK))
		Expect(doc).To(HaveKeyWithValue("issuer", "http://koinon-api.koinon.svc:8080"))
		Expect(doc).To(HaveKeyWithValue("jwks_uri", "http://koinon-api.koinon.svc:8080/.well-known/jwks.json"))
	})

	It("answers 404 for an issuer that is not an origin", func(ctx SpecContext) {
		authSvc, err := auth.New(newPool(ctx), auth.Config{})
		Expect(err).NotTo(HaveOccurred())
		h, err := api.NewHandler(api.Options{Auth: authSvc, Mounts: []func(*http.ServeMux){api.MountPassportIssuer("https://koinon.example.com/path", keys)}})
		Expect(err).NotTo(HaveOccurred())
		srv := httptest.NewServer(h)
		DeferCleanup(srv.Close)
		Expect(get(ctx, srv, "/.well-known/openid-configuration", nil).StatusCode).To(Equal(http.StatusNotFound))
	})

	It("answers 404 without a public URL, and never the web UI", func(ctx SpecContext) {
		srv := serve(ctx, "")
		for _, p := range []string{"/.well-known/openid-configuration", "/.well-known/jwks.json"} {
			Expect(get(ctx, srv, p, nil).StatusCode).To(Equal(http.StatusNotFound), p)
		}
		Expect(keys.Reads()).To(BeZero())
	})
})

// fetched is the result of one request: its status code, or the error of a request that got no answer.
type fetched struct {
	Code int
	Err  error
}

// connStates records the state of each connection of a test server, so a spec sees which requests the server
// still handles.
type connStates struct {
	mu     sync.Mutex
	states map[net.Conn]http.ConnState
}

func (c *connStates) record(conn net.Conn, state http.ConnState) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.states == nil {
		c.states = map[net.Conn]http.ConnState{}
	}
	c.states[conn] = state
}

func (c *connStates) count(state http.ConnState) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, s := range c.states {
		if s == state {
			n++
		}
	}
	return n
}

// active is the number of connections with a request in a handler.
func (c *connStates) active() int { return c.count(http.StateActive) }

// closed is the number of connections that the server closed.
func (c *connStates) closed() int { return c.count(http.StateClosed) }

// The JWK set of the client assertions of private_key_jwt (ADR 0096, amendment of 2026-12-14 for #1806, item 3): an
// authorization server reads it without a session, at a path apart from the passport keys.
var _ = Describe("the JWK set of the client assertions", func() {
	const path = "/oauth/client-jwks.json"
	var (
		keys *passporttest.Keys
		jwk  jws.JWK
	)
	BeforeEach(func() {
		k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		Expect(err).NotTo(HaveOccurred())
		jwk, err = jws.PublicJWKOf(&k.PublicKey)
		Expect(err).NotTo(HaveOccurred())
		keys = passporttest.NewKeys(jwk)
	})
	get := func(ctx context.Context, enabled bool, p string) (*http.Response, []byte) {
		GinkgoHelper()
		authSvc, err := auth.New(newPool(ctx), auth.Config{})
		Expect(err).NotTo(HaveOccurred())
		h, err := api.NewHandler(api.Options{Auth: authSvc, Mounts: []func(*http.ServeMux){api.MountJWKS(path, enabled, keys)}})
		Expect(err).NotTo(HaveOccurred())
		srv := httptest.NewServer(h)
		DeferCleanup(srv.Close)
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+p, nil)
		Expect(err).NotTo(HaveOccurred())
		res, err := srv.Client().Do(req)
		Expect(err).NotTo(HaveOccurred())
		defer func() { _ = res.Body.Close() }()
		body, err := io.ReadAll(res.Body)
		Expect(err).NotTo(HaveOccurred())
		return res, body
	}

	It("serves the keys of its source without a session", func(ctx SpecContext) {
		res, body := get(ctx, true, path)
		Expect(res.StatusCode).To(Equal(http.StatusOK))
		Expect(res.Header.Get("Content-Type")).To(Equal("application/jwk-set+json"))
		Expect(res.Header.Get("Cache-Control")).To(Equal("public, max-age=300"))
		var set struct {
			Keys []map[string]any `json:"keys"`
		}
		Expect(json.Unmarshal(body, &set)).To(Succeed())
		Expect(set.Keys).To(ConsistOf(HaveKeyWithValue("kid", jwk.Kid)))
	})

	It("answers 404 when the install has no https public URL, and reads no key", func(ctx SpecContext) {
		res, _ := get(ctx, false, path)
		Expect(res.StatusCode).To(Equal(http.StatusNotFound))
		Expect(keys.Reads()).To(BeZero())
	})
})
