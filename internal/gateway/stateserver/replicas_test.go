// SPDX-License-Identifier: Apache-2.0

package stateserver_test

import (
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/stateracloud/koinon/internal/gateway"
	"github.com/stateracloud/koinon/internal/gateway/podauth"
	"github.com/stateracloud/koinon/internal/gateway/stateclient"
	"github.com/stateracloud/koinon/internal/gateway/staterev"
	"github.com/stateracloud/koinon/internal/gateway/stateserver"
	gwv1 "github.com/stateracloud/koinon/internal/gen/koinon/gateway/v1alpha1"
	"github.com/stateracloud/koinon/internal/testing/pgtest"
	"github.com/stateracloud/koinon/internal/testing/racescale"
)

// The chart runs two koinon-api replicas behind one Service (#1837). These specs put two State servers on one
// database behind a TCP balancer that stands for the Service: it picks a replica for each new connection, as
// kube-proxy does, and a connection stays on the replica it was opened to. A real gateway copy (stateclient, with
// the production timing) follows the State through it, and a spec takes one replica away while it checks the
// readiness of the copy every 20 ms.

// The modes of a replica behind the balancer.
const (
	replicaUp      = iota // new connections reach it
	replicaRemoved        // gone from the Service: a new connection is refused, as after its endpoint is removed
	replicaSilent         // still in the Service but it answers nothing, as a pod on a lost node does
)

type balancedConn struct{ client, upstream net.Conn }

type replicaBackend struct {
	addr  string
	mode  int
	conns []balancedConn
}

// serviceBalancer is a TCP balancer in front of the replicas. pick chooses the replica of each new connection.
type serviceBalancer struct {
	ln       net.Listener
	mu       sync.Mutex
	replicas map[string]*replicaBackend
	pick     func() string
	held     []net.Conn // client connections that a silent replica holds open
}

func newServiceBalancer(replicas map[string]string) *serviceBalancer {
	ln, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	Expect(err).NotTo(HaveOccurred())
	b := &serviceBalancer{ln: ln, replicas: map[string]*replicaBackend{}}
	for name, addr := range replicas {
		b.replicas[name] = &replicaBackend{addr: addr}
	}
	go b.serve()
	DeferCleanup(b.close)
	return b
}

func (b *serviceBalancer) url() string { return "http://" + b.ln.Addr().String() }

// route sets the choice of replica for each new connection.
func (b *serviceBalancer) route(pick func() string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.pick = pick
}

func (b *serviceBalancer) serve() {
	for {
		c, err := b.ln.Accept()
		if err != nil {
			return
		}
		b.mu.Lock()
		r := b.replicas[b.pick()]
		mode, addr := r.mode, r.addr
		if mode == replicaSilent {
			b.held = append(b.held, c)
			b.mu.Unlock()
			continue
		}
		b.mu.Unlock()
		if mode == replicaRemoved {
			_ = c.Close()
			continue
		}
		up, err := (&net.Dialer{}).DialContext(context.Background(), "tcp", addr)
		if err != nil {
			_ = c.Close()
			continue
		}
		b.mu.Lock()
		r.conns = append(r.conns, balancedConn{client: c, upstream: up})
		b.mu.Unlock()
		go b.pipe(r, c, up)
	}
}

// pipe copies both ways. When the replica goes silent, the upstream is closed and the client connection stays
// open with no answer, as a TCP connection to a lost node does.
func (b *serviceBalancer) pipe(r *replicaBackend, client, up net.Conn) {
	done := make(chan struct{}, 2)
	go func() { _, _ = io.Copy(up, client); done <- struct{}{} }()
	go func() { _, _ = io.Copy(client, up); done <- struct{}{} }()
	<-done
	b.mu.Lock()
	silent := r.mode == replicaSilent
	b.mu.Unlock()
	_ = up.Close()
	if !silent {
		_ = client.Close()
	}
}

// silence makes replica answer nothing from now on, on its open connections and on new ones.
func (b *serviceBalancer) silence(name string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	r := b.replicas[name]
	r.mode = replicaSilent
	for _, c := range r.conns {
		b.held = append(b.held, c.client)
		_ = c.upstream.Close()
	}
	r.conns = nil
}

// remove takes replica out of the Service: new connections no longer reach it.
func (b *serviceBalancer) remove(name string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.replicas[name].mode = replicaRemoved
}

func (b *serviceBalancer) close() {
	_ = b.ln.Close()
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, r := range b.replicas {
		for _, c := range r.conns {
			_ = c.client.Close()
			_ = c.upstream.Close()
		}
	}
	for _, c := range b.held {
		_ = c.Close()
	}
}

// modelHalf applies every model half at once.
type modelHalf struct{}

func (modelHalf) ApplyModel(context.Context, gateway.ModelConfig) (gateway.Revision, error) {
	return "m", nil
}

var _ = Describe("two koinon-api replicas behind one Service (#1837)", Ordered, func() {
	var pool *pgxpool.Pool

	BeforeAll(func(ctx SpecContext) {
		pool = pgtest.Start(ctx)
	}, NodeTimeout(3*time.Minute))

	// replica starts one koinon-api State server on the shared database, behind the real pod token check, and
	// returns its address and a stop that ends it as a pod that is shut down does.
	replica := func() (addr string, stop func()) {
		pod, err := podauth.Middleware(podauth.Config{Reviewer: reviewer, Callers: []string{gatewayAccount}})
		Expect(err).NotTo(HaveOccurred())
		srv, err := stateserver.New(stateserver.Config{
			Store: stateserver.NewPGStore(pool), Auth: pod, Notify: stateserver.PoolNotify(pool), Log: slog.New(slog.DiscardHandler),
		})
		Expect(err).NotTo(HaveOccurred())
		runCtx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() { defer close(done); srv.Run(runCtx) }()
		ts := httptest.NewServer(srv.Mount()(http.NotFoundHandler()))
		var once sync.Once
		stop = func() { once.Do(func() { cancel(); <-done; ts.CloseClientConnections(); ts.Close() }) }
		DeferCleanup(stop)
		return ts.Listener.Addr().String(), stop
	}

	// copyBehind starts a gateway copy with the production timing (a Report every 2 s, a lease of 10 s) and the
	// production HTTP client that reaches koinon-api through the balancer, and waits until it is ready.
	copyBehind := func(ctx context.Context, b *serviceBalancer) (*stateclient.Client, string, *stateclient.Metrics) {
		m := stateclient.NewMetrics(nil)
		id, err := stateclient.NewCopyID(podA)
		Expect(err).NotTo(HaveOccurred())
		c, err := stateclient.New(stateclient.Config{
			URL: b.url(), Token: func() (string, error) { return gatewayToken, nil }, CopyID: id, Model: modelHalf{},
			Metrics: m, Log: slog.New(slog.DiscardHandler),
		})
		Expect(err).NotTo(HaveOccurred())
		runCtx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() { defer close(done); _ = c.Run(runCtx) }()
		DeferCleanup(func() { cancel(); <-done })
		Eventually(c.Current).WithContext(ctx).WithTimeout(racescale.D(15 * time.Second)).WithPolling(50 * time.Millisecond).Should(Succeed())
		return c, id, m
	}

	// staysReady checks the readiness of the copy every 20 ms for d and fails at the first check that is not ready.
	// It returns the largest age of the lease that it saw, in seconds.
	staysReady := func(ctx context.Context, c *stateclient.Client, m *stateclient.Metrics, d time.Duration) float64 {
		end := time.Now().Add(d)
		var maxAge float64
		for time.Now().Before(end) {
			Expect(c.Current()).To(Succeed(), "the copy must stay ready with one koinon-api replica left")
			maxAge = max(maxAge, testutil.ToFloat64(m.LeaseAge))
			select {
			case <-ctx.Done():
				Fail("the spec ended before the check did")
			case <-time.After(20 * time.Millisecond):
			}
		}
		return maxAge
	}

	BeforeEach(func(ctx SpecContext) {
		_, err := pool.Exec(ctx, "DELETE FROM gateway_state_revisions; DELETE FROM gateway_state_copies")
		Expect(err).NotTo(HaveOccurred())
		_, err = staterev.Publisher{DB: pool}.Publish(ctx, stateOf("replicas"))
		Expect(err).NotTo(HaveOccurred())
	})

	It("keeps the copy ready when the replica that serves it is evicted (a node drain)", func(ctx SpecContext) {
		addrA, stopA := replica()
		addrB, _ := replica()
		b := newServiceBalancer(map[string]string{"a": addrA, "b": addrB})
		b.route(func() string { return "a" }) // the copy happens to reach replica a
		c, id, m := copyBehind(ctx, b)

		// The eviction: the endpoint of a leaves the Service, then a shuts down and closes its connections.
		b.remove("a")
		b.route(func() string { return "b" })
		stopA()
		staysReady(ctx, c, m, staterev.CopyFreshFor+5*time.Second)
		// Replica b renews the live row that replica a wrote: the live set and the acks are in the database, so the
		// reconciler still counts the copy as served.
		served, lagging, _, err := staterev.ServedCopies(ctx, pool, gwv1.Half_HALF_MODEL)
		Expect(err).NotTo(HaveOccurred())
		Expect(served).To(ConsistOf(id))
		Expect(lagging).To(BeEmpty())
	}, SpecTimeout(2*time.Minute))

	It("keeps the copy ready when the replica that serves it stops answering and stays in the Service (a lost node)", func(ctx SpecContext) {
		addrA, _ := replica()
		addrB, _ := replica()
		b := newServiceBalancer(map[string]string{"a": addrA, "b": addrB})
		b.route(func() string { return "a" })
		c, _, m := copyBehind(ctx, b)

		// The node of replica a is lost. Kubernetes takes its endpoint out only after the node grace period (50 s
		// by default), so until then the Service still sends new connections to it: here the next new connection
		// goes to a, and every later one goes to b.
		var mu sync.Mutex
		n := 0
		b.route(func() string {
			mu.Lock()
			defer mu.Unlock()
			n++
			if n == 1 {
				return "a"
			}
			return "b"
		})
		b.silence("a")
		// The call on the silent connection times out 4 s after the last confirmation; the new connection to a
		// times out 2 s after a retry of 0.5 s; the next retry reaches b about 7 s after the last confirmation.
		maxAge := staysReady(ctx, c, m, staterev.CopyFreshFor+5*time.Second)
		GinkgoWriter.Printf("largest age of the lease: %.2f s\n", maxAge)
		Expect(maxAge).To(BeNumerically("<", 8.5), "the lease renews with at least 1.5 s to spare")
	}, SpecTimeout(2*time.Minute))
})
