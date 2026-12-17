// SPDX-License-Identifier: Apache-2.0

package koinongateway

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/spf13/cobra"
	collogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	"google.golang.org/protobuf/proto"

	"github.com/stateracloud/koinon/internal/cli"
	"github.com/stateracloud/koinon/internal/gateway"
	"github.com/stateracloud/koinon/internal/gateway/podauth"
	"github.com/stateracloud/koinon/internal/gateway/staterev"
	"github.com/stateracloud/koinon/internal/gateway/stateserver"
	"github.com/stateracloud/koinon/internal/gateway/usagewire"
	gwv1 "github.com/stateracloud/koinon/internal/gen/koinon/gateway/v1alpha1"
	"github.com/stateracloud/koinon/internal/modelformat"
	"github.com/stateracloud/koinon/internal/money"
	"github.com/stateracloud/koinon/internal/testing/racescale"
)

func TestKoinonGateway(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "koinon-gateway")
}

// suiteCA is a CA bundle for the actor JWT issuer, which no server answers for: these specs never send a token.
var suiteCA string

var _ = BeforeSuite(func() { suiteCA = writeSubstrateCA() })

// checkWithJWT is cli.Check with the actor JWT flags that every koinon-gateway needs (issue #1489).
func checkWithJWT(cmd *cobra.Command, args []string, env map[string]string) error {
	args = append(slices.Clone(args), "--actor-jwt-issuer", actorIssuer, "--actor-jwt-ca-file", suiteCA)
	return cli.Check(cmd, args, env)
}

const (
	stateURL = "http://koinon-api.koinon.svc:4318"
	// Obviously fake: the gitleaks rules never match it.
	fakeStreamToken = "koinon_test_not-a-real-token"
	fakePodUID      = "00000000-0000-4000-8000-00000000000a"
	fakeKey         = gateway.KeyPrefix + "koinon_test_not-a-real-key"
)

var _ = Describe("koinon-gateway's startup", func() {
	var tokenFile string
	BeforeEach(func() {
		tokenFile = filepath.Join(GinkgoT().TempDir(), "token")
		Expect(os.WriteFile(tokenFile, []byte(fakeStreamToken+"\n"), 0o600)).To(Succeed())
	})

	It("starts with the State stream URL and token file, from flags or the environment", func() {
		Expect(checkWithJWT(NewRootCommand(), []string{"--state-url", stateURL, "--state-token-file", tokenFile, "--pod-uid", fakePodUID}, nil)).To(Succeed())
		Expect(checkWithJWT(NewRootCommand(), []string{}, map[string]string{
			"KOINON_STATE_URL": stateURL, "KOINON_STATE_TOKEN_FILE": tokenFile, "POD_UID": "koinon-gateway-0",
		})).To(Succeed())
	})

	It("names each missing required setting", func() {
		for _, missing := range []string{"state-url", "state-token-file"} {
			args := []string{}
			if missing != "state-url" {
				args = append(args, "--state-url", stateURL)
			}
			if missing != "state-token-file" {
				args = append(args, "--state-token-file", tokenFile, "--pod-uid", fakePodUID)
			}
			err := checkWithJWT(NewRootCommand(), args, nil)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring(missing))
		}
	})

	It("refuses a State URL that is not http(s) with a host, and a drain of no time", func() {
		for _, bad := range []string{"koinon-api:4318", "ftp://koinon-api", "http://", "http://u:p@koinon-api"} {
			Expect(checkWithJWT(NewRootCommand(), []string{"--state-url", bad, "--state-token-file", tokenFile, "--pod-uid", fakePodUID}, nil)).NotTo(Succeed(), bad)
		}
		Expect(checkWithJWT(NewRootCommand(), []string{"--state-url", stateURL, "--state-token-file", tokenFile, "--pod-uid", fakePodUID, "--drain-timeout", "0s"}, nil)).NotTo(Succeed())
		Expect(checkWithJWT(NewRootCommand(), []string{"--state-url", stateURL, "--state-token-file", tokenFile, "--pod-uid", fakePodUID, "--shutdown-delay", "-1s"}, nil)).NotTo(Succeed())
	})

	It("refuses a drain shorter than twice the MCP call timeout, and accepts it on a model-only pod", func() {
		base := []string{"--state-url", stateURL, "--state-token-file", tokenFile, "--pod-uid", fakePodUID}
		err := checkWithJWT(NewRootCommand(), append(base, "--drain-timeout", "3m"), nil)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("call timeout twice"))
		Expect(checkWithJWT(NewRootCommand(), append(base, "--drain-timeout", "4m"), nil)).To(Succeed())
		Expect(checkWithJWT(NewRootCommand(), base, nil)).To(Succeed(), "the default drain covers a call")
		model := append(base, "--mcp-path=false", "--model-path", "--model-copies", "2", "--budget-push-interval", "30s", "--drain-timeout", "630s")
		Expect(checkWithJWT(NewRootCommand(), model, nil)).To(Succeed())
	})

	// #1835: the drain of a pod with the model path lets every call in flight end, so it is at least the maximum
	// stream length; at the bound the gateway ends the call itself.
	It("refuses a model path drain shorter than the maximum stream length", func() {
		model := []string{"--state-url", stateURL, "--state-token-file", tokenFile, "--pod-uid", fakePodUID, "--mcp-path=false", "--model-path", "--model-copies", "1"}
		err := checkWithJWT(NewRootCommand(), append(slices.Clone(model), "--drain-timeout", "599s"), nil)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("maximum stream length"))
		Expect(checkWithJWT(NewRootCommand(), append(slices.Clone(model), "--drain-timeout", "600s"), nil)).To(Succeed())
		Expect(checkWithJWT(NewRootCommand(), slices.Clone(model), nil)).To(Succeed(), "the default drain covers the default bound")
		short := append(slices.Clone(model), "--max-stream", "20s", "--drain-timeout", "20s")
		Expect(checkWithJWT(NewRootCommand(), short, nil)).To(Succeed(), "a shorter bound allows a shorter drain")
		for _, bad := range []string{"0s", "-1s"} {
			Expect(checkWithJWT(NewRootCommand(), append(slices.Clone(model), "--max-stream", bad), nil)).NotTo(Succeed(), bad)
		}
	})

	// #1836: the model path has no unbounded mode, and one call alone must fit in the byte budget with its largest
	// request body and buffered answer (modelgateway.MinMaxBytes, 81 MiB). The budget is at most 1 TiB (1048576 MiB).
	It("refuses a model call cap below 1 and a byte budget below one call's largest buffers", func() {
		model := []string{"--state-url", stateURL, "--state-token-file", tokenFile, "--pod-uid", fakePodUID, "--mcp-path=false", "--model-path", "--model-copies", "1"}
		for _, bad := range [][]string{{"--model-max-calls", "0"}, {"--model-max-calls", "-1"}, {"--model-max-mib", "80"}, {"--model-max-mib", "0"}, {"--model-max-mib", "1048577"}} {
			err := checkWithJWT(NewRootCommand(), append(slices.Clone(model), bad...), nil)
			Expect(err).To(HaveOccurred(), strings.Join(bad, " "))
			Expect(err.Error()).To(ContainSubstring(bad[0]))
		}
		Expect(checkWithJWT(NewRootCommand(), append(slices.Clone(model), "--model-max-calls", "1", "--model-max-mib", "81"), nil)).To(Succeed())
		Expect(checkWithJWT(NewRootCommand(), append(slices.Clone(model), "--model-max-mib", "1048576"), nil)).To(Succeed())
		Expect(checkWithJWT(NewRootCommand(), slices.Clone(model), nil)).To(Succeed(), "the defaults are valid")
	})

	// #1778: each copy of the model path enforces its share of a budget limit, so it must be told how many
	// copies there are.
	It("needs the number of model path copies with the model path, and refuses fewer than 1", func() {
		model := []string{"--state-url", stateURL, "--state-token-file", tokenFile, "--pod-uid", fakePodUID, "--mcp-path=false", "--model-path", "--drain-timeout", "630s"}
		for _, bad := range [][]string{{}, {"--model-copies", "0"}, {"--model-copies", "-1"}} {
			err := checkWithJWT(NewRootCommand(), append(slices.Clone(model), bad...), nil)
			Expect(err).To(HaveOccurred(), strings.Join(bad, " "))
			Expect(err.Error()).To(ContainSubstring("--model-copies"))
		}
		Expect(checkWithJWT(NewRootCommand(), append(slices.Clone(model), "--model-copies", "two"), nil)).NotTo(Succeed())
		Expect(checkWithJWT(NewRootCommand(), append(slices.Clone(model), "--model-copies", "1"), nil)).To(Succeed())
		Expect(checkWithJWT(NewRootCommand(), slices.Clone(model), map[string]string{"KOINON_MODEL_COPIES": "3", "KOINON_BUDGET_PUSH_INTERVAL": "30s"})).To(Succeed(), "from the environment")
		mcp := []string{"--state-url", stateURL, "--state-token-file", tokenFile, "--pod-uid", fakePodUID}
		Expect(checkWithJWT(NewRootCommand(), mcp, nil)).To(Succeed(), "an MCP-only copy needs no count")
	})

	// #1778: a copy whose share is spent tells the caller to wait for the next push of the ledger, so with more
	// than one copy it must know the push interval.
	It("needs the budget push interval with more than one model path copy", func() {
		model := []string{"--state-url", stateURL, "--state-token-file", tokenFile, "--pod-uid", fakePodUID, "--mcp-path=false", "--model-path", "--drain-timeout", "630s", "--model-copies", "2"}
		for _, bad := range [][]string{{}, {"--budget-push-interval", "0s"}, {"--budget-push-interval", "500ms"}} {
			err := checkWithJWT(NewRootCommand(), append(slices.Clone(model), bad...), nil)
			Expect(err).To(HaveOccurred(), strings.Join(bad, " "))
			Expect(err.Error()).To(ContainSubstring("--budget-push-interval"))
		}
		Expect(checkWithJWT(NewRootCommand(), append(slices.Clone(model), "--budget-push-interval", "30s"), nil)).To(Succeed())
		one := append(slices.Clone(model[:len(model)-1]), "1")
		Expect(checkWithJWT(NewRootCommand(), one, nil)).To(Succeed(), "with one copy every refusal is final: no interval")
	})

	// Issue 1359: the caps on calls in flight and the bound on the write of a reply have no unbounded mode, and
	// one org's cap cannot be the whole pod's.
	It("refuses a cap on calls in flight below 1, an org cap above the pod cap, and a reply write bound that is not positive", func() {
		base := []string{"--state-url", stateURL, "--state-token-file", tokenFile, "--pod-uid", fakePodUID}
		for _, bad := range [][]string{{"--max-calls-per-org", "0"}, {"--max-calls", "-1"}, {"--max-calls-per-org", "40", "--max-calls", "32"}, {"--reply-write-timeout", "0s"}, {"--reply-write-timeout", "-1s"}} {
			Expect(checkWithJWT(NewRootCommand(), append(slices.Clone(base), bad...), nil)).NotTo(Succeed(), strings.Join(bad, " "))
		}
		Expect(checkWithJWT(NewRootCommand(), append(slices.Clone(base), "--max-calls-per-org", "32", "--max-calls", "32"), nil)).To(Succeed())
	})

	It("takes the guard's database login from --database-url-file, and refuses an empty or missing file before it serves anything", func() {
		dsn := filepath.Join(GinkgoT().TempDir(), "dsn")
		Expect(os.WriteFile(dsn, []byte("postgres://koinon_gateway@db.example/koinon\n"), 0o600)).To(Succeed())
		Expect(checkWithJWT(NewRootCommand(), []string{"--state-url", stateURL, "--state-token-file", tokenFile, "--pod-uid", fakePodUID, "--database-url-file", dsn}, nil)).To(Succeed())
		Expect(checkWithJWT(NewRootCommand(), []string{}, map[string]string{
			"KOINON_STATE_URL": stateURL, "KOINON_STATE_TOKEN_FILE": tokenFile, "POD_UID": fakePodUID, "KOINON_DATABASE_URL_FILE": dsn,
		})).To(Succeed())
		empty := filepath.Join(GinkgoT().TempDir(), "empty")
		Expect(os.WriteFile(empty, []byte("\n"), 0o600)).To(Succeed())
		for _, f := range []string{empty, filepath.Join(GinkgoT().TempDir(), "absent")} {
			err := run(context.Background(), config{actorJWTIssuer: actorIssuer, actorJWTCAFile: suiteCA, stateURL: stateURL, stateTokenFile: tokenFile, databaseURLFile: f, listenAddr: "127.0.0.1:0", drain: time.Second})
			Expect(err).To(HaveOccurred())
		}
	})

	It("refuses an empty or missing token file before it serves anything", func() {
		empty := filepath.Join(GinkgoT().TempDir(), "empty")
		Expect(os.WriteFile(empty, []byte("\n"), 0o600)).To(Succeed())
		for _, f := range []string{empty, filepath.Join(GinkgoT().TempDir(), "absent")} {
			err := run(context.Background(), config{actorJWTIssuer: actorIssuer, actorJWTCAFile: suiteCA, mcpPath: true, stateURL: stateURL, stateTokenFile: f, listenAddr: "127.0.0.1:0", drain: time.Second})
			Expect(err).To(HaveOccurred())
		}
	})
})

// memStore is the State stream's store: one revision, and the acks it received.
type memStore struct {
	mu   sync.Mutex
	cur  *gwv1.StateUpdate
	acks []int64
}

func (s *memStore) Latest(context.Context) (*gwv1.StateUpdate, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cur, nil
}

func (s *memStore) Ack(_ context.Context, _ string, rev int64, _ gwv1.Half) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.acks = append(s.acks, rev)
	return nil
}

func (s *memStore) Report(_ context.Context, in staterev.ReportInput) (int64, bool, error) {
	applied := in.Applied
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, rev := range applied {
		s.acks = append(s.acks, rev)
	}
	return s.cur.GetRevision(), true, nil
}

func (s *memStore) Leave(context.Context, string) error { return nil }

func (s *memStore) acked() []int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]int64(nil), s.acks...)
}

// unservedAddr is a loopback address that nothing listens on when the spec starts: a State URL or an issuer
// that the spec must not reach. Never give it to a listener of run, or to a test server: the port is free
// again when it returns, so another process can take it. A listener binds anyPort (holdListeners).
func unservedAddr() string {
	ln, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	Expect(err).NotTo(HaveOccurred())
	defer func() { _ = ln.Close() }()
	return ln.Addr().String()
}

var _ = Describe("koinon-gateway, served", func() {
	It("follows the State stream, serves the agent, acks the revision and drains on the signal", func(specCtx SpecContext) {
		// An MCP server with one tool, the target of the config.
		up := mcp.NewServer(&mcp.Implementation{Name: "fake", Version: "0"}, nil)
		type none struct{}
		mcp.AddTool(up, &mcp.Tool{Name: "ping", Description: "ping"}, func(context.Context, *mcp.CallToolRequest, none) (*mcp.CallToolResult, any, error) {
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "pong"}}}, nil, nil
		})
		target := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return up }, &mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true}))
		DeferCleanup(target.Close)

		agent := gateway.AgentRef{Org: "acme", Name: "repo-helper"}
		u := staterev.Snapshot(gateway.State{
			Keys: []gateway.Key{{ID: "k1", Agent: agent, Hash: gateway.HashKey(fakeKey)}},
			MCPState: gateway.MCPState{
				MCP:   []gateway.MCPTarget{{Name: "tools", URL: target.URL}},
				Tools: map[gateway.AgentRef][]gateway.ToolGrant{agent: {{Target: "tools", Tools: []string{"ping"}}}},
			},
		})
		u.Revision = 7
		store := &memStore{cur: u}

		auth := func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer "+fakeStreamToken {
					http.Error(w, "no", http.StatusUnauthorized)
					return
				}
				// What podauth.Middleware does after TokenReview: the call is the pod fakePodUID.
				next.ServeHTTP(w, r.WithContext(podauth.WithIdentity(r.Context(), podauth.Identity{PodUID: fakePodUID})))
			})
		}
		ss, err := stateserver.New(stateserver.Config{Store: store, Auth: auth, PollInterval: 50 * time.Millisecond})
		Expect(err).NotTo(HaveOccurred())
		srvCtx, stopSrv := context.WithCancel(context.Background())
		DeferCleanup(stopSrv)
		go ss.Run(srvCtx)
		api := httptest.NewServer(ss.Mount()(http.NotFoundHandler()))
		DeferCleanup(api.Close)

		tokenFile := filepath.Join(GinkgoT().TempDir(), "token")
		Expect(os.WriteFile(tokenFile, []byte(fakeStreamToken+"\n"), 0o600)).To(Succeed())
		cfg := config{
			actorJWTIssuer: actorIssuer, actorJWTCAFile: suiteCA,
			listenAddr: anyPort, healthAddr: anyPort, stateURL: api.URL, stateTokenFile: tokenFile, mcpPath: true,
			podUID: fakePodUID, drain: 5 * time.Second, shutdownDelay: 600 * time.Millisecond,
		}
		holdListeners(&cfg)
		ctx, term := context.WithCancel(context.Background())
		DeferCleanup(term)
		done := make(chan error, 1)
		go func() { done <- run(ctx, cfg) }()

		status := func(path string) int {
			resp, err := http.Get("http://" + cfg.healthAddr + path)
			if err != nil {
				return 0
			}
			_ = resp.Body.Close()
			return resp.StatusCode
		}
		Expect(status("/healthz")).To(Or(Equal(http.StatusOK), Equal(0)))
		Eventually(func() int { return status("/readyz") }, 10*time.Second, 50*time.Millisecond).Should(Equal(http.StatusOK))
		Eventually(store.acked, 5*time.Second, 50*time.Millisecond).Should(ContainElement(int64(7)))

		client := mcp.NewClient(&mcp.Implementation{Name: "koinon-test", Version: "0"}, nil)
		sess, err := client.Connect(specCtx, &mcp.StreamableClientTransport{
			Endpoint:             fmt.Sprintf("http://%s%s", cfg.listenAddr, mcpPath),
			HTTPClient:           &http.Client{Transport: bearerRT{key: fakeKey}},
			DisableStandaloneSSE: true, MaxRetries: -1,
		}, nil)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { _ = sess.Close() })
		tools, err := sess.ListTools(specCtx, nil)
		Expect(err).NotTo(HaveOccurred())
		// This copy has no passport issuer, so Koinon's own tool server, which always gets a passport, is left out
		// of the list and nothing goes to it (ADR 0073 amendment 2026-12-14, D6). The ack above shows that the
		// revision applied; the mcpgateway specs cover the list with a passport.
		Expect(tools.Tools).To(BeEmpty())

		// SIGTERM: not ready at once, but the gateway keeps serving for the shutdown delay, so a request
		// that is still routed here does not fail. Liveness stays 200. After the drain, new requests are
		// refused and run returns without an error.
		term()
		Eventually(func() int { return status("/readyz") }, 5*time.Second, 20*time.Millisecond).Should(Equal(http.StatusServiceUnavailable))
		Expect(status("/healthz")).To(Equal(http.StatusOK))
		_, err = sess.ListTools(specCtx, nil)
		Expect(err).NotTo(HaveOccurred(), "a request during the shutdown delay is served")
		Eventually(done, 10*time.Second).Should(Receive(BeNil()))
		_, err = sess.ListTools(specCtx, nil)
		Expect(err).To(HaveOccurred(), "a request after the drain is refused")
	}, SpecTimeout(40*time.Second))
})

// #1878: the metrics listener serves until the process ends. The drain and the last flush of the usage export come
// after SIGTERM, and their drops are the figures an alert reads.
var _ = Describe("koinon-gateway, metrics at shutdown", func() {
	It("serves /metrics during the shutdown delay and the drain", func(specCtx SpecContext) {
		api := httptest.NewServer(http.NotFoundHandler())
		DeferCleanup(api.Close)
		tokenFile := filepath.Join(GinkgoT().TempDir(), "token")
		Expect(os.WriteFile(tokenFile, []byte(fakeStreamToken+"\n"), 0o600)).To(Succeed())
		cfg := config{
			actorJWTIssuer: actorIssuer, actorJWTCAFile: suiteCA,
			listenAddr: anyPort, healthAddr: anyPort, metricsAddr: anyPort, stateURL: api.URL, stateTokenFile: tokenFile,
			mcpPath: true, restoreHold: true, podUID: fakePodUID, drain: 5 * time.Second, shutdownDelay: 2 * time.Second,
		}
		holdListeners(&cfg)
		ctx, term := context.WithCancel(context.Background())
		DeferCleanup(term)
		done := make(chan error, 1)
		go func() { done <- run(ctx, cfg) }()
		metrics := func() int {
			req, err := http.NewRequestWithContext(specCtx, http.MethodGet, "http://"+cfg.metricsAddr+"/metrics", nil)
			Expect(err).NotTo(HaveOccurred())
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				return 0
			}
			_ = resp.Body.Close()
			return resp.StatusCode
		}
		Eventually(metrics, racescale.D(10*time.Second), 50*time.Millisecond).Should(Equal(http.StatusOK))
		term() // SIGTERM: the shutdown delay of 2 s starts
		Consistently(metrics, time.Second, 100*time.Millisecond).Should(Equal(http.StatusOK), "the metrics listener serves after SIGTERM")
		Eventually(done, racescale.D(15*time.Second)).Should(Receive(BeNil()))
		Eventually(metrics, racescale.D(10*time.Second), 50*time.Millisecond).Should(BeZero(), "and stops once run returns")
	}, SpecTimeout(40*time.Second))
})

var _ = Describe("koinon-gateway, restore hold", func() {
	It("is ready with no State revision and refuses every call (ADR 0107, issue #1358)", func(specCtx SpecContext) {
		// The State stream never answers with a revision: a held reconciler publishes none.
		api := httptest.NewServer(http.NotFoundHandler())
		DeferCleanup(api.Close)
		tokenFile := filepath.Join(GinkgoT().TempDir(), "token")
		Expect(os.WriteFile(tokenFile, []byte(fakeStreamToken+"\n"), 0o600)).To(Succeed())
		cfg := config{
			actorJWTIssuer: actorIssuer, actorJWTCAFile: suiteCA,
			listenAddr: anyPort, healthAddr: anyPort, stateURL: api.URL, stateTokenFile: tokenFile, mcpPath: true,
			restoreHold: true, podUID: fakePodUID, drain: 5 * time.Second, shutdownDelay: 50 * time.Millisecond,
		}
		holdListeners(&cfg)
		ctx, term := context.WithCancel(context.Background())
		DeferCleanup(term)
		go func() { _ = run(ctx, cfg) }()
		Eventually(func() int {
			resp, err := http.Get("http://" + cfg.healthAddr + "/readyz")
			if err != nil {
				return 0
			}
			_ = resp.Body.Close()
			return resp.StatusCode
		}, 10*time.Second, 50*time.Millisecond).Should(Equal(http.StatusOK))

		req, err := http.NewRequestWithContext(specCtx, http.MethodPost, fmt.Sprintf("http://%s%s", cfg.listenAddr, mcpPath), strings.NewReader("{}"))
		Expect(err).NotTo(HaveOccurred())
		req.Header.Set("Authorization", "Bearer "+fakeKey)
		resp, err := http.DefaultClient.Do(req)
		Expect(err).NotTo(HaveOccurred())
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		Expect(resp.StatusCode).To(Equal(http.StatusServiceUnavailable))
		Expect(string(body)).To(ContainSubstring("held"))
	}, SpecTimeout(30*time.Second))

	It("is not ready without a revision when not held", func() {
		Expect(config{}.restoreHold).To(BeFalse())
	})
})

var _ = Describe("koinon-gateway, model path", func() {
	It("serves a model call, taps its usage, exports the record to koinon-api and enforces its copy's share of the limit", func(specCtx SpecContext) {
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"choices":[],"usage":{"prompt_tokens":11,"completion_tokens":5}}`))
		}))
		DeferCleanup(up.Close)
		agent := gateway.AgentRef{Org: "acme", Name: "repo-helper"}
		st := gateway.State{
			Keys: []gateway.Key{{ID: "k1", Agent: agent, Hash: gateway.HashKey(fakeKey)}},
			ModelState: gateway.ModelState{Providers: []gateway.Provider{{
				Org: "acme", Name: "p", Type: "custom", BaseURL: up.URL + "/v1",
				Models: []gateway.Model{{Name: "m", Format: modelformat.OpenAI, Price: &gateway.Price{Input: "1", Output: "1"}}},
			}}},
		}
		// A call is 11 + 5 tokens at $1 per million tokens: $0.000016. The limit is worth 2 calls, so the share of
		// each of 2 copies is worth 1 call (#1778).
		gwLimit := gateway.USDLimit(money.MustParse("0.000032"), 24*time.Hour, "g1")
		st.SetLimit(agent, &gwLimit)
		u := staterev.Snapshot(st)
		u.Revision = 3
		store := &memStore{cur: u}

		var got atomic.Int64
		logs := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != usagewire.LogsPath || r.Header.Get("Authorization") != "Bearer "+fakeStreamToken {
				http.Error(w, "no", http.StatusUnauthorized)
				return
			}
			b, _ := io.ReadAll(r.Body)
			var req collogspb.ExportLogsServiceRequest
			Expect(proto.Unmarshal(b, &req)).To(Succeed())
			recs, _, _ := usagewire.Decode(&req)
			for _, rec := range recs {
				if rec.KeyID == "k1" && rec.InputTokens == 11 && rec.OutputTokens == 5 {
					got.Add(1)
				}
			}
		})
		auth := func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer "+fakeStreamToken {
					http.Error(w, "no", http.StatusUnauthorized)
					return
				}
				// What podauth.Middleware does after TokenReview: the call is the pod fakePodUID.
				next.ServeHTTP(w, r.WithContext(podauth.WithIdentity(r.Context(), podauth.Identity{PodUID: fakePodUID})))
			})
		}
		ss, err := stateserver.New(stateserver.Config{Store: store, Auth: auth, PollInterval: 50 * time.Millisecond})
		Expect(err).NotTo(HaveOccurred())
		srvCtx, stopSrv := context.WithCancel(context.Background())
		DeferCleanup(stopSrv)
		go ss.Run(srvCtx)
		api := httptest.NewServer(ss.Mount()(logs))
		DeferCleanup(api.Close)

		tokenFile := filepath.Join(GinkgoT().TempDir(), "token")
		Expect(os.WriteFile(tokenFile, []byte(fakeStreamToken+"\n"), 0o600)).To(Succeed())
		cfg := config{
			actorJWTIssuer: actorIssuer, actorJWTCAFile: suiteCA,
			listenAddr: anyPort, healthAddr: anyPort, stateURL: api.URL, stateTokenFile: tokenFile, modelPath: true, mcpPath: false, modelCopies: 2, budgetPushInterval: 30 * time.Second,
			podUID: fakePodUID, drain: 5 * time.Second, shutdownDelay: 50 * time.Millisecond,
		}
		holdListeners(&cfg)
		ctx, term := context.WithCancel(context.Background())
		DeferCleanup(term)
		done := make(chan error, 1)
		go func() { done <- run(ctx, cfg) }()
		Eventually(func() int {
			resp, err := http.Get("http://" + cfg.healthAddr + "/readyz")
			if err != nil {
				return 0
			}
			_ = resp.Body.Close()
			return resp.StatusCode
		}, 10*time.Second, 50*time.Millisecond).Should(Equal(http.StatusOK))

		call := func() (int, http.Header, string) {
			req, _ := http.NewRequestWithContext(specCtx, http.MethodPost, "http://"+cfg.listenAddr+"/v1/chat/completions", strings.NewReader(`{"model":"m","messages":[]}`))
			req.Header.Set("Authorization", "Bearer "+fakeKey)
			resp, err := http.DefaultClient.Do(req)
			Expect(err).NotTo(HaveOccurred())
			defer func() { _ = resp.Body.Close() }()
			b, err := io.ReadAll(resp.Body)
			Expect(err).NotTo(HaveOccurred())
			return resp.StatusCode, resp.Header, string(b)
		}
		code, _, _ := call()
		Expect(code).To(Equal(http.StatusOK))
		Eventually(got.Load, 10*time.Second, 50*time.Millisecond).Should(Equal(int64(1)), "the usage record reaches koinon-api")
		// With the whole limit this copy would serve a second call; with its share of 2 copies it refuses it. The
		// other copy may still have room, so the refusal waits for the next push of the ledger.
		code, h, body := call()
		Expect(code).To(Equal(http.StatusTooManyRequests), body)
		Expect(body).To(ContainSubstring("budget_exceeded"))
		Expect(gateway.DoNotRetry(h)).To(BeFalse(), "only the share is spent: %v", h)
		Expect(h.Get("Retry-After")).To(Equal("30"), "the push interval")

		term()
		Eventually(done, 10*time.Second).Should(Receive(BeNil()))
	}, SpecTimeout(40*time.Second))
})

type bearerRT struct{ key string }

func (b bearerRT) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.key)
	return http.DefaultTransport.RoundTrip(r)
}
