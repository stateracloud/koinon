// SPDX-License-Identifier: Apache-2.0

package egresscallout

import (
	"crypto/tls"
	"time"

	extprocv3 "github.com/envoyproxy/go-control-plane/envoy/service/ext_proc/v3"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/keepalive"
)

// Listener is the gRPC server of the callout: the ext_proc service and the gRPC health service, on one mTLS port.
// atenet-egress checks the health service (koinon's egress correction of the Substrate install,
// internal/substrateinstall/egresscallout.go), so a copy that is stuck, that has a decision over its limit or that
// drains gets no new request.
type Listener struct {
	GRPC *grpc.Server
	srv  *Server
}

// NewListener returns the gRPC server of s with the TLS configuration tc. The health service reports SERVING while
// [Server.Serving] is true.
func (s *Server) NewListener(tc *tls.Config) *Listener {
	g := grpc.NewServer(
		grpc.Creds(credentials.NewTLS(tc)),
		// Envoy holds its connections open; it may ping them.
		grpc.KeepaliveEnforcementPolicy(keepalive.EnforcementPolicy{MinTime: 10 * time.Second, PermitWithoutStream: true}),
		// A request is one short stream: no stream lives longer than the 2 s limit of Substrate.
		grpc.ConnectionTimeout(5*time.Second),
	)
	extprocv3.RegisterExternalProcessorServer(g, s)
	healthpb.RegisterHealthServer(g, s.health)
	return &Listener{GRPC: g, srv: s}
}

// Drain makes the health service report NOT_SERVING, so atenet-egress sends new requests to another copy. The
// ext_proc service still answers each request that arrives.
func (l *Listener) Drain() {
	l.srv.drain()
}
