// SPDX-License-Identifier: Apache-2.0

package modelgateway_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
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
		mu   sync.Mutex
		recs []gateway.UsageRecord
	)
	records := func() []gateway.UsageRecord {
		mu.Lock()
		defer mu.Unlock()
		return append([]gateway.UsageRecord(nil), recs...)
	}

	// start serves one model "m" of the format from a fake model with the faults, behind a gateway with the bound.
	start := func(ctx context.Context, bound time.Duration, format modelformat.Format, f fakemodel.Faults) (url, key string) {
		mu.Lock()
		recs = nil
		mu.Unlock()
		up, err := fakemodel.New(fakemodel.Script{Model: "m", Faults: f, Turns: []fakemodel.Turn{{
			Text: text, Usage: fakemodel.Usage{InputTokens: 11, OutputTokens: 8},
		}}})
		Expect(err).NotTo(HaveOccurred())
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
		Expect(err).NotTo(HaveOccurred(), "the stream ends cleanly, not with a cut connection")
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

	It("answers a call whose head is not there at the bound with a 504 in the API's error shape", func(ctx SpecContext) {
		url, key := start(ctx, 300*time.Millisecond, modelformat.OpenAI, fakemodel.Faults{Delay: 5 * time.Second})
		status, body := call(ctx, url, key, modelformat.OpenAI, false)
		Expect(status).To(Equal(http.StatusGatewayTimeout))
		Expect(body).To(ContainSubstring(`"type":"` + modelgateway.MaxStreamType + `"`))
		Eventually(records).Should(HaveLen(1))
		Expect(records()[0].Error).To(Equal("MaxStream"))
	})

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
