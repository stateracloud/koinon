// SPDX-License-Identifier: Apache-2.0

package egresscallout_test

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	corev3 "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	extprocv3 "github.com/envoyproxy/go-control-plane/envoy/service/ext_proc/v3"
	typev3 "github.com/envoyproxy/go-control-plane/envoy/type/v3"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/stateracloud/koinon/internal/gateway/egresscallout"
	"github.com/stateracloud/koinon/internal/gateway/route"
	"github.com/stateracloud/koinon/internal/testing/racescale"
)

const (
	serverName  = "koinon-gateway-callout.koinon.svc"
	atenetID    = "spiffe://cluster.local/ns/ate-system/sa/atenet-egress"
	actorID     = "spiffe://substrate-actor.local/worker-for-actor/org-a-ws/actor-1"
	modelHost   = "koinon-model-gateway.koinon.svc.cluster.local"
	fakeToken   = "koinon_test_not-a-real-token"
	secretPath  = "/v1/messages?koinon_test_query=not-a-real-secret"
	filterName  = "envoy.filters.http.ext_proc"
	testTimeout = 5 * time.Second
)

// A callout copy behind a real mTLS gRPC listener, as atenet-egress reaches it.
type harness struct {
	addr      string
	logs      *logSink
	reg       *prometheus.Registry
	listener  *egresscallout.Listener
	srv       *egresscallout.Server
	serverCA  *testCA
	clientCA  *testCA
	serverDir string
}

// startHarness starts a copy; each change edits its configuration first.
func startHarness(changes ...func(*egresscallout.Config)) *harness {
	h := &harness{logs: &logSink{}, reg: prometheus.NewRegistry(), serverCA: newCA("servicedns"), clientCA: newCA("podidentity"), serverDir: GinkgoT().TempDir()}
	callout, err := route.NewCallout([]route.Listener{{Host: modelHost, Port: 8080}})
	Expect(err).NotTo(HaveOccurred())
	cfg := egresscallout.Config{Callout: callout, Log: slog.New(slog.NewJSONHandler(h.logs, nil)), Registerer: h.reg}
	for _, change := range changes {
		change(&cfg)
	}
	srv, err := egresscallout.New(cfg)
	Expect(err).NotTo(HaveOccurred())
	h.srv = srv
	tc, err := srv.ServerTLS(egresscallout.TLSFiles{
		CredentialBundle: writeFile(h.serverDir, "credential-bundle.pem", h.serverCA.leaf([]string{serverName}, "", x509.ExtKeyUsageServerAuth)),
		ClientCA:         writeFile(h.serverDir, "client-ca.pem", h.clientCA.pem),
		ClientIDs:        []string{atenetID},
	})
	Expect(err).NotTo(HaveOccurred())
	lis, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	Expect(err).NotTo(HaveOccurred())
	h.addr = lis.Addr().String()
	h.listener = srv.NewListener(tc)
	go func() { _ = h.listener.GRPC.Serve(lis) }()
	DeferCleanup(h.listener.GRPC.Stop)
	return h
}

// logSink is the log of a harness. After hold, the log line of a decision waits until the release: the decision
// then does not end while the process runs on.
type logSink struct {
	mu   sync.Mutex
	buf  bytes.Buffer
	gate chan struct{}
}

func (l *logSink) Write(p []byte) (int, error) {
	l.mu.Lock()
	gate := l.gate
	l.mu.Unlock()
	if gate != nil && bytes.Contains(p, []byte("egress callout decision")) {
		<-gate
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *logSink) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

// hold makes the log line of each decision wait until the returned release is called.
func (l *logSink) hold() (release func()) {
	gate := make(chan struct{})
	l.mu.Lock()
	l.gate = gate
	l.mu.Unlock()
	var once sync.Once
	release = func() {
		once.Do(func() {
			l.mu.Lock()
			l.gate = nil
			l.mu.Unlock()
			close(gate)
		})
	}
	DeferCleanup(release)
	return release
}

// healthOf returns a function that asks the health service about the ext_proc service, as atenet-egress does.
func healthOf(conn *grpc.ClientConn) func() healthpb.HealthCheckResponse_ServingStatus {
	hc := healthpb.NewHealthClient(conn)
	return func() healthpb.HealthCheckResponse_ServingStatus {
		ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
		defer cancel()
		r, err := hc.Check(ctx, &healthpb.HealthCheckRequest{Service: extprocv3.ExternalProcessor_ServiceDesc.ServiceName})
		Expect(err).NotTo(HaveOccurred())
		return r.GetStatus()
	}
}

// dial connects as a client with the certificate bundle (nil: no client certificate).
func (h *harness) dial(clientBundle []byte) *grpc.ClientConn {
	roots := x509.NewCertPool()
	roots.AddCert(h.serverCA.cert)
	tc := &tls.Config{RootCAs: roots, ServerName: serverName, MinVersion: tls.VersionTLS13}
	if clientBundle != nil {
		c := keyPairOf(clientBundle)
		tc.Certificates = []tls.Certificate{c}
	}
	conn, err := grpc.NewClient(h.addr, grpc.WithTransportCredentials(credentials.NewTLS(tc)))
	Expect(err).NotTo(HaveOccurred())
	DeferCleanup(conn.Close)
	return conn
}

func (h *harness) atenet() *grpc.ClientConn {
	return h.dial(h.clientCA.leaf(nil, atenetID, x509.ExtKeyUsageClientAuth))
}

// headers is the request-headers message of Substrate for a request with these pseudo-headers and the actor
// attribute (empty: none).
func headers(actor, scheme, authority string, extra ...*corev3.HeaderValue) *extprocv3.ProcessingRequest {
	hv := []*corev3.HeaderValue{
		{Key: ":method", RawValue: []byte("POST")},
		{Key: ":scheme", RawValue: []byte(scheme)},
		{Key: ":authority", RawValue: []byte(authority)},
		{Key: ":path", RawValue: []byte(secretPath)},
		{Key: "authorization", RawValue: []byte("Bearer " + fakeToken)},
	}
	hv = append(hv, extra...)
	req := &extprocv3.ProcessingRequest{Request: &extprocv3.ProcessingRequest_RequestHeaders{
		RequestHeaders: &extprocv3.HttpHeaders{Headers: &corev3.HeaderMap{Headers: hv}},
	}}
	if actor != "" {
		req.Attributes = map[string]*structpb.Struct{filterName: {Fields: map[string]*structpb.Value{
			egresscallout.ActorAttribute: structpb.NewStringValue(actor),
		}}}
	}
	return req
}

// ask sends one request on a new stream and returns the answer.
func ask(conn *grpc.ClientConn, req *extprocv3.ProcessingRequest) (*extprocv3.ProcessingResponse, error) {
	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()
	stream, err := extprocv3.NewExternalProcessorClient(conn).Process(ctx)
	if err != nil {
		return nil, err
	}
	if err := stream.Send(req); err != nil {
		return nil, err
	}
	resp, err := stream.Recv()
	_ = stream.CloseSend()
	return resp, err
}

var _ = Describe("the egress callout (ADR 0139 slice 1)", func() {
	var h *harness

	BeforeEach(func() { h = startHarness() })

	It("passes a call to a Koinon gateway listener unchanged", func() {
		resp, err := ask(h.atenet(), headers(actorID, "http", modelHost+":8080"))
		Expect(err).NotTo(HaveOccurred())
		Expect(resp.GetImmediateResponse()).To(BeNil())
		common := resp.GetRequestHeaders().GetResponse()
		Expect(common).NotTo(BeNil())
		Expect(common.GetStatus()).To(Equal(extprocv3.CommonResponse_CONTINUE))
		Expect(common.GetHeaderMutation()).To(BeNil())
		Expect(common.GetBodyMutation()).To(BeNil())
		Expect(common.GetClearRouteCache()).To(BeFalse())
		Expect(testutil.ToFloat64(counter(h.reg, string(route.ReasonListener)))).To(Equal(1.0))
	})

	DescribeTable("refuses every other request with 403 and a fixed reason",
		func(req *extprocv3.ProcessingRequest, reason route.Reason) {
			resp, err := ask(h.atenet(), req)
			Expect(err).NotTo(HaveOccurred())
			ir := resp.GetImmediateResponse()
			Expect(ir).NotTo(BeNil())
			Expect(ir.GetStatus().GetCode()).To(Equal(typev3.StatusCode_Forbidden))
			Expect(string(ir.GetBody())).To(Equal("koinon: egress refused (" + string(reason) + ")\n"))
			Expect(ir.GetDetails()).To(Equal("koinon_egress_callout_" + string(reason)))
		},
		Entry("a public host", headers(actorID, "https", "pypi.org"), route.ReasonNoRoute),
		Entry("a listener host on another port", headers(actorID, "http", modelHost+":9090"), route.ReasonNoRoute),
		Entry("no actor identity", headers("", "http", modelHost+":8080"), route.ReasonNoActor),
		Entry("an actor identity that is not a worker-for-actor ID", headers("spiffe://cluster.local/ns/a/sa/b", "http", modelHost+":8080"), route.ReasonNoActor),
		Entry("an actor named only in a header", headers("", "http", modelHost+":8080",
			&corev3.HeaderValue{Key: "x-actor-identity", RawValue: []byte(actorID)}), route.ReasonNoActor),
		Entry("a bad authority", headers(actorID, "http", "user@"+modelHost+":8080"), route.ReasonBadRequest),
	)

	It("logs each decision with no header value, path or query", func() {
		_, err := ask(h.atenet(), headers(actorID, "http", modelHost+":8080"))
		Expect(err).NotTo(HaveOccurred())
		_, err = ask(h.atenet(), headers(actorID, "https", "pypi.org"))
		Expect(err).NotTo(HaveOccurred())
		out := h.logs.String()
		Expect(out).To(ContainSubstring(`"reason":"gateway_listener"`))
		Expect(out).To(ContainSubstring(`"listener":"` + modelHost + `:8080"`))
		Expect(out).To(ContainSubstring(`"reason":"no_route"`))
		Expect(out).To(ContainSubstring(`"actor":"org-a-ws/actor-1"`))
		Expect(out).NotTo(ContainSubstring(fakeToken))
		Expect(out).NotTo(ContainSubstring("not-a-real-secret"))
		Expect(out).NotTo(ContainSubstring("/v1/messages"))
		Expect(out).NotTo(ContainSubstring("pypi.org"))
		Expect(out).NotTo(ContainSubstring("POST"))
	})

	It("ends the stream with an error on a message that is not the request headers", func() {
		_, err := ask(h.atenet(), &extprocv3.ProcessingRequest{Request: &extprocv3.ProcessingRequest_RequestBody{
			RequestBody: &extprocv3.HttpBody{Body: []byte("x")},
		}})
		Expect(status.Code(err)).To(Equal(codes.FailedPrecondition))
	})

	Describe("the caller", func() {
		It("refuses a client of another identity", func() {
			_, err := ask(h.dial(h.clientCA.leaf(nil, "spiffe://cluster.local/ns/koinon/sa/koinon-agentd", x509.ExtKeyUsageClientAuth)),
				headers(actorID, "http", modelHost+":8080"))
			Expect(err).To(HaveOccurred())
			Expect(testutil.ToFloat64(refused(h.reg, "not_allowed"))).To(BeNumerically(">=", 1))
		})

		It("refuses the atenet-egress ID from another CA", func() {
			_, err := ask(h.dial(newCA("other").leaf(nil, atenetID, x509.ExtKeyUsageClientAuth)), headers(actorID, "http", modelHost+":8080"))
			Expect(err).To(HaveOccurred())
			Expect(testutil.ToFloat64(refused(h.reg, "untrusted"))).To(BeNumerically(">=", 1))
		})

		It("refuses a client without a certificate", func() {
			_, err := ask(h.dial(nil), headers(actorID, "http", modelHost+":8080"))
			Expect(err).To(HaveOccurred())
		})

		It("refuses a certificate with no SPIFFE ID", func() {
			_, err := ask(h.dial(h.clientCA.leaf(nil, "", x509.ExtKeyUsageClientAuth)), headers(actorID, "http", modelHost+":8080"))
			Expect(err).To(HaveOccurred())
		})

		It("admits a certificate of a new CA once the CA file holds it", func() {
			next := newCA("podidentity-next")
			writeFile(h.serverDir, "client-ca.pem", append(append([]byte{}, h.clientCA.pem...), next.pem...))
			resp, err := ask(h.dial(next.leaf(nil, atenetID, x509.ExtKeyUsageClientAuth)), headers(actorID, "http", modelHost+":8080"))
			Expect(err).NotTo(HaveOccurred())
			Expect(resp.GetRequestHeaders()).NotTo(BeNil())
		})
	})

	It("keeps the last good TLS files when a rotated file does not load, and counts and logs it", func() {
		writeFile(h.serverDir, "client-ca.pem", []byte("koinon_test_not-a-pem-file\n"))
		writeFile(h.serverDir, "credential-bundle.pem", []byte("koinon_test_not-a-pem-file\n"))
		for range 2 {
			resp, err := ask(h.atenet(), headers(actorID, "http", modelHost+":8080"))
			Expect(err).NotTo(HaveOccurred())
			Expect(resp.GetRequestHeaders()).NotTo(BeNil())
		}
		for _, file := range []string{"client_ca", "server_certificate"} {
			Expect(testutil.ToFloat64(metricOf(h.reg, "koinon_egress_callout_tls_reload_failures_total", file))).To(BeNumerically(">=", 1), file)
			Expect(strings.Count(h.logs.String(), `"file":"`+file+`"`)).To(Equal(1), "one warning for %s until it loads again", file)
		}

		writeFile(h.serverDir, "client-ca.pem", h.clientCA.pem)
		resp, err := ask(h.atenet(), headers(actorID, "http", modelHost+":8080"))
		Expect(err).NotTo(HaveOccurred())
		Expect(resp.GetRequestHeaders()).NotTo(BeNil())
		Expect(h.logs.String()).To(ContainSubstring("loaded the TLS file again"))
	})

	It("logs the TLS file as loaded again when it comes back unchanged after a read error", func() {
		ca := filepath.Join(h.serverDir, "client-ca.pem")
		Expect(os.Remove(ca)).To(Succeed())
		_, err := ask(h.atenet(), headers(actorID, "http", modelHost+":8080"))
		Expect(err).NotTo(HaveOccurred(), "the last good CA still verifies the client")
		Expect(h.logs.String()).To(ContainSubstring("keeps the last good TLS file"))
		writeFile(h.serverDir, "client-ca.pem", h.clientCA.pem)
		_, err = ask(h.atenet(), headers(actorID, "http", modelHost+":8080"))
		Expect(err).NotTo(HaveOccurred())
		Expect(h.logs.String()).To(ContainSubstring("loaded the TLS file again"))
	})

	It("reports NOT_SERVING on the health service once it drains, and still answers", func() {
		conn := h.atenet()
		hc := healthpb.NewHealthClient(conn)
		ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
		defer cancel()
		r, err := hc.Check(ctx, &healthpb.HealthCheckRequest{})
		Expect(err).NotTo(HaveOccurred())
		Expect(r.GetStatus()).To(Equal(healthpb.HealthCheckResponse_SERVING))
		h.listener.Drain()
		r, err = hc.Check(ctx, &healthpb.HealthCheckRequest{})
		Expect(err).NotTo(HaveOccurred())
		Expect(r.GetStatus()).To(Equal(healthpb.HealthCheckResponse_NOT_SERVING))
		resp, err := ask(conn, headers(actorID, "http", modelHost+":8080"))
		Expect(err).NotTo(HaveOccurred())
		Expect(resp.GetRequestHeaders()).NotTo(BeNil())
	})
})

var _ = Describe("the health of the decision path (ADR 0139 decision 5, issue #2015)", func() {
	var h *harness

	BeforeEach(func() { h = startHarness() })

	It("reports NOT_SERVING while a decision runs longer than its limit, and SERVING again once it ends", func() {
		conn := h.atenet()
		check := healthOf(conn)
		Expect(check()).To(Equal(healthpb.HealthCheckResponse_SERVING))
		release := h.logs.hold()
		answered := make(chan error, 1)
		go func() {
			_, err := ask(conn, headers(actorID, "http", modelHost+":8080"))
			answered <- err
		}()
		// The default limit is 1 s.
		Eventually(check, racescale.D(3*time.Second), 50*time.Millisecond).Should(Equal(healthpb.HealthCheckResponse_NOT_SERVING))
		Consistently(answered, 300*time.Millisecond).ShouldNot(Receive(), "the decision still waits")
		Expect(h.srv.Serving()).To(BeFalse(), "the copy is not ready either")
		Expect(lateDecisions(h.reg)).To(Equal(1.0))
		release()
		Eventually(answered, racescale.D(testTimeout)).Should(Receive(BeNil()))
		Eventually(check, racescale.D(testTimeout), 50*time.Millisecond).Should(Equal(healthpb.HealthCheckResponse_SERVING))
		Expect(h.srv.Serving()).To(BeTrue())
		Expect(lateDecisions(h.reg)).To(BeZero())
		// The log line comes after the status: here the log itself held the decision.
		Expect(h.logs.String()).To(ContainSubstring("runs longer than its limit"))
	})

	It("reports SERVING while each decision ends within its limit", func() {
		conn := h.atenet()
		check := healthOf(conn)
		for range 20 {
			_, err := ask(conn, headers(actorID, "http", modelHost+":8080"))
			Expect(err).NotTo(HaveOccurred())
		}
		Consistently(check, 1500*time.Millisecond, 100*time.Millisecond).Should(Equal(healthpb.HealthCheckResponse_SERVING))
		Expect(h.srv.Serving()).To(BeTrue())
	})

	It("stays NOT_SERVING after a late decision ends when the copy drains", func() {
		conn := h.atenet()
		check := healthOf(conn)
		release := h.logs.hold()
		answered := make(chan error, 1)
		go func() {
			_, err := ask(conn, headers(actorID, "http", modelHost+":8080"))
			answered <- err
		}()
		Eventually(check, racescale.D(3*time.Second), 50*time.Millisecond).Should(Equal(healthpb.HealthCheckResponse_NOT_SERVING))
		h.listener.Drain()
		release()
		Eventually(answered, racescale.D(testTimeout)).Should(Receive(BeNil()))
		Consistently(check, 500*time.Millisecond, 50*time.Millisecond).Should(Equal(healthpb.HealthCheckResponse_NOT_SERVING))
		Expect(h.srv.Serving()).To(BeFalse())
	})

	It("reports that it does not live when decisions stay over their limit for the late limit", func() {
		h = startHarness(func(c *egresscallout.Config) {
			c.DecisionLimit, c.LateLimit = 100*time.Millisecond, 500*time.Millisecond
		})
		srv := h.srv
		Expect(srv.Live()).To(BeTrue())
		release := h.logs.hold()
		conn := h.atenet()
		go func() { _, _ = ask(conn, headers(actorID, "http", modelHost+":8080")) }()
		Eventually(srv.Serving, racescale.D(2*time.Second), 20*time.Millisecond).Should(BeFalse())
		Expect(srv.Live()).To(BeTrue(), "a short stall restarts nothing")
		Eventually(srv.Live, racescale.D(2*time.Second), 20*time.Millisecond).Should(BeFalse())
		release()
		Eventually(srv.Live, racescale.D(testTimeout), 20*time.Millisecond).Should(BeTrue())
		Expect(srv.Serving()).To(BeTrue())
	})

	It("decides on the headers that atenet-egress forwards alone", func() {
		hv := []*corev3.HeaderValue{}
		for _, k := range egresscallout.DecisionHeaders {
			v := map[string]string{":scheme": "http", ":authority": modelHost + ":8080"}[k]
			Expect(v).NotTo(BeEmpty(), "a decision header that this spec does not know: %s", k)
			hv = append(hv, &corev3.HeaderValue{Key: k, RawValue: []byte(v)})
		}
		req := headers(actorID, "http", modelHost+":8080")
		req.GetRequestHeaders().Headers.Headers = hv
		resp, err := ask(h.atenet(), req)
		Expect(err).NotTo(HaveOccurred())
		Expect(resp.GetRequestHeaders().GetResponse().GetStatus()).To(Equal(extprocv3.CommonResponse_CONTINUE))
	})

	It("refuses a negative decision limit", func() {
		callout, err := route.NewCallout([]route.Listener{{Host: modelHost, Port: 8080}})
		Expect(err).NotTo(HaveOccurred())
		_, err = egresscallout.New(egresscallout.Config{Callout: callout, DecisionLimit: -time.Second})
		Expect(err).To(MatchError(ContainSubstring("negative")))
		_, err = egresscallout.New(egresscallout.Config{Callout: callout, LateLimit: -time.Second})
		Expect(err).To(MatchError(ContainSubstring("negative")))
	})
})

// lateDecisions is the value of the gauge koinon_egress_callout_late_decisions.
func lateDecisions(reg *prometheus.Registry) float64 {
	mfs, err := reg.Gather()
	Expect(err).NotTo(HaveOccurred())
	for _, mf := range mfs {
		if mf.GetName() == "koinon_egress_callout_late_decisions" {
			return mf.GetMetric()[0].GetGauge().GetValue()
		}
	}
	Fail("no gauge koinon_egress_callout_late_decisions")
	return -1
}

var _ = DescribeTable("ParseActor",
	func(id, want string) { Expect(egresscallout.ParseActor(id)).To(Equal(want)) },
	Entry("a worker-for-actor ID", actorID, "org-a-ws/actor-1"),
	Entry("an actor ID (not the worker's)", "spiffe://substrate-actor.local/actor/org-a-ws/actor-1", ""),
	Entry("another trust domain", "spiffe://cluster.local/worker-for-actor/a/b", ""),
	Entry("another scheme", "https://substrate-actor.local/worker-for-actor/a/b", ""),
	Entry("a fourth segment", "spiffe://substrate-actor.local/worker-for-actor/a/b/c", ""),
	Entry("an upper-case name", "spiffe://substrate-actor.local/worker-for-actor/A/b", ""),
	Entry("an escaped slash", "spiffe://substrate-actor.local/worker-for-actor/a%2Fb/c", ""),
	Entry("a query", "spiffe://substrate-actor.local/worker-for-actor/a/b?x=1", ""),
	Entry("userinfo", "spiffe://u@substrate-actor.local/worker-for-actor/a/b", ""),
	Entry("empty", "", ""),
)

func counter(reg *prometheus.Registry, reason string) prometheus.Collector {
	return metricOf(reg, "koinon_egress_callout_decisions_total", reason)
}

func refused(reg *prometheus.Registry, reason string) prometheus.Collector {
	return metricOf(reg, "koinon_egress_callout_refused_clients_total", reason)
}

// metricOf finds the series of name with a label of that value in reg.
func metricOf(reg *prometheus.Registry, name, reason string) prometheus.Collector {
	mfs, err := reg.Gather()
	Expect(err).NotTo(HaveOccurred())
	for _, mf := range mfs {
		if mf.GetName() != name {
			continue
		}
		for _, m := range mf.GetMetric() {
			for _, l := range m.GetLabel() {
				if l.GetValue() == reason {
					return prometheus.NewGaugeFunc(prometheus.GaugeOpts{Name: "x"}, func() float64 { return m.GetCounter().GetValue() })
				}
			}
		}
	}
	Fail("no series " + name + "{reason=" + reason + "}")
	return nil
}
