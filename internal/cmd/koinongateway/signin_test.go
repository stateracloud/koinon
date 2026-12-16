// SPDX-License-Identifier: Apache-2.0

package koinongateway

import (
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/cli"
	"github.com/stateracloud/koinon/internal/gateway"
	"github.com/stateracloud/koinon/internal/gateway/signinroute"
	"github.com/stateracloud/koinon/internal/testing/racescale"
)

var _ = Describe("koinon-gateway's sign-in listener (issue #1798)", func() {
	const signInKey = "koinon_test_not-a-real-signin-key-00000000"
	var tokenFile, caFile, hashFile string
	BeforeEach(func() {
		tokenFile = filepath.Join(GinkgoT().TempDir(), "token")
		Expect(os.WriteFile(tokenFile, []byte(fakeStreamToken+"\n"), 0o600)).To(Succeed())
		caFile = writeSubstrateCA()
		hashFile = filepath.Join(GinkgoT().TempDir(), "token.sha256")
		Expect(os.WriteFile(hashFile, []byte(gateway.HashKey(signInKey)+"\n"), 0o600)).To(Succeed())
	})

	It("needs the hash file of its key, and a port of its own", func() {
		args := func(extra ...string) []string {
			return append([]string{
				"--state-url", stateURL, "--state-token-file", tokenFile, "--pod-uid", fakePodUID,
				"--actor-jwt-issuer", actorIssuer, "--actor-jwt-ca-file", caFile,
			}, extra...)
		}
		Expect(cli.Check(NewRootCommand(), args("--signin-addr", ":8082"), nil)).
			To(MatchError(ContainSubstring("--signin-addr needs --signin-key-hash-file")))
		Expect(cli.Check(NewRootCommand(), args("--signin-key-hash-file", hashFile), nil)).
			To(MatchError(ContainSubstring("--signin-key-hash-file needs --signin-addr")))
		Expect(cli.Check(NewRootCommand(), args("--signin-addr", ":8080", "--signin-key-hash-file", hashFile), nil)).
			To(MatchError(ContainSubstring("must differ")))
		Expect(cli.Check(NewRootCommand(), args("--signin-addr", "0.0.0.0:8080", "--signin-key-hash-file", hashFile), nil)).
			To(MatchError(ContainSubstring("must differ")), "one port, written two ways")
		Expect(cli.Check(NewRootCommand(), args("--signin-addr", "127.0.0.1:8090", "--egress-addr", ":8090", "--namespace", "koinon",
			"--signin-key-hash-file", hashFile), nil)).To(MatchError(ContainSubstring("must differ")))
		Expect(cli.Check(NewRootCommand(), args("--signin-addr", ":15021", "--signin-key-hash-file", hashFile), nil)).
			To(MatchError(ContainSubstring("must differ")), "the health listener")
		Expect(cli.Check(NewRootCommand(), args("--signin-addr", ":15020", "--signin-key-hash-file", hashFile), nil)).
			To(MatchError(ContainSubstring("must differ")), "the metrics listener")
		Expect(cli.Check(NewRootCommand(), args("--signin-addr", ":15020", "--metrics-addr", "", "--signin-key-hash-file", hashFile), nil)).
			To(Succeed(), "a listener that is off has no port")
		Expect(cli.Check(NewRootCommand(), args("--signin-addr", "8082", "--signin-key-hash-file", hashFile), nil)).
			To(MatchError(ContainSubstring("not a listen address")))
		Expect(cli.Check(NewRootCommand(), args("--signin-addr", ":8082", "--signin-key-hash-file", hashFile), nil)).To(Succeed())
		Expect(cli.Check(NewRootCommand(), args(), map[string]string{
			"KOINON_SIGNIN_ADDR": ":8082", "KOINON_SIGNIN_KEY_HASH_FILE": hashFile,
		})).To(Succeed())
	})

	It("takes a CA bundle for the calls to authorization servers, and refuses a file without a certificate (issue #1805)", func() {
		args := func(extra ...string) []string {
			return append([]string{
				"--state-url", stateURL, "--state-token-file", tokenFile, "--pod-uid", fakePodUID,
				"--actor-jwt-issuer", actorIssuer, "--actor-jwt-ca-file", caFile,
			}, extra...)
		}
		Expect(cli.Check(NewRootCommand(), args("--signin-ca-file", caFile), nil)).To(Succeed())
		notPEM := filepath.Join(GinkgoT().TempDir(), "not.pem")
		Expect(os.WriteFile(notPEM, []byte("koinon_test_not-a-certificate"), 0o600)).To(Succeed())
		Expect(cli.Check(NewRootCommand(), args("--signin-ca-file", notPEM), nil)).
			To(MatchError(ContainSubstring("--signin-ca-file")))
	})

	It("refuses to start with a file that does not hold the hash of the key", func(ctx SpecContext) {
		bad := filepath.Join(GinkgoT().TempDir(), "token.sha256")
		Expect(os.WriteFile(bad, []byte(signInKey), 0o600)).To(Succeed())
		cfg := config{
			mcpPath: true, stateURL: stateURL, stateTokenFile: tokenFile, listenAddr: "127.0.0.1:0", drain: time.Second,
			actorJWTIssuer: actorIssuer, actorJWTCAFile: caFile, signInAddr: "127.0.0.1:0", signInKeyHashFile: bad,
		}
		Expect(run(ctx, cfg)).To(MatchError(ContainSubstring("hash of the sign-in key")))
	}, SpecTimeout(20*time.Second))

	It("serves the sign-in calls on their own port behind the key, and answers 503 held while the install is held", func(specCtx SpecContext) {
		start := func(held bool) (string, string, func()) {
			cfg := config{
				listenAddr: anyPort, healthAddr: anyPort, signInAddr: anyPort, signInKeyHashFile: hashFile,
				mcpPath: true, stateURL: "http://" + unservedAddr(), stateTokenFile: tokenFile, podUID: fakePodUID,
				drain: time.Second, actorJWTIssuer: "https://" + unservedAddr(), actorJWTCAFile: caFile, restoreHold: held,
			}
			holdListeners(&cfg)
			ctx, term := context.WithCancel(context.Background())
			done := make(chan error, 1)
			go func() { done <- run(ctx, cfg) }()
			DeferCleanup(term)
			return cfg.signInAddr, cfg.listenAddr, func() {
				term()
				Eventually(done, racescale.D(10*time.Second)).Should(Receive(BeNil()))
			}
		}
		post := func(addr, key string) (int, string) {
			req, err := http.NewRequestWithContext(specCtx, http.MethodPost, "http://"+addr+signinroute.PathRedeem, strings.NewReader(`{}`))
			Expect(err).NotTo(HaveOccurred())
			if key != "" {
				req.Header.Set("Authorization", "Bearer "+key)
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				return 0, ""
			}
			defer func() { _ = resp.Body.Close() }()
			b, _ := io.ReadAll(resp.Body)
			return resp.StatusCode, string(b)
		}

		addr, mcp, stop := start(false)
		Eventually(func() int { c, _ := post(addr, ""); return c }, racescale.D(10*time.Second), 50*time.Millisecond).
			Should(Equal(http.StatusUnauthorized))
		code, _ := post(addr, signInKey)
		Expect(code).To(Equal(http.StatusNotImplemented), "the key passed the check; a pod without a database login and keys has no backend for the call")
		code, _ = post(mcp, signInKey)
		Expect(code).To(Equal(http.StatusNotFound), "the main listener does not serve the sign-in calls")
		stop()

		addr, _, stop = start(true)
		Eventually(func() int { c, _ := post(addr, signInKey); return c }, racescale.D(10*time.Second), 50*time.Millisecond).
			Should(Equal(http.StatusServiceUnavailable))
		_, out := post(addr, signInKey)
		Expect(out).To(ContainSubstring(`"reason":"held"`))
		code, _ = post(addr, "")
		Expect(code).To(Equal(http.StatusUnauthorized), "the key comes first, also while held")
		stop()
	}, SpecTimeout(60*time.Second))
})
