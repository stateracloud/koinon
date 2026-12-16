// SPDX-License-Identifier: Apache-2.0

package koinongateway

import (
	"context"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/spf13/pflag"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"

	"github.com/stateracloud/koinon/internal/gateway"
	"github.com/stateracloud/koinon/internal/gateway/podauth"
	"github.com/stateracloud/koinon/internal/gateway/staterev"
	"github.com/stateracloud/koinon/internal/gateway/stateserver"
	"github.com/stateracloud/koinon/internal/mcpgateway"
	"github.com/stateracloud/koinon/internal/modelformat"
	"github.com/stateracloud/koinon/internal/testing/racescale"
	"github.com/stateracloud/koinon/internal/tracing/semconv"
)

// The names an exported span must never carry (issue #1838: IDs and no names), and the provider key. All are
// obviously fake.
const (
	traceOrg     = "koinon-test-org-slug"
	traceTarget  = "koinon-test-target-name"
	traceEntry   = "koinon-test-provider-entry"
	traceAgentID = "0d6f1c2e-0000-4000-8000-000000000001"
	traceProvKey = "koinon_test_not-a-real-provider-key"
)

// keptExporter is the in-memory exporter that keeps its spans when the gateway shuts its provider down, so the
// spec reads what the last flush sent.
type keptExporter struct{ *tracetest.InMemoryExporter }

func (keptExporter) Shutdown(context.Context) error { return nil }

// tracedGateway runs koinon-gateway (both paths, one listener) against a fake koinon-api, a fake provider that
// echoes its key as the response ID, and a fake MCP server with the tool ping. It returns the config and a stop
// that ends run and waits for it.
func tracedGateway(specCtx context.Context, tracing tracingConfig, exp sdktrace.SpanExporter) (config, func()) {
	up := mcp.NewServer(&mcp.Implementation{Name: "fake", Version: "0"}, nil)
	type none struct{}
	mcp.AddTool(up, &mcp.Tool{Name: "ping", Description: "ping"}, func(context.Context, *mcp.CallToolRequest, none) (*mcp.CallToolResult, any, error) {
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "pong"}}}, nil, nil
	})
	target := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return up }, &mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true}))
	DeferCleanup(target.Close)
	// A provider can quote the key it was sent: here it sends it back as its generation ID.
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set(generationHeaderForTest, key)
		_, _ = w.Write([]byte(`{"choices":[],"usage":{"prompt_tokens":11,"completion_tokens":5}}`))
	}))
	DeferCleanup(provider.Close)
	keyFile := filepath.Join(GinkgoT().TempDir(), "provider-key")
	Expect(os.WriteFile(keyFile, []byte(traceProvKey+"\n"), 0o600)).To(Succeed())

	agent := gateway.AgentRef{Org: traceOrg, Name: traceAgentID}
	u := staterev.Snapshot(gateway.State{
		Keys: []gateway.Key{{ID: "k1", Agent: agent, Hash: gateway.HashKey(fakeKey)}},
		ModelState: gateway.ModelState{
			Providers: []gateway.Provider{{
				Org: traceOrg, Name: traceEntry, Type: "openrouter", BaseURL: provider.URL + "/v1", APIKeyFile: keyFile,
				Models: []gateway.Model{{Name: "m", Format: modelformat.OpenAI, Price: &gateway.Price{Input: "1", Output: "1"}}},
			}},
		},
		MCPState: gateway.MCPState{
			MCP: []gateway.MCPTarget{{Name: traceTarget, URL: target.URL}},
			// All lets the agent's text be a tool name, so a call can quote the provider key in its name.
			Tools: map[gateway.AgentRef][]gateway.ToolGrant{agent: {{Target: traceTarget, All: true}}},
		},
	})
	u.Revision = 5
	store := &memStore{cur: u}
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
	// koinon-api also takes the usage records; the spec does not read them.
	api := httptest.NewServer(ss.Mount()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.Copy(io.Discard, r.Body) })))
	DeferCleanup(api.Close)

	tokenFile := filepath.Join(GinkgoT().TempDir(), "token")
	Expect(os.WriteFile(tokenFile, []byte(fakeStreamToken+"\n"), 0o600)).To(Succeed())
	cfg := config{
		actorJWTIssuer: actorIssuer, actorJWTCAFile: suiteCA,
		listenAddr: anyPort, healthAddr: anyPort, stateURL: api.URL, stateTokenFile: tokenFile,
		mcpPath: true, modelPath: true, modelCopies: 1,
		podUID: fakePodUID, drain: 5 * time.Second, shutdownDelay: 50 * time.Millisecond,
		maxCallsPerOrg: 8, maxCalls: 32, replyWriteTimeout: 30 * time.Second,
		tracing: tracing, traceExporter: exp,
		testMCP: runActorHook(agent),
	}
	holdListeners(&cfg)
	ctx, term := context.WithCancel(context.Background())
	DeferCleanup(term)
	done := make(chan error, 1)
	go func() { done <- run(ctx, cfg) }()
	Eventually(func(ctx context.Context) int {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+cfg.healthAddr+"/readyz", http.NoBody)
		Expect(err).NotTo(HaveOccurred())
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return 0
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}).WithContext(specCtx).WithTimeout(racescale.D(10 * time.Second)).WithPolling(50 * time.Millisecond).Should(Equal(http.StatusOK))
	Eventually(store.acked, racescale.D(5*time.Second), 50*time.Millisecond).Should(ContainElement(int64(5)))
	return cfg, func() {
		term()
		Eventually(done, racescale.D(10*time.Second)).Should(Receive(BeNil()))
	}
}

// generationHeaderForTest is the header whose value the model path keeps as the provider's response ID.
const generationHeaderForTest = "X-Generation-Id"

// modelCall makes one chat completion with the agent's key and returns its status.
func modelCall(ctx context.Context, cfg config) int {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+cfg.listenAddr+"/v1/chat/completions", strings.NewReader(`{"model":"m","messages":[],"max_tokens":64}`))
	Expect(err).NotTo(HaveOccurred())
	req.Header.Set("Authorization", "Bearer "+fakeKey)
	resp, err := http.DefaultClient.Do(req)
	Expect(err).NotTo(HaveOccurred())
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.StatusCode
}

// mcpCall calls one tool through the gateway as the agent, with its actor token (runActorHook).
func mcpCall(ctx context.Context, cfg config, tool string) *mcp.CallToolResult {
	client := mcp.NewClient(&mcp.Implementation{Name: "koinon-test", Version: "0"}, nil)
	sess, err := client.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint:             fmt.Sprintf("http://%s%s", cfg.listenAddr, mcpPath),
		HTTPClient:           &http.Client{Transport: bearerRT{key: fakeActorToken}},
		DisableStandaloneSSE: true, MaxRetries: -1,
	}, nil)
	Expect(err).NotTo(HaveOccurred())
	defer func() { _ = sess.Close() }()
	// The agent lists the tools first, as a client does: the gateway vets the target's list, and only a tool in it
	// names a span.
	_, err = sess.ListTools(ctx, nil)
	Expect(err).NotTo(HaveOccurred())
	res, err := sess.CallTool(ctx, &mcp.CallToolParams{Name: tool})
	Expect(err).NotTo(HaveOccurred())
	return res
}

// attrs is a span's attributes by key, each value as a string.
func attrs(kvs []attribute.KeyValue) map[string]string {
	m := map[string]string{}
	for _, kv := range kvs {
		m[string(kv.Key)] = kv.Value.String()
	}
	return m
}

// spanNamed finds the one exported span with the name.
func spanNamed(spans tracetest.SpanStubs, name string) tracetest.SpanStub {
	i := slices.IndexFunc(spans, func(s tracetest.SpanStub) bool { return s.Name == name })
	Expect(i).NotTo(Equal(-1), "a span named %q among %v", name, spanNames(spans))
	return spans[i]
}

func spanNames(spans tracetest.SpanStubs) []string {
	out := make([]string, 0, len(spans))
	for _, s := range spans {
		out = append(out, s.Name)
	}
	return out
}

var _ = Describe("koinon-gateway's trace export (issue #1838)", func() {
	It("exports one span per model call and per MCP tool call, named by the GenAI and MCP conventions, with IDs, no names and no secret", func(specCtx SpecContext) {
		exp := keptExporter{tracetest.NewInMemoryExporter()}
		cfg, stop := tracedGateway(specCtx, tracingConfig{endpoint: "http://otel-collector.koinon-test.svc:4318", sampleRate: 1}, exp)

		Expect(modelCall(specCtx, cfg)).To(Equal(http.StatusOK))
		res := mcpCall(specCtx, cfg, traceTarget+"_ping")
		Expect(res.IsError).To(BeFalse())
		// The agent's text can quote a secret the process holds: this call names a tool after the provider key.
		mcpCall(specCtx, cfg, traceTarget+"_"+traceProvKey)
		// The spans are sent in batches: the last flush at shutdown sends what is queued.
		stop()

		spans := exp.GetSpans()
		Expect(spans).To(HaveLen(3), "one span per call: %v", spanNames(spans))

		model := spanNamed(spans, "chat m")
		Expect(model.SpanKind).To(Equal(trace.SpanKindClient))
		m := attrs(model.Attributes)
		Expect(m).To(HaveKeyWithValue(semconv.GenAIOperationName, "chat"))
		Expect(m).To(HaveKeyWithValue(semconv.GenAIProviderName, "openrouter"), "the provider's type, not its entry name")
		Expect(m).To(HaveKeyWithValue(semconv.GenAIRequestModel, "m"))
		Expect(m).To(HaveKeyWithValue(semconv.GenAIRequestMaxTokens, "64"))
		Expect(m).To(HaveKeyWithValue(semconv.GenAIUsageInputTokens, "11"))
		Expect(m).To(HaveKeyWithValue(semconv.GenAIUsageOutputTokens, "5"))
		Expect(m).To(HaveKeyWithValue(semconv.GenAIAgentID, traceAgentID))
		Expect(m).To(HaveKey(semconv.KoinonRequest))
		Expect(m).To(HaveKeyWithValue(semconv.HTTPResponseStatusCode, "200"))
		Expect(m[semconv.GenAIResponseID]).NotTo(BeEmpty(), "the provider's ID is kept, scrubbed")

		// The tool named after the key is not served by the target: its span keeps the plain name, with no tool.
		plain := spanNamed(spans, semconv.MethodToolsCall)
		Expect(attrs(plain.Attributes)).NotTo(HaveKey(semconv.GenAIToolName))
		Expect(attrs(plain.Attributes)).To(HaveKeyWithValue(semconv.GenAIAgentID, traceAgentID))

		tool := spanNamed(spans, "tools/call ping")
		Expect(tool.SpanKind).To(Equal(trace.SpanKindServer))
		t := attrs(tool.Attributes)
		Expect(t).To(HaveKeyWithValue(semconv.MCPMethodName, "tools/call"))
		Expect(t).To(HaveKeyWithValue(semconv.GenAIOperationName, "execute_tool"))
		Expect(t).To(HaveKeyWithValue(semconv.GenAIToolName, "ping"))
		Expect(t).To(HaveKeyWithValue(semconv.GenAIAgentID, traceAgentID))
		Expect(t).NotTo(HaveKey(semconv.ErrorType))

		Expect(model.Resource.Attributes()).To(ContainElement(attribute.String("service.name", semconv.GatewayServiceName)))
		for _, sp := range spans {
			texts := []string{sp.Name, sp.Status.Description}
			for _, kv := range sp.Attributes {
				texts = append(texts, string(kv.Key), kv.Value.String())
			}
			for _, kv := range sp.Resource.Attributes() {
				texts = append(texts, kv.Value.String())
			}
			for _, s := range texts {
				for _, never := range []string{traceOrg, traceTarget, traceEntry, traceProvKey, fakeKey, fakeStreamToken} {
					Expect(s).NotTo(ContainSubstring(never), "span %q", sp.Name)
				}
			}
		}
	}, SpecTimeout(40*time.Second))

	It("makes and exports no span and installs no global tracer provider when no endpoint is set", func(specCtx SpecContext) {
		before := otel.GetTracerProvider()
		exp := keptExporter{tracetest.NewInMemoryExporter()}
		cfg, stop := tracedGateway(specCtx, tracingConfig{sampleRate: 1}, exp)
		Expect(modelCall(specCtx, cfg)).To(Equal(http.StatusOK))
		Expect(mcpCall(specCtx, cfg, traceTarget+"_ping").IsError).To(BeFalse())
		stop()
		Expect(exp.GetSpans()).To(BeEmpty())
		// The seam itself: with no endpoint there is no tracer and no provider, whatever the rate.
		tr, err := newGatewayTracing(tracingConfig{sampleRate: 1}, mcpgateway.NewCredentialScrub(), exp)
		Expect(err).NotTo(HaveOccurred())
		Expect(tr.tracer).To(BeNil())
		Expect(tr.tp).To(BeNil())
		Expect(tr.shutdown(context.Background())).To(Succeed())
		Expect(otel.GetTracerProvider()).To(BeIdenticalTo(before), "the process sets no global provider")
		_, isSDK := otel.GetTracerProvider().(*sdktrace.TracerProvider)
		Expect(isSDK).To(BeFalse())
	}, SpecTimeout(40*time.Second))

	It("passes the --trace-sample-rate value to the sampler, which keeps about that share of the calls, by trace ID", func() {
		var cfg tracingConfig
		fs := pflag.NewFlagSet("koinon-gateway", pflag.ContinueOnError)
		cfg.flags(fs)
		Expect(fs.Parse([]string{"--trace-endpoint=http://otel-collector.koinon-test.svc:4318", "--trace-sample-rate=0.25"})).To(Succeed())
		Expect(cfg.validate()).To(Succeed())
		exp := keptExporter{tracetest.NewInMemoryExporter()}
		tr, err := newGatewayTracing(cfg, mcpgateway.NewCredentialScrub(), exp)
		Expect(err).NotTo(HaveOccurred())
		for range 4000 {
			_, sp := tr.tracer.Start(context.Background(), "chat m")
			sp.End()
		}
		Expect(tr.shutdown(context.Background())).To(Succeed())
		Expect(len(exp.GetSpans())).To(BeNumerically("~", 1000, 150))
	})
})

// The exporter reaches the flag's endpoint only: it follows no redirect and uses no proxy from the environment.
var _ = Describe("koinon-gateway's trace exporter connection (issue #1838)", func() {
	It("sends spans to the endpoint of the flag only, follows no redirect and uses no proxy", func() {
		var elsewhere atomic.Int32
		other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			elsewhere.Add(1)
			_, _ = io.Copy(io.Discard, r.Body)
		}))
		DeferCleanup(other.Close)
		var first atomic.Int32
		receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			first.Add(1)
			_, _ = io.Copy(io.Discard, r.Body)
			http.Redirect(w, r, other.URL+r.URL.Path, http.StatusTemporaryRedirect)
		}))
		DeferCleanup(receiver.Close)

		tr, err := newGatewayTracing(tracingConfig{endpoint: receiver.URL, sampleRate: 1}, mcpgateway.NewCredentialScrub(), nil)
		Expect(err).NotTo(HaveOccurred())
		_, sp := tr.tracer.Start(context.Background(), "chat m")
		sp.End()
		_ = tr.shutdown(context.Background()) // the endpoint answers with a redirect, so the export fails
		Expect(first.Load()).To(BeNumerically(">=", 1), "the spans went to the endpoint of the flag")
		Expect(elsewhere.Load()).To(BeZero(), "the exporter followed no redirect")

		c := traceHTTPClient()
		Expect(c.Transport.(*http.Transport).Proxy).To(BeNil(), "no proxy from the environment")
	})
})

var _ = Describe("koinon-gateway's trace flags (issue #1838)", func() {
	var base []string
	BeforeEach(func() {
		tokenFile := filepath.Join(GinkgoT().TempDir(), "token")
		Expect(os.WriteFile(tokenFile, []byte(fakeStreamToken+"\n"), 0o600)).To(Succeed())
		base = []string{"--state-url", stateURL, "--state-token-file", tokenFile, "--pod-uid", fakePodUID}
	})

	It("accepts an http endpoint that names a Service, with a sample rate above 0 and at most 1, from flags or the environment", func() {
		Expect(checkWithJWT(NewRootCommand(), base, nil)).To(Succeed(), "export is off by default")
		for _, rate := range []string{"1", "0.01"} {
			Expect(checkWithJWT(NewRootCommand(), append(slices.Clone(base), "--trace-endpoint", "http://otel-collector.koinon-test.svc:4318", "--trace-sample-rate", rate), nil)).To(Succeed(), rate)
		}
		for _, ok := range []string{"http://otel-collector.koinon-test.svc", "http://otel-collector.koinon-test.svc.cluster.local:4318/otlp"} {
			Expect(checkWithJWT(NewRootCommand(), append(slices.Clone(base), "--trace-endpoint", ok), nil)).To(Succeed(), ok)
		}
		Expect(checkWithJWT(NewRootCommand(), append(slices.Clone(base), "--trace-endpoint", "http://otel-collector.koinon-test.svc.k8s.example:4318",
			"--trace-cluster-domain", "k8s.example"), nil)).To(Succeed(), "the cluster domain of the flag")
		Expect(checkWithJWT(NewRootCommand(), base, map[string]string{
			"KOINON_TRACE_ENDPOINT": "http://otel-collector.koinon-test.svc:4318", "KOINON_TRACE_SAMPLE_RATE": "0.5",
		})).To(Succeed())
	})

	It("refuses an endpoint that is not an http URL with a host, or carries a user, a query or a fragment", func() {
		for _, bad := range []string{
			"otel-collector.koinon-test.svc:4318", "grpc://otel-collector.koinon-test.svc:4317", "http://",
			"http://u:p@otel-collector.koinon-test.svc:4318", "http://otel-collector.koinon-test.svc:4318?x=1", "http://otel-collector.koinon-test.svc:4318#f",
			// The in-cluster receiver takes plain http: the gateway has no CA option.
			"https://otel-collector.koinon-test.svc:4318",
		} {
			err := checkWithJWT(NewRootCommand(), append(slices.Clone(base), "--trace-endpoint", bad), nil)
			Expect(err).To(HaveOccurred(), bad)
			Expect(err.Error()).To(ContainSubstring("--trace-endpoint"), bad)
		}
	})

	It("refuses an endpoint whose host is not a Service in the cluster: the receiver is the platform's own", func() {
		for _, bad := range []string{
			"http://otel-collector:4318", "http://otel-collector.koinon-test:4318", "http://traces.example.com:4318",
			"http://10.0.0.7:4318", "http://[fd00::7]:4318", "http://OTEL.koinon-test.svc:4318", "http://otel.koinon-test.svcx:4318",
			// After .svc only the cluster domain (default cluster.local) may follow.
			"http://otel.koinon-test.svc.example.com:4318", "http://otel.koinon-test.svc.cluster.local.example.com:4318",
			"http://otel.koinon-test.svc.cluster:4318",
		} {
			err := checkWithJWT(NewRootCommand(), append(slices.Clone(base), "--trace-endpoint", bad), nil)
			Expect(err).To(HaveOccurred(), bad)
			Expect(err.Error()).To(ContainSubstring("must name a Service in the cluster"), bad)
		}
	})

	It("refuses a cluster domain that is not a DNS domain when export is on", func() {
		for _, bad := range []string{"", "Cluster.Local", "cluster..local", "-x.local"} {
			err := checkWithJWT(NewRootCommand(), append(slices.Clone(base), "--trace-endpoint", "http://otel-collector.koinon-test.svc:4318", "--trace-cluster-domain", bad), nil)
			Expect(err).To(HaveOccurred(), bad)
			Expect(err.Error()).To(ContainSubstring("--trace-cluster-domain"), bad)
		}
	})

	It("refuses a sample rate of 0 or less, above 1, or not a number, also with export off", func() {
		for _, bad := range []string{"0", "-0.1", "1.5", strconv.FormatFloat(math.NaN(), 'f', -1, 64)} {
			err := checkWithJWT(NewRootCommand(), append(slices.Clone(base), "--trace-endpoint", "http://otel-collector.koinon-test.svc:4318", "--trace-sample-rate", bad), nil)
			Expect(err).To(HaveOccurred(), bad)
			Expect(err.Error()).To(ContainSubstring("--trace-sample-rate"), bad)
		}
		Expect(checkWithJWT(NewRootCommand(), append(slices.Clone(base), "--trace-sample-rate", "2"), nil)).NotTo(Succeed())
	})
})
