// SPDX-License-Identifier: Apache-2.0

package koinongateway

import (
	"context"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/cli"
	"github.com/stateracloud/koinon/internal/gateway/actortoken"
	"github.com/stateracloud/koinon/internal/gateway/egress"
	"github.com/stateracloud/koinon/internal/gateway/route"
	"github.com/stateracloud/koinon/internal/restorehold"
	"github.com/stateracloud/koinon/internal/testing/racescale"
)

const actorIssuer = "https://idp.ate-system.svc"

// writeSubstrateCA writes a CA bundle for the Substrate actor JWT issuer and returns its path. No server
// listens at the issuer: the checks that these specs make never need it.
func writeSubstrateCA() string {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	srv.Close()
	ca := filepath.Join(GinkgoT().TempDir(), "ca.pem")
	Expect(os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), 0o600)).To(Succeed())
	return ca
}

var _ = Describe("koinon-gateway's egress listener", func() {
	var tokenFile, caFile string
	BeforeEach(func() {
		tokenFile = filepath.Join(GinkgoT().TempDir(), "token")
		Expect(os.WriteFile(tokenFile, []byte(fakeStreamToken+"\n"), 0o600)).To(Succeed())
		caFile = writeSubstrateCA()
	})

	base := func(extra ...string) []string {
		return append([]string{"--state-url", stateURL, "--state-token-file", tokenFile}, extra...)
	}

	sub := func() []string { return []string{"--actor-jwt-issuer", actorIssuer, "--actor-jwt-ca-file", caFile} }

	It("needs the actor JWT issuer and its CA file, and the namespace with the egress listener (issue #1386)", func() {
		Expect(cli.Check(NewRootCommand(), base(sub()...), nil)).To(Succeed())
		full := append(sub(), "--egress-addr", ":8090", "--namespace", "koinon")
		Expect(cli.Check(NewRootCommand(), base(full...), nil)).To(Succeed())
		Expect(cli.Check(NewRootCommand(), base(full[:6]...), map[string]string{"POD_NAMESPACE": "koinon"})).To(Succeed())

		Expect(cli.Check(NewRootCommand(), base(), nil)).To(MatchError(ContainSubstring("--actor-jwt-issuer")))
		Expect(cli.Check(NewRootCommand(), base("--actor-jwt-issuer", actorIssuer), nil)).To(MatchError(ContainSubstring("--actor-jwt-ca-file")))
		Expect(cli.Check(NewRootCommand(), base("--actor-jwt-ca-file", caFile), nil)).To(MatchError(ContainSubstring("--actor-jwt-issuer")))
		Expect(cli.Check(NewRootCommand(), base(append(sub(), "--egress-addr", ":8090")...), nil)).To(MatchError(ContainSubstring("namespace")))
	})

	It("starts the actor JWT check without contacting the issuer, refuses on a bad config, and fails closed (issue #1386)", func(specCtx SpecContext) {
		// A reserved host: no request in this spec is allowed, so nothing dials it.
		routes := filepath.Join(GinkgoT().TempDir(), "routes.json")
		Expect(os.WriteFile(routes, []byte(`{"routes":[{"name":"reg","class":"registry","host":"registry.example.test","methods":["GET"],"pathPrefixes":["/"]}]}`), 0o600)).To(Succeed())
		cfg := config{
			mcpPath: true, stateURL: "http://" + freeAddr(), stateTokenFile: tokenFile, listenAddr: freeAddr(), healthAddr: freeAddr(), egressAddr: freeAddr(),
			drain: 5 * time.Second, podName: "koinon-gateway-0", namespace: "koinon", egressRoutesFile: routes,
			// No server listens at the issuer: the start must not need it.
			actorJWTIssuer: "https://" + freeAddr(),
			actorJWTCAFile: filepath.Join(GinkgoT().TempDir(), "missing.pem"),
		}
		Expect(run(specCtx, cfg)).To(MatchError(ContainSubstring("Substrate CA file")), "a missing CA file stops the start")
		notPEM := filepath.Join(GinkgoT().TempDir(), "ca.pem")
		Expect(os.WriteFile(notPEM, []byte("not a certificate\n"), 0o600)).To(Succeed())
		cfg.actorJWTCAFile = notPEM
		Expect(run(specCtx, cfg)).To(MatchError(ContainSubstring("no PEM certificate")))
		bad := cfg
		bad.actorJWTIssuer = "http://idp.ate-system.svc"
		Expect(run(specCtx, bad)).To(MatchError(ContainSubstring("https URL")))

		srv := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
		srv.Close()
		ca := filepath.Join(GinkgoT().TempDir(), "ca.pem")
		Expect(os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), 0o600)).To(Succeed())
		cfg.actorJWTCAFile = ca

		ctx, term := context.WithCancel(context.Background())
		DeferCleanup(term)
		done := make(chan error, 1)
		go func() { done <- run(ctx, cfg) }()
		get := func(tok string) (int, string) {
			req, err := http.NewRequestWithContext(specCtx, http.MethodGet, "http://"+cfg.egressAddr+"/egress/registry.example.test/x", nil)
			Expect(err).NotTo(HaveOccurred())
			if tok != "" {
				req.Header.Set(route.TokenHeader, tok)
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				return 0, ""
			}
			_ = resp.Body.Close()
			return resp.StatusCode, resp.Header.Get(egress.RefusalHeader)
		}
		Eventually(func() int { c, _ := get(""); return c }, racescale.D(10*time.Second), 50*time.Millisecond).
			Should(Equal(http.StatusUnauthorized))
		code, reason := get(actortoken.Placeholder)
		Expect([]any{code, reason}).To(Equal([]any{http.StatusUnauthorized, string(route.ReasonBadToken)}))
		// A well-formed token makes the verifier read the issuer's keys; the issuer is down, so it refuses.
		code, reason = get(unsignedLookingJWT())
		Expect([]any{code, reason}).To(Equal([]any{http.StatusServiceUnavailable, string(route.ReasonIdentityUnavailable)}))
		term()
		Eventually(done, racescale.D(10*time.Second)).Should(Receive(BeNil()))
	}, SpecTimeout(40*time.Second))

	It("refuses the MCP listener's address and a bad allowed host", func() {
		on := append(sub(), "--namespace", "koinon")
		Expect(cli.Check(NewRootCommand(), base(append(on, "--egress-addr", ":8080", "--listen-addr", ":8080")...), nil)).
			To(MatchError(ContainSubstring("must differ")))
		Expect(cli.Check(NewRootCommand(), base(append(on, "--egress-addr", ":8090", "--egress-allowed-hosts", "*.svc")...), nil)).
			To(MatchError(ContainSubstring("egress-allowed-hosts")))
	})

	It("refuses to start with a bad route file", func(ctx SpecContext) {
		bad := filepath.Join(GinkgoT().TempDir(), "routes.json")
		Expect(os.WriteFile(bad, []byte(`{"routes":[{"name":"a","class":"registry","org":"acme","host":"pypi.org","methods":["GET"],"pathPrefixes":["/"]}]}`), 0o600)).To(Succeed())
		cfg := config{
			mcpPath: true, stateURL: stateURL, stateTokenFile: tokenFile, listenAddr: "127.0.0.1:0", drain: time.Second,
			egressAddr: "127.0.0.1:0", actorJWTIssuer: actorIssuer, actorJWTCAFile: caFile, namespace: "koinon", egressRoutesFile: bad,
		}
		Expect(run(ctx, cfg)).To(MatchError(ContainSubstring("unknown field")))
	}, SpecTimeout(20*time.Second))

	It("adds the roots of --egress-ca-file to the system roots, and refuses a file without a certificate (#1086 part C2)", func(ctx SpecContext) {
		pool, err := egressRoots("")
		Expect(err).NotTo(HaveOccurred())
		Expect(pool).To(BeNil(), "the system roots")

		srv := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
		DeferCleanup(srv.Close)
		ca := filepath.Join(GinkgoT().TempDir(), "ca.pem")
		Expect(os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), 0o600)).To(Succeed())
		pool, err = egressRoots(ca)
		Expect(err).NotTo(HaveOccurred())
		_, err = srv.Certificate().Verify(x509.VerifyOptions{Roots: pool, DNSName: "example.com"})
		Expect(err).NotTo(HaveOccurred(), "the private root verifies its server")

		empty := filepath.Join(GinkgoT().TempDir(), "empty.pem")
		Expect(os.WriteFile(empty, []byte("not a certificate\n"), 0o600)).To(Succeed())
		_, err = egressRoots(empty)
		Expect(err).To(MatchError(ContainSubstring("no PEM certificate")))
		_, err = egressRoots(filepath.Join(GinkgoT().TempDir(), "missing.pem"))
		Expect(err).To(MatchError(ContainSubstring("--egress-ca-file")))

		cfg := config{
			mcpPath: true, stateURL: stateURL, stateTokenFile: tokenFile, listenAddr: "127.0.0.1:0", drain: time.Second,
			egressAddr: "127.0.0.1:0", actorJWTIssuer: actorIssuer, actorJWTCAFile: caFile, namespace: "koinon", egressCAFile: empty,
		}
		Expect(run(ctx, cfg)).To(MatchError(ContainSubstring("--egress-ca-file")), "a bad file stops the start")
	}, SpecTimeout(20*time.Second))

	It("serves the platform routes on their own listener, refuses a request with no token and drains on the signal", func(specCtx SpecContext) {
		routes := filepath.Join(GinkgoT().TempDir(), "routes.json")
		Expect(os.WriteFile(routes, []byte(`{"routes":[{"name":"npm","class":"registry","host":"registry.npmjs.org","methods":["GET"],"pathPrefixes":["/"]}]}`), 0o600)).To(Succeed())

		cfg := config{
			listenAddr: freeAddr(), healthAddr: freeAddr(), egressAddr: freeAddr(),
			mcpPath: true, stateURL: "http://" + freeAddr(), stateTokenFile: tokenFile, podName: "koinon-gateway-0",
			drain: 5 * time.Second, shutdownDelay: time.Second,
			actorJWTIssuer: "https://" + freeAddr(), actorJWTCAFile: caFile, egressRoutesFile: routes, namespace: "koinon",
		}
		ctx, term := context.WithCancel(context.Background())
		DeferCleanup(term)
		done := make(chan error, 1)
		go func() { done <- run(ctx, cfg) }()

		get := func(path, tok string) (int, string) {
			req, err := http.NewRequestWithContext(specCtx, http.MethodGet, "http://"+cfg.egressAddr+path, nil)
			Expect(err).NotTo(HaveOccurred())
			if tok != "" {
				req.Header.Set(route.TokenHeader, tok)
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				return 0, ""
			}
			_ = resp.Body.Close()
			return resp.StatusCode, resp.Header.Get(egress.RefusalHeader)
		}
		Eventually(func() int { c, _ := get("/egress/registry.npmjs.org/left-pad", ""); return c }, racescale.D(10*time.Second), 50*time.Millisecond).
			Should(Equal(http.StatusUnauthorized))
		code, reason := get("/egress/registry.npmjs.org/left-pad", "")
		Expect(reason).To(Equal(string(route.ReasonNoToken)))
		Expect(code).To(Equal(http.StatusUnauthorized))
		// The MCP listener does not serve the egress path.
		resp, err := http.Get("http://" + cfg.listenAddr + "/egress/registry.npmjs.org/left-pad")
		if err == nil {
			_ = resp.Body.Close()
			Expect(resp.Header.Get(egress.RefusalHeader)).To(BeEmpty())
		}

		// The spec never sends an allowed request: that would dial the real registry. The listener
		// still serves during the shutdown delay. After the drain it is closed. (The package egress
		// specs prove the draining refusal and the routes with a valid token.)
		term()
		Consistently(func() string { _, r := get("/egress/registry.npmjs.org/left-pad", ""); return r }, 200*time.Millisecond, 20*time.Millisecond).
			Should(Equal(string(route.ReasonNoToken)))
		Eventually(done, racescale.D(10*time.Second)).Should(Receive(BeNil()))
		code, _ = get("/egress/registry.npmjs.org/left-pad", "")
		Expect(code).To(Equal(0), "the listener is closed after the drain")
	}, SpecTimeout(40*time.Second))

	// ADR 0107: a held gateway is ready but deny-all, on the egress listener too (issue #1390). The
	// hold is read at start, so the release is a start without --restore-hold.
	It("refuses every egress request while held, also with --egress-routes-file, and serves again after the release", func(specCtx SpecContext) {
		// A reserved host: a regression that serves while held fails to dial and never reaches the internet.
		routes := filepath.Join(GinkgoT().TempDir(), "routes.json")
		Expect(os.WriteFile(routes, []byte(`{"routes":[{"name":"reg","class":"registry","host":"registry.example.test","methods":["GET"],"pathPrefixes":["/"]}]}`), 0o600)).To(Succeed())
		// A well-formed token: the check of the held gateway must come before it.
		token := unsignedLookingJWT()

		start := func(held bool, routesFile string) (string, func()) {
			cfg := config{
				listenAddr: freeAddr(), healthAddr: freeAddr(), egressAddr: freeAddr(),
				mcpPath: true, stateURL: "http://" + freeAddr(), stateTokenFile: tokenFile, podName: "koinon-gateway-0",
				drain: time.Second, actorJWTIssuer: "https://" + freeAddr(), actorJWTCAFile: caFile, egressRoutesFile: routesFile,
				namespace: "koinon", restoreHold: held,
			}
			ctx, term := context.WithCancel(context.Background())
			done := make(chan error, 1)
			go func() { done <- run(ctx, cfg) }()
			stop := func() {
				term()
				Eventually(done, racescale.D(10*time.Second)).Should(Receive(BeNil()))
			}
			DeferCleanup(term)
			return cfg.egressAddr, stop
		}
		get := func(addr, path, tok string) (int, string, string) {
			req, err := http.NewRequestWithContext(specCtx, http.MethodGet, "http://"+addr+path, nil)
			Expect(err).NotTo(HaveOccurred())
			if tok != "" {
				req.Header.Set(route.TokenHeader, tok)
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				return 0, "", ""
			}
			defer func() { _ = resp.Body.Close() }()
			b, _ := io.ReadAll(resp.Body)
			return resp.StatusCode, resp.Header.Get(egress.RefusalHeader), string(b)
		}
		allowed := "/egress/registry.example.test/left-pad"

		for _, routesFile := range []string{routes, ""} {
			By("held, routes file " + strconv.Quote(routesFile))
			addr, stop := start(true, routesFile)
			Eventually(func() int { c, _, _ := get(addr, allowed, token); return c }, racescale.D(10*time.Second), 50*time.Millisecond).
				Should(Equal(http.StatusServiceUnavailable))
			// The request that a platform route allows, one with no token and one with no route: all held.
			for _, c := range []struct{ path, tok string }{{allowed, token}, {allowed, ""}, {"/egress/evil.example.test/x", token}} {
				code, reason, body := get(addr, c.path, c.tok)
				Expect(code).To(Equal(http.StatusServiceUnavailable), c.path)
				Expect(reason).To(Equal(string(egress.ReasonHeld)), c.path)
				Expect(body).To(ContainSubstring(restorehold.Message), c.path)
			}
			stop()
		}

		By("released: the same config without --restore-hold serves the routes again")
		addr, stop := start(false, routes)
		// The gate answers with its own reasons, so the request passed the hold.
		Eventually(func() string { _, r, _ := get(addr, allowed, ""); return r }, racescale.D(10*time.Second), 50*time.Millisecond).
			Should(Equal(string(route.ReasonNoToken)))
		stop()
	}, SpecTimeout(60*time.Second))
})

// unsignedLookingJWT is a compact ES256 JWS with a kid and a zero signature: well formed, so the
// Substrate verifier reads the issuer's keys before it can refuse it. It verifies under no key.
func unsignedLookingJWT() string {
	enc := base64.RawURLEncoding
	header := enc.EncodeToString([]byte(`{"alg":"ES256","kid":"koinon-test-kid","typ":"JWT"}`))
	payload := enc.EncodeToString([]byte(`{"sub":"actor/koinon-test/koinon-test"}`))
	return header + "." + payload + "." + enc.EncodeToString(make([]byte, 64))
}
