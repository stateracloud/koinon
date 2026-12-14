// SPDX-License-Identifier: Apache-2.0

package koinongateway

// Helpers that run one koinon-gateway in this process against a State stream of this process. The
// normal suite (drain_test.go) and the load suite (load_test.go, model_load_test.go) share them.

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/gateway/podauth"
	"github.com/stateracloud/koinon/internal/gateway/stateserver"
	"github.com/stateracloud/koinon/internal/testing/racescale"
)

// loadConfig is the config of a replica of the load suite. The caps on tool calls in flight (#1359) are
// off, and the caps of the model path (#1836) are too high to reach: the suite measures the gateway, not the
// caps (the 2026-11 baseline had none). The actor JWT check is on, as in every koinon-gateway, but no call
// carries a JWT.
func loadConfig(stateURL, tokenFile string) config {
	return config{
		actorJWTIssuer: actorIssuer, actorJWTCAFile: suiteCA,
		listenAddr: freeAddr(), healthAddr: freeAddr(), stateURL: stateURL, stateTokenFile: tokenFile,
		podUID: fakePodUID, maxCallsPerOrg: -1, maxCalls: -1, modelMaxCalls: 1 << 20, modelMaxMiB: 1 << 20,
	}
}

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
	// run can return before the replica is ready, for example when a port that freeAddr picked is taken
	// again before run listens on it. The spec then fails at once with what run returned.
	var early error
	returned := false
	Eventually(func() bool {
		select {
		case early = <-ch:
			returned = true
			return true
		default:
		}
		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "http://"+cfg.healthAddr+"/readyz", nil)
		if err != nil {
			return false
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return false
		}
		_ = resp.Body.Close()
		return resp.StatusCode == http.StatusOK
	}, racescale.D(15*time.Second), 50*time.Millisecond).Should(BeTrue(), "the replica becomes ready")
	Expect(returned).To(BeFalse(), "run returned before the replica became ready: %v", early)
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
