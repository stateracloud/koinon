// SPDX-License-Identifier: Apache-2.0

package modelgateway_test

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/stateracloud/koinon/internal/gateway"
	"github.com/stateracloud/koinon/internal/gateway/failkind"
	"github.com/stateracloud/koinon/internal/modelformat"
	"github.com/stateracloud/koinon/internal/modelgateway"
	"github.com/stateracloud/koinon/internal/testing/fakemodel"
)

// lockedLog is a log sink that many goroutines write to.
type lockedLog struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// lines gives the log lines that hold every part.
func (l *lockedLog) lines(parts ...string) []string {
	var out []string
	for _, line := range strings.Split(l.String(), "\n") {
		ok := line != ""
		for _, p := range parts {
			ok = ok && strings.Contains(line, p)
		}
		if ok {
			out = append(out, line)
		}
	}
	return out
}

// issue #1840: the model path names why a request failed or was refused: a result from a fixed set with the
// provider type, a refusal reason, and one log line with the cause. No error text, header or credential.
var _ = Describe("the cause of a failed or refused model request", func() {
	var (
		clk   *testClock
		met   *modelgateway.Metrics
		logs  *lockedLog
		gw    *modelgateway.Gateway
		gwURL string
		key   string
		up    *fakemodel.Server
		upURL string
	)

	BeforeEach(func() {
		clk = &testClock{t: time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC)}
		met = modelgateway.NewMetrics(prometheus.NewRegistry())
		logs = &lockedLog{}
		var err error
		up, err = fakemodel.New(fakemodel.Script{Model: "m", Turns: []fakemodel.Turn{{Text: "hello"}}})
		Expect(err).NotTo(HaveOccurred())
		ts := httptest.NewServer(up)
		DeferCleanup(ts.Close)
		upURL = ts.URL
	})

	// start serves one agent with one provider entry "p" of the type at base, with the model "m".
	start := func(ctx context.Context, providerType, base, keyFile string) {
		gw = modelgateway.New(modelgateway.Options{
			Now: clk.now, AfterFunc: clk.afterFunc, Metrics: met, Logger: slog.New(slog.NewTextHandler(logs, nil)),
		})
		// The handler itself, with no mux in front: it answers a path that is not a route.
		srv := httptest.NewServer(gw.Handler())
		DeferCleanup(srv.Close)
		gwURL = srv.URL
		k, err := gateway.NewKey(gateway.AgentRef{Org: "acme", Name: "helper"})
		Expect(err).NotTo(HaveOccurred())
		key = k.Material
		_, err = gw.ApplyModel(ctx, gateway.ModelConfig{Keys: []gateway.Key{k.Key}, Providers: []gateway.Provider{{
			Org: "acme", Name: "p", Type: providerType, BaseURL: base + "/v1", APIKeyFile: keyFile,
			Models: []gateway.Model{{Name: "m", Format: modelformat.OpenAI, Price: &gateway.Price{Input: "1", Output: "1"}}},
		}}})
		Expect(err).NotTo(HaveOccurred())
	}

	type request struct {
		method, path, auth, body string
		header                   http.Header
	}
	okRequest := func() request {
		return request{
			method: http.MethodPost, path: "/v1/chat/completions", auth: "Bearer " + key,
			body: `{"model":"m","messages":[{"role":"user","content":"hi"}]}`,
		}
	}
	send := func(ctx context.Context, r request) int {
		req, err := http.NewRequestWithContext(ctx, r.method, gwURL+r.path, strings.NewReader(r.body))
		Expect(err).NotTo(HaveOccurred())
		for k, v := range r.header {
			req.Header[k] = v
		}
		if r.auth != "" {
			req.Header.Set("Authorization", r.auth)
		}
		resp, err := http.DefaultClient.Do(req)
		Expect(err).NotTo(HaveOccurred())
		defer func() { _ = resp.Body.Close() }()
		_, _ = io.ReadAll(resp.Body)
		return resp.StatusCode
	}
	faults := func(f fakemodel.Faults) {
		Expect(up.Register(fakemodel.Script{Model: "m", Faults: f, Turns: []fakemodel.Turn{{Text: "hello"}}})).To(Succeed())
	}
	closedPort := func() string {
		l, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
		Expect(err).NotTo(HaveOccurred())
		addr := l.Addr().String()
		Expect(l.Close()).To(Succeed())
		return "http://" + addr
	}

	Describe("a request the provider did not serve", func() {
		DescribeTable("names the cause in the result, the log line and the provider type",
			func(ctx SpecContext, providerType, wantType string, setup func() string, result, cause string) {
				start(ctx, providerType, setup(), "")
				r := okRequest()
				r.header = http.Header{"X-Stainless-Retry-Count": {"2"}}
				Expect(send(ctx, r)).To(BeNumerically(">=", 400))
				Expect(testutil.ToFloat64(met.Requests.WithLabelValues(result, wantType))).To(Equal(1.0))
				Expect(testutil.ToFloat64(met.Requests.WithLabelValues("upstream_error", wantType))).To(BeZero())
				// The line is written before the reply.
				Expect(logs.lines(`msg="model request failed"`, "result="+result, "provider=p", "provider_type="+wantType, cause, "attempt=3")).To(HaveLen(1))
			},
			Entry("a 429", "openai", "openai", func() string { faults(fakemodel.Faults{RateLimit: 1}); return upURL }, "provider_429", "status=429"),
			Entry("a 401", "openrouter", "openrouter", func() string {
				faults(fakemodel.Faults{Refuse: 1, RefuseStatus: http.StatusUnauthorized})
				return upURL
			}, "provider_4xx", "status=401"),
			Entry("a 503", "custom", "other", func() string { faults(fakemodel.Faults{Unavailable: 1}); return upURL }, "provider_5xx", "status=503"),
			Entry("a closed port", "openai", "openai", closedPort, "connect_error", "error_kind=connect"),
			Entry("a certificate the gateway cannot verify", "anthropic", "anthropic", func() string {
				s := httptest.NewTLSServer(up)
				DeferCleanup(s.Close)
				return s.URL
			}, "connect_error", "error_kind=tls"),
		)

		// A dial that did not end in time never reached the provider, as a refused dial: connect_error. A connection
		// that the provider closed or reset after the connect reached it: upstream_error.
		It("gives the result of each kind of a call that got no answer head", func() {
			Expect(modelgateway.TransportResult(failkind.ConnectTimeout)).To(Equal("connect_error"))
			Expect(modelgateway.TransportResult(failkind.Connect)).To(Equal("connect_error"))
			Expect(modelgateway.TransportResult(failkind.Reset)).To(Equal("upstream_error"))
			Expect(modelgateway.TransportResult(failkind.Timeout)).To(Equal("upstream_error"))
		})

		// The line names a cause it has: a status, or a kind. It never holds a key with an empty value.
		It("writes no empty error_kind in the line of a failure", func() {
			var buf bytes.Buffer
			gw := modelgateway.New(modelgateway.Options{Logger: slog.New(slog.NewTextHandler(&buf, nil))})
			modelgateway.LogFailure(gw, "provider_redirect", 0, "")
			Expect(buf.String()).To(ContainSubstring("result=provider_redirect"))
			Expect(buf.String()).NotTo(ContainSubstring("error_kind"))
			buf.Reset()
			modelgateway.LogFailure(gw, "provider_redirect", http.StatusFound, "")
			Expect(buf.String()).To(ContainSubstring("status=302"))
			buf.Reset()
			modelgateway.LogFailure(gw, "connect_error", 0, failkind.Connect)
			Expect(buf.String()).To(ContainSubstring("error_kind=connect"))
		})

		DescribeTable("writes no try for a retry count that is not a number from 0 to 1000",
			func(ctx SpecContext, count string) {
				faults(fakemodel.Faults{Unavailable: 1})
				start(ctx, "openai", upURL, "")
				r := okRequest()
				r.header = http.Header{"X-Stainless-Retry-Count": {count}}
				Expect(send(ctx, r)).To(Equal(http.StatusServiceUnavailable))
				line := logs.lines(`msg="model request failed"`, "result=provider_5xx")
				Expect(line).To(HaveLen(1))
				Expect(line[0]).NotTo(ContainSubstring("attempt="))
			},
			Entry("a negative count", "-1"),
			Entry("a count over 1000", "1001"),
			Entry("text", "two"),
		)

		It("does not send the retry count to the provider", func(ctx SpecContext) {
			start(ctx, "openai", upURL, "")
			r := okRequest()
			r.header = http.Header{"X-Stainless-Retry-Count": {"2"}}
			Expect(send(ctx, r)).To(Equal(http.StatusOK))
			reqs := up.Requests()
			Expect(reqs).To(HaveLen(1))
			Expect(reqs[0].Header.Values("X-Stainless-Retry-Count")).To(BeEmpty())
		})

		It("names a provider key that the gateway cannot read gateway_error", func(ctx SpecContext) {
			start(ctx, "openai", upURL, filepath.Join(GinkgoT().TempDir(), "missing"))
			Expect(send(ctx, okRequest())).To(Equal(http.StatusBadGateway))
			Expect(testutil.ToFloat64(met.Requests.WithLabelValues("gateway_error", "openai"))).To(Equal(1.0))
			Expect(testutil.ToFloat64(met.Requests.WithLabelValues("upstream_error", "openai"))).To(BeZero())
			Expect(up.Requests()).To(BeEmpty())
		})

		It("counts a served request with its provider type and writes no failure line", func(ctx SpecContext) {
			start(ctx, "openai", upURL, "")
			Expect(send(ctx, okRequest())).To(Equal(http.StatusOK))
			// The record ends with the body, which can be after the client read it.
			Eventually(func() float64 { return testutil.ToFloat64(met.Requests.WithLabelValues("ok", "openai")) }).Should(Equal(1.0))
			Expect(logs.lines(`msg="model request failed"`)).To(BeEmpty())
		})
	})

	Describe("a refused request", func() {
		DescribeTable("counts the reason and writes an Info line with the reason and the agent",
			func(ctx SpecContext, change func(*request), reason, agent string) {
				start(ctx, "openai", upURL, "")
				r := okRequest()
				change(&r)
				Expect(send(ctx, r)).To(BeNumerically(">=", 400))
				Expect(testutil.ToFloat64(met.Refusals.WithLabelValues(reason))).To(Equal(1.0))
				Expect(testutil.ToFloat64(met.Requests.WithLabelValues("refused", "none"))).To(Equal(1.0))
				line := logs.lines(`level=INFO`, `msg="refused a model request"`, "reason="+reason)
				Expect(line).To(HaveLen(1))
				Expect(line[0]).To(ContainSubstring("agent=" + agent))
				Expect(line[0]).NotTo(ContainSubstring(gateway.KeyPrefix))
				Expect(up.Requests()).To(BeEmpty())
			},
			Entry("no key", func(r *request) { r.auth = "" }, "no_key", `""`),
			Entry("a key outside the Authorization header", func(r *request) {
				r.header = http.Header{"X-Api-Key": {strings.TrimPrefix(r.auth, "Bearer ")}}
			}, "key_in_other_header", `""`),
			Entry("an unknown key", func(r *request) { r.auth = "Bearer not-a-key" }, "unknown_key", `""`),
			Entry("no route", func(r *request) { r.path = "/v1/embeddings" }, "no_route", "acme/helper"),
			Entry("a GET", func(r *request) { r.method = http.MethodGet }, "method", "acme/helper"),
			Entry("a body that is not a JSON object", func(r *request) { r.body = "[]" }, "not_json", "acme/helper"),
			Entry("an unknown model", func(r *request) { r.body = `{"model":"nope","messages":[]}` }, "model_not_found", "acme/helper"),
		)

		It("counts a request that a draining gateway refuses", func(ctx SpecContext) {
			start(ctx, "openai", upURL, "")
			gw.Drain()
			Expect(send(ctx, okRequest())).To(Equal(http.StatusServiceUnavailable))
			Expect(testutil.ToFloat64(met.Refusals.WithLabelValues("draining"))).To(Equal(1.0))
			Expect(testutil.ToFloat64(met.Requests.WithLabelValues("refused", "none"))).To(Equal(1.0))
		})

		It("writes at most one line per reason in a window, and the counter counts each refusal", func(ctx SpecContext) {
			start(ctx, "openai", upURL, "")
			r := okRequest()
			r.body = `{"model":"nope","messages":[]}`
			for range 3 {
				send(ctx, r)
			}
			Expect(testutil.ToFloat64(met.Refusals.WithLabelValues("model_not_found"))).To(Equal(3.0))
			Expect(logs.lines(`msg="refused a model request"`, "reason=model_not_found")).To(HaveLen(1))
			clk.add(time.Minute)
			send(ctx, r)
			lines := logs.lines(`msg="refused a model request"`, "reason=model_not_found")
			Expect(lines).To(HaveLen(2))
			Expect(lines[1]).To(ContainSubstring("suppressed=2"))
		})
	})
})
