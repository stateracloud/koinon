// SPDX-License-Identifier: Apache-2.0

package koinongateway

// Helpers that run one koinon-gateway in this process against a State stream of this process. The
// normal suite (drain_test.go) and the load suite (load_test.go, model_load_test.go) share them. The spec at
// the end checks that run serves on the listeners a spec holds.

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"syscall"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/gateway"
	"github.com/stateracloud/koinon/internal/gateway/podauth"
	"github.com/stateracloud/koinon/internal/gateway/staterev"
	"github.com/stateracloud/koinon/internal/gateway/stateserver"
	"github.com/stateracloud/koinon/internal/testing/racescale"
)

// loadConfig is the config of a replica of the load suite. The caps on tool calls in flight (#1359) are
// off: the suite measures the gateway, not the cap (the 2026-11 baseline had none). The actor JWT check is
// on, as in every koinon-gateway, but no call carries a JWT. Its listeners are held (holdListeners).
func loadConfig(stateURL, tokenFile string) config {
	cfg := config{
		actorJWTIssuer: actorIssuer, actorJWTCAFile: suiteCA,
		listenAddr: anyPort, healthAddr: anyPort, stateURL: stateURL, stateTokenFile: tokenFile,
		podUID: fakePodUID, maxCallsPerOrg: -1, maxCalls: -1,
	}
	holdListeners(&cfg)
	return cfg
}

// anyPort marks a listener address for holdListeners: a free port of the loopback.
const anyPort = "127.0.0.1:0"

// holdListeners binds anyPort for each listener address of cfg that is anyPort. It hands the open listener to
// run (cfg.held) and sets the address to the port it got. A spec that runs run must start every listener this
// way: no other process can take a held port before run serves on it. A port that a spec picks and frees first
// can be taken, and then run fails at once with "address already in use". The cleanup closes a listener that
// run never took. A listener that run took is closed already, and a second Close does nothing.
func holdListeners(cfg *config) {
	for _, l := range []struct {
		addr *string
		ln   *net.Listener
	}{
		{&cfg.listenAddr, &cfg.held.main},
		{&cfg.healthAddr, &cfg.held.health},
		{&cfg.metricsAddr, &cfg.held.metrics},
		{&cfg.egressAddr, &cfg.held.egress},
		{&cfg.signInAddr, &cfg.held.signIn},
	} {
		if *l.addr != anyPort {
			continue
		}
		ln, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", anyPort)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { _ = ln.Close() })
		*l.ln, *l.addr = ln, ln.Addr().String()
	}
}

var _ = Describe("koinon-gateway on held listeners", func() {
	It("serves each listener on the one the spec holds, so no other process can take its port first", func(ctx SpecContext) {
		u := staterev.Snapshot(gateway.State{})
		u.Revision = 1
		hashFile := filepath.Join(GinkgoT().TempDir(), "token.sha256")
		Expect(os.WriteFile(hashFile, []byte(gateway.HashKey("koinon_test_not-a-real-signin-key-00000000")+"\n"), 0o600)).To(Succeed())
		cfg := loadConfig(stateAPI(&memStore{cur: u}, nil).URL, writeToken())
		cfg.mcpPath, cfg.drain, cfg.namespace, cfg.signInKeyHashFile = true, time.Second, "koinon", hashFile
		cfg.metricsAddr, cfg.egressAddr, cfg.signInAddr = anyPort, anyPort, anyPort
		holdListeners(&cfg)
		held := map[string]net.Listener{
			"main": cfg.held.main, "health": cfg.held.health, "metrics": cfg.held.metrics,
			"egress": cfg.held.egress, "sign-in": cfg.held.signIn,
		}
		term, done := startReplica(cfg)

		for name, ln := range held {
			_, err := (&net.ListenConfig{}).Listen(ctx, "tcp", ln.Addr().String())
			Expect(err).To(MatchError(syscall.EADDRINUSE), "%s: no other process can bind the port while run serves", name)
			conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", ln.Addr().String())
			Expect(err).NotTo(HaveOccurred(), "%s: run serves on the held listener", name)
			_ = conn.Close()
		}
		resp, err := http.Get("http://" + cfg.metricsAddr + "/metrics")
		Expect(err).NotTo(HaveOccurred())
		_ = resp.Body.Close()
		Expect(resp.StatusCode).To(Equal(http.StatusOK), "the metrics listener answers on the held port")

		term()
		Eventually(done, racescale.D(10*time.Second)).Should(Receive(BeNil()))
		_, err = (&net.Dialer{}).DialContext(ctx, "tcp", cfg.listenAddr)
		Expect(err).To(MatchError(syscall.ECONNREFUSED), "run closed the main listener it was handed")
	}, SpecTimeout(time.Minute))
})

// startReplica runs one koinon-gateway (run, as main calls it) until the spec ends and waits until it is
// ready. term is SIGTERM; done gets what run returns.
func startReplica(cfg config) (term func(), done <-chan error) {
	ctx, cancel := context.WithCancel(context.Background())
	ch := make(chan error, 1)
	fin := make(chan struct{})
	go func() { ch <- run(ctx, cfg); close(fin) }()
	DeferCleanup(func() {
		cancel()
		Eventually(fin, racescale.D(60*time.Second)).Should(BeClosed(), "the replica stops before the next spec")
	})
	// A replica that cannot start returns at once: stop with its error, not on the timeout. The client timeout
	// covers a listener that is open but not served.
	client := &http.Client{Timeout: time.Second}
	Eventually(func() bool {
		select {
		case err := <-ch:
			if err == nil {
				err = errors.New("run returned nil")
			}
			StopTrying("the replica stopped before it was ready").Wrap(err).Now()
		default:
		}
		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "http://"+cfg.healthAddr+"/readyz", nil)
		if err != nil {
			return false
		}
		resp, err := client.Do(req)
		if err != nil {
			return false
		}
		_ = resp.Body.Close()
		return resp.StatusCode == http.StatusOK
	}, racescale.D(15*time.Second), 50*time.Millisecond).Should(BeTrue(), "the replica becomes ready")
	return cancel, ch
}

// stateAPI serves the State stream of store, as koinon-api does after its TokenReview (the caller is the
// pod fakePodUID), and hands the other paths (the usage export) to rest.
func stateAPI(store *memStore, rest http.Handler) *httptest.Server {
	auth := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "Bearer "+fakeStreamToken {
				http.Error(w, "no", http.StatusUnauthorized)
				return
			}
			next.ServeHTTP(w, r.WithContext(podauth.WithIdentity(r.Context(), podauth.Identity{PodUID: fakePodUID})))
		})
	}
	ss, err := stateserver.New(stateserver.Config{Store: store, Auth: auth, PollInterval: 50 * time.Millisecond})
	Expect(err).NotTo(HaveOccurred())
	srvCtx, stopSrv := context.WithCancel(context.Background())
	DeferCleanup(stopSrv)
	go ss.Run(srvCtx)
	api := httptest.NewServer(ss.Mount()(rest))
	DeferCleanup(api.Close)
	return api
}

// writeToken writes the State stream token file of a replica.
func writeToken() string {
	f := filepath.Join(GinkgoT().TempDir(), "token")
	Expect(os.WriteFile(f, []byte(fakeStreamToken+"\n"), 0o600)).To(Succeed())
	return f
}
