// SPDX-License-Identifier: Apache-2.0

package modelgateway_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/gateway"
	"github.com/stateracloud/koinon/internal/modelformat"
	"github.com/stateracloud/koinon/internal/modelgateway"
	"github.com/stateracloud/koinon/internal/money"
	"github.com/stateracloud/koinon/pricing"
)

// The service tier on the OpenAI formats (ADR 0069, amendment of 2026-12-11, #1863): the gateway
// removes service_tier from the request, so the provider serves its default tier. It also records the
// tier that an openai provider reports, and the charge prices that tier, as a safety net.
var _ = Describe("the service tier of the OpenAI formats (#1863)", func() {
	type upstreamCall struct {
		raw  string
		body map[string]json.RawMessage
	}
	var (
		mu          sync.Mutex
		calls       []upstreamCall
		recs        []gateway.UsageRecord
		answer      string
		contentType string
	)
	BeforeEach(func() {
		calls, recs = nil, nil
		answer, contentType = `{"id":"x","choices":[],"usage":{"prompt_tokens":7,"completion_tokens":3}}`, "application/json"
	})
	upstreamCalls := func() []upstreamCall {
		mu.Lock()
		defer mu.Unlock()
		return append([]upstreamCall(nil), calls...)
	}
	records := func() []gateway.UsageRecord {
		mu.Lock()
		defer mu.Unlock()
		return append([]gateway.UsageRecord(nil), recs...)
	}

	// serve runs the gateway in front of an upstream that sends answer, with the models on a provider of
	// type typ. A limit, when given, applies to the agent.
	serve := func(ctx SpecContext, typ string, l *gateway.Limit) (string, string) {
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			var body map[string]json.RawMessage
			_ = json.Unmarshal(raw, &body)
			mu.Lock()
			calls = append(calls, upstreamCall{raw: string(raw), body: body})
			a, ct := answer, contentType
			mu.Unlock()
			w.Header().Set("Content-Type", ct)
			_, _ = io.WriteString(w, a)
		}))
		DeferCleanup(up.Close)
		keyFile := filepath.Join(GinkgoT().TempDir(), "key")
		Expect(os.WriteFile(keyFile, []byte("koinon_test_not-a-real-provider-key\n"), 0o600)).To(Succeed())
		now := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
		gw := modelgateway.New(modelgateway.Options{Now: func() time.Time { return now }, Sink: func(r gateway.UsageRecord) {
			mu.Lock()
			defer mu.Unlock()
			recs = append(recs, r)
		}})
		mux := http.NewServeMux()
		for _, p := range gateway.RoutePaths() {
			mux.Handle(p, gw.Handler())
		}
		srv := httptest.NewServer(mux)
		DeferCleanup(srv.Close)
		agent := gateway.AgentRef{Org: "acme", Name: "helper"}
		k, err := gateway.NewKey(agent)
		Expect(err).NotTo(HaveOccurred())
		cfg := gateway.ModelConfig{Keys: []gateway.Key{k.Key}}
		// 7 + 3 tokens at $1000 per million tokens: $0.01 a call at the default tier.
		price := &gateway.Price{Input: "1000", Output: "1000"}
		cfg.Providers = []gateway.Provider{{
			Org: "acme", Name: "p", Type: typ, BaseURL: up.URL + "/v1", APIKeyFile: keyFile,
			Models: []gateway.Model{
				{Name: "gpt-6-astra", Format: modelformat.Responses, Price: price},
				{Name: "gpt-5", Format: modelformat.OpenAI, Price: price},
				{Name: "claude-x", Format: modelformat.Anthropic, Price: price},
			},
		}}
		if l != nil {
			cfg.SetLimit(agent, l)
		}
		_, err = gw.ApplyModel(ctx, cfg)
		Expect(err).NotTo(HaveOccurred())
		return srv.URL, k.Material
	}
	post := func(ctx SpecContext, url, material, path, body string) (int, string) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, url+path, strings.NewReader(body))
		Expect(err).NotTo(HaveOccurred())
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+material)
		resp, err := http.DefaultClient.Do(req)
		Expect(err).NotTo(HaveOccurred())
		defer func() { _ = resp.Body.Close() }()
		out, err := io.ReadAll(resp.Body)
		Expect(err).NotTo(HaveOccurred())
		return resp.StatusCode, string(out)
	}
	// tierOf sends body on path and returns the service tier of its usage record.
	tierOf := func(ctx SpecContext, typ, path, body string) gateway.UsageRecord {
		url, material := serve(ctx, typ, nil)
		status, _ := post(ctx, url, material, path, body)
		Expect(status).To(Equal(http.StatusOK))
		Eventually(records).Should(HaveLen(1))
		return records()[0]
	}

	// check sends body on path to a provider of type typ and checks the service tiers that reach it: none
	// but want, spelt service_tier, or none at all when want is "".
	check := func(ctx SpecContext, typ, path, body, want string) {
		url, material := serve(ctx, typ, nil)
		status, _ := post(ctx, url, material, path, body)
		Expect(status).To(Equal(http.StatusOK))
		Expect(upstreamCalls()).To(HaveLen(1))
		got := upstreamCalls()[0].body
		for k := range got {
			if strings.EqualFold(k, "service_tier") {
				Expect(k).To(Equal("service_tier"), "no other spelling reaches the upstream")
			}
		}
		Expect(strings.Count(strings.ToLower(upstreamCalls()[0].raw), `"service_tier"`)).To(BeNumerically("<=", 1))
		if want == "" {
			Expect(got).NotTo(HaveKey("service_tier"))
		} else {
			Expect(string(got["service_tier"])).To(Equal(want))
		}
		Expect(got).To(HaveKey("model"))
	}

	// On OpenAI a request without service_tier gets the tier the project defaults to, which can be
	// priority. So an openai provider is asked for the default tier.
	DescribeTable("sets service_tier to default for an openai provider, in any casing the client sent",
		func(ctx SpecContext, path, body string) { check(ctx, "openai", path, body, `"default"`) },
		Entry("chat completions, priority", "/v1/chat/completions", `{"model":"gpt-5","messages":[],"service_tier":"priority"}`),
		Entry("chat completions, a streamed request", "/v1/chat/completions", `{"model":"gpt-5","messages":[],"stream":true,"service_tier":"flex"}`),
		Entry("chat completions, other casings", "/v1/chat/completions", `{"model":"gpt-5","messages":[],"Service_Tier":"priority","SERVICE_TIER":"scale"}`),
		Entry("chat completions, a value that is not a string", "/v1/chat/completions", `{"model":"gpt-5","messages":[],"service_tier":{"tier":"priority"}}`),
		Entry("responses, priority", "/v1/responses", `{"model":"gpt-6-astra","input":"hi","service_tier":"priority"}`),
		Entry("responses, ultrafast", "/v1/responses", `{"model":"gpt-6-astra","input":"hi","service_tier":"ultrafast"}`),
		Entry("responses, auto", "/v1/responses", `{"model":"gpt-6-astra","input":"hi","service_tier":"auto"}`),
		Entry("responses, other casings", "/v1/responses", `{"model":"gpt-6-astra","input":"hi","Service_tier":"priority"}`),
		Entry("responses, a client that sends none", "/v1/responses", `{"model":"gpt-6-astra","input":"hi"}`),
	)

	// Another provider type may not accept the value default: without the field, it serves its own
	// default tier.
	DescribeTable("removes service_tier for a provider of another type",
		func(ctx SpecContext, path, body string) { check(ctx, "custom", path, body, "") },
		Entry("chat completions, priority", "/v1/chat/completions", `{"model":"gpt-5","messages":[],"service_tier":"priority"}`),
		Entry("chat completions, other casings", "/v1/chat/completions", `{"model":"gpt-5","messages":[],"Service_Tier":"flex","SERVICE_TIER":"scale"}`),
		Entry("responses, priority", "/v1/responses", `{"model":"gpt-6-astra","input":"hi","service_tier":"priority"}`),
		Entry("responses, a client that sends none", "/v1/responses", `{"model":"gpt-6-astra","input":"hi"}`),
	)

	It("leaves the service_tier of the anthropic format as the client sent it", func(ctx SpecContext) {
		url, material := serve(ctx, "anthropic", nil)
		_, _ = post(ctx, url, material, "/v1/messages",
			`{"model":"claude-x","max_tokens":16,"messages":[{"role":"user","content":"hi"}],"service_tier":"standard_only"}`)
		Expect(upstreamCalls()).To(HaveLen(1))
		Expect(string(upstreamCalls()[0].body["service_tier"])).To(Equal(`"standard_only"`))
	})

	DescribeTable("records the tier that an openai provider reports",
		func(ctx SpecContext, path, body, ans, ct, want string) {
			answer, contentType = ans, ct
			r := tierOf(ctx, "openai", path, body)
			Expect(r.ServiceTier).To(Equal(want))
			Expect(r.InputKnown).To(BeTrue(), "the tier never costs the usage")
			Expect(r.OutputKnown).To(BeTrue())
		},
		Entry("a chat completion", "/v1/chat/completions", `{"model":"gpt-5","messages":[]}`,
			`{"id":"x","service_tier":"priority","choices":[],"usage":{"prompt_tokens":7,"completion_tokens":3}}`,
			"application/json", "priority"),
		Entry("a chat completion at the default tier", "/v1/chat/completions", `{"model":"gpt-5","messages":[]}`,
			`{"id":"x","service_tier":"default","choices":[],"usage":{"prompt_tokens":7,"completion_tokens":3}}`,
			"application/json", "default"),
		Entry("a chat completion that reports no tier", "/v1/chat/completions", `{"model":"gpt-5","messages":[]}`,
			`{"id":"x","choices":[],"usage":{"prompt_tokens":7,"completion_tokens":3}}`, "application/json", ""),
		Entry("a chat completion whose tier is not a string", "/v1/chat/completions", `{"model":"gpt-5","messages":[]}`,
			`{"id":"x","service_tier":7,"choices":[],"usage":{"prompt_tokens":7,"completion_tokens":3}}`, "application/json", ""),
		Entry("a chat completion with the tier after the usage", "/v1/chat/completions", `{"model":"gpt-5","messages":[]}`,
			`{"id":"x","choices":[],"usage":{"prompt_tokens":7,"completion_tokens":3},"service_tier":"priority"}`,
			"application/json", "priority"),
		Entry("a chat completions stream", "/v1/chat/completions", `{"model":"gpt-5","messages":[],"stream":true}`,
			`data: {"id":"c","service_tier":"priority","choices":[{"index":0,"delta":{"content":"ok"}}],"usage":null}`+"\n\n"+
				`data: {"id":"c","service_tier":"priority","choices":[],"usage":{"prompt_tokens":7,"completion_tokens":3}}`+"\n\n"+
				"data: [DONE]\n\n",
			"text/event-stream", "priority"),
		Entry("a response", "/v1/responses", `{"model":"gpt-6-astra","input":"hi"}`,
			`{"id":"resp_1","object":"response","status":"completed","service_tier":"priority","output":[],`+
				`"usage":{"input_tokens":7,"output_tokens":3}}`,
			"application/json", "priority"),
		Entry("a responses stream", "/v1/responses", `{"model":"gpt-6-astra","input":"hi","stream":true}`,
			"event: response.created\n"+
				`data: {"type":"response.created","response":{"id":"resp_1","status":"in_progress","service_tier":"auto","usage":null}}`+"\n\n"+
				"event: response.completed\n"+
				`data: {"type":"response.completed","response":{"id":"resp_1","status":"completed","service_tier":"priority",`+
				`"usage":{"input_tokens":7,"output_tokens":3}}}`+"\n\n",
			"text/event-stream", "priority"),
		Entry("a responses stream whose terminal event is longer than a line the tap keeps", "/v1/responses",
			`{"model":"gpt-6-astra","input":"hi","stream":true}`,
			"event: response.completed\n"+
				`data: {"type":"response.completed","response":{"id":"resp_1","status":"completed","output":[{"type":"message",`+
				`"role":"assistant","content":[{"type":"output_text","text":"`+strings.Repeat("a", 2<<20)+`"}]}],`+
				`"service_tier":"priority","usage":{"input_tokens":7,"output_tokens":3}}}`+"\n\n",
			"text/event-stream", "priority"),
		// The copy the tap keeps of a body is bounded. A tier repeated past that bound must not cost the
		// usage: of two equal keys the last wins, so one tier is kept.
		Entry("a chat completion that repeats its tier past the bound of the copy", "/v1/chat/completions",
			`{"model":"gpt-5","messages":[]}`,
			`{"id":"x","usage":{"prompt_tokens":7,"completion_tokens":3}`+
				strings.Repeat(`,"service_tier":"`+strings.Repeat("p", 380)+`"`, 800)+`,"service_tier":"priority"}`,
			"application/json", "priority"),
		Entry("a responses stream whose long terminal event repeats its tier", "/v1/responses",
			`{"model":"gpt-6-astra","input":"hi","stream":true}`,
			"event: response.completed\n"+
				`data: {"type":"response.completed","response":{"id":"resp_1","status":"completed","output":[{"type":"message",`+
				`"role":"assistant","content":[{"type":"output_text","text":"`+strings.Repeat("a", 2<<20)+`"}]}]`+
				strings.Repeat(`,"Service_Tier":"`+strings.Repeat("p", 380)+`"`, 800)+
				`,"service_tier":"priority","usage":{"input_tokens":7,"output_tokens":3}}}`+"\n\n",
			"text/event-stream", "priority"),
	)

	// A stream whose terminal event cannot be read has no usage. Its tier is recorded as unknown, at the
	// highest factor, not as the tier of an earlier event, as for a body whose usage cannot be read.
	DescribeTable("records an unknown tier for a stream whose terminal event cannot be read",
		func(ctx SpecContext, path, body, ans string) {
			answer, contentType = ans, "text/event-stream"
			r := tierOf(ctx, "openai", path, body)
			Expect(r.ServiceTier).To(Equal(pricing.UnknownServiceTier))
		},
		Entry("a responses stream whose terminal event is too long to scan", "/v1/responses",
			`{"model":"gpt-6-astra","input":"hi","stream":true}`,
			"event: response.created\n"+
				`data: {"type":"response.created","response":{"id":"resp_1","status":"in_progress","service_tier":"auto","usage":null}}`+"\n\n"+
				"event: response.completed\n"+
				`data: {"type":"response.completed","response":{"id":"resp_1","status":"completed","output":[{"type":"message",`+
				`"role":"assistant","content":[{"type":"output_text","text":"`+strings.Repeat("a", 2<<20)+`"}]}],`+
				`"service_tier":"priority","usage":{"input_tokens":7,"output_tokens":3,"pad":"`+strings.Repeat("a", 70<<10)+`"}}}`+"\n\n"),
		Entry("a responses stream whose terminal event is not valid JSON", "/v1/responses",
			`{"model":"gpt-6-astra","input":"hi","stream":true}`,
			"event: response.created\n"+
				`data: {"type":"response.created","response":{"id":"resp_1","status":"in_progress","service_tier":"auto","usage":null}}`+"\n\n"+
				"event: response.completed\n"+
				`data: {"type":"response.completed","response":{"id":"resp_1","service_tier":"priority","usage":{"input_tokens":7,`+"\n\n"),
		Entry("a chat completions stream whose usage chunk is not valid JSON", "/v1/chat/completions",
			`{"model":"gpt-5","messages":[],"stream":true}`,
			`data: {"id":"c","service_tier":"default","choices":[{"index":0,"delta":{"content":"ok"}}],"usage":null}`+"\n\n"+
				`data: {"id":"c","service_tier":"priority","choices":[],"usage":{"prompt_tokens":7,`+"\n\n"+
				"data: [DONE]\n\n"),
	)

	// A body whose usage object is longer than the tap keeps is unreadable, as such a stream event is:
	// its tier is recorded as unknown, at the highest factor, wherever the body puts it.
	DescribeTable("records an unknown tier for a body whose usage object is too long to read",
		func(ctx SpecContext, path, body, ans string) {
			answer, contentType = ans, "application/json"
			r := tierOf(ctx, "openai", path, body)
			Expect(r.ServiceTier).To(Equal(pricing.UnknownServiceTier))
		},
		Entry("a chat completion, the tier before the usage", "/v1/chat/completions", `{"model":"gpt-5","messages":[]}`,
			`{"id":"x","service_tier":"priority","choices":[],"usage":{"prompt_tokens":7,"completion_tokens":3,"pad":"`+strings.Repeat("a", 70<<10)+`"}}`),
		Entry("a chat completion, the tier after the usage", "/v1/chat/completions", `{"model":"gpt-5","messages":[]}`,
			`{"id":"x","choices":[],"usage":{"prompt_tokens":7,"completion_tokens":3,"pad":"`+strings.Repeat("a", 70<<10)+`"},"service_tier":"priority"}`),
		Entry("a chat completion that reports no tier", "/v1/chat/completions", `{"model":"gpt-5","messages":[]}`,
			`{"id":"x","choices":[],"usage":{"prompt_tokens":7,"completion_tokens":3,"pad":"`+strings.Repeat("a", 70<<10)+`"}}`),
		Entry("a response", "/v1/responses", `{"model":"gpt-6-astra","input":"hi"}`,
			`{"id":"resp_1","object":"response","status":"completed","service_tier":"priority","output":[],`+
				`"usage":{"input_tokens":7,"output_tokens":3,"pad":"`+strings.Repeat("a", 70<<10)+`"}}`),
	)

	It("does not record the tier of a provider that is not of type openai: its tier names are its own", func(ctx SpecContext) {
		answer = `{"id":"x","service_tier":"on_demand","choices":[],"usage":{"prompt_tokens":7,"completion_tokens":3}}`
		r := tierOf(ctx, "custom", "/v1/chat/completions", `{"model":"gpt-5","messages":[]}`)
		Expect(r.ServiceTier).To(BeEmpty())
		Expect(r.InputKnown).To(BeTrue())
	})

	// The budget counter of the gateway prices the reported tier: at priority, one call costs $0.02,
	// which reaches a $0.015 limit, so the next call is refused.
	DescribeTable("charges the budget counter at the price of the reported tier",
		func(ctx SpecContext, tier string, secondStatus int) {
			answer = `{"id":"x","service_tier":"` + tier + `","choices":[],"usage":{"prompt_tokens":7,"completion_tokens":3}}`
			l := &gateway.Limit{Unit: gateway.USD, Amount: money.MustParse("0.015"), Window: 24 * time.Hour, Generation: "g1"}
			url, material := serve(ctx, "openai", l)
			status, _ := post(ctx, url, material, "/v1/chat/completions", `{"model":"gpt-5","messages":[]}`)
			Expect(status).To(Equal(http.StatusOK))
			status, _ = post(ctx, url, material, "/v1/chat/completions", `{"model":"gpt-5","messages":[]}`)
			Expect(status).To(Equal(secondStatus))
		},
		Entry("default: $0.01, room for a second call", "default", http.StatusOK),
		Entry("priority: twice the price", "priority", http.StatusTooManyRequests),
		Entry("a tier the table does not know: the highest price", "turbo", http.StatusTooManyRequests),
	)
})
