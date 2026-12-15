// SPDX-License-Identifier: Apache-2.0

package modelgateway_test

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strconv"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/gateway"
	"github.com/stateracloud/koinon/internal/modelformat"
	"github.com/stateracloud/koinon/internal/modelgateway"
)

// The memory of one call outside the byte budget is bounded (#1836): the walk of a request body keeps no list that
// grows with the number of members or items in it, and a body with more members or items than any real request has is
// refused. The bound is checked on the bytes that one call allocates, not on time.
var _ = Describe("the memory of one model call (#1836)", Serial, func() {
	// paths are the routes of the formats.
	paths := map[modelformat.Format]string{
		modelformat.OpenAI: "/v1/chat/completions", modelformat.Anthropic: "/v1/messages", modelformat.Responses: "/v1/responses",
	}
	// serveFormat sends body to a gateway in process, on the route of a model of the format, and returns the status,
	// the answer and the bytes that the call allocated.
	serveFormat := func(ctx context.Context, format modelformat.Format, body []byte) (int, string, uint64) {
		gw := modelgateway.New(modelgateway.Options{HTTPClient: &http.Client{Transport: answerTransport{}}})
		k, err := gateway.NewKey(gateway.AgentRef{Org: "acme", Name: "helper"})
		Expect(err).NotTo(HaveOccurred())
		_, err = gw.ApplyModel(ctx, gateway.ModelConfig{Keys: []gateway.Key{k.Key}, Providers: []gateway.Provider{{
			Org: "acme", Name: "p", Type: "custom", BaseURL: "http://upstream.example/v1",
			Models: []gateway.Model{{Name: "m", Format: format, Price: &gateway.Price{Input: "1", Output: "1"}}},
		}}})
		Expect(err).NotTo(HaveOccurred())
		req := httptest.NewRequestWithContext(ctx, http.MethodPost, paths[format], bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+k.Material)
		rec := httptest.NewRecorder()
		var before, after runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&before)
		gw.Handler().ServeHTTP(rec, req)
		runtime.ReadMemStats(&after)
		answer, _ := io.ReadAll(rec.Body)
		GinkgoWriter.Printf("a body of %d bytes allocated %d bytes\n", len(body), after.TotalAlloc-before.TotalAlloc)
		return rec.Code, string(answer), after.TotalAlloc - before.TotalAlloc
	}
	serve := func(ctx context.Context, body []byte) (int, string, uint64) {
		return serveFormat(ctx, modelformat.OpenAI, body)
	}
	// bound is what one call may allocate for a body: the body once, its upstream parts and some room.
	bound := func(body []byte) uint64 { return uint64(3*len(body)) + 1<<20 }
	// repeat is a body of about size bytes: head, then part again and again, then tail.
	repeat := func(head, part, tail string, size int) []byte {
		return []byte(head + strings.Repeat(part, (size-len(head)-len(tail))/len(part)) + tail)
	}

	It("refuses a body with more top-level members than any request has, and holds no list of them", func(ctx SpecContext) {
		body := repeat(`{"model":"m"`, `,"a":0`, `}`, 8<<20)
		status, answer, alloc := serve(ctx, body)
		Expect(status).To(Equal(http.StatusBadRequest), answer)
		Expect(answer).To(ContainSubstring("top-level members"))
		Expect(alloc).To(BeNumerically("<", bound(body)))
	})

	It("walks a list without a copy of its items", func(ctx SpecContext) {
		// A list whose first item stops the walk.
		body := repeat(`{"model":"m","messages":[0`, `,0`, `]}`, 8<<20)
		status, answer, alloc := serve(ctx, body)
		Expect(status).To(Equal(http.StatusForbidden), answer)
		Expect(alloc).To(BeNumerically("<", bound(body)))
		// A long list of valid items: the walk checks each one, and the call is served.
		msg := `{"role":"user","content":"` + strings.Repeat("x", 1000) + `"}`
		body = repeat(`{"model":"m","messages":[`+msg, ","+msg, `]}`, 8<<20)
		status, answer, alloc = serve(ctx, body)
		Expect(status).To(Equal(http.StatusOK), answer)
		Expect(alloc).To(BeNumerically("<", bound(body)))
	})

	DescribeTable("refuses an item with a key many times, and holds no list of them",
		func(ctx SpecContext, key string) {
			body := repeat(`{"model":"m","messages":[{"role":"user"`, `,`+key+`:"x"`, `}]}`, 8<<20)
			status, answer, alloc := serve(ctx, body)
			Expect(status).To(Equal(http.StatusForbidden), answer)
			Expect(alloc).To(BeNumerically("<", bound(body)))
		},
		Entry("a key as written", `"content"`),
		Entry("a key with an escape", `"cont\u0065nt"`),
	)

	// longKey is a member key of 8 MiB as written, each byte of it an escape.
	longKey := `"` + strings.Repeat(`\n`, 4<<20) + `"`

	DescribeTable("refuses a member key longer than any request has, and decodes no part of it",
		func(ctx SpecContext, format modelformat.Format, body []byte) {
			status, answer, alloc := serveFormat(ctx, format, body)
			Expect(status).To(Equal(http.StatusBadRequest), answer)
			Expect(answer).To(ContainSubstring("longer than"))
			Expect(alloc).To(BeNumerically("<", bound(body)))
		},
		Entry("at the top level", modelformat.OpenAI, []byte(`{"model":"m",`+longKey+`:0}`)),
		Entry("in a tool", modelformat.Anthropic,
			[]byte(`{"model":"m","max_tokens":8,"messages":[],"tools":[{"name":"t",`+longKey+`:0}]}`)),
	)

	// The heads of a body of each format that filters the tools list.
	const (
		messagesHead  = `{"model":"m","max_tokens":8,"messages":[]`
		responsesHead = `{"model":"m","input":"hi"`
	)

	DescribeTable("walks a tools list one tool at a time, and holds no copy of it",
		func(ctx SpecContext, format modelformat.Format, body []byte, want int) {
			status, answer, alloc := serveFormat(ctx, format, body)
			Expect(status).To(Equal(want), answer)
			Expect(alloc).To(BeNumerically("<", bound(body)))
		},
		Entry("Messages, a list of 8 MiB of 0", modelformat.Anthropic,
			repeat(messagesHead+`,"tools":[0`, `,0`, `]}`, 8<<20), http.StatusBadRequest),
		Entry("Responses, a list of 8 MiB of 0", modelformat.Responses,
			repeat(responsesHead+`,"tools":[0`, `,0`, `]}`, 8<<20), http.StatusBadRequest),
		Entry("Messages, a tool with more members than any tool has", modelformat.Anthropic,
			repeat(messagesHead+`,"tools":[{"name":"t"`, `,"a":0`, `}]}`, 8<<20), http.StatusBadRequest),
		Entry("Messages, kept and dropped tools of 8 MiB", modelformat.Anthropic,
			repeat(messagesHead+`,"tools":[{"name":"t"}`, `,{"type":"web_search_20250305","name":"w"},{"name":"t","description":"`+strings.Repeat("d", 4000)+`"}`, `]}`, 8<<20), http.StatusOK),
		Entry("Responses, a tool with a key twice and a value of 8 MiB", modelformat.Responses,
			repeat(responsesHead+`,"tools":[{"type":"function","name":"t","description":"`, `d`, `","name":"u"}]}`, 8<<20), http.StatusOK),
	)

	DescribeTable("refuses a tools list with more tools than any request has",
		func(ctx SpecContext, format modelformat.Format, head string, tools, want int) {
			tool := `{"type":"custom","name":"t"}`
			body := []byte(head + `,"tools":[` + tool + strings.Repeat(","+tool, tools-1) + `]}`)
			status, answer, _ := serveFormat(ctx, format, body)
			Expect(status).To(Equal(want), answer)
			if want != http.StatusOK {
				Expect(answer).To(ContainSubstring("more than"))
			}
		},
		Entry("Messages, at the cap", modelformat.Anthropic, messagesHead, modelgateway.MaxListItems, http.StatusOK),
		Entry("Messages, over the cap", modelformat.Anthropic, messagesHead, modelgateway.MaxListItems+1, http.StatusForbidden),
		Entry("Responses, at the cap", modelformat.Responses, responsesHead, modelgateway.MaxListItems, http.StatusOK),
		Entry("Responses, over the cap", modelformat.Responses, responsesHead, modelgateway.MaxListItems+1, http.StatusForbidden),
	)

	DescribeTable("refuses a list with more items than any request has",
		func(ctx SpecContext, items, want int) {
			msg := `{"role":"user","content":"x"}`
			body := []byte(`{"model":"m","messages":[` + msg + strings.Repeat(","+msg, items-1) + `]}`)
			status, answer, _ := serve(ctx, body)
			Expect(status).To(Equal(want), answer)
			if want != http.StatusOK {
				Expect(answer).To(ContainSubstring("more than"))
			}
		},
		Entry("at the cap", modelgateway.MaxListItems, http.StatusOK),
		Entry("over the cap", modelgateway.MaxListItems+1, http.StatusForbidden),
	)

	DescribeTable("refuses a member key longer than MaxKeyBytes as written",
		func(ctx SpecContext, format modelformat.Format, head, tail string, keyBytes, want int) {
			body := []byte(head + `"` + strings.Repeat("k", keyBytes) + `":0` + tail)
			status, answer, _ := serveFormat(ctx, format, body)
			Expect(status).To(Equal(want), answer)
			if want != http.StatusOK {
				Expect(answer).To(ContainSubstring("longer than " + strconv.Itoa(modelgateway.MaxKeyBytes) + " bytes"))
			}
		},
		Entry("the top level, at the cap", modelformat.OpenAI, `{"model":"m",`, `}`, modelgateway.MaxKeyBytes, http.StatusOK),
		Entry("the top level, over the cap", modelformat.OpenAI, `{"model":"m",`, `}`, modelgateway.MaxKeyBytes+1, http.StatusBadRequest),
		Entry("a Messages tool, at the cap", modelformat.Anthropic, messagesHead+`,"tools":[{"name":"t",`, `}]}`,
			modelgateway.MaxKeyBytes, http.StatusOK),
		Entry("a Messages tool, over the cap", modelformat.Anthropic, messagesHead+`,"tools":[{"name":"t",`, `}]}`,
			modelgateway.MaxKeyBytes+1, http.StatusBadRequest),
		Entry("a Responses tool, over the cap", modelformat.Responses, responsesHead+`,"tools":[{"type":"function","name":"t",`, `}]}`,
			modelgateway.MaxKeyBytes+1, http.StatusBadRequest),
	)
})
