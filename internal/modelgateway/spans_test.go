// SPDX-License-Identifier: Apache-2.0

package modelgateway_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"

	"github.com/stateracloud/koinon/internal/gateway"
	"github.com/stateracloud/koinon/internal/modelformat"
	"github.com/stateracloud/koinon/internal/modelgateway"
)

// issue #1838: the span of a model call follows the GenAI inference conventions and names the agent, the run and
// the request by their IDs.
var _ = Describe("the span of a model call", func() {
	agent := gateway.AgentRef{Org: "acme-span-org", Name: "agent-1838"}
	var (
		rec    *tracetest.SpanRecorder
		srv    *httptest.Server
		status int
		genID  string
	)

	BeforeEach(func(ctx SpecContext) {
		status, genID = http.StatusOK, ""
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if genID != "" {
				w.Header().Set("X-Generation-Id", genID)
			}
			w.WriteHeader(status)
			_, _ = w.Write([]byte(`{"id":"x","choices":[],"usage":{"prompt_tokens":7,"completion_tokens":3}}`))
		}))
		DeferCleanup(up.Close)
		rec = tracetest.NewSpanRecorder()
		gw := modelgateway.New(modelgateway.Options{
			Tracer: sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec)).Tracer("t"),
			Actors: fakeActors{actorJWT: {Org: agent.Org, Agent: agent.Name, Run: "00000000-0000-4000-8000-000000001838"}},
		})
		mux := http.NewServeMux()
		for _, p := range gateway.RoutePaths() {
			mux.Handle(p, gw.Handler())
		}
		srv = httptest.NewServer(mux)
		DeferCleanup(srv.Close)
		k, err := gateway.NewKey(agent)
		Expect(err).NotTo(HaveOccurred())
		runKey, err := gateway.NewKey(agent)
		Expect(err).NotTo(HaveOccurred())
		runKey.Run = "00000000-0000-4000-8000-000000001838"
		cfg := gateway.ModelConfig{Keys: []gateway.Key{k.Key}}
		cfg.RunKeys = []gateway.Key{runKey.Key}
		cfg.Providers = []gateway.Provider{{Org: agent.Org, Name: "entry-1838", Type: "custom", BaseURL: up.URL + "/v1", Models: []gateway.Model{
			{Name: "m", Format: modelformat.OpenAI, Price: &gateway.Price{Input: "1", Output: "1"}},
		}}}
		_, err = gw.ApplyModel(ctx, cfg)
		Expect(err).NotTo(HaveOccurred())
	})

	call := func() {
		req, err := http.NewRequest(http.MethodPost, srv.URL+"/v1/chat/completions",
			strings.NewReader(`{"model":"m","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`))
		Expect(err).NotTo(HaveOccurred())
		req.Header.Set("Authorization", "Bearer "+actorJWT)
		resp, err := http.DefaultClient.Do(req)
		Expect(err).NotTo(HaveOccurred())
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
	}
	span := func() sdktrace.ReadOnlySpan {
		Eventually(rec.Ended).Should(HaveLen(1))
		s := rec.Ended()[0]
		for _, kv := range s.Attributes() {
			Expect(kv.Value.String()).NotTo(Or(ContainSubstring(agent.Org), ContainSubstring("entry-1838")), string(kv.Key))
		}
		return s
	}

	It("names the operation and the model, and carries the agent, the run, the request and the usage", func() {
		call()
		s := span()
		Expect(s.Name()).To(Equal("chat m"))
		Expect(s.SpanKind()).To(Equal(trace.SpanKindClient))
		Expect(s.Attributes()).To(ContainElements(
			attribute.String("gen_ai.operation.name", "chat"),
			attribute.String("gen_ai.provider.name", "other"),
			attribute.String("gen_ai.request.model", "m"),
			attribute.Int64("gen_ai.request.max_tokens", 64),
			attribute.String("gen_ai.agent.id", agent.Name),
			attribute.String("koinon.run", "00000000-0000-4000-8000-000000001838"),
			attribute.Int64("gen_ai.usage.input_tokens", 7),
			attribute.Int64("gen_ai.usage.output_tokens", 3),
			attribute.Int64("http.response.status_code", 200),
		))
		Expect(s.Attributes()).To(ContainElement(HaveField("Key", attribute.Key("koinon.request"))))
	})

	It("gives a failed call error.type and an error status", func() {
		status = http.StatusInternalServerError
		call()
		s := span()
		Expect(s.Attributes()).To(ContainElements(
			attribute.Int64("http.response.status_code", 500),
			HaveField("Key", attribute.Key("error.type")),
		))
		Expect(s.Status().Code.String()).To(Equal("Error"))
	})

	DescribeTable("sets gen_ai.response.id only to a short ID of plain characters",
		func(id string, set bool) {
			genID = id
			call()
			s := span()
			if set {
				Expect(s.Attributes()).To(ContainElement(attribute.String("gen_ai.response.id", id)))
				return
			}
			Expect(s.Attributes()).NotTo(ContainElement(HaveField("Key", attribute.Key("gen_ai.response.id"))))
		},
		Entry("a generation ID", "gen-1838-abc.DEF_9:x", true),
		Entry("an ID of 128 bytes", strings.Repeat("a", 128), true),
		Entry("an ID of 129 bytes", strings.Repeat("a", 129), false),
		Entry("an ID with a space", "gen 1838", false),
		Entry("an ID with a slash", "gen/1838", false),
		Entry("an ID with other text", "gen-1838é", false),
	)
})
