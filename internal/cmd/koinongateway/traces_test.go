// SPDX-License-Identifier: Apache-2.0

package koinongateway

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"

	"github.com/stateracloud/koinon/internal/gateway"
	"github.com/stateracloud/koinon/internal/gateway/staterev"
	"github.com/stateracloud/koinon/internal/modelformat"
	"github.com/stateracloud/koinon/internal/testing/fakemodel"
	"github.com/stateracloud/koinon/internal/testing/racescale"
)

// Names of the State that no span may carry (issue #1838): the org slug, the MCP target name and the provider
// entry name. Spans name the agent, the run and the request by their IDs only.
const (
	traceOrg      = "acme-trace-org"
	traceAgentID  = "0f6e2a4c-agent-id"
	traceTarget   = "ledgerdocs-target"
	traceProvider = "fakeprov-entry"
	traceModel    = "m-traced"
	traceTool     = "ping"
	// The provider key that the model path sends upstream. No span may carry it.
	traceProviderKey = "koinon_test_not-a-real-provider-key"
)

// spanTexts is every text of a span: its name, its status, and each attribute value of the span, its events and
// its resource.
func spanTexts(s tracetest.SpanStub) []string {
	out := []string{s.Name, s.Status.Description}
	add := func(kvs []attribute.KeyValue) {
		for _, kv := range kvs {
			out = append(out, kv.Value.String())
		}
	}
	add(s.Attributes)
	for _, e := range s.Events {
		out = append(out, e.Name)
		add(e.Attributes)
	}
	if s.Resource != nil {
		add(s.Resource.Attributes())
	}
	return out
}

func attrs(s tracetest.SpanStub) map[string]string {
	out := map[string]string{}
	for _, kv := range s.Attributes {
		out[string(kv.Key)] = kv.Value.String()
	}
	return out
}

// issue #1838: with trace export on, koinon-gateway makes one span per model call and per MCP tool call, with the
// names of the OpenTelemetry GenAI and MCP conventions, and IDs, never names or secrets.
var _ = Describe("koinon-gateway, trace export", func() {
	var exp *tracetest.InMemoryExporter

	BeforeEach(func() {
		exp = tracetest.NewInMemoryExporter()
	})

	// spans waits until the gateway exported want spans, and checks that none carries a name of the State or a
	// secret.
	spans := func(want int) []tracetest.SpanStub {
		var got []tracetest.SpanStub
		Eventually(func() []tracetest.SpanStub { got = exp.GetSpans(); return got }, racescale.D(10*time.Second)).Should(HaveLen(want))
		for _, s := range got {
			for _, t := range spanTexts(s) {
				for _, never := range []string{traceOrg, traceTarget, traceProvider, traceProviderKey, fakeKey} {
					Expect(t).NotTo(ContainSubstring(never), "span %q", s.Name)
				}
			}
			Expect(s.Resource.Attributes()).To(ContainElement(attribute.String("service.name", "koinon-gateway")))
		}
		return got
	}

	It("makes one client span per model call, named after the operation and the model", func(ctx SpecContext) {
		up, err := fakemodel.New(fakemodel.Script{
			Model: traceModel, Turns: []fakemodel.Turn{{Text: "hello", Usage: fakemodel.Usage{InputTokens: 11, OutputTokens: 3}}},
		})
		Expect(err).NotTo(HaveOccurred())
		fake := httptest.NewServer(up)
		DeferCleanup(fake.Close)
		keyFile := filepath.Join(GinkgoT().TempDir(), "provider-key")
		Expect(os.WriteFile(keyFile, []byte(traceProviderKey), 0o600)).To(Succeed())

		agent := gateway.AgentRef{Org: traceOrg, Name: traceAgentID}
		u := staterev.Snapshot(gateway.State{
			Keys: []gateway.Key{{ID: "k1", Agent: agent, Hash: gateway.HashKey(fakeKey)}},
			ModelState: gateway.ModelState{Providers: []gateway.Provider{{
				Org: traceOrg, Name: traceProvider, Type: modelformat.ProviderOpenAI, BaseURL: fake.URL + "/v1", APIKeyFile: keyFile,
				Models: []gateway.Model{{Name: traceModel, Format: modelformat.OpenAI, Price: &gateway.Price{Input: "1", Output: "1"}}},
			}}},
		})
		u.Revision = 1
		cfg := loadConfig(stateAPI(&memStore{cur: u}, (&usageRecords{}).handler()).URL, writeToken())
		cfg.modelPath, cfg.mcpPath, cfg.modelCopies, cfg.drain = true, false, 1, 5*time.Second
		cfg.traceSampleRatio, cfg.traceExporter = 1, exp
		startReplica(cfg)

		req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+cfg.listenAddr+"/v1/chat/completions",
			strings.NewReader(`{"model":"`+traceModel+`","messages":[{"role":"user","content":"hi"}]}`))
		Expect(err).NotTo(HaveOccurred())
		req.Header.Set("Authorization", "Bearer "+fakeKey)
		resp, err := http.DefaultClient.Do(req)
		Expect(err).NotTo(HaveOccurred())
		_ = resp.Body.Close()
		Expect(resp.StatusCode).To(Equal(http.StatusOK))

		s := spans(1)[0]
		Expect(s.Name).To(Equal("chat " + traceModel))
		Expect(s.SpanKind).To(Equal(trace.SpanKindClient))
		Expect(attrs(s)).To(SatisfyAll(
			HaveKeyWithValue("gen_ai.operation.name", "chat"),
			HaveKeyWithValue("gen_ai.provider.name", "openai"),
			HaveKeyWithValue("gen_ai.request.model", traceModel),
			HaveKeyWithValue("gen_ai.agent.id", traceAgentID),
			HaveKey("koinon.request"),
			HaveKeyWithValue("gen_ai.usage.input_tokens", "11"),
			HaveKeyWithValue("gen_ai.usage.output_tokens", "3"),
			HaveKeyWithValue("http.response.status_code", "200"),
		))
		Expect(attrs(s)).NotTo(HaveKey("error.type"))
		Expect(attrs(s)).NotTo(HaveKey("koinon.run"), "a gateway key names no run")
	}, SpecTimeout(time.Minute))

	It("makes one server span per MCP tool call, named after the method and the tool", func(ctx SpecContext) {
		up := mcp.NewServer(&mcp.Implementation{Name: "fake", Version: "0"}, nil)
		type none struct{}
		mcp.AddTool(up, &mcp.Tool{Name: traceTool, Description: "ping"}, func(context.Context, *mcp.CallToolRequest, none) (*mcp.CallToolResult, any, error) {
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "pong"}}}, nil, nil
		})
		target := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return up },
			&mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true}))
		DeferCleanup(target.Close)

		agent := gateway.AgentRef{Org: traceOrg, Name: traceAgentID}
		u := staterev.Snapshot(gateway.State{
			Keys: []gateway.Key{{ID: "k1", Agent: agent, Hash: gateway.HashKey(fakeKey)}},
			MCPState: gateway.MCPState{
				MCP:   []gateway.MCPTarget{{Name: traceTarget, URL: target.URL}},
				Tools: map[gateway.AgentRef][]gateway.ToolGrant{agent: {{Target: traceTarget, Tools: []string{traceTool}}}},
			},
		})
		u.Revision = 1
		cfg := loadConfig(stateAPI(&memStore{cur: u}, http.NotFoundHandler()).URL, writeToken())
		cfg.mcpPath, cfg.drain, cfg.maxCallsPerOrg, cfg.maxCalls = true, 5*time.Second, 4, 4
		cfg.traceSampleRatio, cfg.traceExporter = 1, exp
		startReplica(cfg)

		client := mcp.NewClient(&mcp.Implementation{Name: "koinon-test", Version: "0"}, nil)
		sess, err := client.Connect(ctx, &mcp.StreamableClientTransport{
			Endpoint:             fmt.Sprintf("http://%s%s", cfg.listenAddr, mcpPath),
			HTTPClient:           &http.Client{Transport: bearerRT{key: fakeKey}},
			DisableStandaloneSSE: true, MaxRetries: -1,
		}, nil)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { _ = sess.Close() })
		// The span names a tool that the target's checked list served: the agent lists the tools first.
		listed, err := sess.ListTools(ctx, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(listed.Tools).To(HaveLen(1))
		res, err := sess.CallTool(ctx, &mcp.CallToolParams{Name: traceTarget + "_" + traceTool})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.IsError).To(BeFalse())

		s := spans(1)[0]
		Expect(s.Name).To(Equal("tools/call " + traceTool))
		Expect(s.SpanKind).To(Equal(trace.SpanKindServer))
		Expect(attrs(s)).To(SatisfyAll(
			HaveKeyWithValue("mcp.method.name", "tools/call"),
			HaveKeyWithValue("gen_ai.operation.name", "execute_tool"),
			HaveKeyWithValue("gen_ai.tool.name", traceTool),
			HaveKeyWithValue("gen_ai.agent.id", traceAgentID),
		))
		Expect(attrs(s)).NotTo(HaveKey("error.type"))
		Expect(attrs(s)).NotTo(HaveKey("koinon.run"), "a gateway key names no run")
	}, SpecTimeout(time.Minute))

	It("samples the calls at the ratio", func() {
		// keepSpans keeps the spans past the shutdown, which the in-memory exporter would clear.
		tr, shutdown, err := newTracer(context.Background(), config{traceSampleRatio: 0.5, traceExporter: keepSpans{exp}})
		Expect(err).NotTo(HaveOccurred())
		for range 400 {
			_, s := tr.Start(context.Background(), "chat x")
			s.End()
		}
		Expect(shutdown(context.Background())).To(Succeed())
		Expect(len(exp.GetSpans())).To(BeNumerically("~", 200, 60))
	})

	It("sends no header from the OTLP environment variables", func() {
		got := make(chan http.Header, 4)
		collector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v1/traces" {
				got <- r.Header.Clone()
			}
			w.WriteHeader(http.StatusOK)
		}))
		DeferCleanup(collector.Close)
		for _, name := range []string{"OTEL_EXPORTER_OTLP_HEADERS", "OTEL_EXPORTER_OTLP_TRACES_HEADERS"} {
			Expect(os.Setenv(name, "x-koinon-test-header=not-a-real-value")).To(Succeed())
			DeferCleanup(os.Unsetenv, name)
		}
		tr, shutdown, err := newTracer(context.Background(), config{traceEndpoint: collector.URL, traceSampleRatio: 1})
		Expect(err).NotTo(HaveOccurred())
		_, s := tr.Start(context.Background(), "chat x")
		s.End()
		Expect(shutdown(context.Background())).To(Succeed())
		var h http.Header
		Eventually(got).Should(Receive(&h))
		Expect(h).NotTo(HaveKey("X-Koinon-Test-Header"))
	})

	It("is off by default: no tracer and no exporter", func() {
		tr, shutdown, err := newTracer(context.Background(), config{})
		Expect(err).NotTo(HaveOccurred())
		Expect(tr).To(BeNil())
		Expect(shutdown(context.Background())).To(Succeed())
	})
})

// keepSpans is an exporter whose shutdown keeps the spans.
type keepSpans struct{ *tracetest.InMemoryExporter }

func (keepSpans) Shutdown(context.Context) error { return nil }

var _ sdktrace.SpanExporter = keepSpans{}
