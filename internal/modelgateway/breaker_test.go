// SPDX-License-Identifier: Apache-2.0

package modelgateway_test

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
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

// testClock is the gateway's clock and timers in the breaker specs: it moves only when a spec moves it, and a
// move runs the timers that are due, in the spec's goroutine.
type testClock struct {
	mu     sync.Mutex
	t      time.Time
	timers map[int]testTimer
	next   int
}

type testTimer struct {
	at time.Time
	f  func()
}

func (c *testClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

// afterFunc is Options.AfterFunc.
func (c *testClock) afterFunc(d time.Duration, f func()) func() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.timers == nil {
		c.timers = map[int]testTimer{}
	}
	id := c.next
	c.next++
	c.timers[id] = testTimer{at: c.t.Add(d), f: f}
	return func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		_, ok := c.timers[id]
		delete(c.timers, id)
		return ok
	}
}

func (c *testClock) add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	var due []func()
	for id, tm := range c.timers {
		if !tm.at.After(c.t) {
			due = append(due, tm.f)
			delete(c.timers, id)
		}
	}
	c.mu.Unlock()
	for _, f := range due {
		f()
	}
}

// resetter is an upstream that accepts each connection, reads the request and resets the connection before it
// sends a response head.
func resetter(ctx context.Context) string {
	l, err := (&net.ListenConfig{}).Listen(ctx, "tcp", "127.0.0.1:0")
	Expect(err).NotTo(HaveOccurred())
	DeferCleanup(l.Close)
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			_, _ = c.Read(make([]byte, 4096))
			_ = c.(*net.TCPConn).SetLinger(0) // the close sends a RST
			_ = c.Close()
		}
	}()
	return "http://" + l.Addr().String()
}

// The circuit breaker per (org, provider entry) of the model path (ADR 0097, amendment of 2026-12-13).
var _ = Describe("the provider circuit breaker", func() {
	var (
		clk *testClock
		met *modelgateway.Metrics
		up  *fakemodel.Server
		// upURL is the fake model's base URL; a spec may point it at a closed port.
		upURL string
		gwURL string
		keys  map[string]string // org -> key material
		gw    *modelgateway.Gateway
		cfg   gateway.ModelConfig // the config that start applied
	)

	BeforeEach(func() {
		clk = &testClock{t: time.Date(2026, 12, 13, 9, 0, 0, 0, time.UTC)}
		met = modelgateway.NewMetrics(prometheus.NewRegistry())
		var err error
		up, err = fakemodel.New(fakemodel.Script{Model: "m", Turns: []fakemodel.Turn{{Text: "one two three four five six"}}})
		Expect(err).NotTo(HaveOccurred())
		ts := httptest.NewServer(up)
		DeferCleanup(ts.Close)
		upURL = ts.URL
	})

	// start serves the orgs, each with its own agent, key and provider entry "p" (the same name in
	// every org) on upURL, with one model "m" of the format.
	start := func(ctx context.Context, format modelformat.Format, orgs ...string) {
		gw = modelgateway.New(modelgateway.Options{Now: clk.now, AfterFunc: clk.afterFunc, Metrics: met})
		mux := http.NewServeMux()
		for _, p := range gateway.RoutePaths() {
			mux.Handle(p, gw.Handler())
		}
		srv := httptest.NewServer(mux)
		DeferCleanup(srv.Close)
		gwURL = srv.URL
		keys = map[string]string{}
		cfg = gateway.ModelConfig{}
		for _, org := range orgs {
			k, err := gateway.NewKey(gateway.AgentRef{Org: org, Name: "helper"})
			Expect(err).NotTo(HaveOccurred())
			keys[org] = k.Material
			cfg.Keys = append(cfg.Keys, k.Key)
			cfg.Providers = append(cfg.Providers, gateway.Provider{
				Org: org, Name: "p", Type: "custom", BaseURL: upURL + "/v1",
				Models: []gateway.Model{{Name: "m", Format: format, Price: &gateway.Price{Input: "1", Output: "1"}}},
			})
		}
		_, err := gw.ApplyModel(ctx, cfg)
		Expect(err).NotTo(HaveOccurred())
	}

	type answer struct {
		status int
		header http.Header
		body   string
	}
	// callAs sends one model request of the format as the org's agent and reads the whole answer.
	callAs := func(ctx context.Context, org string, format modelformat.Format, stream bool) answer {
		path, body := "/v1/chat/completions", `{"model":"m","messages":[{"role":"user","content":"hi"}]`
		if format == modelformat.Anthropic {
			path, body = "/v1/messages", `{"model":"m","max_tokens":64,"messages":[{"role":"user","content":"hi"}]`
		}
		if stream {
			body += `,"stream":true`
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, gwURL+path, strings.NewReader(body+"}"))
		Expect(err).NotTo(HaveOccurred())
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+keys[org])
		if format == modelformat.Anthropic {
			req.Header.Set("anthropic-version", "2023-06-01")
		}
		resp, err := http.DefaultClient.Do(req)
		Expect(err).NotTo(HaveOccurred())
		defer func() { _ = resp.Body.Close() }()
		b, _ := io.ReadAll(resp.Body) // a cut stream ends with an error after its bytes
		return answer{status: resp.StatusCode, header: resp.Header, body: string(b)}
	}
	call := func(ctx context.Context) answer { return callAs(ctx, "acme", modelformat.OpenAI, false) }
	faults := func(f fakemodel.Faults) {
		Expect(up.Register(fakemodel.Script{Model: "m", Faults: f, Turns: []fakemodel.Turn{{Text: "one two three four five six"}}})).To(Succeed())
	}
	reached := func() int { return len(up.Requests()) }
	// isOpen: the answer is the breaker's own 503, which never reaches the provider.
	isOpen := func(a answer) bool {
		return a.status == http.StatusServiceUnavailable && strings.Contains(a.body, "provider_unavailable")
	}
	retryAfter := func(a answer) string { return a.header.Get("Retry-After") }
	// send is callAs for a goroutine: it asserts nothing, and gives 0 for a call that failed.
	send := func(ctx context.Context) <-chan int {
		out := make(chan int, 1)
		go func() {
			req, _ := http.NewRequestWithContext(ctx, http.MethodPost, gwURL+"/v1/chat/completions",
				strings.NewReader(`{"model":"m","messages":[{"role":"user","content":"hi"}]}`))
			req.Header.Set("Authorization", "Bearer "+keys["acme"])
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				out <- 0
				return
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			out <- resp.StatusCode
		}()
		return out
	}
	// failN makes n calls that reach the provider, which answers each with 503.
	failN := func(ctx context.Context, n int) {
		faults(fakemodel.Faults{Unavailable: n})
		for i := range n {
			a := call(ctx)
			Expect(a.status).To(Equal(http.StatusServiceUnavailable), "call %d", i+1)
			Expect(isOpen(a)).To(BeFalse(), "call %d is the provider's answer, not the breaker's", i+1)
		}
	}

	// apply applies the config of start with these provider entries.
	apply := func(ctx context.Context, providers []gateway.Provider) {
		c := cfg
		c.Providers = providers
		_, err := gw.ApplyModel(ctx, c)
		Expect(err).NotTo(HaveOccurred())
	}
	// moved gives the provider entries of start with the base URL of a new server of the same fake model.
	moved := func() []gateway.Provider {
		ts := httptest.NewServer(up)
		DeferCleanup(ts.Close)
		ps := slices.Clone(cfg.Providers)
		for i := range ps {
			ps[i].BaseURL = ts.URL + "/v1"
		}
		return ps
	}

	DescribeTable("opens after 5 provider failures in a row and answers the 6th call itself, in the route's format",
		func(ctx SpecContext, format modelformat.Format, upstream string, shape func(map[string]any) any) {
			switch upstream {
			case "closed":
				dead := httptest.NewServer(http.NotFoundHandler())
				upURL = dead.URL
				dead.Close() // connect refused
			case "reset":
				upURL = resetter(ctx)
			}
			start(ctx, format, "acme")
			faults(fakemodel.Faults{Unavailable: 5})
			for i := range 5 {
				a := callAs(ctx, "acme", format, false)
				Expect(a.status).To(BeNumerically(">=", 500), "call %d is the provider's answer", i+1)
				Expect(isOpen(a)).To(BeFalse(), "call %d", i+1)
			}
			before := reached()
			clk.add(10 * time.Second)
			a := callAs(ctx, "acme", format, false)
			Expect(a.status).To(Equal(http.StatusServiceUnavailable))
			Expect(reached()).To(Equal(before), "the 6th call does not reach the provider")
			Expect(retryAfter(a)).To(Equal("20"), "the time left of the 30 s")
			Expect(a.header.Get("Content-Type")).To(HavePrefix("application/json"))
			Expect(gateway.DoNotRetry(a.header)).To(BeFalse(), "a retry after Retry-After is useful")
			var body map[string]any
			Expect(json.Unmarshal([]byte(a.body), &body)).To(Succeed(), a.body)
			Expect(shape(body)).To(Equal("provider_unavailable"), a.body)
			Expect(testutil.ToFloat64(met.Requests.WithLabelValues("provider_unavailable", "other"))).To(Equal(1.0))
			Expect(testutil.ToFloat64(met.BreakerOpens.WithLabelValues("failures"))).To(Equal(1.0))
			Expect(testutil.ToFloat64(met.BreakersOpen)).To(Equal(1.0))
		},
		Entry("OpenAI, provider 503s", modelformat.OpenAI, "fake", func(b map[string]any) any {
			e, _ := b["error"].(map[string]any)
			Expect(e).To(HaveKeyWithValue("code", "provider_unavailable"))
			return e["type"]
		}),
		Entry("Anthropic, provider 503s", modelformat.Anthropic, "fake", func(b map[string]any) any {
			Expect(b).To(HaveKeyWithValue("type", "error"))
			e, _ := b["error"].(map[string]any)
			return e["type"]
		}),
		Entry("OpenAI, connect failures", modelformat.OpenAI, "closed", func(b map[string]any) any {
			e, _ := b["error"].(map[string]any)
			return e["type"]
		}),
		Entry("OpenAI, connections reset before the response head", modelformat.OpenAI, "reset", func(b map[string]any) any {
			e, _ := b["error"].(map[string]any)
			return e["type"]
		}),
	)

	It("stays closed after 4 failures and a success: the success resets the count", func(ctx SpecContext) {
		start(ctx, modelformat.OpenAI, "acme")
		failN(ctx, 4)
		faults(fakemodel.Faults{})
		Expect(call(ctx).status).To(Equal(http.StatusOK))
		failN(ctx, 5) // each reaches the provider: the count restarted at the success
		Expect(reached()).To(Equal(10))
		Expect(isOpen(call(ctx))).To(BeTrue(), "5 failures in a row since the success")
	})

	It("does not count a 429 or a 4xx, and they do not reset the count", func(ctx SpecContext) {
		start(ctx, modelformat.OpenAI, "acme")
		faults(fakemodel.Faults{Unavailable: 4, RateLimit: 1, Refuse: 1, RefuseStatus: http.StatusBadRequest})
		for range 4 {
			Expect(call(ctx).status).To(Equal(http.StatusServiceUnavailable))
		}
		a := call(ctx)
		Expect(a.status).To(Equal(http.StatusTooManyRequests), "the provider's 429 passes through")
		Expect(retryAfter(a)).To(Equal("1"), "with the provider's Retry-After")
		Expect(call(ctx).status).To(Equal(http.StatusBadRequest))
		Expect(reached()).To(Equal(6))
		failN(ctx, 1) // the 5th failure in a row
		Expect(isOpen(call(ctx))).To(BeTrue())
		Expect(reached()).To(Equal(7))
	})

	It("does not count a call the client cancels", func(ctx SpecContext) {
		start(ctx, modelformat.OpenAI, "acme")
		faults(fakemodel.Faults{Unavailable: 4, Lockstep: true})
		for range 4 {
			Expect(call(ctx).status).To(Equal(http.StatusServiceUnavailable))
		}
		cctx, cancel := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() {
			defer GinkgoRecover()
			defer close(done)
			req, _ := http.NewRequestWithContext(cctx, http.MethodPost, gwURL+"/v1/chat/completions",
				strings.NewReader(`{"model":"m","messages":[{"role":"user","content":"hi"}]}`))
			req.Header.Set("Authorization", "Bearer "+keys["acme"])
			if resp, err := http.DefaultClient.Do(req); err == nil {
				_ = resp.Body.Close()
			}
		}()
		Eventually(func() int { return up.Waiting("m") }).Should(Equal(1), "the call reached the provider")
		cancel()
		Eventually(done).Should(BeClosed())
		Eventually(func() int { return up.Waiting("m") }).Should(BeZero())
		failN(ctx, 1) // reaches the provider: the cancel did not count as the 5th failure
		Expect(isOpen(call(ctx))).To(BeTrue(), "the cancel did not reset the count either")
	}, SpecTimeout(30*time.Second))

	It("closes after a successful half-open probe and starts the next opening at 30 s again", func(ctx SpecContext) {
		start(ctx, modelformat.OpenAI, "acme")
		failN(ctx, 5)
		Expect(isOpen(call(ctx))).To(BeTrue())
		clk.add(30*time.Second - time.Millisecond)
		Expect(isOpen(call(ctx))).To(BeTrue(), "still open before 30 s")
		clk.add(time.Millisecond)
		faults(fakemodel.Faults{})
		Expect(call(ctx).status).To(Equal(http.StatusOK), "the probe")
		Expect(testutil.ToFloat64(met.BreakersOpen)).To(BeZero())
		Expect(call(ctx).status).To(Equal(http.StatusOK), "closed")
		failN(ctx, 5)
		a := call(ctx)
		Expect(isOpen(a)).To(BeTrue())
		Expect(retryAfter(a)).To(Equal("30"), "the backoff was reset")
	})

	It("doubles the open time on each failed probe, up to 5 minutes", func(ctx SpecContext) {
		start(ctx, modelformat.OpenAI, "acme")
		failN(ctx, 5)
		a := call(ctx)
		Expect(retryAfter(a)).To(Equal("30"))
		wait := 30 * time.Second
		for _, want := range []string{"60", "120", "240", "300", "300"} {
			clk.add(wait)
			faults(fakemodel.Faults{Unavailable: 1})
			n := reached()
			Expect(call(ctx).status).To(Equal(http.StatusServiceUnavailable), "the probe fails")
			Expect(reached()).To(Equal(n+1), "the probe reached the provider")
			a = call(ctx)
			Expect(isOpen(a)).To(BeTrue())
			Expect(retryAfter(a)).To(Equal(want))
			wait = 2 * wait
			if wait > 5*time.Minute {
				wait = 5 * time.Minute
			}
		}
		Expect(testutil.ToFloat64(met.BreakerOpens.WithLabelValues("probe"))).To(Equal(5.0))
	})

	It("keeps one org's breaker apart from another org on the same provider entry", func(ctx SpecContext) {
		start(ctx, modelformat.OpenAI, "acme", "beta")
		failN(ctx, 5)
		Expect(isOpen(call(ctx))).To(BeTrue())
		Expect(callAs(ctx, "beta", modelformat.OpenAI, false).status).To(Equal(http.StatusOK))
		Expect(isOpen(call(ctx))).To(BeTrue(), "acme's stays open")
	})

	It("lets exactly one probe through in half-open and answers every other call 503 meanwhile", func(ctx SpecContext) {
		start(ctx, modelformat.OpenAI, "acme")
		failN(ctx, 5)
		clk.add(30 * time.Second)
		faults(fakemodel.Faults{Lockstep: true})
		probe := send(ctx) // held at the provider until the spec releases it
		Eventually(func() int { return up.Waiting("m") }).Should(Equal(1))
		const others = 8
		// A call that the gateway let through would wait at the provider with the probe: it times out instead.
		octx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		var wg sync.WaitGroup
		got := make(chan answer, others)
		for range others {
			wg.Go(func() {
				defer GinkgoRecover()
				got <- call(octx)
			})
		}
		wg.Wait()
		close(got)
		for a := range got {
			Expect(isOpen(a)).To(BeTrue())
			Expect(retryAfter(a)).To(Equal("30"), "the time left of the probe's 30 s for a response head")
		}
		Expect(up.Waiting("m")).To(Equal(1), "only the probe reached the provider")
		Expect(up.Release("m", 1)).To(Succeed())
		Eventually(probe).Should(Receive(Equal(http.StatusOK)))
		faults(fakemodel.Faults{})
		Expect(call(ctx).status).To(Equal(http.StatusOK), "the probe closed it")
	}, SpecTimeout(30*time.Second))

	It("passes a stream that started and then broke through once, and counts it as a success", func(ctx SpecContext) {
		start(ctx, modelformat.OpenAI, "acme")
		failN(ctx, 4)
		faults(fakemodel.Faults{Truncate: true})
		a := callAs(ctx, "acme", modelformat.OpenAI, true)
		Expect(a.status).To(Equal(http.StatusOK), "the head was the provider's")
		Expect(a.body).To(ContainSubstring("data: "), "the bytes that came passed through")
		Expect(a.body).NotTo(ContainSubstring("[DONE]"), "cut, not completed or rewritten")
		Expect(reached()).To(Equal(5), "not retried")
		failN(ctx, 5) // each reaches the provider: the started stream reset the count
		Expect(isOpen(call(ctx))).To(BeTrue())
	})

	// A probe that counts nothing (item 3 of the amendment) frees its place: the next call is the probe.
	It("lets the next call probe when the probe's client cancels", func(ctx SpecContext) {
		start(ctx, modelformat.OpenAI, "acme")
		failN(ctx, 5)
		clk.add(30 * time.Second)
		faults(fakemodel.Faults{Lockstep: true})
		pctx, cancel := context.WithCancel(ctx)
		probe := send(pctx)
		Eventually(func() int { return up.Waiting("m") }).Should(Equal(1), "the probe reached the provider")
		cancel()
		Eventually(probe).Should(Receive(BeZero()))
		Eventually(func() int { return up.Waiting("m") }).Should(BeZero())
		faults(fakemodel.Faults{})
		n := reached()
		// The gateway ends the canceled probe a moment after its client: until then the place is taken.
		Eventually(func() int { return call(ctx).status }).Should(Equal(http.StatusOK), "the next call is the probe")
		Expect(reached()).To(Equal(n + 1))
		Expect(call(ctx).status).To(Equal(http.StatusOK), "the new probe closed it")
	}, SpecTimeout(30*time.Second))

	It("lets the next call probe when the probe gets a 429", func(ctx SpecContext) {
		start(ctx, modelformat.OpenAI, "acme")
		failN(ctx, 5)
		clk.add(30 * time.Second)
		faults(fakemodel.Faults{RateLimit: 1})
		Expect(call(ctx).status).To(Equal(http.StatusTooManyRequests), "the probe gets the provider's 429")
		n := reached()
		a := call(ctx)
		Expect(isOpen(a)).To(BeFalse(), "the next call is the probe")
		Expect(a.status).To(Equal(http.StatusOK))
		Expect(reached()).To(Equal(n + 1))
	})

	// The head time limit (the maintainer's decision of 2026-12-13): no response head after 30 s is a failure. The
	// request is not canceled, and a head that comes later changes nothing.
	It("opens after 5 calls with no response head in 30 s, and a late head does not undo it", func(ctx SpecContext) {
		start(ctx, modelformat.OpenAI, "acme")
		faults(fakemodel.Faults{Lockstep: true})
		var held []<-chan int
		for range 5 {
			held = append(held, send(ctx))
		}
		Eventually(func() int { return up.Waiting("m") }).Should(Equal(5))
		// The breaker let each call through before it forwarded it, so its head timer runs from now.
		clk.add(30 * time.Second)
		// A call that the gateway let through would wait at the provider: it times out instead.
		octx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		a := call(octx)
		Expect(isOpen(a)).To(BeTrue(), "5 heads late by 30 s are 5 failures")
		Expect(retryAfter(a)).To(Equal("30"))
		Expect(up.Waiting("m")).To(Equal(5), "the requests go on: the gateway did not cancel them")
		Expect(up.Release("m", 5)).To(Succeed())
		for _, h := range held {
			Eventually(h).Should(Receive(Equal(http.StatusOK)), "the late head reaches the client")
		}
		Expect(isOpen(call(ctx))).To(BeTrue(), "the late success heads do not undo the failures")
	}, SpecTimeout(30*time.Second))

	It("fails a probe with no response head in 30 s, doubles the wait and frees the place", func(ctx SpecContext) {
		start(ctx, modelformat.OpenAI, "acme")
		failN(ctx, 5)
		clk.add(30 * time.Second)
		faults(fakemodel.Faults{Lockstep: true})
		probe := send(ctx)
		Eventually(func() int { return up.Waiting("m") }).Should(Equal(1))
		clk.add(10 * time.Second)
		a := call(ctx)
		Expect(isOpen(a)).To(BeTrue())
		Expect(retryAfter(a)).To(Equal("20"), "the time left of the probe's 30 s")
		clk.add(20 * time.Second)
		a = call(ctx)
		Expect(isOpen(a)).To(BeTrue(), "the hung probe failed")
		Expect(retryAfter(a)).To(Equal("60"), "and doubled the open time")
		Expect(testutil.ToFloat64(met.BreakerOpens.WithLabelValues("probe"))).To(Equal(1.0))
		Expect(up.Release("m", 1)).To(Succeed())
		Eventually(probe).Should(Receive(Equal(http.StatusOK)))
		Expect(isOpen(call(ctx))).To(BeTrue(), "the late head of the failed probe does not close it")
		clk.add(60 * time.Second)
		faults(fakemodel.Faults{})
		Expect(call(ctx).status).To(Equal(http.StatusOK), "the place is free: the next call is the probe")
	}, SpecTimeout(30*time.Second))

	It("does not set the count to zero on a 2xx head that comes after the head time limit", func(ctx SpecContext) {
		start(ctx, modelformat.OpenAI, "acme")
		faults(fakemodel.Faults{Lockstep: true})
		var held []<-chan int
		for range 4 {
			held = append(held, send(ctx))
		}
		Eventually(func() int { return up.Waiting("m") }).Should(Equal(4))
		clk.add(30 * time.Second) // 4 failures
		Expect(up.Release("m", 4)).To(Succeed())
		for _, h := range held {
			Eventually(h).Should(Receive(Equal(http.StatusOK)), "a late 2xx head reaches the client")
		}
		failN(ctx, 1) // the 5th failure in a row
		Expect(isOpen(call(ctx))).To(BeTrue(), "the 4 late 2xx heads did not set the count to zero")
	}, SpecTimeout(30*time.Second))

	// Only an apply makes a breaker (item 2 of the amendment): a call never makes one.
	It("lets calls to an entry that has no breaker through, and counts none of them", func(ctx SpecContext) {
		start(ctx, modelformat.OpenAI, "acme")
		Expect(modelgateway.AdmitAndFail(gw, gateway.Provider{Org: "acme", Name: "q"}, 6)).To(Equal(6),
			"no breaker opens for an entry that no applied config has")
		Expect(modelgateway.AdmitAndFail(gw, cfg.Providers[0], 6)).To(Equal(5), "the applied entry has a breaker")
	})

	DescribeTable("gives an entry a new, closed breaker only when an apply drops its entry or changes its base URL",
		func(ctx SpecContext, change func(context.Context), open bool) {
			start(ctx, modelformat.OpenAI, "acme")
			failN(ctx, 5)
			Expect(isOpen(call(ctx))).To(BeTrue())
			change(ctx)
			faults(fakemodel.Faults{})
			a := call(ctx)
			Expect(isOpen(a)).To(Equal(open))
			if !open {
				Expect(a.status).To(Equal(http.StatusOK))
			}
		},
		Entry("an apply removes the entry and the next adds it again", func(ctx context.Context) {
			apply(ctx, nil)
			apply(ctx, cfg.Providers)
		}, false),
		Entry("an apply changes the base URL", func(ctx context.Context) { apply(ctx, moved()) }, false),
		Entry("an apply keeps the entry as it is", func(ctx context.Context) { apply(ctx, cfg.Providers) }, true),
	)

	It("does not count an outcome of a call on a dropped breaker against the new breaker", func(ctx SpecContext) {
		start(ctx, modelformat.OpenAI, "acme")
		faults(fakemodel.Faults{Lockstep: true})
		var held []<-chan int
		for range 5 {
			held = append(held, send(ctx))
		}
		Eventually(func() int { return up.Waiting("m") }).Should(Equal(5))
		apply(ctx, moved()) // a new base URL: a new breaker
		// The 5 calls on the old base URL reach their head time limit.
		clk.add(30 * time.Second)
		faults(fakemodel.Faults{})
		a := call(ctx)
		Expect(isOpen(a)).To(BeFalse(), "the 5 old calls did not count on the new breaker")
		Expect(a.status).To(Equal(http.StatusOK))
		Expect(testutil.ToFloat64(met.BreakersOpen)).To(BeZero())
		Expect(up.Release("m", 5)).To(Succeed())
		for _, h := range held {
			Eventually(h).Should(Receive(Equal(http.StatusOK)))
		}
	}, SpecTimeout(30*time.Second))

	// A 4xx head ends the head time: what comes after the head never counts (item 3 of the amendment).
	It("does not count a 429 whose body takes more than 30 s, and frees the probe's place at its head", func(ctx SpecContext) {
		// The upstream answers the next call after slow is set with a 429 head and the start of its body, and
		// sends the rest of the body only on release. Every other call goes to the fake model.
		var slow atomic.Bool
		release := make(chan struct{}, 2)
		slowUp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !slow.CompareAndSwap(true, false) {
				up.ServeHTTP(w, r)
				return
			}
			_, _ = io.Copy(io.Discard, r.Body)
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"error":`)
			w.(http.Flusher).Flush()
			select {
			case <-release:
			case <-r.Context().Done():
			}
			_, _ = io.WriteString(w, `{"type":"requests","message":"slow"}}`)
		}))
		DeferCleanup(slowUp.Close)
		upURL = slowUp.URL
		start(ctx, modelformat.OpenAI, "acme")
		// head sends one call and returns at its response head; the body is still on its way.
		head := func() *http.Response {
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, gwURL+"/v1/chat/completions",
				strings.NewReader(`{"model":"m","messages":[{"role":"user","content":"hi"}]}`))
			Expect(err).NotTo(HaveOccurred())
			req.Header.Set("Authorization", "Bearer "+keys["acme"])
			slow.Store(true)
			resp, err := http.DefaultClient.Do(req)
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(resp.Body.Close)
			Expect(resp.StatusCode).To(Equal(http.StatusTooManyRequests))
			return resp
		}
		finish := func(resp *http.Response) {
			release <- struct{}{}
			_, err := io.Copy(io.Discard, resp.Body)
			Expect(err).NotTo(HaveOccurred())
		}

		failN(ctx, 4)
		resp := head()
		clk.add(30 * time.Second) // more than 30 s after the call, the body is not complete
		finish(resp)
		failN(ctx, 1) // reaches the provider: the slow 429 was not the 5th failure
		Expect(isOpen(call(ctx))).To(BeTrue(), "and it did not set the count to zero")

		clk.add(30 * time.Second)
		resp = head() // the probe
		faults(fakemodel.Faults{})
		Expect(call(ctx).status).To(Equal(http.StatusOK), "the probe's 429 head freed its place: this call is the probe")
		finish(resp)
	}, SpecTimeout(30*time.Second))
})
