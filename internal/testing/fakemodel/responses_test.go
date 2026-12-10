// SPDX-License-Identifier: Apache-2.0

package fakemodel_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/testing/fakemodel"
)

// astra is a script of two tool calls in sequence, each turn with a reasoning item, then text.
func astra() fakemodel.Script {
	return fakemodel.Script{Model: "gpt-6-astra", Turns: []fakemodel.Turn{
		{
			ToolCalls: []fakemodel.ToolCall{{Name: "get_weather", Arguments: map[string]any{"city": "Oslo"}}},
			Usage:     fakemodel.Usage{InputTokens: 100, CachedInputTokens: 40, OutputTokens: 30, ReasoningTokens: 20},
		},
		{
			When:      fakemodel.When{ToolResult: fakemodel.AnyTool, AssistantTurns: intPtr(1)},
			ToolCalls: []fakemodel.ToolCall{{Name: "get_time", Arguments: map[string]any{"zone": "CET"}}},
			Usage:     fakemodel.Usage{InputTokens: 200, OutputTokens: 30, ReasoningTokens: 10},
		},
		{
			When:  fakemodel.When{ToolResult: fakemodel.AnyTool, AssistantTurns: intPtr(2)},
			Text:  "It is cold and late.",
			Usage: fakemodel.Usage{InputTokens: 300, OutputTokens: 8},
		},
	}}
}

var _ = Describe("Responses API", func() {
	var (
		srv *fakemodel.Server
		ts  *httptest.Server
	)
	BeforeEach(func() {
		srv, ts = start(astra())
	})

	user := map[string]any{"type": "message", "role": "user", "content": []any{map[string]any{"type": "input_text", "text": "go"}}}
	body := func(input []any, extra map[string]any) map[string]any {
		b := map[string]any{
			"model": "gpt-6-astra", "input": input, "store": false,
			"tools": []any{map[string]any{"type": "function", "name": "get_weather"}, map[string]any{"type": "function", "name": "get_time"}},
		}
		for k, v := range extra {
			b[k] = v
		}
		return b
	}
	send := func(ctx SpecContext, b map[string]any) (int, map[string]any) {
		GinkgoHelper()
		resp := post(ctx, ts.URL+"/v1/responses", b)
		var out map[string]any
		decode(resp, &out)
		return resp.StatusCode, out
	}
	items := func(out map[string]any) []map[string]any {
		GinkgoHelper()
		var res []map[string]any
		for _, it := range out["output"].([]any) {
			res = append(res, it.(map[string]any))
		}
		return res
	}
	// answer is what a stateless client sends next: the output items of the response, and the result
	// of every call.
	answer := func(input []any, out map[string]any) []any {
		GinkgoHelper()
		for _, it := range items(out) {
			input = append(input, it)
			if it["type"] == "function_call" {
				input = append(input, map[string]any{"type": "function_call_output", "call_id": it["call_id"], "output": "ok"})
			}
		}
		return input
	}
	// events reads the SSE events of a streamed request.
	events := func(ctx SpecContext, b map[string]any) []event {
		GinkgoHelper()
		b["stream"] = true
		resp := post(ctx, ts.URL+"/v1/responses", b)
		DeferCleanup(resp.Body.Close)
		Expect(resp.StatusCode).To(Equal(http.StatusOK))
		Expect(resp.Header.Get("Content-Type")).To(Equal("text/event-stream"))
		evs, err := readSSE(resp.Body)
		Expect(err).NotTo(HaveOccurred())
		for _, e := range evs {
			Expect(e.data).NotTo(Equal("[DONE]"))
		}
		return evs
	}
	names := func(evs []event) []string {
		var out []string
		for _, e := range evs {
			out = append(out, e.name)
		}
		return out
	}
	errMessage := func(out map[string]any) string {
		GinkgoHelper()
		e := out["error"].(map[string]any)
		Expect(e).To(HaveKeyWithValue("type", "invalid_request_error"))
		return e["message"].(string)
	}

	It("answers a JSON request with a reasoning item, a function_call and the usage", func(ctx SpecContext) {
		code, out := send(ctx, body([]any{user}, nil))
		Expect(code).To(Equal(http.StatusOK), "%v", out)
		Expect(out).To(HaveKeyWithValue("object", "response"))
		Expect(out).To(HaveKeyWithValue("status", "completed"))
		got := items(out)
		Expect(got).To(HaveLen(2))
		Expect(got[0]).To(HaveKeyWithValue("type", "reasoning"))
		Expect(got[0]["summary"]).To(BeEmpty())
		Expect(got[0]["id"]).NotTo(BeEmpty())
		Expect(got[0]["encrypted_content"]).NotTo(BeEmpty())
		Expect(got[1]).To(HaveKeyWithValue("type", "function_call"))
		Expect(got[1]).To(HaveKeyWithValue("name", "get_weather"))
		Expect(got[1]).To(HaveKeyWithValue("arguments", `{"city":"Oslo"}`))
		Expect(got[1]["call_id"]).NotTo(BeEmpty())
		Expect(out["usage"]).To(Equal(map[string]any{
			"input_tokens": 100.0, "input_tokens_details": map[string]any{"cached_tokens": 40.0},
			"output_tokens": 30.0, "output_tokens_details": map[string]any{"reasoning_tokens": 20.0},
			"total_tokens": 130.0,
		}))
	})

	It("streams a tool call and ends with response.completed carrying the usage, without [DONE]", func(ctx SpecContext) {
		evs := events(ctx, body([]any{user}, nil))
		Expect(names(evs)).To(Equal([]string{
			"response.created",
			"response.output_item.added", "response.output_item.done", // the reasoning item
			"response.output_item.added",
			"response.function_call_arguments.delta", "response.function_call_arguments.delta",
			"response.function_call_arguments.done",
			"response.output_item.done",
			"response.completed",
		}))
		var args string
		for _, e := range evs {
			var d struct {
				Type      string         `json:"type"`
				Delta     string         `json:"delta"`
				Arguments string         `json:"arguments"`
				Item      map[string]any `json:"item"`
				Response  map[string]any `json:"response"`
			}
			Expect(json.Unmarshal([]byte(e.data), &d)).To(Succeed())
			Expect(d.Type).To(Equal(e.name))
			switch e.name {
			case "response.function_call_arguments.delta":
				args += d.Delta
			case "response.function_call_arguments.done":
				Expect(d.Arguments).To(Equal(args))
				Expect(args).To(Equal(`{"city":"Oslo"}`))
			case "response.created":
				Expect(d.Response).To(HaveKeyWithValue("status", "in_progress"))
			case "response.completed":
				Expect(d.Response).To(HaveKeyWithValue("status", "completed"))
				Expect(d.Response["usage"]).To(HaveKeyWithValue("total_tokens", 130.0))
				Expect(d.Response["usage"]).To(HaveKeyWithValue("output_tokens_details", map[string]any{"reasoning_tokens": 20.0}))
				Expect(d.Response["output"]).To(HaveLen(2))
			}
		}
	})

	It("streams text deltas for a final answer", func(ctx SpecContext) {
		in := []any{user}
		for range 2 {
			_, out := send(ctx, body(in, nil))
			in = answer(in, out)
		}
		evs := events(ctx, body(in, nil))
		var text string
		for _, e := range evs {
			if e.name == "response.output_text.delta" {
				var d struct{ Delta string }
				Expect(json.Unmarshal([]byte(e.data), &d)).To(Succeed())
				text += d.Delta
			}
		}
		Expect(text).To(Equal("It is cold and late."))
		Expect(names(evs)).To(HaveExactElements(
			"response.created", "response.output_item.added", "response.content_part.added",
			"response.output_text.delta", "response.output_text.delta", "response.output_text.delta", "response.output_text.delta", "response.output_text.delta",
			"response.output_text.done", "response.content_part.done", "response.output_item.done", "response.completed",
		))
	})

	It("ends a stream with response.failed when the script overloads it mid-stream", func(ctx SpecContext) {
		Expect(srv.Register(fakemodel.Script{
			Model: "gpt-6-astra", Faults: fakemodel.Faults{OverloadedMidStream: true}, Turns: []fakemodel.Turn{{Text: "a b c d"}},
		})).To(Succeed())
		evs := events(ctx, body([]any{user}, nil))
		Expect(evs[len(evs)-1].name).To(Equal("response.failed"))
		Expect(evs[len(evs)-1].data).To(ContainSubstring(`"status":"failed"`))
		Expect(names(evs)).NotTo(ContainElement("response.completed"))
	})

	It("cuts the output to max_output_tokens and ends with response.incomplete", func(ctx SpecContext) {
		Expect(srv.Register(fakemodel.Script{
			Model: "gpt-6-astra", Turns: []fakemodel.Turn{{Text: "a long answer that goes on", Usage: fakemodel.Usage{OutputTokens: 50}}},
		})).To(Succeed())
		evs := events(ctx, body([]any{user}, map[string]any{"max_output_tokens": 16}))
		last := evs[len(evs)-1]
		Expect(last.name).To(Equal("response.incomplete"))
		Expect(last.data).To(ContainSubstring(`"incomplete_details":{"reason":"max_output_tokens"}`))
		Expect(last.data).To(ContainSubstring(`"output_tokens":16`))
		Expect(last.data).NotTo(ContainSubstring("goes on"))
		var done event
		for _, e := range evs {
			if e.name == "response.output_item.done" {
				done = e
			}
		}
		Expect(done.data).To(ContainSubstring(`"status":"incomplete"`))

		code, out := send(ctx, body([]any{user}, map[string]any{"max_output_tokens": 16}))
		Expect(code).To(Equal(http.StatusOK))
		Expect(out).To(HaveKeyWithValue("status", "incomplete"))
		Expect(out["usage"]).To(HaveKeyWithValue("output_tokens", BeNumerically("==", 16)))
		got := items(out)
		Expect(got[len(got)-1]).To(HaveKeyWithValue("status", "incomplete"))
	})

	It("answers an unknown model with the OpenAI error", func(ctx SpecContext) {
		code, out := send(ctx, body([]any{user}, map[string]any{"model": "nope"}))
		Expect(code).To(Equal(http.StatusNotFound))
		Expect(out["error"]).To(HaveKeyWithValue("code", "model_not_found"))
	})

	It("accepts any body when strict mode is off", func(ctx SpecContext) {
		code, out := send(ctx, map[string]any{"model": "gpt-6-astra", "input": "go", "previous_response_id": "resp_x"})
		Expect(code).To(Equal(http.StatusOK), "%v", out)
	})

	Describe("strict mode", func() {
		BeforeEach(func() { srv.SetStrictResponses(true) })

		It("refuses a body whose store is not exactly false", func(ctx SpecContext) {
			for name, b := range map[string]map[string]any{
				"absent": {"model": "gpt-6-astra", "input": "go"},
				"true":   {"model": "gpt-6-astra", "input": "go", "store": true},
				"null":   {"model": "gpt-6-astra", "input": "go", "store": nil},
				"string": {"model": "gpt-6-astra", "input": "go", "store": "false"},
			} {
				code, out := send(ctx, b)
				Expect(code).To(Equal(http.StatusBadRequest), name)
				Expect(errMessage(out)).To(ContainSubstring("store"), name)
			}
			Expect(srv.Requests()).To(HaveLen(4), "a refused request is still recorded")
		})

		It("refuses previous_response_id", func(ctx SpecContext) {
			code, out := send(ctx, body([]any{user}, map[string]any{"previous_response_id": "resp_fake_1"}))
			Expect(code).To(Equal(http.StatusBadRequest))
			Expect(errMessage(out)).To(ContainSubstring("previous_response_id"))
		})

		It("refuses a function_call_output whose reasoning item is not in the input", func(ctx SpecContext) {
			_, first := send(ctx, body([]any{user}, nil))
			Expect(items(first)).To(HaveLen(2))

			By("the client drops the reasoning item")
			call := items(first)[1]
			in := []any{user, call, map[string]any{"type": "function_call_output", "call_id": call["call_id"], "output": "ok"}}
			code, out := send(ctx, body(in, nil))
			Expect(code).To(Equal(http.StatusBadRequest))
			Expect(errMessage(out)).To(And(
				ContainSubstring("reasoning"), ContainSubstring(items(first)[0]["id"].(string)), ContainSubstring(call["call_id"].(string)),
			))

			By("it takes the same input with the reasoning item")
			code, out = send(ctx, body(answer([]any{user}, first), nil))
			Expect(code).To(Equal(http.StatusOK), "%v", out)
		})

		It("keeps the reasoning of two scripts apart when they share generated call IDs", func(ctx SpecContext) {
			Expect(srv.Register(fakemodel.Script{Model: "plain", Turns: []fakemodel.Turn{
				{ToolCalls: []fakemodel.ToolCall{{Name: "get_weather"}}},
				{When: fakemodel.When{ToolResult: fakemodel.AnyTool, AssistantTurns: intPtr(1)}, Text: "done"},
			}})).To(Succeed())
			_, first := send(ctx, body([]any{user}, nil))
			Expect(items(first)[0]).To(HaveKeyWithValue("type", "reasoning"))

			pb := func(in []any) map[string]any { return body(in, map[string]any{"model": "plain"}) }
			_, call := send(ctx, pb([]any{user}))
			Expect(items(call)).To(HaveLen(1))
			Expect(items(call)[0]["call_id"]).To(Equal(items(first)[1]["call_id"]))
			code, out := send(ctx, pb(answer([]any{user}, call)))
			Expect(code).To(Equal(http.StatusOK), "%v", out)
		})

		It("refuses a reasoning item without encrypted_content", func(ctx SpecContext) {
			_, first := send(ctx, body([]any{user}, nil))
			for name, mutate := range map[string]func(map[string]any){
				"missing": func(it map[string]any) { delete(it, "encrypted_content") },
				"empty":   func(it map[string]any) { it["encrypted_content"] = "" },
				"null":    func(it map[string]any) { it["encrypted_content"] = nil },
			} {
				in := answer([]any{user}, first)
				rs := map[string]any{}
				for k, v := range in[1].(map[string]any) {
					rs[k] = v
				}
				mutate(rs)
				in[1] = rs
				code, out := send(ctx, body(in, nil))
				Expect(code).To(Equal(http.StatusBadRequest), name)
				Expect(errMessage(out)).To(And(ContainSubstring("encrypted_content"), ContainSubstring("reasoning.encrypted_content")), name)
			}
		})

		It("refuses an item_reference", func(ctx SpecContext) {
			code, out := send(ctx, body([]any{user, map[string]any{"type": "item_reference", "id": "rs_fake_0"}}, nil))
			Expect(code).To(Equal(http.StatusBadRequest))
			Expect(errMessage(out)).To(ContainSubstring("item_reference"))
		})

		It("replays two tool calls in sequence, with the reasoning items and the results sent back each turn", func(ctx SpecContext) {
			in := []any{user}
			var calls []string
			for turn := range 2 {
				code, out := send(ctx, body(in, nil))
				Expect(code).To(Equal(http.StatusOK), "turn %d: %v", turn, out)
				got := items(out)
				Expect(got).To(HaveLen(2))
				Expect(got[0]).To(HaveKeyWithValue("type", "reasoning"))
				calls = append(calls, got[1]["name"].(string))
				in = answer(in, out)
			}
			Expect(calls).To(Equal([]string{"get_weather", "get_time"}))

			code, out := send(ctx, body(in, nil))
			Expect(code).To(Equal(http.StatusOK), "%v", out)
			got := items(out)
			Expect(got).To(HaveLen(1))
			Expect(got[0]).To(HaveKeyWithValue("type", "message"))
			Expect(got[0]["content"]).To(ConsistOf(HaveKeyWithValue("text", "It is cold and late.")))
			Expect(srv.Requests()).To(HaveLen(3))
		})
	})
})
