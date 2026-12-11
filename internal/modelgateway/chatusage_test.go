// SPDX-License-Identifier: Apache-2.0

package modelgateway_test

import (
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

// A chat-completions stream can carry usage on more than one chunk. Each usage is the cumulative state
// of the request, so the details of the last one that reports the prompt tokens hold (#1862).
var _ = Describe("the usage of a chat-completions stream with more than one usage", func() {
	var (
		mu   sync.Mutex
		recs []gateway.UsageRecord
	)
	records := func() []gateway.UsageRecord {
		mu.Lock()
		defer mu.Unlock()
		return append([]gateway.UsageRecord(nil), recs...)
	}

	stream := func(ctx SpecContext, events ...string) gateway.UsageRecord {
		recs = nil
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			for _, e := range events {
				_, _ = io.WriteString(w, "data: "+e+"\n\n")
			}
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
		}))
		DeferCleanup(up.Close)
		keyFile := filepath.Join(GinkgoT().TempDir(), "key")
		Expect(os.WriteFile(keyFile, []byte("koinon_test_not-a-real-provider-key\n"), 0o600)).To(Succeed())
		gw := modelgateway.New(modelgateway.Options{Sink: func(r gateway.UsageRecord) {
			mu.Lock()
			defer mu.Unlock()
			recs = append(recs, r)
		}})
		srv := httptest.NewServer(gw.Handler())
		DeferCleanup(srv.Close)
		k, err := gateway.NewKey(gateway.AgentRef{Org: "acme", Name: "helper"})
		Expect(err).NotTo(HaveOccurred())
		_, err = gw.ApplyModel(ctx, gateway.ModelConfig{Keys: []gateway.Key{k.Key}, Providers: []gateway.Provider{{
			Org: "acme", Name: "p", Type: "openai", BaseURL: up.URL + "/v1", APIKeyFile: keyFile,
			Models: []gateway.Model{{Name: "gpt-5", Format: modelformat.OpenAI, Price: &gateway.Price{Input: "1", Output: "1"}}},
		}}})
		Expect(err).NotTo(HaveOccurred())

		req, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/v1/chat/completions",
			strings.NewReader(`{"model":"gpt-5","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
		Expect(err).NotTo(HaveOccurred())
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+k.Material)
		resp, err := http.DefaultClient.Do(req)
		Expect(err).NotTo(HaveOccurred())
		_, _ = io.Copy(io.Discard, resp.Body)
		Expect(resp.Body.Close()).To(Succeed())
		Expect(resp.StatusCode).To(Equal(http.StatusOK))
		Eventually(records).Should(HaveLen(1))
		return records()[0]
	}

	const chunk = `{"id":"c","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"content":"ok"}}]`

	It("never records negative input tokens when a later usage has no details", func(ctx SpecContext) {
		r := stream(ctx,
			chunk+`,"usage":{"prompt_tokens":100,"completion_tokens":1,"prompt_tokens_details":{"cached_tokens":80}}}`,
			chunk+`,"usage":{"prompt_tokens":10,"completion_tokens":2}}`,
		)
		Expect(r.InputTokens).To(Equal(int64(10)))
		Expect(r.CacheReadTokens).To(BeZero())
		Expect(r.OutputTokens).To(Equal(int64(2)))
	})

	It("keeps the cached count of the last usage that reports it with the prompt tokens", func(ctx SpecContext) {
		r := stream(ctx,
			chunk+`,"usage":{"prompt_tokens":100,"completion_tokens":1}}`,
			chunk+`,"usage":{"prompt_tokens":100,"completion_tokens":5,"prompt_tokens_details":{"cached_tokens":30}}}`,
		)
		Expect(r.InputTokens).To(Equal(int64(70)))
		Expect(r.CacheReadTokens).To(Equal(int64(30)))
		Expect(r.OutputTokens).To(Equal(int64(5)))
	})

	// A later usage that reports the completion tokens without their details is the whole state: the
	// reasoning count of an earlier usage does not hold for it (the review of #1862).
	It("does not keep the reasoning count of an earlier usage when a later one has no details", func(ctx SpecContext) {
		r := stream(ctx,
			chunk+`,"usage":{"prompt_tokens":10,"completion_tokens":50,"completion_tokens_details":{"reasoning_tokens":40}}}`,
			chunk+`,"usage":{"prompt_tokens":10,"completion_tokens":60}}`,
		)
		Expect(r.OutputTokens).To(Equal(int64(60)))
		Expect(r.ReasoningKnown).To(BeFalse())
		Expect(r.ReasoningTokens).To(BeZero())
	})

	It("keeps the reasoning count of the last usage that reports it with the completion tokens", func(ctx SpecContext) {
		r := stream(ctx,
			chunk+`,"usage":{"prompt_tokens":10,"completion_tokens":50}}`,
			chunk+`,"usage":{"prompt_tokens":10,"completion_tokens":60,"completion_tokens_details":{"reasoning_tokens":45}}}`,
		)
		Expect(r.OutputTokens).To(Equal(int64(15)))
		Expect(r.ReasoningKnown).To(BeTrue())
		Expect(r.ReasoningTokens).To(Equal(int64(45)))
	})

	It("keeps the counts when a later usage reports only the completion tokens", func(ctx SpecContext) {
		r := stream(ctx,
			chunk+`,"usage":{"prompt_tokens":100,"completion_tokens":1,"prompt_tokens_details":{"cached_tokens":30}}}`,
			chunk+`,"usage":{"completion_tokens":5}}`,
		)
		Expect(r.InputTokens).To(Equal(int64(70)))
		Expect(r.CacheReadTokens).To(Equal(int64(30)))
		Expect(r.OutputTokens).To(Equal(int64(5)))
	})
})
