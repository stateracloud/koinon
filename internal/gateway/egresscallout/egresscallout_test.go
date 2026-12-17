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
	logs      *bytes.Buffer
	reg       *prometheus.Registry
	listener  *egresscallout.Listener
	serverCA  *testCA
	clientCA  *testCA
	serverDir string
}

func startHarness() *harness {
	h := &harness{logs: &bytes.Buffer{}, reg: prometheus.NewRegistry(), serverCA: newCA("servicedns"), clientCA: newCA("podidentity"), serverDir: GinkgoT().TempDir()}
	callout, err := route.NewCallout([]route.Listener{{Host: modelHost, Port: 8080}})
	Expect(err).NotTo(HaveOccurred())
	srv, err := egresscallout.New(egresscallout.Config{
		Callout: callout, Log: slog.New(slog.NewJSONHandler(h.logs, nil)), Registerer: h.reg,
	})
	Expect(err).NotTo(HaveOccurred())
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
