// SPDX-License-Identifier: Apache-2.0

package stateclient

import (
	"context"
	"errors"
	"math/rand/v2"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/prometheus/client_golang/prometheus/testutil"
	dto "github.com/prometheus/client_model/go"

	"github.com/stateracloud/koinon/internal/gateway"
	"github.com/stateracloud/koinon/internal/gateway/staterev"
	gwv1 "github.com/stateracloud/koinon/internal/gen/koinon/gateway/v1alpha1"
	"github.com/stateracloud/koinon/internal/gen/koinon/gateway/v1alpha1/gatewayv1alpha1connect"
	"github.com/stateracloud/koinon/internal/testing/racescale"
)

// The tests of the freshness lease (ADR 0132 decision 6, #1610) run on a fake clock and a fake Report call, so
// every edge is tested at the edge. They never open a stream: the lease must not depend on one.

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (f *fakeClock) now() time.Time { f.mu.Lock(); defer f.mu.Unlock(); return f.t }
func (f *fakeClock) advance(d time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.t = f.t.Add(d)
}
func (f *fakeClock) set(t time.Time) { f.mu.Lock(); defer f.mu.Unlock(); f.t = t }

// fakeAPI answers Report from a function; the other calls of the service panic (nil embedded client).
type fakeAPI struct {
	gatewayv1alpha1connect.GatewayStateServiceClient
	mu      sync.Mutex
	reqs    []*gwv1.ReportRequest
	onRerpt func(ctx context.Context, req *gwv1.ReportRequest) (*gwv1.ReportResponse, error)
}

func (f *fakeAPI) Report(ctx context.Context, req *gwv1.ReportRequest) (*gwv1.ReportResponse, error) {
	f.mu.Lock()
	f.reqs = append(f.reqs, req)
	fn := f.onRerpt
	f.mu.Unlock()
	return fn(ctx, req)
}

func (f *fakeAPI) requests() []*gwv1.ReportRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]*gwv1.ReportRequest(nil), f.reqs...)
}

type noopHalf struct{}

func (noopHalf) ApplyModel(context.Context, gateway.ModelConfig) (gateway.Revision, error) {
	return "m", nil
}

func (noopHalf) ApplyMCP(context.Context, gateway.MCPConfig) (gateway.Revision, error) {
	return "c", nil
}

var epoch = time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)

const S = staterev.CopyFreshFor

var _ = Describe("the freshness lease of a gateway copy (#1610)", func() {
	var (
		clock   *fakeClock
		api     *fakeAPI
		c       *Client
		latest  int64
		reports *Metrics
	)

	newClient := func(cfg Config) {
		clock = &fakeClock{t: epoch}
		api = &fakeAPI{}
		latest = 0
		api.onRerpt = func(context.Context, *gwv1.ReportRequest) (*gwv1.ReportResponse, error) {
			return &gwv1.ReportResponse{LatestRevision: latest, AcksStored: true}, nil
		}
		reports = NewMetrics(nil)
		cfg.URL, cfg.CopyID, cfg.Now, cfg.Metrics = "http://koinon-api.invalid", "copy-lease-1", clock.now, reports
		cfg.Token = func() (string, error) { return "koinon_test_not-a-real-token", nil }
		if cfg.Model == nil && cfg.MCP == nil {
			cfg.Model, cfg.MCP = noopHalf{}, noopHalf{}
		}
		var err error
		c, err = New(cfg)
		Expect(err).NotTo(HaveOccurred())
		c.api = api
	}
	// apply says that the copy applied revision rev for every half it serves.
	apply := func(rev int64) {
		c.mu.Lock()
		defer c.mu.Unlock()
		for _, h := range c.halves() {
			c.applied[h] = rev
		}
		c.received = rev
	}
	report := func() { c.Report(context.Background()) }
	// at moves the clock to epoch+d.
	at := func(d time.Duration) { clock.set(epoch.Add(d)) }

	BeforeEach(func() { newClient(Config{}) })

	It("is not current before the first confirming report, and current at once after it", func() {
		Expect(c.Current()).NotTo(Succeed())
		latest = 3
		report()
		Expect(c.Current()).NotTo(Succeed(), "latest is 3 and nothing is applied")
		apply(3)
		report()
		Expect(c.Current()).To(Succeed())
	})

	It("is not current while no revision exists", func() {
		report() // latest 0, nothing applied: "no revision" is no proof
		Expect(c.Current()).NotTo(Succeed())
	})

	It("sends what each half applied and whether it serves MCP", func() {
		latest = 3
		apply(3)
		c.mu.Lock()
		delete(c.applied, gwv1.Half_HALF_MCP)
		c.mu.Unlock()
		report()
		req := api.requests()[0]
		Expect(req.GetCopyId()).To(Equal("copy-lease-1"))
		Expect(req.GetServesMcp()).To(BeTrue())
		Expect(req.GetApplied()).To(HaveLen(1))
		Expect(req.GetApplied()[0].GetHalf()).To(Equal(gwv1.Half_HALF_MODEL))
		Expect(req.GetApplied()[0].GetRevision()).To(Equal(int64(3)))
		Expect(c.Current()).NotTo(Succeed(), "the MCP half applied nothing")
	})

	It("needs only the halves that it serves", func() {
		newClient(Config{Model: noopHalf{}})
		latest = 3
		apply(3)
		report()
		Expect(c.Current()).To(Succeed())
		Expect(api.requests()[0].GetServesMcp()).To(BeFalse())
	})

	It("stays ready until S after the last confirming report when an apply hangs, and not a moment longer", func() {
		latest = 3
		apply(3)
		report() // sent at 0 s, confirmed
		latest = 4
		for t := 2 * time.Second; t <= 8*time.Second; t += 2 * time.Second { // the apply of 4 hangs: nothing confirms
			at(t)
			report()
		}
		at(S - time.Millisecond)
		Expect(c.Current()).To(Succeed())
		at(S)
		Expect(c.Current()).NotTo(Succeed())
	})

	It("is unready at the last confirmation + S when reports fail for 9.9 s and then a hung apply follows (round 4)", func() {
		latest = 3
		apply(3)
		report() // confirmed at 0 s
		api.onRerpt = func(context.Context, *gwv1.ReportRequest) (*gwv1.ReportResponse, error) {
			return nil, errors.New("koinon-api unavailable")
		}
		for t := 2 * time.Second; t < 9900*time.Millisecond; t += 2 * time.Second {
			at(t)
			report()
		}
		at(9900 * time.Millisecond)
		report()
		Expect(testutil.ToFloat64(reports.Reports.WithLabelValues("failed"))).To(BeNumerically(">=", 4))
		api.onRerpt = func(context.Context, *gwv1.ReportRequest) (*gwv1.ReportResponse, error) {
			return &gwv1.ReportResponse{LatestRevision: 4, AcksStored: true}, nil // the apply of 4 hangs
		}
		report()
		Expect(c.Current()).To(Succeed(), "9.9 s since the last confirmation")
		at(S)
		Expect(c.Current()).NotTo(Succeed(), "0.1 s after the reports recover, not 10 s after the revision was received")
	})

	It("counts the lease from the send of the report, not from the answer", func() {
		latest = 3
		apply(3)
		// The answer comes 9 s after the send.
		api.onRerpt = func(context.Context, *gwv1.ReportRequest) (*gwv1.ReportResponse, error) {
			clock.advance(9 * time.Second)
			return &gwv1.ReportResponse{LatestRevision: 3, AcksStored: true}, nil
		}
		report()
		Expect(c.Current()).To(Succeed(), "1 s of the lease is left")
		clock.advance(time.Second - time.Nanosecond)
		Expect(c.Current()).To(Succeed())
		clock.advance(time.Nanosecond)
		Expect(c.Current()).NotTo(Succeed())

		// An answer later than S confirms nothing that is still valid.
		newClient(Config{})
		latest = 3
		apply(3)
		api.onRerpt = func(context.Context, *gwv1.ReportRequest) (*gwv1.ReportResponse, error) {
			clock.advance(S + time.Second)
			return &gwv1.ReportResponse{LatestRevision: 3, AcksStored: true}, nil
		}
		report()
		Expect(c.Current()).NotTo(Succeed(), "sent 11 s ago: unready the moment the answer arrives")
	})

	It("never moves the confirmation back when a slow earlier report finishes after a later one", func() {
		latest = 3
		apply(3)
		// The first Report is sent at 1 s and its answer is held until a later Report confirmed.
		entered, release := make(chan struct{}), make(chan struct{})
		var calls int
		api.onRerpt = func(context.Context, *gwv1.ReportRequest) (*gwv1.ReportResponse, error) {
			api.mu.Lock()
			calls++
			first := calls == 1
			api.mu.Unlock()
			if first {
				close(entered)
				<-release
			}
			return &gwv1.ReportResponse{LatestRevision: 3, AcksStored: true}, nil
		}
		at(time.Second)
		slow := make(chan struct{})
		go func() { defer close(slow); report() }()
		DeferCleanup(func() {
			select {
			case <-release:
			default:
				close(release)
			}
		})
		Eventually(entered).Should(BeClosed())
		at(5 * time.Second)
		report() // confirmed at 5 s
		close(release)
		Eventually(slow).Should(BeClosed()) // the report sent at 1 s finishes now
		at(14*time.Second + 999*time.Millisecond)
		Expect(c.Current()).To(Succeed())
		at(15 * time.Second)
		Expect(c.Current()).NotTo(Succeed())
	})

	It("stays ready while the stream is silent and reports keep confirming; a failing report ends it at S", func() {
		latest = 3
		apply(3)
		for t := time.Duration(0); t <= 5*time.Minute; t += 2 * time.Second { // no revision for five minutes
			at(t)
			report()
			Expect(c.Current()).To(Succeed(), "at %s", t)
		}
		api.onRerpt = func(context.Context, *gwv1.ReportRequest) (*gwv1.ReportResponse, error) {
			return nil, errors.New("database unavailable")
		}
		last := 5 * time.Minute
		for t := last + 2*time.Second; t < last+S; t += 2 * time.Second {
			at(t)
			report()
		}
		at(last + S - time.Millisecond)
		Expect(c.Current()).To(Succeed())
		at(last + S)
		Expect(c.Current()).NotTo(Succeed())
	})

	It("restarts the stream after two reports that see a revision it never delivered, not after one", func() {
		restarts := 0
		c.mu.Lock()
		c.restart = func() { restarts++ }
		c.mu.Unlock()
		latest = 3
		apply(3)
		report()
		latest = 4 // published, never delivered (a silent stream)
		report()
		Expect(restarts).To(BeZero())
		report()
		Expect(restarts).To(Equal(1))
		Expect(c.Current()).To(Succeed(), "the lease runs on while the copy catches up")

		// A revision that was delivered but is still being applied does not end the session, which would
		// cancel the apply.
		latest = 5
		c.mu.Lock()
		c.received = 5
		c.mu.Unlock()
		for range 5 {
			report()
		}
		Expect(restarts).To(Equal(1))
	})

	It("does not restart the stream when a delivery overtakes a Report answer (#1610)", func() {
		restarts := 0
		c.mu.Lock()
		c.restart = func() { restarts++ }
		c.mu.Unlock()
		latest = 2
		apply(2)
		report()
		at(2 * time.Second)
		latest = 3 // published, not yet delivered
		report()
		Expect(restarts).To(BeZero(), "one miss")
		// The next Report reads 4; before its answer is handled, the stream delivers 5.
		api.onRerpt = func(context.Context, *gwv1.ReportRequest) (*gwv1.ReportResponse, error) {
			clock.advance(100 * time.Millisecond)
			c.delivered(5)
			return &gwv1.ReportResponse{LatestRevision: 4, AcksStored: true}, nil
		}
		at(4 * time.Second)
		report()
		Expect(restarts).To(BeZero(), "the stale answer 4 is no second miss: the stream delivered 5 meanwhile")

		// A stream that stays silent still restarts after two misses.
		api.onRerpt = func(context.Context, *gwv1.ReportRequest) (*gwv1.ReportResponse, error) {
			return &gwv1.ReportResponse{LatestRevision: 6, AcksStored: true}, nil
		}
		at(6 * time.Second)
		report()
		Expect(restarts).To(Equal(1))
	})

	It("is unready at S when the stream stays silent after the restart too", func() {
		latest = 3
		apply(3)
		report()
		latest = 4
		for t := 2 * time.Second; t <= 8*time.Second; t += 2 * time.Second {
			at(t)
			report()
		}
		at(S)
		Expect(c.Current()).NotTo(Succeed())
	})

	It("is unready at S when a report never answers (a silent partition of the unary call)", func() {
		newClient(Config{ReportTimeout: 30 * time.Millisecond})
		latest = 3
		apply(3)
		report()
		api.onRerpt = func(ctx context.Context, _ *gwv1.ReportRequest) (*gwv1.ReportResponse, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		at(2 * time.Second)
		report()
		Expect(c.Current()).To(Succeed())
		at(S)
		Expect(c.Current()).NotTo(Succeed())
	})

	It("stays ready when the ack could not be stored, sends it again with the next report, and starts no new session", func() {
		latest = 3
		apply(3)
		restarts := 0
		c.mu.Lock()
		c.restart = func() { restarts++ }
		c.mu.Unlock()
		api.onRerpt = func(context.Context, *gwv1.ReportRequest) (*gwv1.ReportResponse, error) {
			return &gwv1.ReportResponse{LatestRevision: 3, AcksStored: false}, nil // an ack-only write failure
		}
		for t := time.Duration(0); t <= time.Minute; t += 2 * time.Second {
			at(t)
			report()
			Expect(c.Current()).To(Succeed(), "at %s", t)
		}
		Expect(testutil.ToFloat64(reports.AckFailures)).To(BeNumerically(">=", 30))
		for _, r := range api.requests() {
			Expect(r.GetApplied()).To(HaveLen(2), "every report carries the acks again")
		}
		Expect(restarts).To(BeZero())
	})

	It("is unready at S when the egress apply of a new revision hangs, and ready again when it ends", func() {
		release, entered := make(chan struct{}), make(chan struct{})
		newClient(Config{Egress: blockingEgress{release: release, entered: entered}})
		latest = 3
		apply(3)
		report()
		latest = 4
		ctx, cancel := context.WithCancel(context.Background())
		DeferCleanup(cancel) // ends a blocked apply when an assertion fails
		done := make(chan error, 1)
		go func() { done <- c.handle(ctx, &gwv1.StateUpdate{Revision: 4}) }()
		Eventually(entered).Should(BeClosed(), "the egress apply of 4 is blocked")
		for t := 2 * time.Second; t <= 8*time.Second; t += 2 * time.Second {
			at(t)
			report() // the report loop is not held up by the apply
		}
		Expect(len(api.requests())).To(BeNumerically(">=", 5))
		at(S)
		Expect(c.Current()).NotTo(Succeed())
		close(release)
		Eventually(done).Should(Receive(BeNil()))
		report()
		Expect(c.Current()).To(Succeed())
	})

	It("follows a restored database: a lower newest revision is not current until the copy applied it", func() {
		latest = 5
		apply(5)
		report()
		at(S + time.Second)
		latest = 3
		report()
		Expect(c.Current()).NotTo(Succeed(), "applied 5, newest 3")
		apply(3)
		report()
		Expect(c.Current()).To(Succeed())
	})

	It("keeps its defaults inside the timing order of ADR 0132 decision 6", func() {
		Expect(DefaultFreshFor).To(Equal(staterev.CopyFreshFor))
		Expect(DefaultFreshFor + staterev.ReadinessProbeWindow + staterev.EndpointMargin + staterev.ClockMargin).To(BeNumerically("<=", staterev.LagBound))
		Expect(DefaultMaxBackoff).To(Equal(5 * time.Second))
		Expect(DefaultReportInterval).To(Equal(staterev.ReportInterval))
		Expect(DefaultLeaveTimeout).To(BeNumerically("<", staterev.LiveCopyMaxAge), "a leave that fails must cost less than the age-out it avoids")
	})

	It("sends one last Report with leaving set when it stops, after every other Report (#1610)", func() {
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() { defer close(done); c.reportLoop(ctx, make(chan struct{})) }()
		Eventually(func() int { return len(api.requests()) }).Should(BeNumerically(">=", 1))
		cancel()
		Eventually(done).Should(BeClosed())
		reqs := api.requests()
		last := reqs[len(reqs)-1]
		Expect(last.GetLeaving()).To(BeTrue())
		Expect(last.GetCopyId()).To(Equal("copy-lease-1"))
		for _, r := range reqs[:len(reqs)-1] {
			Expect(r.GetLeaving()).To(BeFalse(), "only the last Report leaves")
		}
	})

	It("tries a failed Report again soon, and waits the interval again after a success (#1837)", func() {
		Expect(DefaultReportRetry+DefaultReportTimeout).To(BeNumerically("<=", DefaultFreshFor/4),
			"a retry and its timeout take at most a quarter of the lease, so a copy gets several new connections in one lease")
		newClient(Config{ReportInterval: time.Hour, ReportRetry: 10 * time.Millisecond})
		var mu sync.Mutex
		failures := 3
		api.onRerpt = func(context.Context, *gwv1.ReportRequest) (*gwv1.ReportResponse, error) {
			mu.Lock()
			defer mu.Unlock()
			if failures > 0 {
				failures--
				return nil, errors.New("the connection to a koinon-api replica was lost")
			}
			return &gwv1.ReportResponse{LatestRevision: latest, AcksStored: true}, nil
		}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() { defer close(done); c.reportLoop(ctx, make(chan struct{})) }()
		// Three failures and one success; then the next Report waits the hour of the interval.
		Eventually(func() int { return len(api.requests()) }).WithTimeout(racescale.D(2 * time.Second)).Should(Equal(4))
		Consistently(func() int { return len(api.requests()) }).WithTimeout(200 * time.Millisecond).Should(Equal(4))
		cancel()
		Eventually(done).Should(BeClosed())
	})

	It("reports the age of the lease, and its age at each renewal (#1837)", func() {
		age := func() float64 { return testutil.ToFloat64(reports.LeaseAge) }
		at(3 * time.Second)
		Expect(age()).To(Equal(3.0), "before the first confirmation the age counts from the start")
		latest = 1
		apply(1)
		report()
		Expect(age()).To(Equal(0.0))
		Expect(testutil.CollectAndCount(reports.LeaseRenewalAge)).To(Equal(1))
		at(5 * time.Second)
		Expect(age()).To(Equal(2.0))
		report() // renews a lease that is 2 s old
		at(12 * time.Second)
		Expect(age()).To(Equal(7.0))
		report() // renews a lease that is 7 s old: near the limit
		Expect(testutil.ToFloat64(reports.LeaseAge)).To(Equal(0.0))
		m := &dto.Metric{}
		Expect(reports.LeaseRenewalAge.Write(m)).To(Succeed())
		Expect(m.GetHistogram().GetSampleCount()).To(Equal(uint64(2)), "the first confirmation renews nothing")
		Expect(m.GetHistogram().GetSampleSum()).To(Equal(9.0))
		for _, b := range m.GetHistogram().GetBucket() {
			if b.GetUpperBound() == 6 {
				Expect(b.GetCumulativeCount()).To(Equal(uint64(1)), "one renewal came after the alert threshold of 6 s")
			}
		}
	})

	It("does not hold up shutdown longer than LeaveTimeout when the leaving Report hangs or fails (#1610)", func() {
		newClient(Config{LeaveTimeout: 100 * time.Millisecond})
		api.onRerpt = func(ctx context.Context, req *gwv1.ReportRequest) (*gwv1.ReportResponse, error) {
			if req.GetLeaving() {
				<-ctx.Done() // koinon-api does not answer
				return nil, ctx.Err()
			}
			return &gwv1.ReportResponse{}, nil
		}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		start := time.Now()
		c.reportLoop(ctx, make(chan struct{}))
		Expect(time.Since(start)).To(BeNumerically("<", time.Second))
		Expect(api.requests()).To(HaveLen(1))
		Expect(api.requests()[0].GetLeaving()).To(BeTrue())
		Expect(testutil.ToFloat64(reports.Reports.WithLabelValues(resultFailed))).To(Equal(1.0))

		newClient(Config{LeaveTimeout: 100 * time.Millisecond})
		api.onRerpt = func(context.Context, *gwv1.ReportRequest) (*gwv1.ReportResponse, error) {
			return nil, errors.New("koinon-api unavailable")
		}
		c.reportLoop(ctx, make(chan struct{}))
		Expect(testutil.ToFloat64(reports.Reports.WithLabelValues(resultFailed))).To(Equal(1.0))
	})

	// The timeline check: whatever the copy does, it leaves the Service (unready on its own clock, W + E
	// before the reconciler's drop) before the reconciler drops it, unless it applied the revision. The drop
	// time is on the database clock: created_at + LagBound, with created_at up to ClockMargin before the
	// commit. Each scenario draws outages, answer delays, the moment the server reads, the apply time (or a
	// hang), and the phase of the first report. It would have caught rounds 2, 3 and 4 of the receipt clocks.
	It("makes the copy unready before the reconciler drops it, in every random timeline", func() {
		rng := rand.New(rand.NewPCG(1610, 2))
		for i := range 3000 {
			newClient(Config{})
			commit := time.Duration(rng.IntN(60_000)) * time.Millisecond // R commits at this time
			stamp := commit - time.Duration(rng.IntN(int(staterev.ClockMargin/time.Millisecond)))*time.Millisecond
			drop := stamp + staterev.LagBound
			check := drop - staterev.ReadinessProbeWindow - staterev.EndpointMargin
			hung := rng.IntN(3) == 0
			applyAt := commit + time.Duration(rng.IntN(40_000))*time.Millisecond
			outageFrom := time.Duration(rng.IntN(70_000)) * time.Millisecond
			outageTo := outageFrom + time.Duration(rng.IntN(30_000))*time.Millisecond
			maxDelay := time.Duration(rng.IntN(12_000)) * time.Millisecond
			now := time.Duration(rng.IntN(2000)) * time.Millisecond // phase of the first report
			settle := func(t time.Duration) {                       // the apply of R finishes at applyAt, if it does
				c.mu.Lock()
				defer c.mu.Unlock()
				for _, h := range c.halves() {
					rev := int64(1)
					if !hung && t >= applyAt {
						rev = 2
					}
					c.applied[h] = rev
					c.received = rev
				}
			}
			checked := false
			verify := func() {
				if checked {
					return
				}
				checked = true
				settle(check) // an apply that finished before the check is applied
				at(check)
				c.mu.Lock()
				appliedR := true
				for _, h := range c.halves() {
					appliedR = appliedR && c.applied[h] == 2
				}
				c.mu.Unlock()
				if !appliedR {
					Expect(c.Current()).NotTo(Succeed(), "scenario %d: commit %s, apply %s (hung %v), check %s, outage %s-%s, delay <= %s",
						i, commit, applyAt, hung, check, outageFrom, outageTo, maxDelay)
				}
			}
			// The server: revision 1 until the commit of revision 2 (R).
			newest := func(t time.Duration) int64 {
				if t >= commit {
					return 2
				}
				return 1
			}
			api.onRerpt = func(_ context.Context, _ *gwv1.ReportRequest) (*gwv1.ReportResponse, error) {
				sent := now
				delay := time.Duration(0)
				if maxDelay > 0 {
					delay = time.Duration(rng.Int64N(int64(maxDelay)))
				}
				read := sent + delay/2
				if sent >= outageFrom && sent < outageTo {
					read = sent // dropped: no answer
				}
				end := sent + delay
				if sent >= outageFrom && sent < outageTo || delay >= DefaultReportTimeout {
					end = sent + DefaultReportTimeout // the call times out
				}
				if check > sent && check <= end { // the check falls inside this call
					verify()
				}
				at(end)
				if sent >= outageFrom && sent < outageTo || delay >= DefaultReportTimeout {
					return nil, errors.New("timeout")
				}
				return &gwv1.ReportResponse{LatestRevision: newest(read), AcksStored: true}, nil
			}
			for now < check+time.Second && now < 200*time.Second {
				settle(now)
				// The sent time is the clock at the call.
				at(now)
				if now > check {
					verify()
					break
				}
				c.Report(context.Background())
				if now = clock.now().Sub(epoch); now > check {
					verify()
					break
				}
				now += staterev.ReportInterval
				at(now)
				if now > check {
					verify()
					break
				}
			}
			verify()
		}
	})
})

// blockingEgress closes entered when its apply starts, then blocks until release or the end of ctx.
type blockingEgress struct{ release, entered chan struct{} }

func (b blockingEgress) ApplyEgress(ctx context.Context, _ gateway.EgressState) error {
	close(b.entered)
	select {
	case <-b.release:
	case <-ctx.Done():
	}
	return nil
}
