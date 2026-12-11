// SPDX-License-Identifier: Apache-2.0

package modelgateway_test

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/gateway"
	"github.com/stateracloud/koinon/internal/modelformat"
	"github.com/stateracloud/koinon/internal/modelgateway"
	"github.com/stateracloud/koinon/internal/money"
)

// The budget of one key across the copies of the model path (#1778, ADR 0097 amendment of 2026-12-11): the
// ledger pushes one net amount to every copy, and each copy enforces its share of it.
var _ = Describe("the budget stop across copies of the model path", func() {
	const (
		copies         = 2
		callersPerCopy = 3
		callsPerCaller = 50 // far more than the limit allows: every caller ends on a refusal
		limitUSD       = "0.10"
		callUSD        = "0.01" // 7 + 3 tokens at $1000 per million tokens
		// The net amount is 10 calls. The bound adds one in-flight response per concurrent call.
		netCalls   = 10
		boundCalls = netCalls + copies*callersPerCopy
		// The ledger's push interval: the wait of a refusal that is not final.
		pushInterval = 30 * time.Second
	)
	var (
		hits atomic.Int64
		up   *httptest.Server
	)
	agent := gateway.AgentRef{Org: "acme", Name: "helper"}

	BeforeEach(func() {
		hits.Store(0)
		up = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			hits.Add(1)
			time.Sleep(time.Millisecond) // keep calls of one copy in flight together
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"x","choices":[],"usage":{"prompt_tokens":7,"completion_tokens":3}}`))
		}))
		DeferCleanup(up.Close)
	})

	It("serves no more than the net amount and one in-flight response per concurrent call, over all copies", func(ctx SpecContext) {
		key, err := gateway.NewKey(agent)
		Expect(err).NotTo(HaveOccurred())
		cfg := gateway.ModelConfig{}
		cfg.Keys = []gateway.Key{key.Key}
		cfg.Providers = []gateway.Provider{{Org: "acme", Name: "p", Type: "custom", BaseURL: up.URL + "/v1", Models: []gateway.Model{
			{Name: "m", Format: modelformat.OpenAI, Price: &gateway.Price{Input: "1000", Output: "1000"}},
		}}}
		// One push of the ledger reaches every copy: the same net amount and generation.
		cfg.SetLimit(agent, &gateway.Limit{Unit: gateway.USD, Amount: money.MustParse(limitUSD), Window: 24 * time.Hour, Generation: "g1"})

		urls := make([]string, copies)
		for i := range copies {
			gw := modelgateway.New(modelgateway.Options{Copies: copies, PushInterval: pushInterval})
			_, err := gw.ApplyModel(ctx, cfg)
			Expect(err).NotTo(HaveOccurred())
			srv := httptest.NewServer(gw.Handler())
			DeferCleanup(srv.Close)
			urls[i] = srv.URL
		}

		var served, refused atomic.Int64
		var wg sync.WaitGroup
		for i := range copies * callersPerCopy {
			wg.Add(1)
			go func(url string) {
				defer GinkgoRecover()
				defer wg.Done()
				for range callsPerCaller {
					req, err := http.NewRequest(http.MethodPost, url+"/v1/chat/completions", bytes.NewBufferString(`{"model":"m","messages":[]}`))
					Expect(err).NotTo(HaveOccurred())
					req.Header.Set("Content-Type", "application/json")
					req.Header.Set("Authorization", "Bearer "+key.Material)
					resp, err := http.DefaultClient.Do(req)
					Expect(err).NotTo(HaveOccurred())
					_, _ = io.Copy(io.Discard, resp.Body)
					Expect(resp.Body.Close()).To(Succeed())
					if resp.StatusCode == http.StatusTooManyRequests {
						refused.Add(1)
						return
					}
					Expect(resp.StatusCode).To(Equal(http.StatusOK))
					served.Add(1)
				}
			}(urls[i%copies])
		}
		wg.Wait()

		Expect(refused.Load()).To(BeEquivalentTo(copies*callersPerCopy), "every caller ends on the budget refusal")
		Expect(hits.Load()).To(Equal(served.Load()), "a refused call never reaches the provider")
		Expect(served.Load()).To(BeNumerically("<=", boundCalls),
			"the copies together serve at most $%s and one $%s response per concurrent call", limitUSD, callUSD)
		Expect(served.Load()).To(BeNumerically(">=", netCalls), "with even traffic the copies spend the whole net amount")
	})

	// The rule of the #1778 amendment: a copy whose share is spent, while the net amount is not, refuses
	// without the final marker and asks the caller to wait for the next push of the ledger. Only a spent net
	// amount gets the final refusal.
	It("refuses with a retryable 429 when only the copy's share is spent, and with the final one when the net amount is", func(ctx SpecContext) {
		key, err := gateway.NewKey(agent)
		Expect(err).NotTo(HaveOccurred())
		cfg := gateway.ModelConfig{}
		cfg.Keys = []gateway.Key{key.Key}
		cfg.Providers = []gateway.Provider{{Org: "acme", Name: "p", Type: "custom", BaseURL: up.URL + "/v1", Models: []gateway.Model{
			{Name: "m", Format: modelformat.OpenAI, Price: &gateway.Price{Input: "1000", Output: "1000"}},
		}}}
		// $0.02 is 2 calls of $0.01: the share of each of the 2 copies is 1 call.
		cfg.SetLimit(agent, &gateway.Limit{Unit: gateway.USD, Amount: money.MustParse("0.02"), Window: 24 * time.Hour, Generation: "g1"})

		gws := make([]*modelgateway.Gateway, copies)
		urls := make([]string, copies)
		for i := range copies {
			gws[i] = modelgateway.New(modelgateway.Options{Copies: copies, PushInterval: pushInterval})
			_, err := gws[i].ApplyModel(ctx, cfg)
			Expect(err).NotTo(HaveOccurred())
			srv := httptest.NewServer(gws[i].Handler())
			DeferCleanup(srv.Close)
			urls[i] = srv.URL
		}
		call := func(url string) (int, http.Header, string) {
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, url+"/v1/chat/completions", bytes.NewBufferString(`{"model":"m","messages":[]}`))
			Expect(err).NotTo(HaveOccurred())
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", "Bearer "+key.Material)
			resp, err := http.DefaultClient.Do(req)
			Expect(err).NotTo(HaveOccurred())
			defer func() { _ = resp.Body.Close() }()
			b, err := io.ReadAll(resp.Body)
			Expect(err).NotTo(HaveOccurred())
			return resp.StatusCode, resp.Header, string(b)
		}

		code, _, _ := call(urls[0])
		Expect(code).To(Equal(http.StatusOK))
		code, h, body := call(urls[0])
		Expect(code).To(Equal(http.StatusTooManyRequests), body)
		Expect(body).To(ContainSubstring("budget_exceeded"))
		Expect(gateway.DoNotRetry(h)).To(BeFalse(), "the share of copy 0 is spent, the net amount is not: the refusal is not final: %v", h)
		Expect(h.Get("Retry-After")).To(Equal("30"), "the wait is the push interval of the ledger, not the end of the window")
		code, _, body = call(urls[1])
		Expect(code).To(Equal(http.StatusOK), "copy 1 still has its share: %s", body)
		Expect(hits.Load()).To(BeEquivalentTo(2), "the refused call never reaches the provider")

		// The ledger records the 2 calls and pushes the remainder: zero, under a new generation.
		cfg.SetLimit(agent, &gateway.Limit{Unit: gateway.USD, Amount: 0, Window: 24 * time.Hour, Generation: "g2"})
		for i := range copies {
			_, err := gws[i].ApplyModel(ctx, cfg)
			Expect(err).NotTo(HaveOccurred())
			code, h, body := call(urls[i])
			Expect(code).To(Equal(http.StatusTooManyRequests), body)
			Expect(body).To(ContainSubstring("budget_exceeded"))
			Expect(gateway.DoNotRetry(h)).To(BeTrue(), "copy %d: the net amount is spent: the refusal is final: %v", i, h)
			wait, err := strconv.Atoi(h.Get("Retry-After"))
			Expect(err).NotTo(HaveOccurred())
			Expect(wait).To(BeNumerically(">", 30), "copy %d: the wait is until the window ends", i)
		}
		Expect(hits.Load()).To(BeEquivalentTo(2))
	})

	// The wait of a refusal that is not final is the push interval, but never past the end of the window: a
	// new window resets the counter before the next push could.
	It("waits only until the window ends when that comes before the next push", func(ctx SpecContext) {
		key, err := gateway.NewKey(agent)
		Expect(err).NotTo(HaveOccurred())
		cfg := gateway.ModelConfig{}
		cfg.Keys = []gateway.Key{key.Key}
		cfg.Providers = []gateway.Provider{{Org: "acme", Name: "p", Type: "custom", BaseURL: up.URL + "/v1", Models: []gateway.Model{
			{Name: "m", Format: modelformat.OpenAI, Price: &gateway.Price{Input: "1000", Output: "1000"}},
		}}}
		// $0.02 is 2 calls of $0.01: the share of each of the 2 copies is 1 call.
		cfg.SetLimit(agent, &gateway.Limit{Unit: gateway.USD, Amount: money.MustParse("0.02"), Window: 24 * time.Hour, Generation: "g1"})
		// A daily window ends at midnight UTC: the clock is 12 s before it, less than the push interval.
		now := time.Date(2026, 12, 12, 23, 59, 48, 0, time.UTC)
		gw := modelgateway.New(modelgateway.Options{Copies: copies, PushInterval: pushInterval, Now: func() time.Time { return now }})
		_, err = gw.ApplyModel(ctx, cfg)
		Expect(err).NotTo(HaveOccurred())
		srv := httptest.NewServer(gw.Handler())
		DeferCleanup(srv.Close)

		var h http.Header
		var body string
		for _, want := range []int{http.StatusOK, http.StatusTooManyRequests} {
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/v1/chat/completions", bytes.NewBufferString(`{"model":"m","messages":[]}`))
			Expect(err).NotTo(HaveOccurred())
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", "Bearer "+key.Material)
			resp, err := http.DefaultClient.Do(req)
			Expect(err).NotTo(HaveOccurred())
			b, err := io.ReadAll(resp.Body)
			Expect(err).NotTo(HaveOccurred())
			Expect(resp.Body.Close()).To(Succeed())
			h, body = resp.Header, string(b)
			Expect(resp.StatusCode).To(Equal(want), body)
		}
		Expect(body).To(ContainSubstring("budget_exceeded"))
		Expect(gateway.DoNotRetry(h)).To(BeFalse(), "only the copy's share is spent: the refusal is not final: %v", h)
		Expect(h.Get("Retry-After")).To(Equal("12"), "the window ends in 12 s, before the next push in 30 s")
	})
})
