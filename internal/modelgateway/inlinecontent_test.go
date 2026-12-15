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

// Inline content only (ADR 0069, amendment of 2026-12-10, decision 2): koinon-gateway accepts file and
// image content inline only (data: URL or base64). It refuses a remote URL or a provider file ID, as it
// refuses stored item references, on all three formats.
var _ = Describe("file and image content is accepted inline only", func() {
	const (
		refusedInline = "refused: file and image content is accepted inline only (data: URL or base64)"
		refusedPart   = "refused: a content part of this type is not allowed"
		png           = "data:image/png;base64,iVBORw0KGgo="
	)
	var (
		mu    sync.Mutex
		calls int
		recs  []gateway.UsageRecord
	)
	BeforeEach(func() { calls, recs = 0, nil })
	upstreamCalls := func() int {
		mu.Lock()
		defer mu.Unlock()
		return calls
	}
	records := func() []gateway.UsageRecord {
		mu.Lock()
		defer mu.Unlock()
		return append([]gateway.UsageRecord(nil), recs...)
	}

	serve := func(ctx SpecContext) (string, string) {
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			mu.Lock()
			calls++
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"id":"x","choices":[],"usage":{"prompt_tokens":1,"completion_tokens":1}}`)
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
		price := &gateway.Price{Input: "1", Output: "1"}
		cfg := gateway.ModelConfig{Keys: []gateway.Key{k.Key}, Providers: []gateway.Provider{{
			Org: "acme", Name: "p", Type: "openai", BaseURL: up.URL + "/v1", APIKeyFile: keyFile,
			Models: []gateway.Model{
				{Name: "gpt-5", Format: modelformat.OpenAI, Price: price},
				{Name: "gpt-6-astra", Format: modelformat.Responses, Price: price},
				{Name: "claude-x", Format: modelformat.Anthropic, Price: price},
			},
		}}}
		_, err = gw.ApplyModel(ctx, cfg)
		Expect(err).NotTo(HaveOccurred())
		return srv.URL, k.Material
	}
	post := func(ctx SpecContext, path, body string) (int, string) {
		url, material := serve(ctx)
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

	// The request bodies of each format, with the content given.
	chat := func(content string) string {
		return `{"model":"gpt-5","messages":[{"role":"user","content":` + content + `}]}`
	}
	responses := func(input string) string { return `{"model":"gpt-6-astra","input":` + input + `}` }
	responsesMessage := func(content string) string {
		return responses(`[{"role":"user","content":` + content + `}]`)
	}
	messages := func(content string) string {
		return `{"model":"claude-x","max_tokens":16,"messages":[{"role":"user","content":` + content + `}]}`
	}
	q := func(v string) string { b, _ := json.Marshal(v); return string(b) }

	refuses := func(ctx SpecContext, path, body, text string) {
		status, out := post(ctx, path, body)
		Expect(status).To(Equal(http.StatusForbidden), out)
		Expect(out).To(ContainSubstring(text))
		Expect(upstreamCalls()).To(BeZero())
		Expect(records()).To(BeEmpty())
	}

	DescribeTable("refuses a remote URL or a provider file ID with 403 and sends nothing upstream",
		func(ctx SpecContext, path, body string) { refuses(ctx, path, body, refusedInline) },
		// Chat completions.
		Entry("chat: an https image URL", "/v1/chat/completions",
			chat(`[{"type":"image_url","image_url":{"url":"https://example.com/a.png"}}]`)),
		Entry("chat: an http image URL", "/v1/chat/completions",
			chat(`[{"type":"text","text":"see"},{"type":"image_url","image_url":{"url":"http://example.com/a.png","detail":"low"}}]`)),
		Entry("chat: an image URL given as a string", "/v1/chat/completions",
			chat(`[{"type":"image_url","image_url":"https://example.com/a.png"}]`)),
		Entry("chat: a URL of another scheme", "/v1/chat/completions",
			chat(`[{"type":"image_url","image_url":{"url":"ftp://example.com/a.png"}}]`)),
		Entry("chat: a file ID", "/v1/chat/completions", chat(`[{"type":"file","file":{"file_id":"file-abc"}}]`)),
		Entry("chat: a file ID beside inline data", "/v1/chat/completions",
			chat(`[{"type":"file","file":{"file_data":`+q(png)+`,"file_id":"file-abc"}}]`)),
		Entry("chat: a file ID in another casing", "/v1/chat/completions",
			chat(`[{"type":"file","file":{"file_data":`+q(png)+`,"File_Id":"file-abc"}}]`)),
		Entry("chat: a file URL", "/v1/chat/completions",
			chat(`[{"type":"file","file":{"file_url":"https://example.com/a.pdf"}}]`)),
		Entry("chat: file data that is a URL, which a provider may fetch", "/v1/chat/completions",
			chat(`[{"type":"file","file":{"filename":"a.pdf","file_data":"https://example.com/a.pdf"}}]`)),
		Entry("chat: a file ID that is an empty string", "/v1/chat/completions",
			chat(`[{"type":"file","file":{"file_data":`+q(png)+`,"file_id":""}}]`)),
		Entry("chat: in an earlier message of the conversation", "/v1/chat/completions",
			`{"model":"gpt-5","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"https://example.com/a.png"}}]},`+
				`{"role":"assistant","content":"ok"},{"role":"user","content":"and now?"}]}`),
		// Responses.
		Entry("responses: an https image URL", "/v1/responses",
			responsesMessage(`[{"type":"input_image","image_url":"https://example.com/a.png"}]`)),
		Entry("responses: an image file ID", "/v1/responses",
			responsesMessage(`[{"type":"input_image","file_id":"file-abc"}]`)),
		Entry("responses: an image file ID beside an inline URL", "/v1/responses",
			responsesMessage(`[{"type":"input_image","image_url":`+q(png)+`,"file_id":"file-abc"}]`)),
		Entry("responses: a file URL", "/v1/responses",
			responsesMessage(`[{"type":"input_file","file_url":"https://example.com/a.pdf"}]`)),
		Entry("responses: a file ID", "/v1/responses", responsesMessage(`[{"type":"input_file","file_id":"file-abc"}]`)),
		Entry("responses: file data that is a URL", "/v1/responses",
			responsesMessage(`[{"type":"input_file","filename":"a.pdf","file_data":"https://example.com/a.pdf"}]`)),
		Entry("responses: file data that is neither a data: URL nor base64", "/v1/responses",
			responsesMessage(`[{"type":"input_file","filename":"a.pdf","file_data":"see example.com/a.pdf"}]`)),
		Entry("responses: a file ID in another casing", "/v1/responses",
			responsesMessage(`[{"type":"input_file","file_data":`+q(png)+`,"FILE_ID":"file-abc"}]`)),
		Entry("responses: in a typed message", "/v1/responses",
			responses(`[{"type":"message","role":"user","content":[{"type":"input_image","image_url":"https://example.com/a.png"}]}]`)),
		Entry("responses: in a function call output", "/v1/responses",
			responses(`[{"type":"function_call","call_id":"c1","name":"look","arguments":"{}"},`+
				`{"type":"function_call_output","call_id":"c1","output":[{"type":"input_image","image_url":"https://example.com/a.png"}]}]`)),
		Entry("responses: in a custom tool call output", "/v1/responses",
			responses(`[{"type":"custom_tool_call","call_id":"c1","name":"look","input":"x"},`+
				`{"type":"custom_tool_call_output","call_id":"c1","output":[{"type":"input_file","file_id":"file-abc"}]}]`)),
		// Messages.
		Entry("anthropic: an image of source url", "/v1/messages",
			messages(`[{"type":"image","source":{"type":"url","url":"https://example.com/a.png"}}]`)),
		Entry("anthropic: an image of source file", "/v1/messages",
			messages(`[{"type":"image","source":{"type":"file","file_id":"file_abc"}}]`)),
		Entry("anthropic: a document of source url", "/v1/messages",
			messages(`[{"type":"document","source":{"type":"url","url":"https://example.com/a.pdf"}}]`)),
		Entry("anthropic: a document of source file", "/v1/messages",
			messages(`[{"type":"document","source":{"type":"file","file_id":"file_abc"}}]`)),
		Entry("anthropic: in a tool result", "/v1/messages",
			`{"model":"claude-x","max_tokens":16,"messages":[`+
				`{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"look","input":{}}]},`+
				`{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":[`+
				`{"type":"image","source":{"type":"url","url":"https://example.com/a.png"}}]}]}]}`),
		Entry("anthropic: in a document made of content blocks", "/v1/messages",
			messages(`[{"type":"document","source":{"type":"content","content":[`+
				`{"type":"image","source":{"type":"url","url":"https://example.com/a.png"}}]}}]`)),
	)

	// Inline data is base64: a data: URL of the ;base64, form with a base64 payload. Raw base64 is
	// accepted only where the format documents it: chat file_data and a Messages base64 source.
	DescribeTable("refuses data that is not base64 with 403 and sends nothing upstream",
		func(ctx SpecContext, path, body string) { refuses(ctx, path, body, refusedInline) },
		Entry("chat: an image data URL that is not base64", "/v1/chat/completions",
			chat(`[{"type":"image_url","image_url":{"url":"data:image/png,http://example.com/a.png"}}]`)),
		Entry("chat: an image data URL that is not base64, given as a string", "/v1/chat/completions",
			chat(`[{"type":"image_url","image_url":"data:image/png,http://example.com/a.png"}]`)),
		Entry("chat: an image data URL whose payload is not base64", "/v1/chat/completions",
			chat(`[{"type":"image_url","image_url":{"url":"data:image/png;base64,http://example.com/a.png"}}]`)),
		Entry("chat: an image data URL with no payload", "/v1/chat/completions",
			chat(`[{"type":"image_url","image_url":{"url":"data:image/png;base64,"}}]`)),
		Entry("chat: an image given as raw base64", "/v1/chat/completions",
			chat(`[{"type":"image_url","image_url":{"url":"iVBORw0KGgo="}}]`)),
		Entry("chat: file data that is a data URL but not base64", "/v1/chat/completions",
			chat(`[{"type":"file","file":{"filename":"a.pdf","file_data":"data:application/pdf,http://example.com/a.pdf"}}]`)),
		Entry("responses: an image data URL that is not base64", "/v1/responses",
			responsesMessage(`[{"type":"input_image","image_url":"data:image/png,http://example.com/a.png"}]`)),
		Entry("responses: file data that is a data URL but not base64", "/v1/responses",
			responsesMessage(`[{"type":"input_file","filename":"a.pdf","file_data":"data:application/pdf,http://example.com/a.pdf"}]`)),
		Entry("responses: file data whose payload is not base64", "/v1/responses",
			responsesMessage(`[{"type":"input_file","filename":"a.pdf","file_data":"data:application/pdf;base64,http://example.com/a.pdf"}]`)),
		Entry("responses: file data given as raw base64", "/v1/responses",
			responsesMessage(`[{"type":"input_file","filename":"a.pdf","file_data":"JVBERi0xLjQK"}]`)),
		Entry("anthropic: a base64 image source whose data is not base64", "/v1/messages",
			messages(`[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"https://example.com/a.png"}}]`)),
	)

	// The keys that decide the rule are read exactly, as the provider reads them: one in another casing,
	// or one given twice, is refused, not guessed at. So is a content part of a type the gateway does not
	// know, which may carry content in a form it does not read.
	DescribeTable("refuses a content part it cannot read exactly with 403",
		func(ctx SpecContext, path, body string) { refuses(ctx, path, body, refusedPart) },
		Entry("chat: an unknown part type", "/v1/chat/completions", chat(`[{"type":"video_url","video_url":{"url":"https://example.com/a.mp4"}}]`)),
		Entry("chat: a type in another casing", "/v1/chat/completions", chat(`[{"type":"Image_URL","image_url":{"url":"https://example.com/a.png"}}]`)),
		Entry("chat: a type key in another casing", "/v1/chat/completions", chat(`[{"TYPE":"image_url","image_url":{"url":`+q(png)+`}}]`)),
		Entry("chat: the type key twice", "/v1/chat/completions", chat(`[{"type":"text","type":"image_url","image_url":{"url":`+q(png)+`}}]`)),
		Entry("chat: the type key three times, text last", "/v1/chat/completions",
			chat(`[{"type":"image_url","type":"image_url","type":"text","text":"hi","image_url":{"url":"https://example.com/a.png"}}]`)),
		Entry("chat: the type key five times, text last", "/v1/chat/completions",
			chat(`[{"type":"image_url","type":"image_url","type":"image_url","type":"image_url","type":"text","text":"hi","image_url":{"url":"https://example.com/a.png"}}]`)),
		Entry("chat: a part with no type", "/v1/chat/completions", chat(`[{"image_url":{"url":"https://example.com/a.png"}}]`)),
		Entry("chat: the image_url key in another casing", "/v1/chat/completions", chat(`[{"type":"image_url","Image_Url":{"url":`+q(png)+`}}]`)),
		Entry("chat: the image_url key twice", "/v1/chat/completions",
			chat(`[{"type":"image_url","image_url":{"url":`+q(png)+`},"image_url":{"url":"https://example.com/a.png"}}]`)),
		Entry("chat: the url key twice", "/v1/chat/completions",
			chat(`[{"type":"image_url","image_url":{"url":`+q(png)+`,"URL":"https://example.com/a.png"}}]`)),
		Entry("chat: a file part without inline data", "/v1/chat/completions", chat(`[{"type":"file","file":{"filename":"a.pdf"}}]`)),
		Entry("chat: content that is neither a string nor a list", "/v1/chat/completions", chat(`{"type":"image_url"}`)),
		Entry("chat: a content key in another casing", "/v1/chat/completions",
			`{"model":"gpt-5","messages":[{"role":"user","content":"hi","Content":[{"type":"image_url","image_url":{"url":"https://example.com/a.png"}}]}]}`),
		Entry("chat: messages that are not a list", "/v1/chat/completions", `{"model":"gpt-5","messages":{"role":"user","content":"hi"}}`),
		Entry("responses: an unknown part type", "/v1/responses", responsesMessage(`[{"type":"input_video","video_url":"https://example.com/a.mp4"}]`)),
		Entry("responses: an image with no image_url", "/v1/responses", responsesMessage(`[{"type":"input_image","detail":"low"}]`)),
		Entry("responses: the image_url key twice", "/v1/responses",
			responsesMessage(`[{"type":"input_image","image_url":`+q(png)+`,"image_url":"https://example.com/a.png"}]`)),
		Entry("responses: an output that is not a string or a list", "/v1/responses",
			responses(`[{"type":"function_call","call_id":"c1","name":"look","arguments":"{}"},{"type":"function_call_output","call_id":"c1","output":{"type":"input_image"}}]`)),
		Entry("anthropic: an unknown block type", "/v1/messages", messages(`[{"type":"container_upload","file_id":"file_abc"}]`)),
		Entry("anthropic: a source type in another casing", "/v1/messages",
			messages(`[{"type":"image","source":{"type":"URL","url":"https://example.com/a.png"}}]`)),
		Entry("anthropic: the source type key twice", "/v1/messages",
			messages(`[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"iVBORw0KGgo=","type":"url"}}]`)),
		Entry("anthropic: the source key twice", "/v1/messages",
			messages(`[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"iVBORw0KGgo="},"Source":{"type":"url","url":"https://example.com/a.png"}}]`)),
		Entry("anthropic: an image with no source", "/v1/messages", messages(`[{"type":"image"}]`)),
		Entry("anthropic: an image URL in a system block", "/v1/messages",
			`{"model":"claude-x","max_tokens":16,"system":[{"type":"image","source":{"type":"url","url":"https://example.com/a.png"}}],"messages":[{"role":"user","content":"hi"}]}`),
		Entry("responses: an image URL in instructions given as a list", "/v1/responses",
			`{"model":"gpt-6-astra","instructions":[{"role":"user","content":[{"type":"input_image","image_url":"https://example.com/a.png"}]}],"input":"hi"}`),
		Entry("anthropic: a system block that is not text", "/v1/messages",
			`{"model":"claude-x","max_tokens":16,"system":[{"type":"document","source":{"type":"base64","media_type":"application/pdf","data":"JVBERi0="}}],"messages":[]}`),
		Entry("anthropic: a system prompt that is not a string or a list", "/v1/messages",
			`{"model":"claude-x","max_tokens":16,"system":{"type":"text","text":"x"},"messages":[]}`),
		Entry("anthropic: a search result whose content is not text", "/v1/messages",
			messages(`[{"type":"search_result","source":"s","title":"t","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"iVBORw0KGgo="}}]}]`)),
		Entry("responses: instructions that are not a string", "/v1/responses",
			`{"model":"gpt-6-astra","instructions":[{"role":"developer","content":"x"}],"input":"hi"}`),
		Entry("chat: a file ID key in another casing that is null", "/v1/chat/completions",
			chat(`[{"type":"file","file":{"file_data":`+q(png)+`,"File_ID":null}}]`)),
		Entry("anthropic: a text source on an image", "/v1/messages",
			messages(`[{"type":"image","source":{"type":"text","media_type":"text/plain","data":"x"}}]`)),
		Entry("anthropic: base64 data that is not a string", "/v1/messages",
			messages(`[{"type":"document","source":{"type":"base64","media_type":"application/pdf","data":{"url":"https://example.com/a.pdf"}}}]`)),
		Entry("anthropic: the data key of a base64 source twice", "/v1/messages",
			messages(`[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"iVBORw0KGgo=","Data":"https://example.com/a.png"}}]`)),
	)

	DescribeTable("passes inline content and the content a client sends without files",
		func(ctx SpecContext, path, body string) {
			status, out := post(ctx, path, body)
			Expect(status).To(Equal(http.StatusOK), out)
			Expect(upstreamCalls()).To(Equal(1))
		},
		Entry("chat: a string", "/v1/chat/completions", chat(`"hi"`)),
		Entry("chat: a file with a null file ID and base64 data", "/v1/chat/completions",
			chat(`[{"type":"file","file":{"filename":"a.pdf","file_data":"JVBERi0xLjQK","file_id":null}}]`)),
		Entry("chat: text, an inline image, inline audio and an inline file", "/v1/chat/completions",
			chat(`[{"type":"text","text":"see"},{"type":"image_url","image_url":{"url":`+q(png)+`,"detail":"low"}},`+
				`{"type":"input_audio","input_audio":{"data":"UklGRg==","format":"wav"}},`+
				`{"type":"file","file":{"filename":"a.pdf","file_data":"data:application/pdf;base64,JVBERi0="}}]`)),
		Entry("chat: a data URL with an upper-case scheme", "/v1/chat/completions",
			chat(`[{"type":"image_url","image_url":{"url":"DATA:image/png;base64,iVBORw0KGgo="}}]`)),
		Entry("chat: a data URL with a parameter and an upper-case encoding", "/v1/chat/completions",
			chat(`[{"type":"image_url","image_url":{"url":"data:image/png;name=a.png;BASE64,iVBORw0KGgo="}}]`)),
		Entry("chat: an assistant message with tool calls and no content", "/v1/chat/completions",
			`{"model":"gpt-5","messages":[{"role":"user","content":"hi"},{"role":"assistant","content":null,"tool_calls":[`+
				`{"id":"c1","type":"function","function":{"name":"look","arguments":"{}"}}]},{"role":"tool","tool_call_id":"c1","content":"ok"},`+
				`{"role":"assistant","content":[{"type":"refusal","refusal":"no"}]}]}`),
		Entry("chat: a text part with a cache marker", "/v1/chat/completions",
			chat(`[{"type":"text","text":"hi","cache_control":{"type":"ephemeral"}}]`)),
		Entry("responses: a string", "/v1/responses", responses(`"hi"`)),
		Entry("responses: instructions as a string, null file IDs and URLs, and base64 file data", "/v1/responses",
			`{"model":"gpt-6-astra","instructions":"be brief","input":[{"role":"user","content":[`+
				`{"type":"input_image","image_url":`+q(png)+`,"file_id":null},`+
				`{"type":"input_file","filename":"a.pdf","file_data":"data:application/pdf;base64,JVBERi0xLjQK\nJSVFT0Y=","file_id":null,"file_url":null}]}]}`),
		Entry("responses: text, an inline image and an inline file", "/v1/responses",
			responsesMessage(`[{"type":"input_text","text":"see"},{"type":"input_image","image_url":`+q(png)+`,"detail":"auto"},`+
				`{"type":"input_file","filename":"a.pdf","file_data":"data:application/pdf;base64,JVBERi0="}]`)),
		Entry("responses: an assistant message replayed", "/v1/responses",
			responses(`[{"type":"message","id":"msg_0","role":"assistant","content":[{"type":"output_text","text":"done","annotations":[]},{"type":"refusal","refusal":"no"}]}]`)),
		Entry("responses: a function call output as a string and as parts", "/v1/responses",
			responses(`[{"type":"function_call","call_id":"c1","name":"look","arguments":"{}"},{"type":"function_call_output","call_id":"c1","output":"ok"},`+
				`{"type":"function_call","call_id":"c2","name":"look","arguments":"{}"},`+
				`{"type":"function_call_output","call_id":"c2","output":[{"type":"input_text","text":"ok"},{"type":"input_image","image_url":`+q(png)+`}]}]`)),
		Entry("responses: a reasoning item replayed with its own content", "/v1/responses",
			responses(`[{"type":"reasoning","id":"rs_0","encrypted_content":"enc","summary":[{"type":"summary_text","text":"x"}],"content":[{"type":"reasoning_text","text":"y"}]}]`)),
		Entry("anthropic: a string", "/v1/messages", messages(`"hi"`)),
		Entry("anthropic: a system prompt of text blocks and a search result", "/v1/messages",
			`{"model":"claude-x","max_tokens":16,"system":[{"type":"text","text":"be brief","cache_control":{"type":"ephemeral"}}],`+
				`"messages":[{"role":"user","content":[{"type":"search_result","source":"https://example.com/page","title":"t",`+
				`"content":[{"type":"text","text":"x"}]}]}]}`),
		Entry("anthropic: a system prompt as a string", "/v1/messages",
			`{"model":"claude-x","max_tokens":16,"system":"be brief","messages":[{"role":"user","content":"hi"}]}`),
		Entry("anthropic: text, a base64 image and documents of each inline source", "/v1/messages",
			messages(`[{"type":"text","text":"see","cache_control":{"type":"ephemeral"}},`+
				`{"type":"image","source":{"type":"base64","media_type":"image/png","data":"iVBORw0KGgo="}},`+
				`{"type":"document","source":{"type":"base64","media_type":"application/pdf","data":"JVBERi0="}},`+
				`{"type":"document","source":{"type":"text","media_type":"text/plain","data":"x"}},`+
				`{"type":"document","source":{"type":"content","content":[{"type":"text","text":"x"},`+
				`{"type":"image","source":{"type":"base64","media_type":"image/png","data":"iVBORw0KGgo="}}]}}]`)),
		Entry("anthropic: a tool turn with thinking and an inline image result", "/v1/messages",
			`{"model":"claude-x","max_tokens":16,"messages":[{"role":"user","content":"hi"},`+
				`{"role":"assistant","content":[{"type":"thinking","thinking":"t","signature":"s"},{"type":"redacted_thinking","data":"d"},`+
				`{"type":"tool_use","id":"t1","name":"look","input":{"url":"https://example.com"}}]},`+
				`{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"ok"},`+
				`{"type":"tool_result","tool_use_id":"t1","is_error":false,"content":[{"type":"text","text":"ok"},`+
				`{"type":"image","source":{"type":"base64","media_type":"image/png","data":"iVBORw0KGgo="}}]}]}]}`),
	)

	// The content rule does not count on the input rule: a rendering may have the content rule
	// alone.
	DescribeTable("the content rule alone refuses a Responses input it cannot read",
		func(input string) {
			r := gateway.Rendering{Content: gateway.ContentResponses}
			Expect(modelgateway.RequestRuleRefusal(responses(input), r)).To(Equal(refusedPart))
		},
		Entry("an object", `{"role":"user","content":[{"type":"input_image","image_url":"https://example.com/a.png"}]}`),
		Entry("a number", `1`),
		Entry("null", `null`),
		Entry("an item that is not an object", `["hi"]`),
	)

	It("the content rule alone passes a Responses input that is a string or a list of items", func() {
		r := gateway.Rendering{Content: gateway.ContentResponses}
		Expect(modelgateway.RequestRuleRefusal(responses(`"hi"`), r)).To(BeEmpty())
		Expect(modelgateway.RequestRuleRefusal(responsesMessage(`[{"type":"input_text","text":"hi"}]`), r)).To(BeEmpty())
	})
})
