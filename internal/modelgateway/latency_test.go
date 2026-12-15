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
	"github.com/stateracloud/koinon/internal/testing/racescale"
)

// pacedWriter moves the test clock by rest before the second write of the body, once the spec has read the first
// event (go_ closed). The upstream handler moves it by 2 s before it answers.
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

// stepTransport is the gateway's upstream transport. It moves the test clock by 1 s at the first read of an answer's
// body: after the gateway has the head, before it has the first bytes of the body.
type stepTransport struct{ clk *testClock }

func (t stepTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := http.DefaultTransport.RoundTrip(r)
	if err == nil {
		resp.Body = &stepBody{ReadCloser: resp.Body, clk: t.clk}
	}
	return resp, err
}

type stepBody struct {
	io.ReadCloser
	clk  *testClock
	once sync.Once
}

func (b *stepBody) Read(p []byte) (int, error) {
	b.once.Do(func() { b.clk.add(time.Second) })
	return b.ReadCloser.Read(p)
}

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
		armed   atomic.Bool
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

		armed.Store(false)
		// The first reading of the clock of an armed request is its arrival: the clock moves 1 s after it, so the
		// send to the provider is 1 s later than the arrival.
		now := func() time.Time {
			t := clk.now()
			if armed.CompareAndSwap(true, false) {
				clk.add(time.Second)
			}
			return t
		}
		gw := modelgateway.New(modelgateway.Options{
			Now: now, AfterFunc: clk.afterFunc, Metrics: met, HTTPClient: &http.Client{Transport: stepTransport{clk: clk}},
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
		armed.Store(true)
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
	// lastRecord waits for the record of the call: the gateway finishes the call when it reads the end of the
	// answer, which can be after the client has the whole answer. The metrics are observed before the record is
	// sent, so a spec reads them after lastRecord.
	lastRecord := func() gateway.UsageRecord {
		GinkgoHelper()
		got := func() []gateway.UsageRecord {
			mu.Lock()
			defer mu.Unlock()
			return append([]gateway.UsageRecord(nil), records...)
		}
		Eventually(got).WithTimeout(racescale.D(5 * time.Second)).Should(HaveLen(1))
		Consistently(got).WithTimeout(50 * time.Millisecond).Should(HaveLen(1))
		return got()[0]
	}

	// A stream: the arrival at 0 s, the send at 1 s, the head at 3 s, the first body bytes at 4 s and the end at
	// 7 s.
	It("observes the duration, the upstream duration and the time to the first token of a stream", func(ctx SpecContext) {
		Expect(send(ctx, true)).To(Equal(http.StatusOK))
		r := lastRecord()
		Expect(r.Duration).To(Equal(7 * time.Second))
		Expect(r.TTFT).To(Equal(4*time.Second), "the first body bytes, not the head")
		n, sum := observed(met.RequestDuration, "ok", "openai")
		Expect(n).To(Equal(uint64(1)))
		Expect(sum).To(Equal(7.0))
		n, sum = observed(met.UpstreamDuration, "ok", "openai")
		Expect(n).To(Equal(uint64(1)))
		Expect(sum).To(Equal(6.0), "from the send, not the arrival")
		n, sum = observed(met.TimeToFirstToken, "openai", "openai")
		Expect(n).To(Equal(uint64(1)))
		Expect(sum).To(Equal(4.0))
	})

	// One JSON answer: the arrival at 0 s, the send at 1 s, the head at 3 s, and the whole body at 4 s.
	It("observes no time to the first token of an answer that is not a stream", func(ctx SpecContext) {
		Expect(send(ctx, false)).To(Equal(http.StatusOK))
		r := lastRecord()
		Expect(r.Duration).To(Equal(4 * time.Second))
		Expect(r.TTFT).To(BeZero())
		n, sum := observed(met.RequestDuration, "ok", "openai")
		Expect(n).To(Equal(uint64(1)))
		Expect(sum).To(Equal(4.0))
		n, sum = observed(met.UpstreamDuration, "ok", "openai")
		Expect(n).To(Equal(uint64(1)))
		Expect(sum).To(Equal(3.0))
		n, _ = observed(met.TimeToFirstToken, "openai", "openai")
		Expect(n).To(BeZero())
	})

	It("observes the duration of a request the provider refused, by its result", func(ctx SpecContext) {
		Expect(up.Register(fakemodel.Script{Model: "m", Faults: fakemodel.Faults{RateLimit: 1}, Turns: []fakemodel.Turn{{Text: "x"}}})).To(Succeed())
		Expect(send(ctx, false)).To(Equal(http.StatusTooManyRequests))
		// The arrival at 0 s, the send at 1 s, the head at 3 s: the call ends at the head of an error answer.
		Expect(lastRecord().Duration).To(Equal(3*time.Second), "to the head of the error answer")
		// Main counts an error head as upstream_error (#1840 splits it by status).
		n, sum := observed(met.RequestDuration, "upstream_error", "openai")
		Expect(n).To(Equal(uint64(1)))
		Expect(sum).To(Equal(3.0))
		n, sum = observed(met.UpstreamDuration, "upstream_error", "openai")
		Expect(n).To(Equal(uint64(1)))
		Expect(sum).To(Equal(2.0))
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
