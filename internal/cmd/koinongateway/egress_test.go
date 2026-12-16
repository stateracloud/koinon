// SPDX-License-Identifier: Apache-2.0

package koinongateway

import (
	"context"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/cli"
	"github.com/stateracloud/koinon/internal/gateway"
	"github.com/stateracloud/koinon/internal/gateway/actortoken"
	"github.com/stateracloud/koinon/internal/gateway/egress"
	"github.com/stateracloud/koinon/internal/gateway/proberoute"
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
		return append([]string{"--state-url", stateURL, "--state-token-file", tokenFile, "--pod-uid", fakePodUID}, extra...)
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
			mcpPath: true, stateURL: "http://" + unservedAddr(), stateTokenFile: tokenFile, listenAddr: anyPort, healthAddr: anyPort, egressAddr: anyPort,
			drain: 5 * time.Second, podUID: fakePodUID, namespace: "koinon", egressRoutesFile: routes,
			// No server listens at the issuer: the start must not need it.
			actorJWTIssuer: "https://" + unservedAddr(),
			actorJWTCAFile: filepath.Join(GinkgoT().TempDir(), "missing.pem"),
		}
		holdListeners(&cfg)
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
			listenAddr: anyPort, healthAddr: anyPort, egressAddr: anyPort,
			mcpPath: true, stateURL: "http://" + unservedAddr(), stateTokenFile: tokenFile, podUID: fakePodUID,
			drain: 5 * time.Second, shutdownDelay: time.Second,
			actorJWTIssuer: "https://" + unservedAddr(), actorJWTCAFile: caFile, egressRoutesFile: routes, namespace: "koinon",
		}
		holdListeners(&cfg)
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
				listenAddr: anyPort, healthAddr: anyPort, egressAddr: anyPort,
				mcpPath: true, stateURL: "http://" + unservedAddr(), stateTokenFile: tokenFile, podUID: fakePodUID,
				drain: time.Second, actorJWTIssuer: "https://" + unservedAddr(), actorJWTCAFile: caFile, egressRoutesFile: routesFile,
				namespace: "koinon", restoreHold: held,
			}
			holdListeners(&cfg)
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

var _ = Describe("koinon-gateway's egress probe route (issue #1787)", func() {
	const probeKey = "koinon_test_not-a-real-probe-key-0000000000"
	var tokenFile, caFile, hashFile string
	BeforeEach(func() {
		tokenFile = filepath.Join(GinkgoT().TempDir(), "token")
		Expect(os.WriteFile(tokenFile, []byte(fakeStreamToken+"\n"), 0o600)).To(Succeed())
		caFile = writeSubstrateCA()
		hashFile = filepath.Join(GinkgoT().TempDir(), "token.sha256")
		Expect(os.WriteFile(hashFile, []byte(gateway.HashKey(probeKey)+"\n"), 0o600)).To(Succeed())
	})

	It("needs the egress listener", func() {
		args := []string{
			"--state-url", stateURL, "--state-token-file", tokenFile, "--pod-uid", fakePodUID,
			"--actor-jwt-issuer", actorIssuer, "--actor-jwt-ca-file", caFile, "--egress-probe-key-hash-file", hashFile,
		}
		Expect(cli.Check(NewRootCommand(), args, nil)).To(MatchError(ContainSubstring("needs --egress-addr")))
		Expect(cli.Check(NewRootCommand(), append(args, "--egress-addr", ":8090", "--namespace", "koinon"), nil)).To(Succeed())
	})

	It("refuses to start with a file that does not hold the hash of the key", func(ctx SpecContext) {
		bad := filepath.Join(GinkgoT().TempDir(), "token.sha256")
		Expect(os.WriteFile(bad, []byte(probeKey), 0o600)).To(Succeed())
		cfg := config{
			mcpPath: true, stateURL: stateURL, stateTokenFile: tokenFile, listenAddr: "127.0.0.1:0", drain: time.Second,
			egressAddr: "127.0.0.1:0", actorJWTIssuer: actorIssuer, actorJWTCAFile: caFile, namespace: "koinon", egressProbeKeyHashFile: bad,
		}
		Expect(run(ctx, cfg)).To(MatchError(ContainSubstring("hash of the egress probe key")))
	}, SpecTimeout(20*time.Second))

	It("serves the route on the main listener behind the key, and answers 503 held while the install is held", func(specCtx SpecContext) {
		// gw is one gateway started by start: addr is its main listener, and done receives once,
		// when run returns.
		type gw struct {
			addr string
			done chan error
		}
		start := func(held bool) (gw, func()) {
			cfg := config{
				listenAddr: anyPort, healthAddr: anyPort, egressAddr: anyPort,
				mcpPath: true, stateURL: "http://" + unservedAddr(), stateTokenFile: tokenFile, podUID: fakePodUID,
				drain: time.Second, actorJWTIssuer: "https://" + unservedAddr(), actorJWTCAFile: caFile, namespace: "koinon",
				restoreHold: held, egressProbeKeyHashFile: hashFile,
			}
			holdListeners(&cfg)
			ctx, term := context.WithCancel(context.Background())
			g := gw{addr: cfg.listenAddr, done: make(chan error, 1)}
			go func() { g.done <- run(ctx, cfg) }()
			DeferCleanup(term)
			return g, func() {
				term()
				Eventually(g.done, racescale.D(10*time.Second)).Should(Receive(BeNil()))
			}
		}
		// exited returns the error of run when run returned before the spec stopped it, and nil
		// while it runs: a request to a gateway that is gone gets no answer, and the spec must say why.
		exited := func(g gw) error {
			select {
			case err := <-g.done:
				if err == nil {
					err = errors.New("run returned nil")
				}
				return fmt.Errorf("the gateway stopped before the spec stopped it: %w", err)
			default:
				return nil
			}
		}
		// post returns the transport error too: a request with no HTTP answer fails with it.
		post := func(g gw, key, body string) (int, string, error) {
			req, err := http.NewRequestWithContext(specCtx, http.MethodPost, "http://"+g.addr+proberoute.Path, strings.NewReader(body))
			Expect(err).NotTo(HaveOccurred())
			if key != "" {
				req.Header.Set("Authorization", "Bearer "+key)
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				return 0, "", err
			}
			defer func() { _ = resp.Body.Close() }()
			b, err := io.ReadAll(resp.Body)
			return resp.StatusCode, string(b), err
		}
		// answers waits until a POST gets the status want; a failure names the last transport error.
		answers := func(g gw, key, body string, want int) {
			Eventually(func(o Gomega) {
				if err := exited(g); err != nil {
					StopTrying(err.Error()).Now()
				}
				code, _, err := post(g, key, body)
				o.Expect(err).NotTo(HaveOccurred(), "POST to %s", g.addr)
				o.Expect(code).To(Equal(want))
			}, racescale.D(10*time.Second), 50*time.Millisecond).Should(Succeed())
		}
		// once is one POST that must get an HTTP answer.
		once := func(g gw, key, body string) (int, string) {
			Expect(exited(g)).To(Succeed())
			code, out, err := post(g, key, body)
			Expect(err).NotTo(HaveOccurred(), "POST to %s", g.addr)
			return code, out
		}
		// A reserved host: no spec here dials it.
		body := `{"host":"git.example.test"}`

		g, stop := start(false)
		answers(g, "", body, http.StatusUnauthorized)
		code, _ := once(g, probeKey, `{"host":"*.example.test"}`)
		Expect(code).To(Equal(http.StatusBadRequest), "the key passed and the host rule refused the pattern")
		stop()

		g, stop = start(true)
		answers(g, probeKey, body, http.StatusServiceUnavailable)
		_, out := once(g, probeKey, body)
		Expect(out).To(ContainSubstring(`"reason":"held"`))
		code, _ = once(g, "", body)
		Expect(code).To(Equal(http.StatusUnauthorized), "the key comes first, also while held")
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
