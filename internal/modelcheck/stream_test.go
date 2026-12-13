// SPDX-License-Identifier: Apache-2.0

package modelcheck_test

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"

	"github.com/jackc/pgx/v5/pgtype"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/modelcheck"
	"github.com/stateracloud/koinon/internal/modelformat"
)

// writeSSE answers with a 200 event stream of the pairs of event name ("" for none) and data.
func writeSSE(w http.ResponseWriter, pairs ...string) {
	w.Header().Set("Content-Type", "text/event-stream")
	var b strings.Builder
	for i := 0; i+1 < len(pairs); i += 2 {
		if pairs[i] != "" {
			fmt.Fprintf(&b, "event: %s\n", pairs[i])
		}
		fmt.Fprintf(&b, "data: %s\n\n", pairs[i+1])
	}
	_, _ = w.Write([]byte(b.String()))
}

// writeResponse answers with a Responses stream that ends with the terminal event of the status of
// the response object.
func writeResponse(w http.ResponseWriter, response string) {
	terminal := "response.completed"
	switch {
	case strings.Contains(response, `"status":"incomplete"`):
		terminal = "response.incomplete"
	case strings.Contains(response, `"status":"failed"`):
		terminal = "response.failed"
	}
	writeSSE(w,
		"response.created", `{"type":"response.created","response":{"status":"in_progress","output":[]}}`,
		terminal, `{"type":"`+terminal+`","response":`+response+`}`)
}

// A provider error that comes in the stream, after the 200 head, has no status: the check names the
// provider's error type and a cut of its message, as it cuts the body of a status error (#1889).
var _ = Describe("GatewayChat stream errors", func() {
	serve := func(pairs ...string) string {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { writeSSE(w, pairs...) }))
		DeferCleanup(srv.Close)
		return srv.URL
	}
	complete := func(ctx SpecContext, url string, format modelformat.Format) (string, error) {
		return modelcheck.GatewayChat{URL: url, Keys: key("k")}.Complete(ctx, pgtype.UUID{}, "m", format, "hi")
	}

	DescribeTable("reports an error event in the stream with the provider's type and message",
		func(ctx SpecContext, format modelformat.Format, want string, pairs ...string) {
			_, err := complete(ctx, serve(pairs...), format)
			Expect(err).To(MatchError("the reply stream failed " + want))
			var status *modelcheck.GatewayError
			Expect(err).NotTo(BeAssignableToTypeOf(status), "no status: the provider sent none")
		},
		Entry("chat completions", modelformat.OpenAI, "(server_error): The model failed.",
			"", `{"choices":[{"delta":{"content":"hel"}}]}`,
			"", `{"error":{"type":"server_error","code":null,"message":"The model failed."}}`),
		Entry("chat completions: the code names the error when it has one", modelformat.OpenAI, "(rate_limit_exceeded): slow down",
			"", `{"error":{"type":"requests","code":"rate_limit_exceeded","message":"slow down"}}`),
		Entry("Messages", modelformat.Anthropic, "(overloaded_error): Overloaded",
			"message_start", `{"type":"message_start","message":{"content":[]}}`,
			"content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":"hel"}}`,
			"error", `{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`),
		Entry("Responses", modelformat.Responses, "(server_error): The model failed.",
			"response.created", `{"type":"response.created","response":{"status":"in_progress","output":[]}}`,
			"error", `{"type":"error","code":"server_error","message":"The model failed."}`),
		Entry("Responses: no code", modelformat.Responses, "(unknown)",
			"error", `{"type":"error"}`),
	)

	It("cuts a long message of an error event", func(ctx SpecContext) {
		_, err := complete(ctx, serve("error", `{"type":"error","error":{"type":"api_error","message":"`+strings.Repeat("x", 1000)+`"}}`), modelformat.Anthropic)
		Expect(err).To(MatchError(ContainSubstring("...")))
		Expect(len(err.Error())).To(BeNumerically("<", 400))
	})

	DescribeTable("reports a stream that ends before its last event",
		func(ctx SpecContext, format modelformat.Format, pairs ...string) {
			_, err := complete(ctx, serve(pairs...), format)
			Expect(err).To(MatchError(ContainSubstring("the reply stream ended before it was complete")))
		},
		Entry("chat completions: no [DONE]", modelformat.OpenAI, "", `{"choices":[{"delta":{"content":"hel"}}]}`),
		Entry("Messages: no message_stop", modelformat.Anthropic,
			"content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":"hel"}}`),
		Entry("Responses: no terminal event", modelformat.Responses,
			"response.created", `{"type":"response.created","response":{"status":"in_progress","output":[]}}`),
		Entry("no event at all", modelformat.OpenAI),
	)

	It("reports a chat completion stream with no choices", func(ctx SpecContext) {
		_, err := complete(ctx, serve("", `{"choices":[]}`, "", "[DONE]"), modelformat.OpenAI)
		Expect(err).To(MatchError("the reply has no choices"))
	})

	It("joins the text of every text block of a Messages stream, and skips the rest", func(ctx SpecContext) {
		got, err := complete(ctx, serve(
			"message_start", `{"type":"message_start","message":{"content":[]}}`,
			"content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}`,
			"content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"hmm"}}`,
			"content_block_start", `{"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}`,
			"content_block_delta", `{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"hel"}}`,
			"ping", `{"type":"ping"}`,
			"content_block_delta", `{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"lo"}}`,
			"message_stop", `{"type":"message_stop"}`,
		), modelformat.Anthropic)
		Expect(err).NotTo(HaveOccurred())
		Expect(got).To(Equal("hello"))
	})
})
