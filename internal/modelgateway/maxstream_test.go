// SPDX-License-Identifier: Apache-2.0

package modelgateway_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing/iotest"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/gateway"
	"github.com/stateracloud/koinon/internal/modelformat"
	"github.com/stateracloud/koinon/internal/modelgateway"
	"github.com/stateracloud/koinon/internal/testing/fakemodel"
)

// The maximum stream length of the model path (#1835, ADR 0097): a call that is still open at the bound ends with
// an error in the API's own shape, so the drain, which is at least the bound, never cuts a call.
var _ = Describe("the maximum stream length", func() {
	const text = "one two three four five six seven eight"

	var (
		mu       sync.Mutex
		recs     []gateway.UsageRecord
		lastType string // the content type of the last answer that call read
	)
	records := func() []gateway.UsageRecord {
		mu.Lock()
		defer mu.Unlock()
		return append([]gateway.UsageRecord(nil), recs...)
	}

	// startWith serves one model "m" of the format from the upstream, behind a gateway with the bound.
	startWith := func(ctx context.Context, bound time.Duration, format modelformat.Format, up http.Handler) (url, key string) {
		mu.Lock()
		recs = nil
		mu.Unlock()
		ts := httptest.NewServer(up)
		DeferCleanup(ts.Close)
		gw := modelgateway.New(modelgateway.Options{MaxStream: bound, Sink: func(r gateway.UsageRecord) {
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
		_, err = gw.ApplyModel(ctx, gateway.ModelConfig{Keys: []gateway.Key{k.Key}, Providers: []gateway.Provider{{
			Org: "acme", Name: "p", Type: "custom", BaseURL: ts.URL + "/v1",
			Models: []gateway.Model{{Name: "m", Format: format, Price: &gateway.Price{Input: "1", Output: "1"}}},
		}}})
		Expect(err).NotTo(HaveOccurred())
		return srv.URL, k.Material
	}
	// start serves one model "m" of the format from a fake model with the faults, behind a gateway with the bound.
	start := func(ctx context.Context, bound time.Duration, format modelformat.Format, f fakemodel.Faults) (url, key string) {
		up, err := fakemodel.New(fakemodel.Script{Model: "m", Faults: f, Turns: []fakemodel.Turn{{
			Text: text, Usage: fakemodel.Usage{InputTokens: 11, OutputTokens: 8},
		}}})
		Expect(err).NotTo(HaveOccurred())
		return startWith(ctx, bound, format, up)
	}
	// stall is an upstream that answers 200 with the content type, writes the body start, and then sends nothing
	// more until the gateway ends the call. An empty content type sends no head at all.
	stall := func(contentType, bodyStart string) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if contentType != "" {
				w.Header().Set("Content-Type", contentType)
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, bodyStart)
				http.NewResponseController(w).Flush() //nolint:errcheck // a test upstream
			}
			select { // a failed spec must not leave the upstream open
			case <-r.Context().Done():
			case <-time.After(10 * time.Second):
			}
		})
	}

	// call sends one request of the format and reads the whole answer. A read error fails the spec: the gateway
	// ends a stream at the bound cleanly, it does not cut the connection.
	call := func(ctx context.Context, url, key string, format modelformat.Format, stream bool) (int, string) {
		path, body := "/v1/chat/completions", `{"model":"m","max_tokens":64,"messages":[{"role":"user","content":"hi"}]`
		switch format {
		case modelformat.Anthropic:
			path = "/v1/messages"
		case modelformat.Responses:
			path, body = "/v1/responses", `{"model":"m","max_output_tokens":64,"input":"hi"`
		}
		if stream {
			body += `,"stream":true`
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, url+path, strings.NewReader(body+"}"))
		Expect(err).NotTo(HaveOccurred())
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+key)
		if format == modelformat.Anthropic {
			req.Header.Set("anthropic-version", "2023-06-01")
		}
		resp, err := http.DefaultClient.Do(req)
		Expect(err).NotTo(HaveOccurred())
		defer func() { _ = resp.Body.Close() }()
		b, err := io.ReadAll(resp.Body)
		Expect(err).NotTo(HaveOccurred(), "the answer ends cleanly, not with a cut connection")
		lastType = resp.Header.Get("Content-Type")
		return resp.StatusCode, string(b)
	}

	DescribeTable("ends a stream that is open at the bound with an error event of the API's shape",
		func(ctx SpecContext, format modelformat.Format, event string) {
			url, key := start(ctx, 300*time.Millisecond, format, fakemodel.Faults{EventInterval: 150 * time.Millisecond})
			status, body := call(ctx, url, key, format, true)
			Expect(status).To(Equal(http.StatusOK))
			Expect(body).To(ContainSubstring(event), "the last event is the API's error event")
			Expect(body).To(ContainSubstring(modelgateway.MaxStreamType))
			Expect(body).NotTo(ContainSubstring("eight"), "the stream ended at the bound, before its last word")
			Eventually(records).Should(HaveLen(1))
			Expect(records()[0].Error).To(Equal("MaxStream"), "the record says the bound ended the call")
		},
		Entry("chat completions", modelformat.OpenAI, `data: {"error":`),
		Entry("messages", modelformat.Anthropic, "event: error\ndata: {\"type\":\"error\""),
		Entry("responses", modelformat.Responses, "event: error\ndata: {\"type\":\"error\""),
	)

	// An open event is held up to modelgateway.MaxEventSize bytes (ADR 0097, amendment of 2026-12-14): an event that
	// is longer ends the stream like the bound does, with one error event on a boundary and no part of the event.
	It("holds an open event up to the maximum event size, then ends the stream with an error event", func(ctx SpecContext) {
		var written atomic.Int64
		first := `data: {"id":"c1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"content":"hello"}}]}` + "\n\n"
		up := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, first+`data: {"id":"c1","choices":[{"index":0,"delta":{"content":"`)
			chunk := []byte(strings.Repeat("x", 64<<10))
			for written.Load() < 2*modelgateway.MaxEventSize { // the event has no end
				n, err := w.Write(chunk)
				written.Add(int64(n))
				if err != nil {
					return
				}
			}
			select { // a failed spec must not leave the upstream open
			case <-r.Context().Done():
			case <-time.After(10 * time.Second):
			}
		})
		url, key := startWith(ctx, 5*time.Second, modelformat.OpenAI, up)
		status, body := call(ctx, url, key, modelformat.OpenAI, true)
		Expect(status).To(Equal(http.StatusOK))
		Expect(body).To(HavePrefix(first), "the whole events before it pass")
		Expect(body).To(ContainSubstring(modelgateway.MaxEventType), "the stream ends with the error event")
		Expect(body).To(HaveSuffix("\n\n"), "the error event is whole")
		Expect(body).NotTo(ContainSubstring("xxxx"), "no part of the open event reaches the client")
		Expect(written.Load()).To(BeNumerically("<", modelgateway.MaxEventSize+16<<20),
			"the gateway stops reading the upstream at the maximum event size")
		Eventually(records).Should(HaveLen(1))
		Expect(records()[0].Error).To(Equal("MaxEvent"), "the record says the event size ended the call")
	}, SpecTimeout(30*time.Second))

	It("holds at most the maximum event size of an open event", func() {
		src := io.MultiReader(strings.NewReader(`data: {"type":"response.output_text.delta","delta":"`),
			io.LimitReader(xs{}, 2*modelgateway.MaxEventSize), iotest.ErrReader(errors.New("the upstream ended")))
		var readErr error
		body, held := modelgateway.BoundedStream(src, modelformat.Responses, func(err error) { readErr = err })
		var out []byte
		most := 0
		buf := make([]byte, 32<<10)
		var err error
		for err == nil {
			var n int
			n, err = body.Read(buf)
			out = append(out, buf[:n]...)
			most = max(most, held())
		}
		Expect(err).To(MatchError(io.EOF), "the stream ends cleanly")
		Expect(most).To(BeNumerically("<=", modelgateway.MaxEventSize))
		Expect(string(out)).To(HavePrefix("event: error\n"), "only the error event is sent")
		Expect(string(out)).To(ContainSubstring(modelgateway.MaxEventType))
		Expect(string(out)).NotTo(ContainSubstring("delta"))
		Expect(readErr).To(HaveOccurred(), "the tap records the stream as ended by an error")
	})

	It("answers a call whose head is not there at the bound with a 504 in the API's error shape", func(ctx SpecContext) {
		url, key := start(ctx, 300*time.Millisecond, modelformat.OpenAI, fakemodel.Faults{Delay: 5 * time.Second})
		status, body := call(ctx, url, key, modelformat.OpenAI, false)
		Expect(status).To(Equal(http.StatusGatewayTimeout))
		Expect(body).To(ContainSubstring(`"type":"` + modelgateway.MaxStreamType + `"`))
		Eventually(records).Should(HaveLen(1))
		Expect(records()[0].Error).To(Equal("MaxStream"))
	})

	// Review of #1906: the bound also ends a non-stream answer, and the answer's framing follows the upstream's
	// content type once the head is in, and the request's "stream" before it.
	It("answers a non-stream call whose body is open at the bound with a 504 in the API's error shape", func(ctx SpecContext) {
		url, key := startWith(ctx, 300*time.Millisecond, modelformat.OpenAI, stall("application/json", `{"id":"x","choices":[`))
		status, body := call(ctx, url, key, modelformat.OpenAI, false)
		Expect(status).To(Equal(http.StatusGatewayTimeout), "not a cut 200")
		Expect(lastType).To(HavePrefix("application/json"))
		Expect(body).To(ContainSubstring(`"type":"` + modelgateway.MaxStreamType + `"`))
		Expect(body).NotTo(ContainSubstring("choices"), "no part of the open body reaches the client")
		Eventually(records).Should(HaveLen(1))
		Expect(records()[0].Error).To(Equal("MaxStream"))
		Expect(records()[0].Status).To(Equal(int64(http.StatusGatewayTimeout)))
	})

	It("follows the upstream's JSON answer to a stream request: a 504 in the API's error shape", func(ctx SpecContext) {
		url, key := startWith(ctx, 300*time.Millisecond, modelformat.OpenAI, stall("application/json", `{"id":"x","choices":[`))
		status, body := call(ctx, url, key, modelformat.OpenAI, true)
		Expect(status).To(Equal(http.StatusGatewayTimeout))
		Expect(lastType).To(HavePrefix("application/json"))
		Expect(body).To(HavePrefix("{"), "a JSON body, not an SSE event after JSON")
		Expect(body).To(ContainSubstring(`"type":"` + modelgateway.MaxStreamType + `"`))
	})

	It("follows the upstream's stream answer to a non-stream request: an error event at the end", func(ctx SpecContext) {
		url, key := startWith(ctx, 300*time.Millisecond, modelformat.OpenAI, stall("text/event-stream", "data: {\"a\":1}\n\n"))
		status, body := call(ctx, url, key, modelformat.OpenAI, false)
		Expect(status).To(Equal(http.StatusOK))
		Expect(body).To(ContainSubstring(`data: {"error":`))
		Expect(body).To(ContainSubstring(modelgateway.MaxStreamType))
	})

	DescribeTable("answers a stream call whose head is not there at the bound with an SSE error event of the API's shape",
		func(ctx SpecContext, format modelformat.Format, event string) {
			url, key := startWith(ctx, 300*time.Millisecond, format, stall("", ""))
			status, body := call(ctx, url, key, format, true)
			Expect(status).To(Equal(http.StatusGatewayTimeout))
			Expect(lastType).To(HavePrefix("text/event-stream"))
			Expect(body).To(HavePrefix(event), "the body is one error event")
			Expect(body).To(ContainSubstring(modelgateway.MaxStreamType))
			Expect(body).To(HaveSuffix("\n\n"))
			Eventually(records).Should(HaveLen(1))
			Expect(records()[0].Error).To(Equal("MaxStream"))
		},
		Entry("chat completions", modelformat.OpenAI, `data: {"error":`),
		Entry("messages", modelformat.Anthropic, "event: error\ndata: {\"type\":\"error\""),
		Entry("responses", modelformat.Responses, "event: error\ndata: {\"type\":\"error\""),
	)

	// sseLines checks that each event of an SSE body is whole: every data line holds one JSON value.
	sseWhole := func(body string) {
		for line := range strings.Lines(body) {
			if data, ok := strings.CutPrefix(strings.TrimRight(line, "\n"), "data: "); ok && data != "[DONE]" {
				Expect(json.Valid([]byte(data))).To(BeTrue(), "a whole data line: %q", data)
			}
		}
	}

	DescribeTable("starts the error event on an event boundary when the bound splits an event",
		func(ctx SpecContext, format modelformat.Format, bodyStart, partial string) {
			url, key := startWith(ctx, 300*time.Millisecond, format, stall("text/event-stream", bodyStart+partial))
			status, body := call(ctx, url, key, format, true)
			Expect(status).To(Equal(http.StatusOK))
			Expect(body).To(HavePrefix(bodyStart), "the whole events before the split reach the client")
			Expect(body).NotTo(ContainSubstring(partial), "the open event does not")
			Expect(body).To(ContainSubstring(modelgateway.MaxStreamType))
			sseWhole(body)
		},
		Entry("a split data line", modelformat.OpenAI, "data: {\"a\":1}\n\n", `data: {"choi`),
		Entry("an event with its type and no data yet", modelformat.Anthropic,
			"event: ping\ndata: {\"type\":\"ping\"}\n\n", "event: content_block_delta\n"),
		Entry("CRLF line ends", modelformat.Responses, "data: {\"a\":1}\r\n\r\n", "data: {\"type\":\"respo"),
	)

	It("lets a stream shorter than the bound finish, with its real usage and no error", func(ctx SpecContext) {
		url, key := start(ctx, 5*time.Second, modelformat.OpenAI, fakemodel.Faults{EventInterval: 20 * time.Millisecond})
		status, body := call(ctx, url, key, modelformat.OpenAI, true)
		Expect(status).To(Equal(http.StatusOK))
		Expect(body).To(ContainSubstring("eight"))
		Expect(body).NotTo(ContainSubstring(modelgateway.MaxStreamType))
		Eventually(records).Should(HaveLen(1))
		r := records()[0]
		Expect(r.Error).To(BeEmpty())
		Expect(r.OutputTokens).To(Equal(int64(8)))
	})

	It("has a default bound of 600 s", func() {
		Expect(modelgateway.MaxStream).To(Equal(600 * time.Second))
	})
})

// xs is an endless reader of "x".
type xs struct{}

func (xs) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = 'x'
	}
	return len(p), nil
}
