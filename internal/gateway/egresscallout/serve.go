// SPDX-License-Identifier: Apache-2.0

package egresscallout

import (
	"crypto/tls"
	"time"

	extprocv3 "github.com/envoyproxy/go-control-plane/envoy/service/ext_proc/v3"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/keepalive"
)

// Listener is the gRPC server of the callout: the ext_proc service and the gRPC health service, on one mTLS port.
// atenet-egress checks the health service (koinon's egress correction of the Substrate install,
// internal/substrateinstall/egress.go), so a copy that is stuck or draining gets no new request.
type Listener struct {
	GRPC   *grpc.Server
	health *health.Server
}

// NewListener returns the gRPC server of s with the TLS configuration tc. The health service reports SERVING until
// [Listener.Drain].
func (s *Server) NewListener(tc *tls.Config) *Listener {
	g := grpc.NewServer(
		grpc.Creds(credentials.NewTLS(tc)),
		// Envoy holds its connections open; it may ping them.
		grpc.KeepaliveEnforcementPolicy(keepalive.EnforcementPolicy{MinTime: 10 * time.Second, PermitWithoutStream: true}),
		// A request is one short stream: no stream lives longer than the 2 s limit of Substrate.
		grpc.ConnectionTimeout(5*time.Second),
	)
	extprocv3.RegisterExternalProcessorServer(g, s)
	h := health.NewServer()
	h.SetServingStatus("", healthpb.HealthCheckResponse_SERVING)
	h.SetServingStatus(extprocv3.ExternalProcessor_ServiceDesc.ServiceName, healthpb.HealthCheckResponse_SERVING)
	healthpb.RegisterHealthServer(g, h)
	return &Listener{GRPC: g, health: h}
}

// Drain makes the health service report NOT_SERVING, so atenet-egress sends new requests to another copy. The
// ext_proc service still answers each request that arrives.
func (l *Listener) Drain() {
	l.health.Shutdown()
}
