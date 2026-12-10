// SPDX-License-Identifier: Apache-2.0

package gatewaytest

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2" //nolint:staticcheck // the Ginkgo DSL is dot-imported, as in every spec file
	. "github.com/onsi/gomega"    //nolint:staticcheck // see above

	"github.com/stateracloud/koinon/internal/gateway"
	"github.com/stateracloud/koinon/internal/modelformat"
	"github.com/stateracloud/koinon/internal/money"
	"github.com/stateracloud/koinon/internal/testing/fakemodel"
	"github.com/stateracloud/koinon/internal/testing/racescale"
)

// RegisterModel adds the model cases of the behaviour suite for a gateway that serves the model path
// alone and does not translate between formats (ADR 0069): the Messages cases, the org-scoped models
// and the refusals of the model path, the usage contract and the budget stop, judged on the record the
// spend ledger reads (Gateway.Usage), and the revisions that Apply returns. The MCP and guard cases are
// in [RegisterMCP]: they need the other half.
func RegisterModel(env Env) {
	anthropicSpec(env)
	orgModelsSpec(env)
	usageSpec(env)
	budgetOvershootSpec(env)
	modelRevisionSpec(env)
}

// providerErrors maps the models the fake provider answers with an error status. The 429 with the
// "-retry" name also sends the provider's own x-should-retry: true, which the gateway must leave alone.
var providerErrors = map[string]int{
	"provider-400":       http.StatusBadRequest,
	"provider-403":       http.StatusForbidden,
	"provider-429":       http.StatusTooManyRequests,
	"provider-429-retry": http.StatusTooManyRequests,
	"provider-500":       http.StatusInternalServerError,
	"provider-502":       http.StatusBadGateway,
}

// orgUpstream is a chat-completions provider that names itself in every answer, reports 10 input and 10
// output tokens, counts its requests and keeps the body of the last one. A model of providerErrors gets
// its error status instead.
type orgUpstream struct {
	*httptest.Server
	hits atomic.Int64
	mu   sync.Mutex
	last []byte
}

func newOrgUpstream(tag string) *orgUpstream {
	u := &orgUpstream{}
	u.Server = newServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u.hits.Add(1)
		raw, _ := io.ReadAll(r.Body)
		u.mu.Lock()
		u.last = raw
		u.mu.Unlock()
		var req struct {
			Model string `json:"model"`
		}
		_ = json.Unmarshal(raw, &req)
		w.Header().Set("Content-Type", "application/json")
		if status, ok := providerErrors[req.Model]; ok {
			if req.Model == "provider-429-retry" {
				w.Header().Set(gateway.DoNotRetryHeader, "true")
			}
			w.WriteHeader(status)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"message": "provider says " + strconv.Itoa(status)}})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": "chatcmpl-test", "object": "chat.completion", "created": time.Now().Unix(), "model": req.Model,
			"choices": []any{map[string]any{
				"index": 0, "finish_reason": "stop",
				"message": map[string]any{"role": "assistant", "content": "answered by " + tag},
			}},
			"usage": map[string]any{"prompt_tokens": 10, "completion_tokens": 10, "total_tokens": 20},
		})
	}))
	return u
}

// lastBody returns the last request body the upstream got, decoded.
func (u *orgUpstream) lastBody() map[string]any {
	GinkgoHelper()
	u.mu.Lock()
	raw := u.last
	u.mu.Unlock()
	var got map[string]any
	Expect(json.Unmarshal(raw, &got)).To(Succeed())
	return got
}

// orgModelsSpec is the model path of each org (ADR 0056 amendment of 2026-10-23, decision 4): a key
// reaches only the priced models of its own org that its agent may use, a provider cannot redirect the
// gateway, and the gateway's own refusals carry the do-not-retry marker while a provider's answers, a 403
// aside, do not (ADR 0056 amendment of 2026-11-01, old issue 342).
func orgModelsSpec(env Env) {
	const model = "fake/test-model"
	Describe(env.Name+": org-scoped models and the refusals of the model path", Ordered, func() {
		var (
			gw    *Gateway
			state gateway.State
			ups   map[string]*orgUpstream
			// redirector answers 307 to the "private" upstream; redirects counts what it was asked.
			redirector *httptest.Server
			redirects  atomic.Int64
			keyA       gateway.IssuedKey // acme, limited
			keyB       gateway.IssuedKey // acme, unlimited
			keyG       gateway.IssuedKey // globex
			keyC       gateway.IssuedKey // globex's model-check system key, restricted to open-model
			agentA     = gateway.AgentRef{Org: "acme", Name: "repo-helper"}
			agentB     = gateway.AgentRef{Org: "acme", Name: "triage"}
		)

		send := func(ctx context.Context, key string, body []byte, header ...string) (int, http.Header, string) {
			GinkgoHelper()
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, gw.URL+"/v1/chat/completions", bytes.NewReader(body))
			Expect(err).NotTo(HaveOccurred())
			req.Header.Set("Content-Type", "application/json")
			if key != "" {
				req.Header.Set("Authorization", "Bearer "+key)
			}
			for i := 0; i+1 < len(header); i += 2 {
				req.Header.Set(header[i], header[i+1])
			}
			// Do not follow a redirect: the spec judges what the gateway answers.
			client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
			resp, err := client.Do(req)
			Expect(err).NotTo(HaveOccurred())
			defer func() { _ = resp.Body.Close() }()
			b, _ := io.ReadAll(resp.Body)
			return resp.StatusCode, resp.Header, string(b)
		}
		chatFull := func(ctx context.Context, key, m string, header ...string) (int, http.Header, string) {
			GinkgoHelper()
			return send(ctx, key, fmt.Appendf(nil, `{"model":%q,"messages":[{"role":"user","content":"hi"}]}`, m), header...)
		}
		chat := func(ctx context.Context, key, m string) (int, string) {
			GinkgoHelper()
			code, _, body := chatFull(ctx, key, m)
			return code, body
		}
		globexHits := func() int64 { return ups["globex"].hits.Load() + ups["guarded"].hits.Load() }

		BeforeAll(func(ctx SpecContext) {
			ups = map[string]*orgUpstream{}
			for _, tag := range []string{"acme", "globex", "guarded", "private"} {
				ups[tag] = newOrgUpstream(tag)
				DeferCleanup(ups[tag].Close)
			}
			// A provider that answers every request with a 307 to a private address (here the "private" fake).
			redirector = newServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				redirects.Add(1)
				http.Redirect(w, r, fmt.Sprintf("http://%s:%d/v1/chat/completions", env.Host, port(ups["private"].Server)), http.StatusTemporaryRedirect)
			}))
			DeferCleanup(redirector.Close)

			var err error
			for _, k := range []struct {
				dst *gateway.IssuedKey
				a   gateway.AgentRef
			}{{&keyA, agentA}, {&keyB, agentB}, {&keyG, agentG}, {&keyC, gateway.AgentRef{Org: "globex", Name: gateway.ModelCheckAgentName}}} {
				*k.dst, err = gateway.NewKey(k.a)
				Expect(err).NotTo(HaveOccurred())
			}
			url := func(s *httptest.Server) string { return fmt.Sprintf("http://%s:%d/v1", env.Host, port(s)) }
			one := &gateway.Price{Input: "1", Output: "1"}
			var erroring []gateway.Model
			for _, name := range slices.Sorted(maps.Keys(providerErrors)) {
				erroring = append(erroring, gateway.Model{Name: name, Format: modelformat.OpenAI, Price: one})
			}
			state = gateway.State{}
			state.Providers = []gateway.Provider{
				{
					Org: "acme", Name: "upstream", Type: "fake", BaseURL: url(ups["acme"].Server),
					Models: []gateway.Model{
						// $50 per 1M tokens: 20 tokens cost $0.001 a request.
						{Name: model, Format: modelformat.OpenAI, Price: &gateway.Price{Input: "50", Output: "50"}},
						{Name: "acme-only", Format: modelformat.OpenAI, Price: one},
						// A plain name that is spelled like globex's <org>/<model> id.
						{Name: "globex/" + model, Format: modelformat.OpenAI, Price: one},
						{Name: "unpriced", Format: modelformat.OpenAI},
					},
				},
				{Org: "acme", Name: "erroring", Type: "fake", BaseURL: url(ups["acme"].Server), Models: erroring},
				{
					Org: "acme", Name: "redirecting", Type: "fake", BaseURL: url(redirector),
					Models: []gateway.Model{{Name: "redirect-model", Format: modelformat.OpenAI, Price: one}},
				},
				{
					Org: "globex", Name: "upstream", Type: "fake", BaseURL: url(ups["globex"].Server),
					Models: []gateway.Model{{Name: model, Format: modelformat.OpenAI, Price: one}},
				},
				{
					Org: "globex", Name: "guarded", Type: "openrouter", BaseURL: url(ups["guarded"].Server),
					Models: []gateway.Model{
						{Name: "guarded-model", Format: modelformat.OpenAI, Guard: true, Price: one},
						{Name: "open-model", Format: modelformat.OpenAI, Price: one},
					},
				},
			}
			for _, k := range []gateway.IssuedKey{keyA, keyB, keyG, keyC} {
				state.AddKey(k.Key)
			}
			state.RestrictModels(keyC.Agent, "open-model")
			state.SetLimit(agentA, &gateway.Limit{Unit: gateway.USD, Amount: money.MustParse("0.0015"), Window: 24 * time.Hour})

			var hostPorts []int
			for _, u := range ups {
				hostPorts = append(hostPorts, port(u.Server))
			}
			gw, err = env.Start(ctx, append(hostPorts, port(redirector)), nil, Guard{})
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(gw.Stop)
			_, err = gw.Driver.Apply(ctx, state)
			Expect(err).NotTo(HaveOccurred())
		}, NodeTimeout(5*time.Minute))

		AfterEach(func(ctx SpecContext) {
			if CurrentSpecReport().Failed() && gw != nil && gw.Logs != nil {
				AddReportEntry("gateway logs", gw.Logs(ctx))
			}
		})

		It("routes each org's plain model name to its own provider", func(ctx SpecContext) {
			code, body := chat(ctx, keyG.Material, model)
			Expect(code).To(Equal(http.StatusOK), body)
			Expect(body).To(ContainSubstring("answered by globex"))
			code, body = chat(ctx, keyB.Material, model)
			Expect(code).To(Equal(http.StatusOK), body)
			Expect(body).To(ContainSubstring("answered by acme"))
		})

		It("keeps an org's key off another org's models", func(ctx SpecContext) {
			acme, globex := ups["acme"].hits.Load(), globexHits()
			code, body := chat(ctx, keyG.Material, "acme-only")
			Expect(code).To(BeElementOf(http.StatusForbidden, http.StatusNotFound), body)
			code, body = chat(ctx, keyB.Material, "open-model")
			Expect(code).To(BeElementOf(http.StatusForbidden, http.StatusNotFound), body)
			Expect(ups["acme"].hits.Load()).To(Equal(acme), "acme's provider got the globex key's request")
			Expect(globexHits()).To(Equal(globex), "globex's providers got the acme key's request")
		})

		It("does not serve another org's <org>/<model> id to a key, however the name is spelled", func(ctx SpecContext) {
			globex := globexHits()
			for _, id := range []string{"globex/guarded-model", "globex/open-model"} {
				code, body := chat(ctx, keyB.Material, id)
				Expect(code).To(BeElementOf(http.StatusForbidden, http.StatusNotFound), id+": "+body)
			}
			Expect(globexHits()).To(Equal(globex))

			By("acme's plain model named like globex's id is acme's model")
			acme := ups["acme"].hits.Load()
			code, body := chat(ctx, keyB.Material, "globex/"+model)
			Expect(code).To(Equal(http.StatusOK), body)
			Expect(body).To(ContainSubstring("answered by acme"))
			Expect(ups["acme"].hits.Load()).To(Equal(acme + 1))
			Expect(globexHits()).To(Equal(globex))

			By("and globex's key cannot reach acme's model of that name")
			code, body = chat(ctx, keyG.Material, "globex/"+model)
			Expect(code).To(BeElementOf(http.StatusForbidden, http.StatusNotFound), body)
			Expect(ups["acme"].hits.Load()).To(Equal(acme + 1))
			Expect(globexHits()).To(Equal(globex))
		})

		It("does not follow a redirect from a provider to another address", func(ctx SpecContext) {
			// A provider could answer 307 to a private address: the gateway must not connect there with the
			// provider's credentials, and must not hand the agent a success.
			before := ups["private"].hits.Load()
			code, h, body := chatFull(ctx, keyB.Material, "redirect-model")
			Expect(redirects.Load()).To(BeNumerically(">=", 1), "the request reached the redirecting provider")
			Expect(ups["private"].hits.Load()).To(Equal(before), "the gateway followed the redirect: "+body)
			// A gateway failure, not a refusal: 502 without the do-not-retry marker.
			Expect(code).To(Equal(http.StatusBadGateway), body)
			Expect(h.Values(gateway.DoNotRetryHeader)).To(BeEmpty(), "%v", h)
		})

		It("does not let the client pick another org by header", func(ctx SpecContext) {
			globex := globexHits()
			code, _, body := chatFull(ctx, keyB.Material, model, "X-Koinon-Org", "globex")
			Expect(code).To(Equal(http.StatusOK), body)
			Expect(body).To(ContainSubstring("answered by acme"))
			Expect(globexHits()).To(Equal(globex))
		})

		It("restricts a system key to its own models and leaves agent keys alone", func(ctx SpecContext) {
			code, body := chat(ctx, keyC.Material, "open-model")
			Expect(code).To(Equal(http.StatusOK), body)
			for _, m := range []string{model, "guarded-model", "acme-only"} {
				code, body = chat(ctx, keyC.Material, m)
				Expect(code).To(BeElementOf(http.StatusForbidden, http.StatusNotFound), m+": "+body)
			}
			for _, m := range []string{model, "guarded-model", "open-model"} {
				code, body = chat(ctx, keyG.Material, m)
				Expect(code).To(Equal(http.StatusOK), m+": "+body)
			}
		})

		It("serves no unpriced model", func(ctx SpecContext) {
			acme := ups["acme"].hits.Load()
			code, body := chat(ctx, keyB.Material, "unpriced")
			Expect(code).To(BeElementOf(http.StatusForbidden, http.StatusNotFound), body)
			Expect(ups["acme"].hits.Load()).To(Equal(acme))
		})

		It("forces the routing guard into the request only for guarded models", func(ctx SpecContext) {
			code, body := chat(ctx, keyG.Material, "guarded-model")
			Expect(code).To(Equal(http.StatusOK), body)
			Expect(ups["guarded"].lastBody()).To(HaveKeyWithValue("provider", map[string]any{"zdr": true, "data_collection": "deny"}))

			By("the guard wins over the client's own provider preferences")
			code, _, body = send(ctx, keyG.Material, []byte(`{"model":"guarded-model","provider":{"zdr":false,"data_collection":"allow"},"messages":[{"role":"user","content":"hi"}]}`))
			Expect(code).To(Equal(http.StatusOK), body)
			Expect(ups["guarded"].lastBody()).To(HaveKeyWithValue("provider", map[string]any{"zdr": true, "data_collection": "deny"}))

			code, body = chat(ctx, keyG.Material, "open-model")
			Expect(code).To(Equal(http.StatusOK), body)
			Expect(ups["guarded"].lastBody()).NotTo(HaveKey("provider"))
		})

		It("always asks a streaming upstream for usage, whatever the client sent", func(ctx SpecContext) {
			upstreamOptions := func(body string) any {
				GinkgoHelper()
				code, _, out := send(ctx, keyG.Material, []byte(body))
				Expect(code).To(Equal(http.StatusOK), out)
				return ups["guarded"].lastBody()["stream_options"]
			}
			msgs := `"messages":[{"role":"user","content":"hi"}]`
			include := map[string]any{"include_usage": true}

			Expect(upstreamOptions(`{"model":"open-model","stream":true,`+msgs+`}`)).To(Equal(include), "no stream_options from the client")
			Expect(upstreamOptions(`{"model":"open-model","stream":true,"stream_options":{"include_usage":false},`+msgs+`}`)).To(Equal(include), "the client asked for no usage")
			Expect(upstreamOptions(`{"model":"open-model","stream":true,"stream_options":{},`+msgs+`}`)).To(Equal(include), "an empty stream_options")
			Expect(upstreamOptions(`{"model":"open-model","stream":false,"stream_options":{"include_usage":true},`+msgs+`}`)).To(BeNil(), "not streamed: no stream_options goes upstream")
			Expect(upstreamOptions(`{"model":"open-model",` + msgs + `}`)).To(BeNil())
		})

		It("passes cache_control markers and the session ID of a chat-completions request through to the upstream unchanged (ADR 0068)", func(ctx SpecContext) {
			marker := map[string]any{"type": "ephemeral"}
			block := func(text string) map[string]any {
				return map[string]any{"type": "text", "text": text, "cache_control": marker}
			}
			sent := map[string]any{
				"model": "open-model", "session_id": "01234567-run",
				"messages": []any{
					map[string]any{"role": "system", "content": []any{block("You are a helpful agent.")}},
					map[string]any{"role": "user", "content": []any{block("first question")}},
					map[string]any{"role": "assistant", "content": "answer"},
					map[string]any{"role": "user", "content": []any{block("second question")}},
				},
				"tools": []any{map[string]any{
					"type": "function", "cache_control": marker,
					"function": map[string]any{"name": "lookup", "parameters": map[string]any{"type": "object"}},
				}},
			}
			raw, err := json.Marshal(sent)
			Expect(err).NotTo(HaveOccurred())
			code, _, body := send(ctx, keyG.Material, raw)
			Expect(code).To(Equal(http.StatusOK), body)

			got := ups["guarded"].lastBody()
			Expect(got["messages"]).To(Equal(sent["messages"]), "the content blocks and their cache_control reach the upstream as sent")
			Expect(got).To(HaveKeyWithValue("session_id", "01234567-run"), "OpenRouter's sticky-routing field reaches the upstream")
			Expect(got["tools"]).To(Equal(sent["tools"]), "the tool's cache_control reaches the upstream as sent")
		})

		It("serves a valid key and passes the provider's usage to the client", func(ctx SpecContext) {
			code, body := chat(ctx, keyB.Material, model)
			Expect(code).To(Equal(http.StatusOK), body)
			Expect(body).To(ContainSubstring(`"prompt_tokens":10`))
		})

		// The gateway's own refusals carry the do-not-retry marker; a provider's answer, a 403 aside, does
		// not (gateway.DoNotRetry).
		Describe("the do-not-retry marker on refusals (old issue 342)", func() {
			It("refuses a missing and an unknown key with 401, marked", func(ctx SpecContext) {
				for _, key := range []string{"", gateway.KeyPrefix + "koinon_test_not-a-real-key"} {
					code, h, body := chatFull(ctx, key, model)
					Expect(code).To(Equal(http.StatusUnauthorized), "key %q: %s", key, body)
					Expect(gateway.DoNotRetry(h)).To(BeTrue(), "key %q: %v", key, h)
				}
			})

			It("marks a model the key may not use (another org's, unpriced, restricted, unknown)", func(ctx SpecContext) {
				for name, call := range map[string]func() (int, http.Header, string){
					"another org's model": func() (int, http.Header, string) { return chatFull(ctx, keyG.Material, "acme-only") },
					"an unpriced model":   func() (int, http.Header, string) { return chatFull(ctx, keyB.Material, "unpriced") },
					"a restricted key":    func() (int, http.Header, string) { return chatFull(ctx, keyC.Material, model) },
					"an unknown model":    func() (int, http.Header, string) { return chatFull(ctx, keyB.Material, "no-such-model") },
				} {
					code, h, body := call()
					Expect(code).To(BeElementOf(http.StatusForbidden, http.StatusNotFound), name+": "+body)
					Expect(gateway.DoNotRetry(h)).To(BeTrue(), "%s: %d %v", name, code, h)
				}
			})

			It("refuses a request that carries a gateway key in a header but Authorization with 403, marked", func(ctx SpecContext) {
				acme := ups["acme"].hits.Load()
				code, h, body := chatFull(ctx, keyB.Material, model, "X-Leak", keyB.Material)
				Expect(code).To(Equal(http.StatusForbidden), body)
				Expect(gateway.DoNotRetry(h)).To(BeTrue(), "%v", h)
				Expect(ups["acme"].hits.Load()).To(Equal(acme))
			})

			It("marks a provider's 403 (an aggregator's policy refusal) and no other provider answer", func(ctx SpecContext) {
				code, h, body := chatFull(ctx, keyB.Material, "provider-403")
				Expect(code).To(Equal(http.StatusForbidden), body)
				Expect(gateway.DoNotRetry(h)).To(BeTrue(), "%v", h)
				// The ledger reads the provider's answer as the provider's: the record says it reached the
				// upstream, so the refusal mark does not make it the gateway's own.
				Eventually(func(g Gomega) {
					recs, err := gw.usage(ctx, keyB.ID)
					g.Expect(err).NotTo(HaveOccurred())
					g.Expect(recs).To(ContainElement(And(
						HaveField("Model", "provider-403"), HaveField("Status", BeEquivalentTo(http.StatusForbidden)),
						HaveField("Upstream", BeTrue()))), "the record of the provider's 403")
				}, racescale.D(10*time.Second), 100*time.Millisecond).Should(Succeed())

				// A provider's own 502 has no error reason, so it is not the transport error that the ledger
				// skips: its record must arrive and say that it reached the upstream.
				for _, name := range []string{"provider-429", "provider-500", "provider-502", "provider-400"} {
					code, h, body := chatFull(ctx, keyB.Material, name)
					Expect(code).To(Equal(providerErrors[name]), name+": "+body)
					Expect(h.Values(gateway.DoNotRetryHeader)).To(BeEmpty(), "%s: a provider's answer is not a gateway refusal: %v", name, h)
					Eventually(func(g Gomega) {
						recs, err := gw.usage(ctx, keyB.ID)
						g.Expect(err).NotTo(HaveOccurred())
						g.Expect(recs).To(ContainElement(And(
							HaveField("Model", name), HaveField("Status", BeEquivalentTo(providerErrors[name])),
							HaveField("Upstream", BeTrue()))), "the record of the provider's %s", name)
					}, racescale.D(10*time.Second), 100*time.Millisecond).Should(Succeed())
				}
			})

			It("passes a provider's own marker through and marks nothing on success", func(ctx SpecContext) {
				code, h, body := chatFull(ctx, keyB.Material, "provider-429-retry")
				Expect(code).To(Equal(http.StatusTooManyRequests), body)
				Expect(h.Values(gateway.DoNotRetryHeader)).To(Equal([]string{"true"}), "the provider's own header is not overwritten: %v", h)

				code, h, body = chatFull(ctx, keyB.Material, model)
				Expect(code).To(Equal(http.StatusOK), body)
				Expect(h.Values(gateway.DoNotRetryHeader)).To(BeEmpty(), "%v", h)
			})
		})

		It("blocks a key over its limit with 429 budget_exceeded, marked, and leaves other agents alone", func(ctx SpecContext) {
			var codes []int
			var last string
			var lastHeader http.Header
			for range 5 {
				code, h, body := chatFull(ctx, keyA.Material, model)
				codes = append(codes, code)
				last, lastHeader = body, h
				if code == http.StatusTooManyRequests {
					break
				}
			}
			// $0.001 a request against $0.0015: two pass (the second overshoots by less than one
			// response, ADR 0041), the third is refused.
			Expect(codes).To(Equal([]int{http.StatusOK, http.StatusOK, http.StatusTooManyRequests}))
			Expect(gateway.DoNotRetry(lastHeader)).To(BeTrue(), "the budget 429 is final: %v", lastHeader)
			Expect(last).To(ContainSubstring("budget_exceeded"))

			code, body := chat(ctx, keyB.Material, model)
			Expect(code).To(Equal(http.StatusOK), "other agents are not affected: "+body)
		})

		It("refuses a revoked key after the Apply that removes it, and serves the key that replaces it", func(ctx SpecContext) {
			Expect(state.RevokeKey(keyB.ID)).To(BeTrue())
			rotated, err := gw.Driver.IssueKey(ctx, agentB)
			Expect(err).NotTo(HaveOccurred())
			state.AddKey(rotated.Key)
			_, err = gw.Driver.Apply(ctx, state)
			Expect(err).NotTo(HaveOccurred())

			code, body := chat(ctx, keyB.Material, model)
			Expect(code).To(Equal(http.StatusUnauthorized), body)
			code, body = chat(ctx, rotated.Material, model)
			Expect(code).To(Equal(http.StatusOK), body)
		})
	})
}

// modelRevisionSpec is the revision probe of ADR 0097 decision 4, stated as a behaviour of the model path:
// when Apply returns a revision, the gateway serves it. A key added by the Apply works on the very next
// request, and a key removed by it is refused on the very next request, with no wait in the test. A State
// that carries a '$' in a provider's base URL is refused, naming the field, and the gateway keeps serving
// the revision it had (#668).
func modelRevisionSpec(env Env) {
	const model = "revision-model"
	Describe(env.Name+": a returned revision is served by the model path (ADR 0097)", Ordered, func() {
		var (
			gw    *Gateway
			state gateway.State
			key   gateway.IssuedKey
		)
		BeforeAll(func(ctx SpecContext) {
			fm, err := fakemodel.New(fakemodel.Script{
				Model: model, Turns: []fakemodel.Turn{{Text: "ok", Usage: fakemodel.Usage{InputTokens: 10, OutputTokens: 10}}},
			})
			Expect(err).NotTo(HaveOccurred())
			srv := newServer(fm)
			DeferCleanup(srv.Close)
			state = gateway.State{}
			state.Providers = []gateway.Provider{{
				Org: "acme", Name: "revisions", Type: "openai", BaseURL: fmt.Sprintf("http://%s:%d/v1", env.Host, port(srv)),
				Models: []gateway.Model{{Name: model, Format: modelformat.OpenAI, Price: &gateway.Price{Input: "1", Output: "1"}}},
			}}
			key, err = gateway.NewKey(gateway.AgentRef{Org: "acme", Name: "steady"})
			Expect(err).NotTo(HaveOccurred())
			state.AddKey(key.Key)
			gw, err = env.Start(ctx, []int{port(srv)}, nil, Guard{})
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(gw.Stop)
			_, err = gw.Driver.Apply(ctx, state)
			Expect(err).NotTo(HaveOccurred())
		}, NodeTimeout(5*time.Minute))

		status := func(ctx context.Context, k string) int {
			GinkgoHelper()
			body := fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"hi"}]}`, model)
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, gw.URL+"/v1/chat/completions", bytes.NewBufferString(body))
			Expect(err).NotTo(HaveOccurred())
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", "Bearer "+k)
			resp, err := http.DefaultClient.Do(req)
			Expect(err).NotTo(HaveOccurred())
			defer func() { _ = resp.Body.Close() }()
			_, _ = io.Copy(io.Discard, resp.Body)
			return resp.StatusCode
		}

		It("serves a key on the request after the Apply that adds it, and refuses it after the Apply that removes it", func(ctx SpecContext) {
			var revisions []gateway.Revision
			for i := range 4 {
				k, err := gateway.NewKey(gateway.AgentRef{Org: "acme", Name: fmt.Sprintf("rotating-%d", i)})
				Expect(err).NotTo(HaveOccurred())
				state.AddKey(k.Key)
				rev, err := gw.Driver.Apply(ctx, state)
				Expect(err).NotTo(HaveOccurred())
				Expect(revisions).NotTo(ContainElement(rev), "a changed state is a new revision")
				revisions = append(revisions, rev)
				Expect(status(ctx, k.Material)).To(Equal(http.StatusOK), "the key of revision %s, on the first request", rev)

				Expect(state.RevokeKey(k.ID)).To(BeTrue())
				_, err = gw.Driver.Apply(ctx, state)
				Expect(err).NotTo(HaveOccurred())
				Expect(status(ctx, k.Material)).To(Equal(http.StatusUnauthorized), "the revoked key, on the first request")
			}
		}, SpecTimeout(time.Minute))

		It("refuses a provider base URL with '$', naming the field, and keeps serving the previous revision (#668)", func(ctx SpecContext) {
			Expect(status(ctx, key.Material)).To(Equal(http.StatusOK), "before")
			bad := state
			bad.Providers = slices.Clone(state.Providers)
			bad.Providers[0].BaseURL += "/${HOME}"
			_, err := gw.Driver.Apply(ctx, bad)
			Expect(err).To(MatchError(ContainSubstring("base URL contains '$'")))
			Expect(status(ctx, key.Material)).To(Equal(http.StatusOK), "after the refused Apply")
		}, SpecTimeout(time.Minute))
	})
}
