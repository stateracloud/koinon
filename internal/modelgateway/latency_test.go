// SPDX-License-Identifier: Apache-2.0

package modelgateway_test

import (
	"bufio"
	"context"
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
	dto "github.com/prometheus/client_model/go"

	"github.com/stateracloud/koinon/internal/gateway"
	"github.com/stateracloud/koinon/internal/modelformat"
	"github.com/stateracloud/koinon/internal/modelgateway"
	"github.com/stateracloud/koinon/internal/testing/fakemodel"
)

// pacedWriter moves the test clock as the upstream answers: by head before the response head, and by rest
// before the second write of the body, once the spec has read the first event (go_ closed).
type pacedWriter struct {
	http.ResponseWriter
	clk    *testClock
	rest   time.Duration
	go_    <-chan struct{}
	writes int
}

func (w *pacedWriter) Write(p []byte) (int, error) {
	w.writes++
	if w.writes == 2 {
		<-w.go_
		w.clk.add(w.rest)
	}
	return w.ResponseWriter.Write(p)
}

func (w *pacedWriter) Flush() { _ = http.NewResponseController(w.ResponseWriter).Flush() }

// observed is the sample count and the sample sum of one series of a histogram.
func observed(h *prometheus.HistogramVec, labels ...string) (uint64, float64) {
	GinkgoHelper()
	m := &dto.Metric{}
	o, err := h.GetMetricWithLabelValues(labels...)
	Expect(err).NotTo(HaveOccurred())
	Expect(o.(prometheus.Metric).Write(m)).To(Succeed())
	return m.GetHistogram().GetSampleCount(), m.GetHistogram().GetSampleSum()
}

// issue #1839: the model path exports its latency (the request, the upstream call and the time to the first token),
// and the usage record carries the duration and the time to the first token.
var _ = Describe("the latency of a model request", func() {
	var (
		clk     *testClock
		met     *modelgateway.Metrics
		mu      sync.Mutex
		records []gateway.UsageRecord
		gwURL   string
		key     string
		up      *fakemodel.Server
		head    atomic.Int64
		rest    atomic.Int64
		go_     chan struct{}
	)

	BeforeEach(func(ctx SpecContext) {
		clk = &testClock{t: time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC)}
		met = modelgateway.NewMetrics(prometheus.NewRegistry())
		records = nil
		head.Store(int64(2 * time.Second))
		rest.Store(int64(3 * time.Second))
		go_ = make(chan struct{})
		var err error
		up, err = fakemodel.New(fakemodel.Script{Model: "m", Turns: []fakemodel.Turn{{Text: "hello there, this is long"}}})
		Expect(err).NotTo(HaveOccurred())
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			clk.add(time.Duration(head.Load()))
			up.ServeHTTP(&pacedWriter{ResponseWriter: w, clk: clk, rest: time.Duration(rest.Load()), go_: go_}, r)
		}))
		DeferCleanup(ts.Close)

		gw := modelgateway.New(modelgateway.Options{
			Now: clk.now, AfterFunc: clk.afterFunc, Metrics: met,
			Sink: func(r gateway.UsageRecord) { mu.Lock(); defer mu.Unlock(); records = append(records, r) },
		})
		srv := httptest.NewServer(gw.Handler())
		DeferCleanup(srv.Close)
		gwURL = srv.URL
		k, err := gateway.NewKey(gateway.AgentRef{Org: "acme", Name: "helper"})
		Expect(err).NotTo(HaveOccurred())
		key = k.Material
		_, err = gw.ApplyModel(ctx, gateway.ModelConfig{Keys: []gateway.Key{k.Key}, Providers: []gateway.Provider{{
			Org: "acme", Name: "p", Type: "openai", BaseURL: ts.URL + "/v1",
			Models: []gateway.Model{{Name: "m", Format: modelformat.OpenAI, Price: &gateway.Price{Input: "1", Output: "1"}}},
		}}})
		Expect(err).NotTo(HaveOccurred())
	})

	// send posts one chat request. For a stream, it closes go_ once it has read the first event.
	send := func(ctx context.Context, stream bool) int {
		GinkgoHelper()
		body := `{"model":"m","messages":[{"role":"user","content":"hi"}]}`
		if stream {
			body = `{"model":"m","stream":true,"messages":[{"role":"user","content":"hi"}]}`
		} else {
			close(go_)
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, gwURL+"/v1/chat/completions", strings.NewReader(body))
		Expect(err).NotTo(HaveOccurred())
		req.Header.Set("Authorization", "Bearer "+key)
		resp, err := http.DefaultClient.Do(req)
		Expect(err).NotTo(HaveOccurred())
		defer func() { _ = resp.Body.Close() }()
		if stream {
			br := bufio.NewReader(resp.Body)
			for {
				line, err := br.ReadString('\n')
				Expect(err).NotTo(HaveOccurred())
				if strings.HasPrefix(line, "data: ") {
					break
				}
			}
			close(go_)
			_, _ = io.Copy(io.Discard, br)
		} else {
			_, _ = io.Copy(io.Discard, resp.Body)
		}
		return resp.StatusCode
	}
	lastRecord := func() gateway.UsageRecord {
		GinkgoHelper()
		mu.Lock()
		defer mu.Unlock()
		Expect(records).To(HaveLen(1))
		return records[0]
	}

	It("observes the duration, the upstream duration and the time to the first token of a stream", func(ctx SpecContext) {
		Expect(send(ctx, true)).To(Equal(http.StatusOK))
		n, sum := observed(met.RequestDuration, "ok", "openai")
		Expect(n).To(Equal(uint64(1)))
		Expect(sum).To(Equal(5.0))
		n, sum = observed(met.UpstreamDuration, "ok", "openai")
		Expect(n).To(Equal(uint64(1)))
		Expect(sum).To(Equal(5.0))
		n, sum = observed(met.TimeToFirstToken, "openai", "openai")
		Expect(n).To(Equal(uint64(1)))
		Expect(sum).To(Equal(2.0))
		r := lastRecord()
		Expect(r.Duration).To(Equal(5 * time.Second))
		Expect(r.TTFT).To(Equal(2 * time.Second))
	})

	It("observes no time to the first token of an answer that is not a stream", func(ctx SpecContext) {
		Expect(send(ctx, false)).To(Equal(http.StatusOK))
		n, sum := observed(met.RequestDuration, "ok", "openai")
		Expect(n).To(Equal(uint64(1)))
		Expect(sum).To(Equal(2.0))
		n, _ = observed(met.TimeToFirstToken, "openai", "openai")
		Expect(n).To(BeZero())
		r := lastRecord()
		Expect(r.Duration).To(Equal(2 * time.Second))
		Expect(r.TTFT).To(BeZero())
	})

	It("observes the duration of a request the provider refused, by its result", func(ctx SpecContext) {
		Expect(up.Register(fakemodel.Script{Model: "m", Faults: fakemodel.Faults{RateLimit: 1}, Turns: []fakemodel.Turn{{Text: "x"}}})).To(Succeed())
		Expect(send(ctx, false)).To(Equal(http.StatusTooManyRequests))
		n, sum := observed(met.RequestDuration, "provider_429", "openai")
		Expect(n).To(Equal(uint64(1)))
		Expect(sum).To(Equal(2.0))
		n, _ = observed(met.UpstreamDuration, "provider_429", "openai")
		Expect(n).To(Equal(uint64(1)))
		Expect(lastRecord().Duration).To(Equal(2 * time.Second))
	})

	It("observes nothing for a request the gateway refused before the provider", func(ctx SpecContext) {
		close(go_)
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, gwURL+"/v1/chat/completions", strings.NewReader(`{}`))
		Expect(err).NotTo(HaveOccurred())
		resp, err := http.DefaultClient.Do(req)
		Expect(err).NotTo(HaveOccurred())
		_ = resp.Body.Close()
		Expect(resp.StatusCode).To(Equal(http.StatusUnauthorized))
		for _, h := range []*prometheus.HistogramVec{met.RequestDuration, met.UpstreamDuration, met.TimeToFirstToken} {
			Expect(testutilCount(h)).To(BeZero())
		}
	})

	It("uses the OTel GenAI buckets, up to the longest stream", func() {
		Expect(modelgateway.DurationBuckets).To(Equal([]float64{0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60, 120, 300, 600}))
		Expect(modelgateway.TTFTBuckets).To(Equal([]float64{0.001, 0.0025, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60, 120}))
	})
})

// testutilCount is the sample count of all the series of a histogram.
func testutilCount(h *prometheus.HistogramVec) uint64 {
	GinkgoHelper()
	ch := make(chan prometheus.Metric, 64)
	h.Collect(ch)
	close(ch)
	var n uint64
	for m := range ch {
		d := &dto.Metric{}
		Expect(m.Write(d)).To(Succeed())
		n += d.GetHistogram().GetSampleCount()
	}
	return n
}
