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

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/gateway"
	"github.com/stateracloud/koinon/internal/modelformat"
	"github.com/stateracloud/koinon/internal/modelgateway"
)

// Recorded Responses answers, in the shape of OpenAI's API reference (ResponseUsage, the streaming
// events; read 2026-12-10). input_tokens includes the cached tokens and output_tokens includes the
// reasoning tokens, as prompt_tokens and completion_tokens do on chat completions.
const (
	responsesUsage = `{"input_tokens":120,"input_tokens_details":{"cached_tokens":30},` +
		`"output_tokens":50,"output_tokens_details":{"reasoning_tokens":20},"total_tokens":170}`

	responsesJSON = `{"id":"resp_1","object":"response","created_at":1765324800,"status":"completed",` +
		`"error":null,"incomplete_details":null,"model":"gpt-6-astra","store":false,"output":[` +
		`{"id":"rs_1","type":"reasoning","summary":[],"encrypted_content":"opaque"},` +
		`{"id":"msg_1","type":"message","status":"completed","role":"assistant","content":[` +
		`{"type":"output_text","text":"the \"usage\" is fine","annotations":[]}]}],` +
		`"usage":` + responsesUsage + `}`

	// responsesHead is a stream up to its terminal event. A text delta that mentions "usage" must not
	// count: only the terminal event's response.usage does.
	responsesHead = "event: response.created\n" +
		`data: {"type":"response.created","sequence_number":0,"response":{"id":"resp_1","status":"in_progress","error":null,"usage":null}}` + "\n\n" +
		"event: response.in_progress\n" +
		`data: {"type":"response.in_progress","sequence_number":1,"response":{"id":"resp_1","status":"in_progress","usage":null}}` + "\n\n" +
		"event: response.output_item.added\n" +
		`data: {"type":"response.output_item.added","sequence_number":2,"output_index":0,"item":{"id":"msg_1","type":"message","status":"in_progress","role":"assistant","content":[]}}` + "\n\n" +
		"event: response.output_text.delta\n" +
		`data: {"type":"response.output_text.delta","sequence_number":3,"item_id":"msg_1","output_index":0,"content_index":0,"delta":"{\"usage\":{\"input_tokens\":999999}}"}` + "\n\n"

	responsesCompleted = "event: response.completed\n" +
		`data: {"type":"response.completed","sequence_number":4,"response":{"id":"resp_1","status":"completed","error":null,"usage":` + responsesUsage + `}}` + "\n\n"

	responsesIncomplete = "event: response.incomplete\n" +
		`data: {"type":"response.incomplete","sequence_number":4,"response":{"id":"resp_1","status":"incomplete",` +
		`"incomplete_details":{"reason":"max_output_tokens"},"error":null,"usage":` + responsesUsage + `}}` + "\n\n"

	responsesFailed = "event: response.failed\n" +
		`data: {"type":"response.failed","sequence_number":4,"response":{"id":"resp_1","status":"failed",` +
		`"error":{"code":"server_error","message":"The model failed."},"usage":` + responsesUsage + `}}` + "\n\n"
)

// The responses format (ADR 0069, amendment of 2026-12-10, decision 2): koinon-gateway keeps every
// request stateless, removes the tools OpenAI runs itself, and counts the usage of response.usage.
var _ = Describe("the responses format (#1824)", func() {
	type upstreamCall struct {
		path string
		raw  string
		body map[string]json.RawMessage
	}
	var (
		mu    sync.Mutex
		calls []upstreamCall
		recs  []gateway.UsageRecord
		// answer is what the upstream sends: a JSON body or an SSE stream.
		answer      string
		contentType string
	)

	BeforeEach(func() {
		calls, recs = nil, nil
		answer, contentType = responsesJSON, "application/json"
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

	// serve runs the model gateway in front of an upstream that records each request and sends answer.
	serve := func(ctx SpecContext) (string, string) {
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var body map[string]json.RawMessage
			raw, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(raw, &body)
			mu.Lock()
			calls = append(calls, upstreamCall{path: r.URL.Path, raw: string(raw), body: body})
			a, ct := answer, contentType
			mu.Unlock()
			w.Header().Set("Content-Type", ct)
			_, _ = io.WriteString(w, a)
		}))
		DeferCleanup(up.Close)
		keyFile := filepath.Join(GinkgoT().TempDir(), "key")
		Expect(os.WriteFile(keyFile, []byte("koinon_test_not-a-real-provider-key\n"), 0o600)).To(Succeed())
		gw := modelgateway.New(modelgateway.Options{Sink: func(r gateway.UsageRecord) {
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
		k, err := gateway.NewKey(gateway.AgentRef{Org: "acme", Name: "helper"})
		Expect(err).NotTo(HaveOccurred())
		cfg := gateway.ModelConfig{Keys: []gateway.Key{k.Key}}
		cfg.Providers = []gateway.Provider{{
			Org: "acme", Name: "p", Type: "openai", BaseURL: up.URL + "/v1", APIKeyFile: keyFile,
			Models: []gateway.Model{
				{Name: "gpt-6-astra", Format: modelformat.Responses, Price: &gateway.Price{Input: "1", Output: "1"}},
				{Name: "gpt-5", Format: modelformat.OpenAI, Price: &gateway.Price{Input: "1", Output: "1"}},
				{Name: "claude-x", Format: modelformat.Anthropic, Price: &gateway.Price{Input: "1", Output: "1"}},
			},
		}}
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

	It("is served on POST /v1/responses, a route of the table", func() {
		r, err := gateway.RenderingOf(gateway.Model{Format: modelformat.Responses})
		Expect(err).NotTo(HaveOccurred())
		Expect(r.Path).To(Equal("/v1/responses"))
		Expect(gateway.RoutePaths()).To(ContainElement("/v1/responses"))
	})

	It("passes the request to <provider URL>/responses and the answer back unchanged", func(ctx SpecContext) {
		url, material := serve(ctx)
		status, out := post(ctx, url, material, "/v1/responses", `{"model":"gpt-6-astra","input":"hi"}`)
		Expect(status).To(Equal(http.StatusOK))
		Expect(out).To(Equal(responsesJSON))
		Expect(upstreamCalls()).To(HaveLen(1))
		Expect(upstreamCalls()[0].path).To(Equal("/v1/responses"))
	})

	// testdata/opencode-responses.json is the last request of a turn with two tool calls, as OpenCode's
	// koinon-responses entry sent it (test/harnesses, "koinon-opencode with --model-format
	// responses"), with the instructions and the tool descriptions cut short. It sends each earlier item
	// again with its ID, and each reasoning item with its encrypted content.
	It("passes the body the harness's Responses entry sends after two tool calls", func(ctx SpecContext) {
		raw, err := os.ReadFile(filepath.Join("testdata", "opencode-responses.json"))
		Expect(err).NotTo(HaveOccurred())
		var sent map[string]json.RawMessage
		Expect(json.Unmarshal(raw, &sent)).To(Succeed())
		url, material := serve(ctx)
		status, out := post(ctx, url, material, "/v1/responses", string(raw))
		Expect(status).To(Equal(http.StatusOK), out)
		Expect(upstreamCalls()).To(HaveLen(1))
		got := upstreamCalls()[0].body
		Expect(got["input"]).To(MatchJSON(sent["input"]), "the conversation reaches the provider as the harness sent it")
		Expect(got["tools"]).To(MatchJSON(sent["tools"]))
		Expect(string(got["store"])).To(Equal("false"))
	})

	It("serves a model only on the route of its own format", func(ctx SpecContext) {
		url, material := serve(ctx)
		status, _ := post(ctx, url, material, "/v1/chat/completions", `{"model":"gpt-6-astra","messages":[]}`)
		Expect(status).To(Equal(http.StatusNotFound))
		status, _ = post(ctx, url, material, "/v1/responses", `{"model":"gpt-5","input":"hi"}`)
		Expect(status).To(Equal(http.StatusNotFound))
		Expect(upstreamCalls()).To(BeEmpty())
	})

	// The API's default is store: true, so the gateway sets the field on every request.
	DescribeTable("sets store: false on every upstream body",
		func(ctx SpecContext, body string) {
			url, material := serve(ctx)
			status, _ := post(ctx, url, material, "/v1/responses", body)
			Expect(status).To(Equal(http.StatusOK))
			Expect(upstreamCalls()).To(HaveLen(1))
			got := upstreamCalls()[0].body
			Expect(string(got["store"])).To(Equal("false"))
			for k := range got {
				if strings.EqualFold(k, "store") {
					Expect(k).To(Equal("store"), "no other spelling of store reaches the upstream")
				}
			}
		},
		Entry("the client omits store", `{"model":"gpt-6-astra","input":"hi"}`),
		Entry("the client sends store: true", `{"model":"gpt-6-astra","input":"hi","store":true}`),
		Entry("the client sends store: false", `{"model":"gpt-6-astra","input":"hi","store":false}`),
		Entry("the client sends store: null", `{"model":"gpt-6-astra","input":"hi","store":null}`),
		Entry("the client sends store as a string", `{"model":"gpt-6-astra","input":"hi","store":"true"}`),
		Entry("the client sends store twice, true last", `{"model":"gpt-6-astra","input":"hi","store":false,"store":true}`),
		Entry("the client sends Store in other casing", `{"model":"gpt-6-astra","input":"hi","Store":true,"STORE":true}`),
		Entry("a streamed request", `{"model":"gpt-6-astra","input":"hi","stream":true,"store":true}`),
	)

	// These fields need state at OpenAI or make OpenAI run the request without the gateway.
	DescribeTable("refuses a stateful field with 403 and sends nothing upstream",
		func(ctx SpecContext, field, value string) {
			url, material := serve(ctx)
			status, out := post(ctx, url, material, "/v1/responses",
				`{"model":"gpt-6-astra","input":"hi","`+field+`":`+value+`}`)
			Expect(status).To(Equal(http.StatusForbidden))
			Expect(out).To(ContainSubstring("is not allowed"))
			Expect(upstreamCalls()).To(BeEmpty())
			Expect(records()).To(BeEmpty())
		},
		Entry("previous_response_id", "previous_response_id", `"resp_0"`),
		Entry("conversation", "conversation", `"conv_0"`),
		Entry("conversation as an object", "conversation", `{"id":"conv_0"}`),
		Entry("background", "background", `true`),
		Entry("background: false is still refused", "background", `false`),
		Entry("prompt", "prompt", `{"id":"pmpt_0","version":"1"}`),
		Entry("previous_response_id: null, as the Anthropic row refuses a present field", "previous_response_id", `null`),
		Entry("previous_response_id in other casing", "Previous_Response_ID", `"resp_0"`),
	)

	// A stateless request carries its items in full: a reference names an item stored at the provider.
	DescribeTable("refuses an input item of a type the input list does not keep with 403 and sends nothing upstream",
		func(ctx SpecContext, input string) {
			url, material := serve(ctx)
			status, out := post(ctx, url, material, "/v1/responses",
				`{"model":"gpt-6-astra","input":`+input+`}`)
			Expect(status).To(Equal(http.StatusForbidden))
			Expect(out).To(ContainSubstring("refused: an input item of this type is not allowed"))
			Expect(upstreamCalls()).To(BeEmpty())
			Expect(records()).To(BeEmpty())
		},
		Entry("type item_reference", `[{"role":"user","content":"hi"},{"type":"item_reference","id":"msg_0"}]`),
		Entry("type in other casing", `[{"type":"Item_Reference","id":"msg_0"}]`),
		Entry("a type key in other casing", `[{"TYPE":"item_reference","id":"msg_0"}]`),
		Entry("no type and no role: the API reads it as a reference", `[{"id":"msg_0"}]`),
		Entry("type null and no role", `[{"type":null,"id":"rs_0"}]`),
		Entry("the type key twice, the reference first", `[{"type":"item_reference","type":"message","role":"user","content":"hi","id":"msg_0"}]`),
		Entry("the type key twice, both kept types", `[{"type":"message","type":"message","role":"user","content":"hi"}]`),
		Entry("the type key three times, a function call last",
			`[{"type":"message","type":"message","type":"function_call","call_id":"call_0","name":"read","arguments":"{}"}]`),
		Entry("the type key five times, a function call last",
			`[{"type":"message","type":"message","type":"message","type":"message","type":"function_call","call_id":"call_0","name":"read","arguments":"{}"}]`),
		Entry("a role key in other casing", `[{"id":"rs_1","Role":"user"}]`),
		Entry("role null", `[{"id":"rs_1","role":null}]`),
		Entry("a role that is not a string", `[{"id":"rs_1","role":1}]`),
		Entry("a type that is not a string", `[{"type":1,"role":"user","content":"hi"}]`),
		Entry("a message with only an ID", `[{"type":"message","id":"msg_1"}]`),
		Entry("an item with its own tools list", `[{"type":"additional_tools","role":"developer","tools":[{"type":"function","name":"x"}]}]`),
		Entry("a tool search output", `[{"type":"tool_search_output","tools":[]}]`),
		Entry("a provider tool call", `[{"type":"web_search_call","id":"ws_0","status":"completed"}]`),
		Entry("an input that is an object", `{"id":"msg_1"}`),
		Entry("an input that is a number", `1`),
		Entry("an input that is null", `null`),
		Entry("an untyped message without content", `[{"role":"user","id":"msg_1"}]`),
		Entry("a typed message without content", `[{"type":"message","role":"user","id":"msg_1"}]`),
		Entry("a message with content null", `[{"role":"user","content":null}]`),
		Entry("a message with a content key in other casing", `[{"role":"user","Content":"hi"}]`),
		Entry("a message with the content key twice", `[{"role":"user","content":"hi","content":"again"}]`),
		Entry("a function call without call_id", `[{"type":"function_call","id":"fc_0","name":"read","arguments":"{}"}]`),
		Entry("a custom tool call without call_id", `[{"type":"custom_tool_call","id":"ctc_0","name":"grep","input":"x"}]`),
		Entry("a function call output without call_id", `[{"type":"function_call_output","output":"ok"}]`),
		Entry("a custom tool call output without call_id", `[{"type":"custom_tool_call_output","output":"ok"}]`),
		Entry("a call_id that is empty", `[{"type":"function_call","call_id":"","name":"read","arguments":"{}"}]`),
		Entry("a call_id key in other casing", `[{"type":"function_call","Call_ID":"call_0","name":"read","arguments":"{}"}]`),
		Entry("the call_id key twice", `[{"type":"function_call","call_id":"call_0","call_id":"call_1","name":"read","arguments":"{}"}]`),
		Entry("an item that is not an object", `["hi"]`),
	)

	DescribeTable("refuses a reasoning input item without its encrypted_content with 403",
		func(ctx SpecContext, item string) {
			url, material := serve(ctx)
			status, out := post(ctx, url, material, "/v1/responses", `{"model":"gpt-6-astra","input":[`+item+`]}`)
			Expect(status).To(Equal(http.StatusForbidden))
			Expect(out).To(ContainSubstring("refused: a reasoning input item needs its encrypted_content"))
			Expect(upstreamCalls()).To(BeEmpty())
		},
		Entry("no encrypted_content", `{"type":"reasoning","id":"rs_0","summary":[]}`),
		Entry("encrypted_content null", `{"type":"reasoning","id":"rs_0","summary":[],"encrypted_content":null}`),
		Entry("encrypted_content empty", `{"type":"reasoning","id":"rs_0","summary":[],"encrypted_content":""}`),
		Entry("encrypted_content in other casing", `{"type":"reasoning","id":"rs_0","summary":[],"Encrypted_Content":"enc"}`),
		Entry("encrypted_content twice", `{"type":"reasoning","id":"rs_0","summary":[],"encrypted_content":"enc","encrypted_content":""}`),
	)

	DescribeTable("passes the input items a stateless client sends",
		func(ctx SpecContext, input string) {
			url, material := serve(ctx)
			status, _ := post(ctx, url, material, "/v1/responses", `{"model":"gpt-6-astra","input":`+input+`}`)
			Expect(status).To(Equal(http.StatusOK))
			Expect(upstreamCalls()).To(HaveLen(1))
		},
		Entry("a string", `"hi"`),
		Entry("a message without a type", `[{"role":"user","content":"hi"}]`),
		Entry("custom tool calls and outputs", `[{"type":"custom_tool_call","call_id":"c1","name":"grep","input":"x"},{"type":"custom_tool_call_output","call_id":"c1","output":"y"}]`),
		Entry("a full turn with reasoning and a tool call", `[
			{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]},
			{"type":"reasoning","id":"rs_0","encrypted_content":"enc","summary":[]},
			{"type":"function_call","id":"fc_0","call_id":"call_0","name":"read","arguments":"{}"},
			{"type":"function_call_output","call_id":"call_0","output":"ok"},
			{"type":"message","id":"msg_0","role":"assistant","content":[{"type":"output_text","text":"done"}]}]`),
	)

	// tool_choice must not name a tool that the provider runs: the gateway removes those tools.
	DescribeTable("refuses a tool_choice that names a tool type other than function or custom with 403",
		func(ctx SpecContext, choice string) {
			url, material := serve(ctx)
			status, out := post(ctx, url, material, "/v1/responses",
				`{"model":"gpt-6-astra","input":"hi","tool_choice":`+choice+`}`)
			Expect(status).To(Equal(http.StatusForbidden))
			Expect(out).To(ContainSubstring("refused: a tool_choice of this type is not allowed"))
			Expect(upstreamCalls()).To(BeEmpty())
		},
		Entry("web_search_preview", `{"type":"web_search_preview"}`),
		Entry("mcp", `{"type":"mcp","server_label":"x"}`),
		Entry("allowed_tools", `{"type":"allowed_tools","mode":"auto","tools":[{"type":"function","name":"read"}]}`),
		Entry("function in other casing", `{"type":"Function","name":"read"}`),
		Entry("a type key in other casing", `{"TYPE":"function","name":"read"}`),
		Entry("no type", `{"name":"read"}`),
		Entry("the type key twice", `{"type":"function","type":"file_search","name":"read"}`),
		Entry("a string mode that is not auto, none or required", `"web_search"`),
		Entry("a string mode in other casing", `"Auto"`),
		Entry("an array", `[{"type":"function","name":"read"}]`),
		Entry("a number", `1`),
	)

	DescribeTable("passes a tool_choice the harness sends",
		func(ctx SpecContext, choice string) {
			url, material := serve(ctx)
			status, _ := post(ctx, url, material, "/v1/responses",
				`{"model":"gpt-6-astra","input":"hi","tool_choice":`+choice+`}`)
			Expect(status).To(Equal(http.StatusOK))
			Expect(upstreamCalls()).To(HaveLen(1))
		},
		Entry("auto", `"auto"`),
		Entry("none", `"none"`),
		Entry("required", `"required"`),
		Entry("null", `null`),
		Entry("a function", `{"type":"function","name":"read"}`),
		Entry("a custom tool", `{"type":"custom","name":"grep"}`),
	)

	It("does not apply the responses input and tool_choice rules to the other formats", func() {
		for _, f := range []modelformat.Format{modelformat.OpenAI, modelformat.Anthropic} {
			r, err := gateway.RenderingOf(gateway.Model{Format: f})
			Expect(err).NotTo(HaveOccurred())
			Expect(r.InputItems).To(BeNil(), "%s", f)
			Expect(r.FullReasoning).To(BeFalse(), "%s", f)
			Expect(r.ToolChoice).To(BeNil(), "%s", f)
		}
	})

	It("keeps only the function and custom tools and drops every tool OpenAI runs itself", func(ctx SpecContext) {
		url, material := serve(ctx)
		status, _ := post(ctx, url, material, "/v1/responses", `{"model":"gpt-6-astra","input":"hi","tools":[
			{"type":"function","name":"read","parameters":{"type":"object","properties":{}}},
			{"type":"web_search"},
			{"type":"web_search_preview"},
			{"type":"file_search","vector_store_ids":["vs_1"]},
			{"type":"mcp","server_label":"x","server_url":"https://mcp.example.invalid"},
			{"type":"code_interpreter","container":{"type":"auto"}},
			{"type":"computer_use_preview","display_width":1,"display_height":1,"environment":"browser"},
			{"type":"shell"},
			{"type":"local_shell"},
			{"type":"image_generation"},
			{"type":"custom","name":"patch"},
			{"type":"Function","name":"cased"},
			{"name":"untyped"},
			{"type":"mcp","type":"function","name":"twice"}
		]}`)
		Expect(status).To(Equal(http.StatusOK))
		Expect(upstreamCalls()).To(HaveLen(1))
		var tools []map[string]json.RawMessage
		Expect(json.Unmarshal(upstreamCalls()[0].body["tools"], &tools)).To(Succeed())
		var names []string
		for _, t := range tools {
			var typ, name string
			Expect(json.Unmarshal(t["type"], &typ)).To(Succeed())
			_ = json.Unmarshal(t["name"], &name)
			Expect(typ).To(BeElementOf("function", "custom"))
			names = append(names, name)
		}
		// A tool with its type twice reaches the upstream with the one type the gateway read.
		Expect(names).To(Equal([]string{"read", "patch", "twice"}))
		Expect(upstreamCalls()[0].raw).NotTo(ContainSubstring(`"mcp"`))
	})

	It("refuses a tools value that is not a list of objects", func(ctx SpecContext) {
		url, material := serve(ctx)
		status, _ := post(ctx, url, material, "/v1/responses", `{"model":"gpt-6-astra","input":"hi","tools":[{"type":7}]}`)
		Expect(status).To(Equal(http.StatusBadRequest))
		Expect(upstreamCalls()).To(BeEmpty())
	})

	// The keep-list is per format: the anthropic row still keeps untyped and custom tools. Both read
	// the type key exactly, as the provider does, and refuse a refused field in any casing.
	It("keeps the anthropic keep-list, and reads tool types and refused fields as the provider does", func(ctx SpecContext) {
		answer = `{"type":"message","content":[],"usage":{"input_tokens":1,"output_tokens":1}}`
		url, material := serve(ctx)
		status, _ := post(ctx, url, material, "/v1/messages", `{"model":"claude-x","max_tokens":8,"messages":[],"tools":[
			{"name":"untyped"},
			{"type":"custom","name":"custom"},
			{"type":"function","name":"function"},
			{"type":"web_search_20250305","Type":"custom","name":"cased"},
			{"type":null,"name":"null_type"}
		]}`)
		Expect(status).To(Equal(http.StatusOK))
		Expect(upstreamCalls()).To(HaveLen(1))
		var tools []struct{ Name string }
		Expect(json.Unmarshal(upstreamCalls()[0].body["tools"], &tools)).To(Succeed())
		Expect(tools).To(Equal([]struct{ Name string }{{"untyped"}, {"custom"}, {"null_type"}}))
		Expect(upstreamCalls()[0].body).NotTo(HaveKey("store"), "store is a field of the responses row only")

		status, _ = post(ctx, url, material, "/v1/messages", `{"model":"claude-x","max_tokens":8,"messages":[],"MCP_Servers":[]}`)
		Expect(status).To(Equal(http.StatusForbidden))
		Expect(upstreamCalls()).To(HaveLen(1))
	})

	// The tools filter reads the key "tools". A key that differs only in casing is removed, as for
	// store: the upstream finds one tools list, and it is the filtered one.
	DescribeTable("removes a tools key in another casing",
		func(ctx SpecContext, path, body string, want []string) {
			if path == "/v1/messages" {
				answer = `{"type":"message","content":[],"usage":{"input_tokens":1,"output_tokens":1}}`
			}
			url, material := serve(ctx)
			status, _ := post(ctx, url, material, path, body)
			Expect(status).To(Equal(http.StatusOK))
			Expect(upstreamCalls()).To(HaveLen(1))
			up := upstreamCalls()[0].body
			for k := range up {
				Expect(k == "tools" || !strings.EqualFold(k, "tools")).To(BeTrue(), "the key %s reached the upstream", k)
			}
			var tools []struct{ Name string }
			if raw, ok := up["tools"]; ok {
				Expect(json.Unmarshal(raw, &tools)).To(Succeed())
			}
			var names []string
			for _, t := range tools {
				names = append(names, t.Name)
			}
			Expect(names).To(Equal(want))
		},
		Entry("responses, Tools only", "/v1/responses",
			`{"model":"gpt-6-astra","input":"hi","Tools":[{"type":"mcp","name":"m","server_label":"x"}]}`, []string(nil)),
		Entry("responses, TOOLS only", "/v1/responses",
			`{"model":"gpt-6-astra","input":"hi","TOOLS":[{"type":"web_search","name":"w"}]}`, []string(nil)),
		Entry("responses, tools and Tools", "/v1/responses",
			`{"model":"gpt-6-astra","input":"hi","tools":[{"type":"function","name":"f"}],"Tools":[{"type":"mcp","name":"m","server_label":"x"}]}`,
			[]string{"f"}),
		Entry("messages, Tools only", "/v1/messages",
			`{"model":"claude-x","max_tokens":8,"messages":[],"Tools":[{"type":"web_search_20250305","name":"w"}]}`, []string(nil)),
		Entry("messages, tools and tOOls", "/v1/messages",
			`{"model":"claude-x","max_tokens":8,"messages":[],"tools":[{"name":"u"}],"tOOls":[{"type":"web_search_20250305","name":"w"}]}`,
			[]string{"u"}),
	)

	// On the anthropic row a tool whose type is not a string is dropped, and the rest of the request
	// goes on; the responses row refuses the request (above).
	It("drops an anthropic tool whose type is not a string and keeps the others", func(ctx SpecContext) {
		answer = `{"type":"message","content":[],"usage":{"input_tokens":1,"output_tokens":1}}`
		url, material := serve(ctx)
		status, _ := post(ctx, url, material, "/v1/messages", `{"model":"claude-x","max_tokens":8,"messages":[],"tools":[
			{"type":7,"name":"number_type"},
			{"type":{"x":1},"name":"object_type"},
			{"type":"custom","name":"custom"},
			{"name":"untyped"}
		]}`)
		Expect(status).To(Equal(http.StatusOK))
		Expect(upstreamCalls()).To(HaveLen(1))
		var tools []struct{ Name string }
		Expect(json.Unmarshal(upstreamCalls()[0].body["tools"], &tools)).To(Succeed())
		Expect(tools).To(Equal([]struct{ Name string }{{"custom"}, {"untyped"}}))
	})

	// A null tools value is an empty list: the upstream gets an empty tools list.
	DescribeTable("sends a null tools value as an empty list",
		func(ctx SpecContext, path, body string) {
			if path == "/v1/messages" {
				answer = `{"type":"message","content":[],"usage":{"input_tokens":1,"output_tokens":1}}`
			}
			url, material := serve(ctx)
			status, _ := post(ctx, url, material, path, body)
			Expect(status).To(Equal(http.StatusOK))
			Expect(upstreamCalls()).To(HaveLen(1))
			Expect(upstreamCalls()[0].body).To(HaveKeyWithValue("tools", json.RawMessage(`[]`)))
		},
		Entry("messages", "/v1/messages", `{"model":"claude-x","max_tokens":8,"messages":[],"tools":null}`),
		Entry("responses", "/v1/responses", `{"model":"gpt-6-astra","input":"hi","tools":null}`),
	)

	It("records max_output_tokens as the request's output limit", func(ctx SpecContext) {
		url, material := serve(ctx)
		status, _ := post(ctx, url, material, "/v1/responses", `{"model":"gpt-6-astra","input":"hi","max_output_tokens":4096}`)
		Expect(status).To(Equal(http.StatusOK))
		Eventually(records).Should(HaveLen(1))
		Expect(records()[0].MaxTokens).To(Equal(int64(4096)))
	})

	// usage is the record's view of responsesUsage: disjoint buckets, so input excludes the cached
	// tokens and output excludes the reasoning tokens.
	expectUsage := func(r gateway.UsageRecord) {
		Expect(r.Format).To(Equal(modelformat.Responses))
		Expect(r.InputKnown).To(BeTrue())
		Expect(r.InputTokens).To(Equal(int64(90)))
		Expect(r.CacheReadTokens).To(Equal(int64(30)))
		Expect(r.CacheWriteTokens).To(BeZero())
		Expect(r.OutputKnown).To(BeTrue())
		Expect(r.OutputTokens).To(Equal(int64(30)))
		Expect(r.ReasoningKnown).To(BeTrue())
		Expect(r.ReasoningTokens).To(Equal(int64(20)))
	}

	It("records the usage of a JSON answer", func(ctx SpecContext) {
		url, material := serve(ctx)
		status, _ := post(ctx, url, material, "/v1/responses", `{"model":"gpt-6-astra","input":"hi"}`)
		Expect(status).To(Equal(http.StatusOK))
		Eventually(records).Should(HaveLen(1))
		r := records()[0]
		expectUsage(r)
		Expect(r.Stream).To(BeFalse())
		Expect(r.Error).To(BeEmpty())
	})

	DescribeTable("records the usage of a stream's terminal event",
		func(ctx SpecContext, stream string, failed bool) {
			answer, contentType = stream, "text/event-stream"
			url, material := serve(ctx)
			status, out := post(ctx, url, material, "/v1/responses", `{"model":"gpt-6-astra","input":"hi","stream":true}`)
			Expect(status).To(Equal(http.StatusOK))
			Expect(out).To(Equal(stream))
			Eventually(records).Should(HaveLen(1))
			r := records()[0]
			expectUsage(r)
			Expect(r.Stream).To(BeTrue())
			if failed {
				Expect(r.Error).To(Equal("Upstream"))
			} else {
				Expect(r.Error).To(BeEmpty())
			}
		},
		Entry("response.completed, no [DONE]", responsesHead+responsesCompleted, false),
		Entry("response.completed, then [DONE]", responsesHead+responsesCompleted+"data: [DONE]\n\n", false),
		// An incomplete response ended as the API ends it (max_output_tokens, a content filter), as a
		// chat completion with finish_reason "length" does: its usage is the bill, and it is not failed.
		Entry("response.incomplete", responsesHead+responsesIncomplete, false),
		Entry("response.failed: failed, with the usage it carries", responsesHead+responsesFailed, true),
	)

	// A terminal event carries the whole response: every output item, the encrypted reasoning, and the
	// echoed instructions and tools. An agent that pads its instructions, or a long answer, makes the
	// event's one data line larger than the line the tap holds; its usage is still the bill.
	DescribeTable("records the usage of a terminal event larger than one MiB",
		func(ctx SpecContext, event string) {
			stream := responsesHead + event
			answer, contentType = stream, "text/event-stream"
			url, material := serve(ctx)
			status, out := post(ctx, url, material, "/v1/responses", `{"model":"gpt-6-astra","input":"hi","stream":true}`)
			Expect(status).To(Equal(http.StatusOK))
			Expect(out).To(HaveLen(len(stream)))
			Eventually(records).Should(HaveLen(1))
			r := records()[0]
			expectUsage(r)
			Expect(r.Error).To(BeEmpty())
		},
		Entry("usage before a large output", "event: response.completed\n"+
			`data: {"type":"response.completed","sequence_number":4,"response":{"id":"resp_1","status":"completed","usage":`+
			responsesUsage+`,"output":[{"type":"message","content":[{"type":"output_text","text":"`+
			strings.Repeat("a \\\"usage\\\": {} ", 1<<17)+`"}]}]}}`+"\n\n"),
		Entry("usage after large instructions and output", "event: response.completed\n"+
			`data: {"type":"response.completed","sequence_number":4,"response":{"id":"resp_1","status":"completed",`+
			`"instructions":"`+strings.Repeat("x", 2<<20)+`","tools":[{"type":"function","name":"f","parameters":{"usage":{"input_tokens":7}}}],`+
			`"output":[{"type":"message","content":[{"type":"output_text","text":"`+strings.Repeat("}]{[\\\"", 1<<17)+`"}]}],`+
			`"usage":`+responsesUsage+`}}`+"\n\n"),
		Entry("type after the response", "event: response.incomplete\n"+
			`data: {"sequence_number":4,"response":{"id":"resp_1","status":"incomplete","instructions":"`+
			strings.Repeat("y", 2<<20)+`","usage":`+responsesUsage+`},"type":"response.incomplete"}`+"\n\n"),
	)

	It("marks a large response.failed failed, with the usage it carries", func(ctx SpecContext) {
		answer, contentType = responsesHead+"event: response.failed\n"+
			`data: {"type":"response.failed","sequence_number":4,"response":{"id":"resp_1","status":"failed",`+
			`"instructions":"`+strings.Repeat("z", 2<<20)+`","error":{"code":"server_error","message":"x"},"usage":`+
			responsesUsage+`}}`+"\n\n", "text/event-stream"
		url, material := serve(ctx)
		status, _ := post(ctx, url, material, "/v1/responses", `{"model":"gpt-6-astra","input":"hi","stream":true}`)
		Expect(status).To(Equal(http.StatusOK))
		Eventually(records).Should(HaveLen(1))
		r := records()[0]
		expectUsage(r)
		Expect(r.Error).To(Equal("Upstream"))
	})

	It("does not read the usage of a large event that is not terminal", func(ctx SpecContext) {
		answer, contentType = responsesHead+"event: response.in_progress\n"+
			`data: {"type":"response.in_progress","sequence_number":4,"response":{"id":"resp_1","instructions":"`+
			strings.Repeat("x", 2<<20)+`","usage":`+responsesUsage+`}}`+"\n\n", "text/event-stream"
		url, material := serve(ctx)
		status, _ := post(ctx, url, material, "/v1/responses", `{"model":"gpt-6-astra","input":"hi","stream":true}`)
		Expect(status).To(Equal(http.StatusOK))
		Eventually(records).Should(HaveLen(1))
		r := records()[0]
		Expect(r.Error).To(Equal("Upstream"))
		Expect(r.InputKnown).To(BeFalse())
	})

	// Each response.usage is a whole object: a detail it does not carry is zero, not the value of an
	// earlier event. A stale cached count made the input negative.
	It("reads each terminal event's usage whole, so a stale cached count cannot make the input negative", func(ctx SpecContext) {
		answer, contentType = responsesHead+responsesCompleted+"event: response.failed\n"+
			`data: {"type":"response.failed","sequence_number":5,"response":{"id":"resp_1","status":"failed",`+
			`"usage":{"input_tokens":1,"output_tokens":2}}}`+"\n\n", "text/event-stream"
		url, material := serve(ctx)
		status, _ := post(ctx, url, material, "/v1/responses", `{"model":"gpt-6-astra","input":"hi","stream":true}`)
		Expect(status).To(Equal(http.StatusOK))
		Eventually(records).Should(HaveLen(1))
		r := records()[0]
		Expect(r.InputTokens).To(Equal(int64(1)))
		Expect(r.CacheReadTokens).To(BeZero())
		Expect(r.OutputTokens).To(Equal(int64(2)))
		Expect(r.ReasoningTokens).To(BeZero())
	})

	It("marks a stream cut before its terminal event failed", func(ctx SpecContext) {
		answer, contentType = responsesHead, "text/event-stream"
		url, material := serve(ctx)
		status, _ := post(ctx, url, material, "/v1/responses", `{"model":"gpt-6-astra","input":"hi","stream":true}`)
		Expect(status).To(Equal(http.StatusOK))
		Eventually(records).Should(HaveLen(1))
		r := records()[0]
		Expect(r.Error).To(Equal("Upstream"))
		Expect(r.InputKnown).To(BeFalse(), "a text delta's \"usage\" is not the usage")
		Expect(r.OutputKnown).To(BeFalse())
	})

	It("marks a stream with an error event failed", func(ctx SpecContext) {
		answer, contentType = responsesHead+"event: error\n"+
			`data: {"type":"error","code":"server_error","message":"x","sequence_number":4}`+"\n\n", "text/event-stream"
		url, material := serve(ctx)
		status, _ := post(ctx, url, material, "/v1/responses", `{"model":"gpt-6-astra","input":"hi","stream":true}`)
		Expect(status).To(Equal(http.StatusOK))
		Eventually(records).Should(HaveLen(1))
		Expect(records()[0].Error).To(Equal("Upstream"))
	})

	// A body that is not one JSON value is malformed: the tap must not fail on it, and it reads no
	// usage from it.
	DescribeTable("reads no usage from a malformed JSON body, in every format",
		func(ctx SpecContext, path, model string) {
			answer = `]]{"usage":{"input_tokens":5,"output_tokens":5,"prompt_tokens":5,"completion_tokens":5}}`
			url, material := serve(ctx)
			status, out := post(ctx, url, material, path, `{"model":"`+model+`","input":"hi","messages":[]}`)
			Expect(status).To(Equal(http.StatusOK))
			Expect(out).To(Equal(answer))
			Eventually(records).Should(HaveLen(1))
			r := records()[0]
			Expect(r.Error).To(Equal("Upstream"))
			Expect(r.InputKnown).To(BeFalse())
			Expect(r.OutputKnown).To(BeFalse())
		},
		Entry("responses", "/v1/responses", "gpt-6-astra"),
		Entry("chat completions", "/v1/chat/completions", "gpt-5"),
		Entry("messages", "/v1/messages", "claude-x"),
	)

	// A data line longer than one MiB is scanned as it passes, not parsed whole. The scan must read the
	// event as the parse of a short line does (encoding/json: the last of two equal keys wins, and a
	// malformed line is no event). PAD marks where the large text goes; the same stream without it is
	// short.
	DescribeTable("reads a terminal event larger than one MiB as it reads a short one",
		func(ctx SpecContext, stream string, wantUsage bool, wantError string) {
			recordOf := func(s string) gateway.UsageRecord {
				mu.Lock()
				recs = nil
				answer, contentType = s, "text/event-stream"
				mu.Unlock()
				url, material := serve(ctx)
				status, out := post(ctx, url, material, "/v1/responses", `{"model":"gpt-6-astra","input":"hi","stream":true}`)
				Expect(status).To(Equal(http.StatusOK))
				Expect(out).To(HaveLen(len(s)))
				Eventually(records).Should(HaveLen(1))
				return records()[0]
			}
			small := recordOf(strings.ReplaceAll(stream, "PAD", ""))
			big := recordOf(strings.ReplaceAll(stream, "PAD", strings.Repeat("x", 2<<20)))
			for _, r := range []gateway.UsageRecord{small, big} {
				Expect(r.Error).To(Equal(wantError))
				if wantUsage {
					expectUsage(r)
				} else {
					Expect(r.InputKnown).To(BeFalse())
					Expect(r.OutputKnown).To(BeFalse())
				}
			}
			type tokens struct {
				in, out, cacheRead, cacheWrite, reasoning int64
				inKnown, outKnown, reasoningKnown         bool
			}
			of := func(r gateway.UsageRecord) tokens {
				return tokens{
					r.InputTokens, r.OutputTokens, r.CacheReadTokens, r.CacheWriteTokens, r.ReasoningTokens,
					r.InputKnown, r.OutputKnown, r.ReasoningKnown,
				}
			}
			Expect(of(big)).To(Equal(of(small)))
		},
		Entry("two usage objects in the response: the last", responsesHead+
			`data: {"type":"response.completed","response":{"usage":{"input_tokens":1,"output_tokens":1},"instructions":"PAD","usage":`+
			responsesUsage+`}}`+"\n\n", true, ""),
		Entry("two types: the last, terminal", responsesHead+
			`data: {"type":"response.in_progress","response":{"instructions":"PAD","usage":`+responsesUsage+`},"type":"response.completed"}`+"\n\n",
			true, ""),
		Entry("two types: the last, not terminal", responsesHead+
			`data: {"type":"response.completed","response":{"instructions":"PAD","usage":`+responsesUsage+`},"type":"response.in_progress"}`+"\n\n",
			false, "Upstream"),
		Entry("a line without its last brace: no event", responsesHead+
			`data: {"type":"response.completed","response":{"instructions":"PAD","usage":`+responsesUsage+`}`+"\n\n",
			false, "Upstream"),
		Entry("a line that starts with closing brackets: no event", responsesHead+
			`data: ]]{"type":"response.completed","response":{"instructions":"PAD","usage":`+responsesUsage+`}}`+"\n\n",
			false, "Upstream"),
		Entry("an error event after the terminal event: failed", responsesHead+responsesCompleted+
			`data: {"type":"error","code":"server_error","message":"PAD"}`+"\n\n",
			true, "Upstream"),
	)
})
