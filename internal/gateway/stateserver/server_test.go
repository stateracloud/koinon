// SPDX-License-Identifier: Apache-2.0

package stateserver_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	connect "connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"github.com/jackc/pgx/v5/pgxpool"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/stateracloud/koinon/internal/gateway"
	"github.com/stateracloud/koinon/internal/gateway/podauth"
	"github.com/stateracloud/koinon/internal/gateway/staterev"
	"github.com/stateracloud/koinon/internal/gateway/stateserver"
	gwv1 "github.com/stateracloud/koinon/internal/gen/koinon/gateway/v1alpha1"
	"github.com/stateracloud/koinon/internal/gen/koinon/gateway/v1alpha1/gatewayv1alpha1connect"
	"github.com/stateracloud/koinon/internal/otlpauth"
	"github.com/stateracloud/koinon/internal/testing/pgtest"
	"github.com/stateracloud/koinon/internal/tokenreview"
)

func TestStateServer(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Gateway State server")
}

// The tokens are fake. The fake reviewer stands for the TokenReview of the API server: it names the pod of each
// token, as the projected token of a pod is bound to that pod.
const (
	gatewayToken   = "koinon_test_not-a-real-token-gateway-0001" // pod A, the gateway ServiceAccount
	podBToken      = "koinon_test_not-a-real-token-gateway-0002" // pod B, the gateway ServiceAccount
	unboundToken   = "koinon_test_not-a-real-token-unbound-0003" // the gateway ServiceAccount, no pod binding
	otherSAToken   = "koinon_test_not-a-real-token-othersa-0004" // another ServiceAccount, with a pod binding
	traceToken     = "koinon_test_not-a-real-token-traces-00002"
	gatewayAccount = "system:serviceaccount:koinon:koinon-model-gateway"
	podA           = "00000000-0000-4000-8000-00000000000a"
	podB           = "00000000-0000-4000-8000-00000000000b"
)

type fakeReviewer map[string]tokenreview.Identity

func (f fakeReviewer) Review(_ context.Context, token string) (tokenreview.Identity, error) {
	id, ok := f[token]
	if !ok {
		return tokenreview.Identity{}, errors.New("not authenticated")
	}
	return id, nil
}

var reviewer = fakeReviewer{
	gatewayToken: {Username: gatewayAccount, PodUID: podA, PodName: "gateway-a"},
	podBToken:    {Username: gatewayAccount, PodUID: podB, PodName: "gateway-b"},
	unboundToken: {Username: gatewayAccount},
	otherSAToken: {Username: "system:serviceaccount:koinon:koinon-api", PodUID: podA, PodName: "api"},
}

func tokens(dir, token string) *otlpauth.Tokens {
	Expect(os.MkdirAll(dir, 0o700)).To(Succeed())
	Expect(os.WriteFile(filepath.Join(dir, otlpauth.TokenFile), []byte(token), 0o600)).To(Succeed())
	t, err := otlpauth.NewTokens(dir, nil)
	Expect(err).NotTo(HaveOccurred())
	return t
}

type withToken struct{ token string }

func (w withToken) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	if w.token != "" {
		r.Header.Set("Authorization", "Bearer "+w.token)
	}
	return http.DefaultTransport.RoundTrip(r)
}

// failingReport is a Store whose Report fails, as when koinon-api cannot reach the database.
type failingReport struct{ stateserver.Store }

func (failingReport) Report(context.Context, staterev.ReportInput) (int64, bool, error) {
	return 0, false, errors.New("database unavailable")
}

func stateOf(name string) gateway.State {
	var s gateway.State
	s.MCP = []gateway.MCPTarget{{Name: name, URL: "http://" + name + "/mcp"}}
	return s
}

var _ = Describe("the gateway State stream", Ordered, func() {
	var (
		pool *pgxpool.Pool
		pub  staterev.Publisher
	)

	BeforeAll(func(ctx SpecContext) {
		pool = pgtest.Start(ctx)
		pub = staterev.Publisher{DB: pool}
	}, NodeTimeout(3*time.Minute))

	BeforeEach(func(ctx SpecContext) {
		_, err := pool.Exec(ctx, "DELETE FROM gateway_state_revisions; DELETE FROM gateway_state_copies")
		Expect(err).NotTo(HaveOccurred())
	})

	publish := func(ctx context.Context, name string) int64 {
		p, err := pub.Publish(ctx, stateOf(name))
		Expect(err).NotTo(HaveOccurred())
		Expect(p.Changed).To(BeTrue())
		return p.Revision
	}

	// serve starts a Server behind the real token check on an httptest listener.
	serve := func(cfg stateserver.Config) (*httptest.Server, gatewayv1alpha1connect.GatewayStateServiceClient, *stateserver.Server) {
		dir := GinkgoT().TempDir()
		if cfg.Store == nil {
			cfg.Store = stateserver.NewPGStore(pool)
		}
		pod, err := podauth.Middleware(podauth.Config{Reviewer: reviewer, Callers: []string{gatewayAccount}})
		Expect(err).NotTo(HaveOccurred())
		cfg.Auth = podauth.Scoped(pod, map[string]func(http.Handler) http.Handler{
			"/v1/traces": otlpauth.Middleware(tokens(filepath.Join(dir, "tr"), traceToken), nil),
		})
		srv, err := stateserver.New(cfg)
		Expect(err).NotTo(HaveOccurred())
		runCtx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() { defer close(done); srv.Run(runCtx) }()
		ts := httptest.NewServer(srv.Mount()(http.NotFoundHandler()))
		DeferCleanup(func() { ts.CloseClientConnections(); cancel(); <-done; ts.Close() })
		return ts, clientFor(ts.URL, gatewayToken), srv
	}

	receive := func(ctx context.Context, st gatewayv1alpha1connect.GatewayStateServiceStreamStateClientStream) (*gwv1.StateUpdate, error) {
		type res struct {
			u   *gwv1.StateUpdate
			err error
		}
		ch := make(chan res, 1)
		go func() { u, err := st.Receive(); ch <- res{u, err} }()
		select {
		case r := <-ch:
			return r.u, r.err
		case <-time.After(10 * time.Second):
			Fail("no message within 10 s")
		case <-ctx.Done():
		}
		return nil, ctx.Err()
	}

	It("sends the newest revision at connect, then each new one (poll only, notifications off)", func(ctx SpecContext) {
		publish(ctx, "one")
		r2 := publish(ctx, "two")
		_, c, _ := serve(stateserver.Config{PollInterval: 50 * time.Millisecond})

		st, err := c.StreamState(ctx, &gwv1.StreamStateRequest{CopyId: "00000000-0000-4000-8000-00000000000a-0000000000000001"})
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(st.Close)
		u, err := receive(ctx, st)
		Expect(err).NotTo(HaveOccurred())
		Expect(u.GetRevision()).To(Equal(r2), "a full snapshot of the newest revision, not a replay")
		Expect(u.GetMcp().GetTargets()).To(HaveLen(1))
		Expect(u.GetMcp().GetTargets()[0].GetName()).To(Equal("two"))

		r3 := publish(ctx, "three")
		u, err = receive(ctx, st)
		Expect(err).NotTo(HaveOccurred())
		Expect(u.GetRevision()).To(Equal(r3))
	})

	It("is woken by a publish notification well before the poll would run", func(ctx SpecContext) {
		publish(ctx, "one")
		_, c, _ := serve(stateserver.Config{PollInterval: time.Hour, Notify: stateserver.PoolNotify(pool)})
		st, err := c.StreamState(ctx, &gwv1.StreamStateRequest{CopyId: "00000000-0000-4000-8000-00000000000a-0000000000000001"})
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(st.Close)
		_, err = receive(ctx, st)
		Expect(err).NotTo(HaveOccurred())

		var got int64
		Eventually(func() bool { // the LISTEN may not be in place yet; publish until it is seen
			got = publish(ctx, "n"+time.Now().Format("150405.000000"))
			u, err := receive(ctx, st)
			return err == nil && u.GetRevision() >= got
		}, 20*time.Second).Should(BeTrue())
	})

	It("follows a lower revision after a database restore, on the same stream", func(ctx SpecContext) {
		publish(ctx, "one")
		r2 := publish(ctx, "two")
		_, c, _ := serve(stateserver.Config{PollInterval: 50 * time.Millisecond})
		st, err := c.StreamState(ctx, &gwv1.StreamStateRequest{CopyId: "00000000-0000-4000-8000-00000000000a-0000000000000001"})
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(st.Close)
		u, err := receive(ctx, st)
		Expect(err).NotTo(HaveOccurred())
		Expect(u.GetRevision()).To(Equal(r2))

		_, err = pool.Exec(ctx, "DELETE FROM gateway_state_revisions WHERE revision = $1", r2)
		Expect(err).NotTo(HaveOccurred())
		u, err = receive(ctx, st)
		Expect(err).NotTo(HaveOccurred())
		Expect(u.GetRevision()).To(BeNumerically("<", r2))
		Expect(u.GetMcp().GetTargets()[0].GetName()).To(Equal("one"))
	})

	It("makes a copy live by its Report, not by an open stream (ADR 0132, #1610)", func(ctx SpecContext) {
		publish(ctx, "one")
		_, c, _ := serve(stateserver.Config{PollInterval: 50 * time.Millisecond})
		st, err := c.StreamState(ctx, &gwv1.StreamStateRequest{CopyId: "00000000-0000-4000-8000-00000000000a-00000000000000a1", Halves: []gwv1.Half{gwv1.Half_HALF_MODEL}})
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(st.Close)
		_, err = receive(ctx, st)
		Expect(err).NotTo(HaveOccurred())
		live := func(h gwv1.Half) []string {
			ids, err := staterev.LiveCopies(ctx, pool, 0, h)
			Expect(err).NotTo(HaveOccurred())
			return ids
		}
		Consistently(func() []string { return live(gwv1.Half_HALF_MODEL) }).WithTimeout(300*time.Millisecond).Should(BeEmpty(), "an open stream is not a sign of life")

		_, err = c.Report(ctx, &gwv1.ReportRequest{CopyId: "00000000-0000-4000-8000-00000000000a-00000000000000a1"})
		Expect(err).NotTo(HaveOccurred())
		Expect(live(gwv1.Half_HALF_MODEL)).To(Equal([]string{"00000000-0000-4000-8000-00000000000a-00000000000000a1"}))
		Expect(live(gwv1.Half_HALF_MCP)).To(BeEmpty(), "a copy that serves only the model half is not asked to ack the MCP half")
		_, err = c.Report(ctx, &gwv1.ReportRequest{CopyId: "00000000-0000-4000-8000-00000000000a-00000000000000a1", ServesMcp: true})
		Expect(err).NotTo(HaveOccurred())
		Expect(live(gwv1.Half_HALF_MCP)).To(Equal([]string{"00000000-0000-4000-8000-00000000000a-00000000000000a1"}))

		// A copy that stops reporting leaves the live set after LiveCopyMaxAge, whatever its stream does.
		_, err = pool.Exec(ctx, "UPDATE gateway_state_copies SET last_seen = now() - interval '17 seconds' WHERE copy_id = '00000000-0000-4000-8000-00000000000a-00000000000000a1'")
		Expect(err).NotTo(HaveOccurred())
		Expect(live(gwv1.Half_HALF_MODEL)).To(BeEmpty())
	})

	It("drops a copy from the live set at once when its last Report says leaving (#1610)", func(ctx SpecContext) {
		rev := publish(ctx, "one")
		_, c, _ := serve(stateserver.Config{PollInterval: time.Hour})
		live := func() []string {
			ids, err := staterev.LiveCopies(ctx, pool, 0, gwv1.Half_HALF_MCP)
			Expect(err).NotTo(HaveOccurred())
			return ids
		}
		for _, id := range []string{"00000000-0000-4000-8000-00000000000a-00000000000000a2", "00000000-0000-4000-8000-00000000000a-00000000000000a3"} {
			_, err := c.Report(ctx, &gwv1.ReportRequest{CopyId: id, ServesMcp: true})
			Expect(err).NotTo(HaveOccurred())
		}
		Expect(live()).To(Equal([]string{"00000000-0000-4000-8000-00000000000a-00000000000000a2", "00000000-0000-4000-8000-00000000000a-00000000000000a3"}))

		resp, err := c.Report(ctx, &gwv1.ReportRequest{
			CopyId: "00000000-0000-4000-8000-00000000000a-00000000000000a2", ServesMcp: true, Leaving: true,
			Applied: []*gwv1.HalfApplied{{Half: gwv1.Half_HALF_MCP, Revision: rev}},
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(resp.GetLatestRevision()).To(BeZero(), "a leaving copy gets no revision: it serves nothing more")
		Expect(live()).To(Equal([]string{"00000000-0000-4000-8000-00000000000a-00000000000000a3"}), "not after LiveCopyMaxAge: gated starts must not wait for it")
		var acks int
		Expect(pool.QueryRow(ctx, "SELECT count(*) FROM gateway_state_acks WHERE copy_id = '00000000-0000-4000-8000-00000000000a-00000000000000a2'").Scan(&acks)).To(Succeed())
		Expect(acks).To(BeZero(), "a leaving Report stores no ack")
	})

	Context("Report", func() {
		report := func(c gatewayv1alpha1connect.GatewayStateServiceClient, ctx context.Context, id string, applied ...*gwv1.HalfApplied) (*gwv1.ReportResponse, error) {
			return c.Report(ctx, &gwv1.ReportRequest{CopyId: id, Applied: applied, ServesMcp: true})
		}
		applied := func(h gwv1.Half, rev int64) *gwv1.HalfApplied { return &gwv1.HalfApplied{Half: h, Revision: rev} }

		It("answers 0 before the first revision, and a revision committed before the call started", func(ctx SpecContext) {
			_, c, _ := serve(stateserver.Config{PollInterval: time.Hour}) // the poll cannot be what finds it
			resp, err := report(c, ctx, "00000000-0000-4000-8000-00000000000a-0000000000000001")
			Expect(err).NotTo(HaveOccurred())
			Expect(resp.GetLatestRevision()).To(BeZero())
			r1 := publish(ctx, "one")
			resp, err = report(c, ctx, "00000000-0000-4000-8000-00000000000a-0000000000000001")
			Expect(err).NotTo(HaveOccurred())
			Expect(resp.GetLatestRevision()).To(Equal(r1))
			Expect(resp.GetAcksStored()).To(BeTrue())
		})

		It("stores the acks of both halves in one call, idempotently, and touches the row each time", func(ctx SpecContext) {
			r1 := publish(ctx, "one")
			_, c, _ := serve(stateserver.Config{PollInterval: time.Hour})
			var first, later time.Time
			for i := range 2 {
				resp, err := report(c, ctx, "00000000-0000-4000-8000-00000000000a-0000000000000001", applied(gwv1.Half_HALF_MODEL, r1), applied(gwv1.Half_HALF_MCP, r1))
				Expect(err).NotTo(HaveOccurred())
				Expect(resp.GetAcksStored()).To(BeTrue())
				Expect(pool.QueryRow(ctx, "SELECT last_seen FROM gateway_state_copies WHERE copy_id = '00000000-0000-4000-8000-00000000000a-0000000000000001'").Scan(&later)).To(Succeed())
				if i == 0 {
					first = later
				}
			}
			Expect(later).To(BeTemporally(">", first))
			for _, h := range []gwv1.Half{gwv1.Half_HALF_MODEL, gwv1.Half_HALF_MCP} {
				ok, err := staterev.AllAcked(ctx, pool, r1, h, []string{"00000000-0000-4000-8000-00000000000a-0000000000000001"})
				Expect(err).NotTo(HaveOccurred())
				Expect(ok).To(BeTrue())
			}
			var n int
			Expect(pool.QueryRow(ctx, "SELECT count(*) FROM gateway_state_acks").Scan(&n)).To(Succeed())
			Expect(n).To(Equal(2), "a repeated report stores nothing new")
		})

		It("still answers the newest revision and touches the row when an ack names a revision that is not stored", func(ctx SpecContext) {
			r1 := publish(ctx, "one")
			m := stateserver.NewMetrics(nil)
			_, c, _ := serve(stateserver.Config{PollInterval: time.Hour, Metrics: m})
			resp, err := report(c, ctx, "00000000-0000-4000-8000-00000000000a-0000000000000001", applied(gwv1.Half_HALF_MODEL, r1+1000), applied(gwv1.Half_HALF_MCP, r1))
			Expect(err).NotTo(HaveOccurred())
			Expect(resp.GetLatestRevision()).To(Equal(r1))
			Expect(resp.GetAcksStored()).To(BeFalse())
			Expect(testutil.ToFloat64(m.AckFailures)).To(Equal(1.0))
			live, err := staterev.LiveCopies(ctx, pool, 0, gwv1.Half_HALF_MCP)
			Expect(err).NotTo(HaveOccurred())
			Expect(live).To(Equal([]string{"00000000-0000-4000-8000-00000000000a-0000000000000001"}))
			ok, err := staterev.AllAcked(ctx, pool, r1, gwv1.Half_HALF_MCP, []string{"00000000-0000-4000-8000-00000000000a-0000000000000001"})
			Expect(err).NotTo(HaveOccurred())
			Expect(ok).To(BeTrue(), "the stored ack of the other half is kept")
		})

		It("stores the credential fault list of a half with its ack, and drops a list with an unknown reason without losing the acks (#1610 slice 1c)", func(ctx SpecContext) {
			const id = "00000000-0000-4000-8000-00000000000a-0000000000000001"
			r1 := publish(ctx, "one")
			_, c, _ := serve(stateserver.Config{PollInterval: time.Hour})
			faults := func(gen int64, fs ...*gwv1.CredentialFault) []*gwv1.HalfFaults {
				return []*gwv1.HalfFaults{{Half: gwv1.Half_HALF_MCP, Generation: gen, Revision: r1, Faults: fs}}
			}
			nf := &gwv1.CredentialFault{CredentialId: "cred-1", Hash: "sha256:aa", Reason: gwv1.FaultReason_FAULT_REASON_NOT_FOUND}
			_, err := c.Report(ctx, &gwv1.ReportRequest{CopyId: id, ServesMcp: true, NoModel: true, Applied: []*gwv1.HalfApplied{applied(gwv1.Half_HALF_MCP, r1)}, Faults: faults(1, nf)})
			Expect(err).NotTo(HaveOccurred())
			lists, err := staterev.CopyFaults(ctx, pool, gwv1.Half_HALF_MCP, []string{id})
			Expect(err).NotTo(HaveOccurred())
			Expect(lists[id].Faults).To(HaveLen(1))
			Expect(lists[id].Faults[0].Reason).To(Equal(gateway.FaultNotFound))
			var serves bool
			Expect(pool.QueryRow(ctx, "SELECT serves_model FROM gateway_state_copies WHERE copy_id = $1", id).Scan(&serves)).To(Succeed())
			Expect(serves).To(BeFalse(), "no_model reaches the live row")

			_, err = c.Report(ctx, &gwv1.ReportRequest{CopyId: id, ServesMcp: true, Faults: faults(2)})
			Expect(err).NotTo(HaveOccurred())
			lists, err = staterev.CopyFaults(ctx, pool, gwv1.Half_HALF_MCP, []string{id})
			Expect(err).NotTo(HaveOccurred())
			Expect(lists[id].Faults).To(BeEmpty(), "an empty list of a higher generation clears the faults")

			bad := &gwv1.CredentialFault{CredentialId: "cred-1", Reason: gwv1.FaultReason_FAULT_REASON_UNSPECIFIED}
			// A list that this build cannot take is dropped, not refused: the acks and the lease are kept and the
			// stored list stays (a newer gateway may add a reason during a rolling upgrade).
			r2 := publish(ctx, "two")
			badReport := &gwv1.ReportRequest{CopyId: id, ServesMcp: true, Applied: []*gwv1.HalfApplied{applied(gwv1.Half_HALF_MCP, r2)}, Faults: faults(3, bad)}
			resp, err := c.Report(ctx, badReport)
			Expect(err).NotTo(HaveOccurred())
			Expect(resp.GetAcksStored()).To(BeTrue(), "the acks of a Report with a bad fault list are stored")
			ok, err := staterev.AllAcked(ctx, pool, r2, gwv1.Half_HALF_MCP, []string{id})
			Expect(err).NotTo(HaveOccurred())
			Expect(ok).To(BeTrue())
			lists, err = staterev.CopyFaults(ctx, pool, gwv1.Half_HALF_MCP, []string{id})
			Expect(err).NotTo(HaveOccurred())
			Expect(lists[id].Generation).To(Equal(int64(2)), "the stored fault list is unchanged")
			many := make([]*gwv1.CredentialFault, staterev.MaxFaults+1)
			for i := range many {
				many[i] = &gwv1.CredentialFault{CredentialId: fmt.Sprintf("cred-%d", i), Reason: gwv1.FaultReason_FAULT_REASON_NOT_FOUND}
			}
			resp, err = c.Report(ctx, &gwv1.ReportRequest{CopyId: id, ServesMcp: true, Applied: []*gwv1.HalfApplied{applied(gwv1.Half_HALF_MCP, r2)}, Faults: faults(4, many...)})
			Expect(err).NotTo(HaveOccurred())
			Expect(resp.GetAcksStored()).To(BeTrue())
			_, err = c.Report(ctx, &gwv1.ReportRequest{CopyId: id, Faults: []*gwv1.HalfFaults{{Half: gwv1.Half_HALF_UNSPECIFIED, Generation: 1}}})
			Expect(connect.CodeOf(err)).To(Equal(connect.CodeInvalidArgument))
		})

		It("rejects a bad request and records nothing", func(ctx SpecContext) {
			r1 := publish(ctx, "one")
			_, c, _ := serve(stateserver.Config{PollInterval: time.Hour})
			code := func(id string, a ...*gwv1.HalfApplied) connect.Code {
				_, err := report(c, ctx, id, a...)
				Expect(err).To(HaveOccurred())
				return connect.CodeOf(err)
			}
			Expect(code("", applied(gwv1.Half_HALF_MCP, r1))).To(Equal(connect.CodeInvalidArgument), "no copy id")
			Expect(code("00000000-0000-4000-8000-00000000000a-0000000000000001", applied(gwv1.Half_HALF_UNSPECIFIED, r1))).To(Equal(connect.CodeInvalidArgument), "no half")
			Expect(code("00000000-0000-4000-8000-00000000000a-0000000000000001", applied(gwv1.Half_HALF_MCP, 0))).To(Equal(connect.CodeInvalidArgument), "no revision")
			var n int
			Expect(pool.QueryRow(ctx, "SELECT count(*) FROM gateway_state_copies").Scan(&n)).To(Succeed())
			Expect(n).To(BeZero())
		})

		It("answers an error when the database fails, so the copy cannot confirm", func(ctx SpecContext) {
			_, c, _ := serve(stateserver.Config{Store: failingReport{stateserver.NewPGStore(pool)}, PollInterval: time.Hour})
			_, err := report(c, ctx, "00000000-0000-4000-8000-00000000000a-0000000000000001")
			Expect(connect.CodeOf(err)).To(Equal(connect.CodeInternal))
		})
	})

	It("sends nothing before the first revision exists, then the first one", func(ctx SpecContext) {
		_, c, _ := serve(stateserver.Config{PollInterval: 50 * time.Millisecond})
		st, err := c.StreamState(ctx, &gwv1.StreamStateRequest{CopyId: "00000000-0000-4000-8000-00000000000a-0000000000000001"})
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(st.Close)
		r1 := publish(ctx, "first")
		u, err := receive(ctx, st)
		Expect(err).NotTo(HaveOccurred())
		Expect(u.GetRevision()).To(Equal(r1))
	})

	It("stores an ack, idempotently, and rejects a bad one", func(ctx SpecContext) {
		r1 := publish(ctx, "one")
		ts, c, srv := serve(stateserver.Config{PollInterval: 50 * time.Millisecond})
		_ = srv
		for range 2 {
			_, err := c.AckRevision(ctx, &gwv1.AckRevisionRequest{CopyId: "00000000-0000-4000-8000-00000000000a-0000000000000001", Revision: r1, Half: gwv1.Half_HALF_MODEL})
			Expect(err).NotTo(HaveOccurred())
		}
		ok, err := staterev.AllAcked(ctx, pool, r1, gwv1.Half_HALF_MODEL, []string{"00000000-0000-4000-8000-00000000000a-0000000000000001"})
		Expect(err).NotTo(HaveOccurred())
		Expect(ok).To(BeTrue())
		ok, err = staterev.AllAcked(ctx, pool, r1, gwv1.Half_HALF_MCP, []string{"00000000-0000-4000-8000-00000000000a-0000000000000001"})
		Expect(err).NotTo(HaveOccurred())
		Expect(ok).To(BeFalse(), "the MCP half was not acked")

		code := func(req *gwv1.AckRevisionRequest) connect.Code {
			_, err := c.AckRevision(ctx, req)
			Expect(err).To(HaveOccurred())
			return connect.CodeOf(err)
		}
		Expect(code(&gwv1.AckRevisionRequest{CopyId: "00000000-0000-4000-8000-00000000000a-0000000000000001", Revision: r1 + 1000, Half: gwv1.Half_HALF_MCP})).To(Equal(connect.CodeFailedPrecondition))
		Expect(code(&gwv1.AckRevisionRequest{CopyId: "00000000-0000-4000-8000-00000000000a-0000000000000001", Revision: r1})).To(Equal(connect.CodeInvalidArgument), "no half")
		Expect(code(&gwv1.AckRevisionRequest{Revision: r1, Half: gwv1.Half_HALF_MCP})).To(Equal(connect.CodeInvalidArgument), "no copy id")
		Expect(code(&gwv1.AckRevisionRequest{CopyId: "00000000-0000-4000-8000-00000000000a-0000000000000001", Half: gwv1.Half_HALF_MCP})).To(Equal(connect.CodeInvalidArgument), "no revision")
		_ = ts
	})

	It("refuses a caller without the gateway's token, and serves nothing else", func(ctx SpecContext) {
		publish(ctx, "one")
		ts, _, _ := serve(stateserver.Config{PollInterval: 50 * time.Millisecond})
		for name, tok := range map[string]string{"no token": "", "a wrong token": "koinon_test_not-a-real-token-wrong-00003", "the traces token": traceToken} {
			c := clientFor(ts.URL, tok)
			st, err := c.StreamState(ctx, &gwv1.StreamStateRequest{CopyId: "00000000-0000-4000-8000-00000000000a-0000000000000001"})
			if err == nil {
				_, err = st.Receive()
				_ = st.Close()
			}
			Expect(err).To(HaveOccurred(), name)
			Expect(connect.CodeOf(err)).To(Equal(connect.CodeUnauthenticated), name)
			_, err = c.AckRevision(ctx, &gwv1.AckRevisionRequest{CopyId: "00000000-0000-4000-8000-00000000000a-0000000000000001", Revision: 1, Half: gwv1.Half_HALF_MODEL})
			Expect(connect.CodeOf(err)).To(Equal(connect.CodeUnauthenticated), name)
			_, err = c.Report(ctx, &gwv1.ReportRequest{CopyId: "00000000-0000-4000-8000-00000000000a-0000000000000001"})
			Expect(connect.CodeOf(err)).To(Equal(connect.CodeUnauthenticated), name)
		}
		var n int
		Expect(pool.QueryRow(ctx, "SELECT count(*) FROM gateway_state_acks").Scan(&n)).To(Succeed())
		Expect(n).To(BeZero(), "a refused caller records nothing")
		Expect(pool.QueryRow(ctx, "SELECT count(*) FROM gateway_state_copies").Scan(&n)).To(Succeed())
		Expect(n).To(BeZero(), "a refused report touches no row")
	})

	Context("the pod binding of a copy id (issue 1623)", func() {
		// A token for pod A may use only copy ids that start with pod A's UID, on every RPC.
		podBCopy := podB + "-0000000000000001"
		podACopy := podA + "-0000000000000001"

		It("refuses the token of one pod as the copy of another, on Report, AckRevision and StreamState", func(ctx SpecContext) {
			r1 := publish(ctx, "one")
			ts, cA, _ := serve(stateserver.Config{PollInterval: 50 * time.Millisecond})
			cB := clientFor(ts.URL, podBToken)
			// Pod A's token with pod B's copy id.
			_, err := cA.Report(ctx, &gwv1.ReportRequest{CopyId: podBCopy})
			Expect(connect.CodeOf(err)).To(Equal(connect.CodePermissionDenied), "Report")
			_, err = cA.AckRevision(ctx, &gwv1.AckRevisionRequest{CopyId: podBCopy, Revision: r1, Half: gwv1.Half_HALF_MCP})
			Expect(connect.CodeOf(err)).To(Equal(connect.CodePermissionDenied), "AckRevision")
			st, err := cA.StreamState(ctx, &gwv1.StreamStateRequest{CopyId: podBCopy})
			if err == nil {
				_, err = st.Receive()
				_ = st.Close()
			}
			Expect(connect.CodeOf(err)).To(Equal(connect.CodePermissionDenied), "StreamState")
			// Pod B's token with pod A's copy id: the same refusal the other way round.
			_, err = cB.Report(ctx, &gwv1.ReportRequest{CopyId: podACopy})
			Expect(connect.CodeOf(err)).To(Equal(connect.CodePermissionDenied))
			var n int
			Expect(pool.QueryRow(ctx, "SELECT count(*) FROM gateway_state_acks").Scan(&n)).To(Succeed())
			Expect(n).To(BeZero(), "a refused ack stores nothing")
			Expect(pool.QueryRow(ctx, "SELECT count(*) FROM gateway_state_copies").Scan(&n)).To(Succeed())
			Expect(n).To(BeZero(), "a refused report renews no live row")
			// Each token works under its own pod's copy id.
			_, err = cA.AckRevision(ctx, &gwv1.AckRevisionRequest{CopyId: podACopy, Revision: r1, Half: gwv1.Half_HALF_MCP})
			Expect(err).NotTo(HaveOccurred())
			_, err = cB.AckRevision(ctx, &gwv1.AckRevisionRequest{CopyId: podBCopy, Revision: r1, Half: gwv1.Half_HALF_MCP})
			Expect(err).NotTo(HaveOccurred())
		})

		It("refuses a copy id that only looks like the pod's", func(ctx SpecContext) {
			_, cA, _ := serve(stateserver.Config{PollInterval: time.Hour})
			for name, id := range map[string]string{
				"the bare UID":             podA,
				"a name, not the UID":      "gateway-a-0000000000000001",
				"a nonce of the wrong len": podA + "-1",
				"a nonce that is not hex":  podA + "-zzzzzzzzzzzzzzzz",
				"a longer suffix":          podA + "-0000000000000001-x",
				"the other pod's UID":      podB + "-0000000000000001",
			} {
				_, err := cA.Report(ctx, &gwv1.ReportRequest{CopyId: id})
				Expect(connect.CodeOf(err)).To(Equal(connect.CodePermissionDenied), name)
			}
		})

		It("refuses a token without a pod binding and a token of another ServiceAccount", func(ctx SpecContext) {
			ts, _, _ := serve(stateserver.Config{PollInterval: time.Hour})
			for name, tok := range map[string]struct {
				token string
				code  connect.Code
			}{
				"a token without a pod binding":               {unboundToken, connect.CodeUnauthenticated},
				"a token of a ServiceAccount not a gateway's": {otherSAToken, connect.CodePermissionDenied},
			} {
				c := clientFor(ts.URL, tok.token)
				_, err := c.Report(ctx, &gwv1.ReportRequest{CopyId: podACopy})
				Expect(connect.CodeOf(err)).To(Equal(tok.code), name)
				_, err = c.AckRevision(ctx, &gwv1.AckRevisionRequest{CopyId: podACopy, Revision: 1, Half: gwv1.Half_HALF_MCP})
				Expect(connect.CodeOf(err)).To(Equal(tok.code), name)
			}
		})

		It("refuses every RPC when the wrapper puts no pod identity in the context", func(ctx SpecContext) {
			srv, err := stateserver.New(stateserver.Config{Store: stateserver.NewPGStore(pool), Auth: func(h http.Handler) http.Handler { return h }})
			Expect(err).NotTo(HaveOccurred())
			ts := httptest.NewServer(srv.Mount()(http.NotFoundHandler()))
			DeferCleanup(ts.Close)
			_, err = clientFor(ts.URL, "").Report(ctx, &gwv1.ReportRequest{CopyId: podACopy})
			Expect(connect.CodeOf(err)).To(Equal(connect.CodeUnauthenticated))
		})
	})

	It("does not start without an authentication wrapper", func() {
		_, err := stateserver.New(stateserver.Config{Store: stateserver.NewPGStore(pool)})
		Expect(err).To(MatchError(ContainSubstring("authentication")))
	})

	It("keeps copy ids and counts out of metric labels", func(ctx SpecContext) {
		m := stateserver.NewMetrics(nil)
		r1 := publish(ctx, "one")
		_, c, _ := serve(stateserver.Config{PollInterval: 50 * time.Millisecond, Metrics: m})
		_, err := c.AckRevision(ctx, &gwv1.AckRevisionRequest{CopyId: "00000000-0000-4000-8000-00000000000a-5ec2e7005ec2e700", Revision: r1, Half: gwv1.Half_HALF_MCP})
		Expect(err).NotTo(HaveOccurred())
		Expect(testutil.ToFloat64(m.Acks.WithLabelValues("mcp", "ok"))).To(Equal(1.0))
	})
})

func clientFor(url, token string) gatewayv1alpha1connect.GatewayStateServiceClient {
	return gatewayv1alpha1connect.NewGatewayStateServiceClient(
		connect.NewClient(connecthttp.NewTransport(&http.Client{Transport: withToken{token}}, url)))
}
