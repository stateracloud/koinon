// SPDX-License-Identifier: Apache-2.0

package stateclient

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"sync/atomic"
	"time"

	connect "connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/prometheus/client_golang/prometheus/testutil"
	dto "github.com/prometheus/client_model/go"

	gwv1 "github.com/stateracloud/koinon/internal/gen/koinon/gateway/v1alpha1"
	"github.com/stateracloud/koinon/internal/gen/koinon/gateway/v1alpha1/gatewayv1alpha1connect"
	"github.com/stateracloud/koinon/internal/testing/racescale"
)

// These specs run the report loop with the production timing and the production HTTP client against fake
// koinon-api replicas on a real clock (#1837): the wait after a failed Report, and the dial of a new connection.

// The modes of a fake replica.
const (
	fakeUp      = iota // it answers Report: revision 1 is the newest
	fakeRefuses        // it answers 503, as podauth.Middleware does when the TokenReview call fails
	fakeSilent         // it reads the request and answers nothing, as a pod on a lost node does
)

// fakeReplica is one koinon-api replica that serves Report.
type fakeReplica struct {
	gatewayv1alpha1connect.UnimplementedGatewayStateServiceHandler
	ts    *httptest.Server
	mode  atomic.Int32
	calls atomic.Int32
	// served counts the Reports that it answered with success.
	served atomic.Int32
	// silenceAfter makes the replica silent right after the next Report that it answers.
	silenceAfter atomic.Bool
	stop         chan struct{}
}

func (f *fakeReplica) Report(context.Context, *gwv1.ReportRequest) (*gwv1.ReportResponse, error) {
	return &gwv1.ReportResponse{LatestRevision: 1, AcksStored: true}, nil
}

func newFakeReplica() *fakeReplica {
	f := &fakeReplica{stop: make(chan struct{})}
	srv := connect.NewServer()
	gatewayv1alpha1connect.RegisterGatewayStateServiceHandler(srv, f)
	mux := http.NewServeMux()
	connecthttp.Mount(mux, srv)
	f.ts = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.calls.Add(1)
		switch f.mode.Load() {
		case fakeRefuses:
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		case fakeSilent:
			// Read the request, so the server sees the client close the connection, and answer nothing.
			_, _ = io.Copy(io.Discard, r.Body)
			select {
			case <-r.Context().Done():
			case <-f.stop:
			}
			return
		}
		mux.ServeHTTP(w, r)
		f.served.Add(1)
		if f.silenceAfter.CompareAndSwap(true, false) {
			f.mode.Store(fakeSilent)
		}
	}))
	DeferCleanup(func() { close(f.stop); f.ts.CloseClientConnections(); f.ts.Close() })
	return f
}

func (f *fakeReplica) addr() string {
	u, err := url.Parse(f.ts.URL)
	Expect(err).NotTo(HaveOccurred())
	return u.Host
}

// logRecords keeps the level and message of each log record.
type logRecords struct {
	mu  sync.Mutex
	all []slog.Record
}

func (l *logRecords) Enabled(context.Context, slog.Level) bool { return true }
func (l *logRecords) Handle(_ context.Context, r slog.Record) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.all = append(l.all, r)
	return nil
}
func (l *logRecords) WithAttrs([]slog.Attr) slog.Handler { return l }
func (l *logRecords) WithGroup(string) slog.Handler      { return l }

// count returns the number of records at level.
func (l *logRecords) count(level slog.Level) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := 0
	for _, r := range l.all {
		if r.Level == level {
			n++
		}
	}
	return n
}

var _ = Describe("the wait after a failed Report and the dial of a new connection (#1837)", func() {
	// startCopy runs the report loop of a copy that applied revision 1, with the production timing and the
	// production HTTP client (Config.HTTP nil).
	startCopy := func(apiURL string) (*Client, *Metrics, *logRecords) {
		m, logs := NewMetrics(nil), &logRecords{}
		c, err := New(Config{
			URL: apiURL, CopyID: "copy-retry-1", Model: noopHalf{}, MCP: noopHalf{}, Metrics: m, Log: slog.New(logs),
			Token: func() (string, error) { return "koinon_test_not-a-real-token", nil },
		})
		Expect(err).NotTo(HaveOccurred())
		c.mu.Lock()
		for _, h := range c.halves() {
			c.applied[h] = 1
		}
		c.received = 1
		c.mu.Unlock()
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() { defer close(done); c.reportLoop(ctx, make(chan struct{})) }()
		DeferCleanup(func() { cancel(); <-done })
		return c, m, logs
	}
	failedCalls := func(m *Metrics) float64 { return testutil.ToFloat64(m.Reports.WithLabelValues(resultFailed)) }

	It("waits ReportRetry, then twice as long up to the interval, each with a jitter of ±20% but never longer than the interval, and starts again after a success", func() {
		p := retryPolicy{first: DefaultReportRetry, interval: DefaultReportInterval}
		within := func(d, want time.Duration) {
			GinkgoHelper()
			Expect(d).To(BeNumerically(">=", want-want/5))
			Expect(d).To(BeNumerically("<=", want+want/5))
		}
		// A wait that reached the interval is never longer than the interval: the jitter only shortens it.
		atInterval := func(d time.Duration) {
			GinkgoHelper()
			Expect(d).To(BeNumerically(">=", DefaultReportInterval-DefaultReportInterval/5))
			Expect(d).To(BeNumerically("<=", DefaultReportInterval))
		}
		for range 200 {
			p = retryPolicy{first: DefaultReportRetry, interval: DefaultReportInterval}
			within(p.next(reportAnswered, true), 500*time.Millisecond)
			within(p.next(reportAnswered, true), time.Second)
			atInterval(p.next(reportAnswered, true))
			atInterval(p.next(reportAnswered, true))
			Expect(p.next(reportOK, true)).To(Equal(DefaultReportInterval), "the cadence of a healthy copy has no jitter")
			within(p.next(reportAnswered, true), 500*time.Millisecond)
			// No answer while the lease is live: a new connection soon, every time.
			p = retryPolicy{first: DefaultReportRetry, interval: DefaultReportInterval}
			for range 5 {
				within(p.next(reportNoAnswer, true), 500*time.Millisecond)
			}
			// Once the lease ended, a call that got no answer backs off too.
			p.next(reportNoAnswer, false)
			p.next(reportNoAnswer, false)
			atInterval(p.next(reportNoAnswer, false))
		}
		seen := map[time.Duration]bool{}
		for range 50 {
			seen[jitter(DefaultReportRetry)] = true
		}
		Expect(len(seen)).To(BeNumerically(">", 1), "the waits of two copies differ")
	})

	It("counts a call as answered only when koinon-api sent the whole response, not when the connection broke after the head", func() {
		// cut answers with the head of a response and part of its body, then closes the connection.
		cut := func(status int) *httptest.Server {
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				ct := "application/json" // the type of a Connect error body
				if status == http.StatusOK {
					ct = r.Header.Get("Content-Type") // a Connect answer has the type of its request
				}
				w.Header().Set("Content-Type", ct)
				w.Header().Set("Content-Length", "64")
				w.WriteHeader(status)
				_, _ = w.Write([]byte(`{"code":`))
				w.(http.Flusher).Flush()
				conn, _, err := http.NewResponseController(w).Hijack()
				if err == nil {
					_ = conn.Close()
				}
			}))
			DeferCleanup(ts.Close)
			return ts
		}
		result := func(apiURL string) reportResult {
			GinkgoHelper()
			c, err := New(Config{
				URL: apiURL, CopyID: "copy-retry-cut", Model: noopHalf{}, MCP: noopHalf{}, Metrics: NewMetrics(nil),
				Token: func() (string, error) { return "koinon_test_not-a-real-token", nil },
			})
			Expect(err).NotTo(HaveOccurred())
			res, err := c.report(context.Background())
			Expect(err).To(HaveOccurred())
			return res
		}
		Expect(result(cut(http.StatusServiceUnavailable).URL)).To(Equal(reportNoAnswer), "an error head with a cut body")
		Expect(result(cut(http.StatusOK).URL)).To(Equal(reportNoAnswer), "a success head with a cut body")
		whole := newFakeReplica()
		whole.mode.Store(fakeRefuses)
		Expect(result(whole.ts.URL)).To(Equal(reportAnswered), "a whole error response")
	})

	It("makes at most 5 calls in 5 s, and logs one warning, while koinon-api answers every Report with an error", func() {
		api := newFakeReplica()
		c, m, logs := startCopy(api.ts.URL)
		Eventually(c.Current).WithTimeout(racescale.D(5 * time.Second)).Should(Succeed())
		api.mode.Store(fakeRefuses)
		Eventually(func() float64 { return failedCalls(m) }).WithTimeout(racescale.D(5 * time.Second)).Should(Equal(1.0))
		first := api.calls.Load()
		time.Sleep(5 * time.Second)
		Expect(api.calls.Load()-first).To(BeNumerically("<=", 4), "the first failed call and at most 4 more in the next 5 s")
		Expect(logs.count(slog.LevelWarn)).To(Equal(1), "one warning for the run of failures")
		api.mode.Store(fakeUp)
		Eventually(func() int { return logs.count(slog.LevelInfo) }).WithTimeout(racescale.D(5*time.Second)).Should(Equal(1), "one line when it works again")
	})

	It("makes at most 5 calls in 5 s while no koinon-api replica takes a connection and the copy has no lease", func() {
		ln, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
		Expect(err).NotTo(HaveOccurred())
		addr := ln.Addr().String()
		Expect(ln.Close()).To(Succeed()) // a dial to it is refused, as to a Service with no endpoints
		_, m, logs := startCopy("http://" + addr)
		time.Sleep(5 * time.Second)
		Expect(failedCalls(m)).To(BeNumerically("<=", 5))
		Expect(logs.count(slog.LevelWarn)).To(Equal(1))
	})

	It("renews the lease soon after a lost node, when new connections to the lost pod get no answer to their dial", func() {
		// The Service is two replicas: a, which serves the copy until its node is lost, and b. After the loss
		// the Service still sends the first two new connections to a, whose SYN gets no answer; the third
		// goes to b.
		a, b := newFakeReplica(), newFakeReplica()
		var lost atomic.Bool
		var lostDials atomic.Int32
		stop := make(chan struct{})
		DeferCleanup(func() { close(stop) })
		orig := dialTCP
		DeferCleanup(func() { dialTCP = orig })
		aAddr, bAddr := a.addr(), b.addr()
		dialTCP = func(ctx context.Context, network, _ string) (net.Conn, error) {
			to := aAddr
			if lost.Load() {
				if lostDials.Add(1) <= 2 {
					select { // the SYN gets no answer
					case <-ctx.Done():
						return nil, ctx.Err()
					case <-stop:
						return nil, errors.New("the spec ended")
					}
				}
				to = bAddr
			}
			return (&net.Dialer{}).DialContext(ctx, network, to)
		}
		c, m, _ := startCopy("http://koinon-api.invalid")
		Eventually(c.Current).WithTimeout(racescale.D(5 * time.Second)).Should(Succeed())
		renewals := func() (uint64, float64) {
			h := &dto.Metric{}
			Expect(m.LeaseRenewalAge.Write(h)).To(Succeed())
			return h.GetHistogram().GetSampleCount(), h.GetHistogram().GetSampleSum()
		}
		// a goes silent right after it answers the next Report, so the lease is 0 s old at the loss.
		lost.Store(true)
		a.silenceAfter.Store(true)
		Eventually(func() int32 { return a.mode.Load() }).WithTimeout(racescale.D(5 * time.Second)).Should(Equal(int32(fakeSilent)))
		// The client can record the last answer of a after a went silent. Every answer of a but the first renewed
		// the lease, so wait until the client recorded each of them.
		Eventually(func() uint64 { n, _ := renewals(); return n }).WithTimeout(racescale.D(5 * time.Second)).
			Should(Equal(uint64(a.served.Load() - 1)))
		count, sum := renewals()
		var maxAge float64
		var unready error
		Eventually(func() int32 {
			if err := c.Current(); err != nil && unready == nil {
				unready = err
			}
			maxAge = max(maxAge, c.leaseAge())
			return b.calls.Load()
		}).WithTimeout(racescale.D(15 * time.Second)).WithPolling(10 * time.Millisecond).Should(BeNumerically(">=", 1))
		Expect(unready).NotTo(HaveOccurred(), "the copy stays ready")
		Eventually(func() uint64 { n, _ := renewals(); return n }).Should(Equal(count + 1))
		_, newSum := renewals()
		GinkgoWriter.Printf("lease age when b renewed it: %.2f s; largest age seen: %.2f s\n", newSum-sum, maxAge)
		// The call on the silent connection times out after 2+2 s; then two dials of 1 s each with a retry of
		// 0.5 s before each, and a retry before the call to b: about 7.5 s. A dial that only the call timeout
		// ends takes 2 s, which gives about 9.5 s.
		Expect(newSum-sum).To(BeNumerically("<", 8.5), "the age of the lease when b renewed it")
		Expect(maxAge).To(BeNumerically("<", 8.5))
		Expect(lostDials.Load()).To(BeNumerically(">=", 3))
	})

	It("renews the lease through another replica when the replica that serves it answers every Report with an error", func() {
		// The Service is two replicas and sends each new connection to the next one: a, b, a, b ... a answers the
		// first Reports, then loses its database and answers each Report with an error at once; b is healthy.
		a, b := newFakeReplica(), newFakeReplica()
		addrs := []string{a.addr(), b.addr()}
		var dials atomic.Int32
		orig := dialTCP
		DeferCleanup(func() { dialTCP = orig })
		dialTCP = func(ctx context.Context, network, _ string) (net.Conn, error) {
			to := addrs[(dials.Add(1)-1)%2]
			return (&net.Dialer{}).DialContext(ctx, network, to)
		}
		c, m, _ := startCopy("http://koinon-api.invalid")
		Eventually(c.Current).WithTimeout(racescale.D(5 * time.Second)).Should(Succeed())
		Expect(b.calls.Load()).To(BeZero(), "the copy starts on a")
		a.mode.Store(fakeRefuses)
		var maxAge float64
		var unready error
		Eventually(func() int32 {
			if err := c.Current(); err != nil && unready == nil {
				unready = err
			}
			maxAge = max(maxAge, c.leaseAge())
			return b.served.Load()
		}).WithTimeout(racescale.D(DefaultFreshFor + 5*time.Second)).WithPolling(10 * time.Millisecond).Should(BeNumerically(">=", 1))
		Expect(unready).NotTo(HaveOccurred(), "the copy stays ready")
		GinkgoWriter.Printf("largest age of the lease: %.2f s; calls to a: %d\n", maxAge, a.calls.Load())
		// The failed call comes 2 s after the last confirmation, and the next call, on a new connection to b, about
		// 0.5 s (at most 0.6 s) after it.
		Expect(maxAge).To(BeNumerically("<", 4), "b renews the lease soon after the first failed call")
		Expect(failedCalls(m)).To(Equal(1.0), "one call went to a after its fault")
	})
})
