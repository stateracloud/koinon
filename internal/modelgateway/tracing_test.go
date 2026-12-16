// SPDX-License-Identifier: Apache-2.0

package modelgateway_test

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/stateracloud/koinon/internal/gateway"
	"github.com/stateracloud/koinon/internal/modelformat"
	"github.com/stateracloud/koinon/internal/modelgateway"
	"github.com/stateracloud/koinon/internal/tracing/semconv"
)

// A Substrate actor's model call names its run on the span by ID (issue #1838): the actor JWT is the only way the
// model listener learns the run, so the gateway's command spec cannot reach it.
var _ = Describe("the span of an actor's model call (issue #1838)", func() {
	It("names the agent, the run and the request by ID, and the model by name, never the org or the provider entry", func(ctx SpecContext) {
		const run = "0d6f1c2e-0000-4000-8000-0000000000cc"
		agent := gateway.AgentRef{Org: "koinon-test-org-slug", Name: "0d6f1c2e-0000-4000-8000-000000000003"}
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"choices":[],"usage":{"prompt_tokens":7,"completion_tokens":3}}`))
		}))
		DeferCleanup(up.Close)
		rec := tracetest.NewSpanRecorder()
		s := &sink{}
		gw := modelgateway.New(modelgateway.Options{
			Sink: s.put, Actors: fakeActors{actorJWT: {Org: agent.Org, Agent: agent.Name, Run: run}},
			Tracer: sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec)).Tracer("koinon-gateway"),
		})
		mux := http.NewServeMux()
		for _, p := range gateway.RoutePaths() {
			mux.Handle(p, gw.Handler())
		}
		srv := httptest.NewServer(mux)
		DeferCleanup(srv.Close)
		own, err := gateway.NewKey(agent)
		Expect(err).NotTo(HaveOccurred())
		runKey, err := gateway.NewKey(agent)
		Expect(err).NotTo(HaveOccurred())
		runKey.Run = run
		cfg := gateway.ModelConfig{Keys: []gateway.Key{own.Key}}
		cfg.RunKeys = []gateway.Key{runKey.Key}
		cfg.Providers = []gateway.Provider{{Org: agent.Org, Name: "koinon-test-provider-entry", Type: "anthropic", BaseURL: up.URL + "/v1", Models: []gateway.Model{
			{Name: "m", Format: modelformat.OpenAI, Price: &gateway.Price{Input: "1", Output: "1"}},
		}}}
		_, err = gw.ApplyModel(ctx, cfg)
		Expect(err).NotTo(HaveOccurred())

		req, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/v1/chat/completions", bytes.NewBufferString(`{"model":"m","messages":[]}`))
		Expect(err).NotTo(HaveOccurred())
		req.Header.Set("Authorization", "Bearer "+actorJWT)
		resp, err := http.DefaultClient.Do(req)
		Expect(err).NotTo(HaveOccurred())
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		Expect(resp.StatusCode).To(Equal(http.StatusOK))
		Eventually(func() int { return len(s.of(runKey.ID)) }).Should(Equal(1))
		recs := s.of(runKey.ID)

		Eventually(rec.Ended).Should(HaveLen(1))
		sp := rec.Ended()[0]
		Expect(sp.Name()).To(Equal("chat m"))
		Expect(sp.Attributes()).To(ContainElements(
			attribute.String(semconv.GenAIProviderName, "anthropic"),
			attribute.String(semconv.GenAIAgentID, agent.Name),
			attribute.String(semconv.KoinonRun, run),
			attribute.String(semconv.KoinonRequest, recs[0].RequestID),
		))
		for _, kv := range sp.Attributes() {
			Expect(kv.Value.String()).NotTo(ContainSubstring(agent.Org), string(kv.Key))
			Expect(kv.Value.String()).NotTo(ContainSubstring("koinon-test-provider-entry"), string(kv.Key))
		}
	})
})
