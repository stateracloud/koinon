// SPDX-License-Identifier: Apache-2.0

package modelgateway_test

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/stateracloud/koinon/internal/gateway"
	"github.com/stateracloud/koinon/internal/modelformat"
	"github.com/stateracloud/koinon/internal/modelgateway"
	"github.com/stateracloud/koinon/internal/testing/fakemodel"
)

// The caps of one model path copy (#1836, ADR 0097 amendment of 2026-12-14): a cap on the calls in flight, open streams
// included, and a byte budget for the request bodies, the JSON answers that the gateway reads whole and the open
// stream events that it holds. A call over a cap gets 503 with Retry-After, and the provider is not called.
var _ = Describe("the caps of a model path copy (#1836)", func() {
	// A spec ends at this bound, so a call that the gateway lets through by mistake fails the spec, not the suite.
	const specTimeout = 30 * time.Second
	type copyUnder struct {
		url, key string
		met      *modelgateway.Metrics
		hits     *atomic.Int64 // the requests that reached the provider
		records  func() int    // the usage records sent
	}
	// start serves one chat completions model "m" from up, behind a gateway copy with the options.
	start := func(ctx context.Context, o modelgateway.Options, up http.Handler) copyUnder {
		c := copyUnder{met: modelgateway.NewMetrics(prometheus.NewRegistry()), hits: &atomic.Int64{}}
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			c.hits.Add(1)
			up.ServeHTTP(w, r)
		}))
		DeferCleanup(ts.Close)
		var mu sync.Mutex
		n := 0
		c.records = func() int {
			mu.Lock()
			defer mu.Unlock()
			return n
		}
		o.Metrics = c.met
		o.Sink = func(gateway.UsageRecord) {
			mu.Lock()
			defer mu.Unlock()
			n++
		}
		gw := modelgateway.New(o)
		srv := httptest.NewServer(gw.Handler())
		DeferCleanup(srv.Close)
		k, err := gateway.NewKey(gateway.AgentRef{Org: "acme", Name: "helper"})
		Expect(err).NotTo(HaveOccurred())
		_, err = gw.ApplyModel(ctx, gateway.ModelConfig{Keys: []gateway.Key{k.Key}, Providers: []gateway.Provider{{
			Org: "acme", Name: "p", Type: "custom", BaseURL: ts.URL + "/v1",
			Models: []gateway.Model{{Name: "m", Format: modelformat.OpenAI, Price: &gateway.Price{Input: "1", Output: "1"}}},
		}}})
		Expect(err).NotTo(HaveOccurred())
		c.url, c.key = srv.URL, k.Material
		return c
	}
	// body is a chat completions request whose message has about pad bytes of text.
	body := func(stream bool, pad int) string {
		b, err := json.Marshal(map[string]any{
			"model": "m", "stream": stream,
			"messages": []any{map[string]any{"role": "user", "content": "hi" + strings.Repeat("x", pad)}},
		})
		Expect(err).NotTo(HaveOccurred())
		return string(b)
	}
	// post sends the body. A chunked body has no Content-Length, so the gateway learns its size only as it reads it.
	post := func(ctx context.Context, c copyUnder, b string, chunked bool) *http.Response {
		var r io.Reader = strings.NewReader(b)
		if chunked {
			r = struct{ io.Reader }{r} // hides the length from net/http
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url+"/v1/chat/completions", r)
		Expect(err).NotTo(HaveOccurred())
		req.Header.Set("Authorization", "Bearer "+c.key)
		resp, err := http.DefaultClient.Do(req)
		Expect(err).NotTo(HaveOccurred())
		return resp
	}
	// expectBusy checks a refusal of a full cap: 503 gateway_busy with Retry-After, no do-not-retry marker.
	expectBusy := func(resp *http.Response) {
		defer func() { _ = resp.Body.Close() }()
		b, err := io.ReadAll(resp.Body)
		Expect(err).NotTo(HaveOccurred())
		Expect(resp.StatusCode).To(Equal(http.StatusServiceUnavailable), string(b))
		Expect(resp.Header.Get("Retry-After")).To(Equal("1"))
		Expect(gateway.DoNotRetry(resp.Header)).To(BeFalse())
		var e struct {
			Error struct{ Type, Code string }
		}
		Expect(json.Unmarshal(b, &e)).To(Succeed())
		Expect(e.Error.Type).To(Equal(modelgateway.BusyType))
	}
	inFlight := func(c copyUnder) float64 { return testutil.ToFloat64(c.met.CallsInFlight) }
	bytesHeld := func(c copyUnder) float64 { return testutil.ToFloat64(c.met.BytesInFlight) }
	refused := func(c copyUnder, full string) float64 {
		return testutil.ToFloat64(c.met.CallsRefusedBusy.WithLabelValues(full))
	}
	unbuffered := func(c copyUnder, answer string) float64 {
		return testutil.ToFloat64(c.met.AnswersUnbuffered.WithLabelValues(answer))
	}

	// stalled is a fake model whose stream sends half its events and then holds the stream open.
	stalled := func() http.Handler {
		up, err := fakemodel.New(fakemodel.Script{Model: "m", Faults: fakemodel.Faults{StallMidStream: true}, Turns: []fakemodel.Turn{{
			Text: "one two three four five six seven eight", Usage: fakemodel.Usage{InputTokens: 11, OutputTokens: 8},
		}}})
		Expect(err).NotTo(HaveOccurred())
		return up
	}
	// open starts a stream and waits for its first event, so the call is in flight at the gateway.
	open := func(ctx context.Context, c copyUnder, b string) *http.Response {
		resp := post(ctx, c, b, false)
		Expect(resp.StatusCode).To(Equal(http.StatusOK))
		line, err := bufio.NewReader(resp.Body).ReadString('\n')
		Expect(err).NotTo(HaveOccurred())
		Expect(line).To(HavePrefix("data: "))
		return resp
	}

	It("refuses the call after N open streams with 503 and Retry-After, and the provider never sees it", func(ctx SpecContext) {
		const n = 3
		c := start(ctx, modelgateway.Options{MaxCalls: n}, stalled())
		var streams []*http.Response
		for range n {
			streams = append(streams, open(ctx, c, body(true, 0)))
		}
		Expect(inFlight(c)).To(Equal(float64(n)))

		expectBusy(post(ctx, c, body(true, 0), false))
		Expect(c.hits.Load()).To(Equal(int64(n)), "the call over the cap reached the provider")
		Expect(refused(c, "calls")).To(Equal(1.0))
		Expect(c.records()).To(BeZero(), "the refused call has no usage record, so nothing is charged")

		// A slot frees when a stream ends, and the next call is served.
		Expect(streams[0].Body.Close()).To(Succeed())
		Eventually(func() float64 { return inFlight(c) }).WithContext(ctx).Should(Equal(float64(n - 1)))
		streams[0] = open(ctx, c, body(true, 0))
		for _, s := range streams {
			Expect(s.Body.Close()).To(Succeed())
		}
		Eventually(func() float64 { return inFlight(c) }).WithContext(ctx).Should(BeZero())
		Eventually(func() float64 { return bytesHeld(c) }).WithContext(ctx).Should(BeZero())
	}, SpecTimeout(specTimeout))

	DescribeTable("refuses a request body that the byte budget has no room for, with 503 and Retry-After",
		func(ctx SpecContext, chunked bool) {
			const budget = 64 << 10
			c := start(ctx, modelgateway.Options{MaxBytes: budget}, stalled())
			s := open(ctx, c, body(true, 40<<10))
			DeferCleanup(s.Body.Close)
			Expect(bytesHeld(c)).To(BeNumerically(">=", 40<<10), "the open call holds its request body")

			expectBusy(post(ctx, c, body(true, 40<<10), chunked))
			Expect(c.hits.Load()).To(Equal(int64(1)), "the call over the budget reached the provider")
			Expect(refused(c, "bytes")).To(Equal(1.0))
			Expect(bytesHeld(c)).To(BeNumerically("<=", budget))

			// A body that fits in what is left is served.
			small := open(ctx, c, body(true, 1<<10))
			Expect(small.Body.Close()).To(Succeed())
		},
		Entry("with a Content-Length", false, SpecTimeout(specTimeout)),
		Entry("chunked, without a Content-Length", true, SpecTimeout(specTimeout)),
	)

	DescribeTable("gives back the slot and the bytes of a call that ends in an error",
		func(ctx SpecContext, b string, status int) {
			up := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				http.Error(w, `{"error":{"message":"down"}}`, http.StatusInternalServerError)
			})
			c := start(ctx, modelgateway.Options{MaxCalls: 1}, up)
			for range 3 { // with one slot, a call that kept it would make the next one busy
				resp := post(ctx, c, b, false)
				_, _ = io.Copy(io.Discard, resp.Body)
				_ = resp.Body.Close()
				Expect(resp.StatusCode).To(Equal(status))
				Eventually(func() float64 { return inFlight(c) }).WithContext(ctx).Should(BeZero())
				Eventually(func() float64 { return bytesHeld(c) }).WithContext(ctx).Should(BeZero())
			}
			Expect(refused(c, "calls")).To(BeZero())
		},
		Entry("a provider error", `{"model":"m","messages":[{"role":"user","content":"hi"}]}`,
			http.StatusInternalServerError, SpecTimeout(specTimeout)),
		Entry("a refusal of an unknown model", `{"model":"none","messages":[]}`,
			http.StatusNotFound, SpecTimeout(specTimeout)),
		Entry("a refusal of a body that is not JSON", `{"model":`, http.StatusBadRequest, SpecTimeout(specTimeout)),
	)

	// A buffer that grows holds the old and the new copy while it copies: the reservation covers both (#1836). A body
	// of 100 KiB of unknown length grows to 128 KiB from 64 KiB, so its peak is 192 KiB. An open event that comes in
	// 4 KiB reads grows the same way.
	Context("a buffer that grows", func() {
		const size = 100 << 10
		DescribeTable("reserves the old and the new buffer while it copies",
			func(budget int64, fits bool) {
				b := []byte(strings.Repeat("x", size))
				got, ok := modelgateway.ReadInBudget(struct{ io.Reader }{strings.NewReader(string(b))}, budget)
				Expect(ok).To(Equal(fits), "a request body")
				if ok {
					Expect(got).To(Equal(b))
				}
				event := append([]byte("data: "), b...) // an open event: no end yet
				Expect(modelgateway.HoldInBudget(event, 4<<10, budget)).To(Equal(fits), "a stream event")
			},
			Entry("no room in 160 KiB", int64(160<<10), false),
			Entry("room in 192 KiB", int64(192<<10), true),
		)

		// The last growth of an open event goes from at most half of MaxEventSize to MaxEventSize and one read, so the
		// event never holds more than 1.5 × MaxEventSize and two reads, even at its largest.
		It("holds an event of MaxEventSize in 1.5 × MaxEventSize and two reads", func() {
			const read = 32 << 10
			event := make([]byte, modelgateway.MaxEventSize+read) // longer than the bound: the stream ends with an error
			copy(event, "data: ")
			for i := 6; i < len(event); i++ {
				event[i] = 'x'
			}
			Expect(modelgateway.HoldInBudget(event, read, modelgateway.MaxEventSize*3/2+2*read)).To(BeTrue())
		})
	})

	DescribeTable("answers 408 to a request body that is not read whole in time, and gives back the slot and the bytes",
		func(ctx SpecContext, o modelgateway.Options) {
			o.MaxCalls = 1
			c := start(ctx, o, stalled())
			b := body(true, 40<<10)
			pr, pw := io.Pipe()
			DeferCleanup(pw.Close)
			go func() { _, _ = io.WriteString(pw, b[:len(b)/2]) }() // half the body, then nothing more
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url+"/v1/chat/completions", pr)
			Expect(err).NotTo(HaveOccurred())
			req.Header.Set("Authorization", "Bearer "+c.key)
			req.ContentLength = int64(len(b))
			resp, err := http.DefaultClient.Do(req)
			Expect(err).NotTo(HaveOccurred())
			got, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			Expect(resp.StatusCode).To(Equal(http.StatusRequestTimeout), string(got))
			Expect(gateway.DoNotRetry(resp.Header)).To(BeFalse())
			Expect(c.hits.Load()).To(BeZero(), "the provider saw a call whose body was not read whole")
			Expect(inFlight(c)).To(BeZero())
			Expect(bytesHeld(c)).To(BeZero())

			// The one slot is free again: the next call is served.
			s := open(ctx, c, body(true, 0))
			Expect(s.Body.Close()).To(Succeed())
		},
		Entry("at the body read timeout", modelgateway.Options{BodyReadTimeout: 300 * time.Millisecond},
			SpecTimeout(specTimeout)),
		Entry("at the maximum stream length, which counts from the arrival",
			modelgateway.Options{MaxStream: 300 * time.Millisecond}, SpecTimeout(specTimeout)),
	)

	// upstreamParts answers 200 with the content type, writes first, and writes rest only once release is closed.
	upstreamParts := func(contentType, first, rest string, release <-chan struct{}) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			w.Header().Set("Content-Type", contentType)
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, first)
			w.(http.Flusher).Flush()
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
			_, _ = io.WriteString(w, rest)
		})
	}
	usageJSON := func(pad int) (string, string) {
		doc := `{"id":"x","choices":[{"message":{"role":"assistant","content":"` + strings.Repeat("y", pad) + `"}}],` +
			`"usage":{"prompt_tokens":7,"completion_tokens":3}}`
		return doc[:len(doc)/2], doc[len(doc)/2:]
	}

	Context("the answer buffers", func() {
		It("counts a JSON answer that the gateway reads whole in the byte budget", func(ctx SpecContext) {
			release := make(chan struct{})
			first, rest := usageJSON(200 << 10)
			// The answer grows to 256 KiB from 128 KiB: a peak of 384 KiB while it copies, and 256 KiB after.
			c := start(ctx, modelgateway.Options{MaxBytes: 512 << 10}, upstreamParts("application/json", first, rest, release))
			done := make(chan *http.Response, 1)
			go func() {
				defer GinkgoRecover()
				done <- post(ctx, c, body(false, 0), false)
			}()
			// The first half of the answer (100 KiB) is in the gateway's buffer: the call holds it in the budget.
			Eventually(func() float64 { return bytesHeld(c) }).WithContext(ctx).Should(BeNumerically(">=", 100<<10))
			expectBusy(post(ctx, c, body(false, 400<<10), false)) // 128 KiB held + 400 KiB > 512 KiB
			Expect(refused(c, "bytes")).To(Equal(1.0))

			close(release)
			var resp *http.Response
			Eventually(done).WithContext(ctx).Should(Receive(&resp))
			defer func() { _ = resp.Body.Close() }()
			got, err := io.ReadAll(resp.Body)
			Expect(err).NotTo(HaveOccurred())
			Expect(resp.StatusCode).To(Equal(http.StatusOK))
			Expect(string(got)).To(Equal(first + rest))
			Expect(unbuffered(c, "json")).To(BeZero())
		}, SpecTimeout(specTimeout))

		It("passes a JSON answer that the byte budget has no room for through as it comes, whole", func(ctx SpecContext) {
			const budget = 64 << 10
			release := make(chan struct{})
			first, rest := usageJSON(300 << 10)
			c := start(ctx, modelgateway.Options{MaxBytes: budget}, upstreamParts("application/json", first, rest, release))
			resp := post(ctx, c, body(false, 0), false)
			defer func() { _ = resp.Body.Close() }()
			// The head came before the upstream sent the rest: the gateway did not wait to read the answer whole.
			Expect(resp.StatusCode).To(Equal(http.StatusOK))
			Expect(unbuffered(c, "json")).To(Equal(1.0))
			Expect(bytesHeld(c)).To(BeNumerically("<=", budget))
			close(release)
			got, err := io.ReadAll(resp.Body)
			Expect(err).NotTo(HaveOccurred())
			Expect(string(got)).To(Equal(first + rest))
			Eventually(c.records).WithContext(ctx).Should(Equal(1))
		}, SpecTimeout(specTimeout))

		It("counts an open stream event in the byte budget", func(ctx SpecContext) {
			release := make(chan struct{})
			event := `data: {"choices":[{"delta":{"content":"` + strings.Repeat("y", 150<<10) + `"}}]}` + "\n\n"
			c := start(ctx, modelgateway.Options{MaxBytes: 512 << 10},
				upstreamParts("text/event-stream", event[:len(event)-10], event[len(event)-10:]+"data: [DONE]\n\n", release))
			done := make(chan *http.Response, 1)
			go func() {
				defer GinkgoRecover()
				done <- post(ctx, c, body(true, 0), false)
			}()
			// The gateway holds the open event until it is whole, and sends nothing of it: the call holds its bytes in
			// the budget.
			Eventually(func() float64 { return bytesHeld(c) }).WithContext(ctx).Should(BeNumerically(">=", 150<<10))
			expectBusy(post(ctx, c, body(true, 300<<10), false))

			close(release)
			var resp *http.Response
			Eventually(done).WithContext(ctx).Should(Receive(&resp))
			defer func() { _ = resp.Body.Close() }()
			Expect(resp.StatusCode).To(Equal(http.StatusOK))
			got, err := io.ReadAll(resp.Body)
			Expect(err).NotTo(HaveOccurred())
			Expect(string(got)).To(Equal(event + "data: [DONE]\n\n"))
			Expect(unbuffered(c, "event")).To(BeZero())
		}, SpecTimeout(specTimeout))

		It("passes a stream event that the byte budget has no room for through as it comes, unchanged", func(ctx SpecContext) {
			const budget = 64 << 10
			release := make(chan struct{})
			event := `data: {"choices":[{"delta":{"content":"` + strings.Repeat("y", 200<<10) + `"}}]}` + "\n\n"
			usage := `data: {"choices":[],"usage":{"prompt_tokens":7,"completion_tokens":3}}` + "\n\n"
			c := start(ctx, modelgateway.Options{MaxBytes: budget},
				upstreamParts("text/event-stream", event[:len(event)-10], event[len(event)-10:]+usage+"data: [DONE]\n\n", release))
			resp := post(ctx, c, body(true, 0), false)
			defer func() { _ = resp.Body.Close() }()
			// The start of the event reaches the client before the event is whole.
			start := make([]byte, 100<<10)
			_, err := io.ReadFull(resp.Body, start)
			Expect(err).NotTo(HaveOccurred())
			Expect(unbuffered(c, "event")).To(Equal(1.0))
			Expect(bytesHeld(c)).To(BeNumerically("<=", budget))
			close(release)
			rest, err := io.ReadAll(resp.Body)
			Expect(err).NotTo(HaveOccurred())
			Expect(string(start) + string(rest)).To(Equal(event + usage + "data: [DONE]\n\n"))
			Eventually(c.records).WithContext(ctx).Should(Equal(1))
		}, SpecTimeout(specTimeout))

		It("cuts the connection at the maximum stream length while a part of an event is sent", func(ctx SpecContext) {
			event := `data: {"choices":[{"delta":{"content":"` + strings.Repeat("y", 200<<10) + `"}}]}` + "\n\n"
			never := make(chan struct{})
			c := start(ctx, modelgateway.Options{MaxBytes: 64 << 10, MaxStream: 500 * time.Millisecond},
				upstreamParts("text/event-stream", event[:len(event)-10], "", never))
			resp := post(ctx, c, body(true, 0), false)
			defer func() { _ = resp.Body.Close() }()
			got, err := io.ReadAll(resp.Body)
			// No error event can start on a boundary: the client sees a cut stream, never a clean end.
			Expect(err).To(HaveOccurred())
			Expect(string(got)).NotTo(ContainSubstring(modelgateway.MaxStreamType))
		}, SpecTimeout(specTimeout))
	})
})
