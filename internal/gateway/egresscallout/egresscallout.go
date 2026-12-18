// SPDX-License-Identifier: Apache-2.0

// Package egresscallout is the part of koinon-gateway that answers Agent Substrate about each request of an actor
// (ADR 0139 decisions 2 and 5). atenet-egress, Substrate's egress gateway, calls it over the Envoy ext_proc API
// (envoy.service.ext_proc.v3) before it connects to the host of the request. The answer is yes (the request passes
// unchanged) or no (Substrate answers the actor with 403 and does not connect).
//
// The decision is the function of package route ([route.Callout]). In slice 1 it permits only Koinon's own gateway
// listeners. Substrate treats no answer, a late answer (2 s) and an error as a refusal, so this server never fails
// open: an error ends the stream, and Substrate refuses the request.
//
// The actor comes only from the client identity that Substrate verified: the request attribute
// filter_state['dev.ate.actor.identity'], which atenet-egress sets from the URI SAN of the actor's certificate. A
// header never names the actor. The caller itself must be atenet-egress: the TLS listener (tls.go) refuses any other
// client certificate.
//
// The log has one line for each decision: the actor, the reason and, for a permitted request, the listener. It has no
// header value, no path and no query.
package egresscallout

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/url"
	"strings"
	"time"

	corev3 "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	extprocv3 "github.com/envoyproxy/go-control-plane/envoy/service/ext_proc/v3"
	typev3 "github.com/envoyproxy/go-control-plane/envoy/type/v3"
	"github.com/prometheus/client_golang/prometheus"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/stateracloud/koinon/internal/gateway/route"
)

// ActorAttribute is the request attribute that carries the actor's SPIFFE ID. Agent Substrate v1.1.0 asks Envoy for
// it in the filter that it adds for an external processor (cmd/ate-setup/internal/steps/overlay.go,
// emitAdditionalEgressExtprocFilter) and sets it from the verified peer certificate of the actor
// (manifests/ate-install/atenet-egress.yaml, set_filter_state of the CONNECT chain).
const ActorAttribute = "filter_state['dev.ate.actor.identity']"

// The actor's SPIFFE ID: spiffe://substrate-actor.local/worker-for-actor/<atespace>/<name> (Substrate v1.1.0
// internal/resources/spiffe.go, WorkerForActorSPIFFEID).
const (
	actorTrustDomain = "substrate-actor.local"
	actorPathKind    = "worker-for-actor"
)

// RefusalStatus is the HTTP status that Substrate gives the actor for a refused request.
const RefusalStatus = typev3.StatusCode_Forbidden

// Server is the ext_proc service. Make it with [New].
type Server struct {
	extprocv3.UnimplementedExternalProcessorServer

	decide *route.Callout
	log    *slog.Logger
	m      *metrics
}

// Config is what [New] needs.
type Config struct {
	// Callout decides each request. Required.
	Callout *route.Callout
	// Log gets one line for each decision. Nil discards it.
	Log *slog.Logger
	// Registerer gets the metrics. Nil registers none.
	Registerer prometheus.Registerer
}

// New returns the server.
func New(c Config) (*Server, error) {
	if c.Callout == nil {
		return nil, errors.New("egresscallout: no decision")
	}
	log := c.Log
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	m, err := newMetrics(c.Registerer)
	if err != nil {
		return nil, err
	}
	return &Server{decide: c.Callout, log: log, m: m}, nil
}

// Process serves one ext_proc stream: one request of an actor. Substrate sends the request headers only
// (processing_mode request_header_mode SEND, every other mode SKIP or NONE). Any other message ends the stream with
// an error, so Substrate refuses the request: the server never answers a phase that it did not decide.
func (s *Server) Process(stream extprocv3.ExternalProcessor_ProcessServer) error {
	ctx := stream.Context()
	for {
		req, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		hdrs := req.GetRequestHeaders()
		if hdrs == nil {
			s.m.unexpected.Inc()
			return status.Error(codes.FailedPrecondition, "egresscallout: only the request headers are decided")
		}
		resp := s.answer(ctx, hdrs, req.GetAttributes())
		if err := stream.Send(resp); err != nil {
			return err
		}
	}
}

// answer decides one request.
func (s *Server) answer(ctx context.Context, hdrs *extprocv3.HttpHeaders, attrs map[string]*structpb.Struct) *extprocv3.ProcessingResponse {
	start := time.Now()
	actor := actorOf(attrs)
	req := route.CalloutRequest{Actor: actor}
	for _, h := range hdrs.GetHeaders().GetHeaders() {
		switch strings.ToLower(h.GetKey()) {
		case ":scheme":
			req.Scheme = headerValue(h)
		case ":authority":
			req.Authority = headerValue(h)
		}
	}
	d := s.decide.Decide(req)
	s.m.decisions.WithLabelValues(string(d.Reason)).Inc()
	s.m.seconds.Observe(time.Since(start).Seconds())
	attrsLog := []slog.Attr{slog.Bool("allowed", d.Allowed), slog.String("reason", string(d.Reason)), slog.String("actor", actor)}
	if d.Allowed {
		// The listener that the request matched: a value of the configuration, not of the request.
		attrsLog = append(attrsLog, slog.String("listener", d.Listener.String()))
	}
	s.log.LogAttrs(ctx, slog.LevelInfo, "egress callout decision", attrsLog...)
	if d.Allowed {
		// No mutation: the request passes unchanged.
		return &extprocv3.ProcessingResponse{Response: &extprocv3.ProcessingResponse_RequestHeaders{
			RequestHeaders: &extprocv3.HeadersResponse{Response: &extprocv3.CommonResponse{Status: extprocv3.CommonResponse_CONTINUE}},
		}}
	}
	return refusal(d.Reason)
}

// refusal is the answer for a refused request: 403 with a fixed body that names the reason.
func refusal(reason route.Reason) *extprocv3.ProcessingResponse {
	return &extprocv3.ProcessingResponse{Response: &extprocv3.ProcessingResponse_ImmediateResponse{
		ImmediateResponse: &extprocv3.ImmediateResponse{
			Status:  &typev3.HttpStatus{Code: RefusalStatus},
			Body:    []byte("koinon: egress refused (" + string(reason) + ")\n"),
			Details: "koinon_egress_callout_" + string(reason),
			Headers: &extprocv3.HeaderMutation{SetHeaders: []*corev3.HeaderValueOption{{
				Header:       &corev3.HeaderValue{Key: "content-type", RawValue: []byte("text/plain; charset=utf-8")},
				AppendAction: corev3.HeaderValueOption_OVERWRITE_IF_EXISTS_OR_ADD,
			}}},
		},
	}}
}

// headerValue is the value of h. Envoy sends raw_value; value is the older field.
func headerValue(h *corev3.HeaderValue) string {
	if len(h.GetRawValue()) > 0 {
		return string(h.GetRawValue())
	}
	return h.GetValue()
}

// actorOf returns the actor of the request attributes as "<atespace>/<name>", or "" when the attributes hold no
// valid actor SPIFFE ID. The attributes map is keyed by the name of the ext_proc filter, so every entry is read.
func actorOf(attrs map[string]*structpb.Struct) string {
	for _, a := range attrs {
		if v, ok := a.GetFields()[ActorAttribute]; ok {
			return ParseActor(v.GetStringValue())
		}
	}
	return ""
}

// ParseActor returns "<atespace>/<name>" of a worker-for-actor SPIFFE ID, or "" when id is not one.
func ParseActor(id string) string {
	u, err := url.Parse(id)
	if err != nil || u.Scheme != "spiffe" || u.Host != actorTrustDomain || u.User != nil || u.RawQuery != "" ||
		u.ForceQuery || u.Fragment != "" || u.Opaque != "" || u.RawPath != "" {
		return ""
	}
	segs := strings.Split(strings.TrimPrefix(u.Path, "/"), "/")
	if len(segs) != 3 || segs[0] != actorPathKind || !validName(segs[1]) || !validName(segs[2]) {
		return ""
	}
	return segs[1] + "/" + segs[2]
}

// validName is a DNS label as Substrate names atespaces and actors: lower-case letters, digits and inner dashes, at
// most 63 characters.
func validName(s string) bool {
	if s == "" || len(s) > 63 || s[0] == '-' || s[len(s)-1] == '-' {
		return false
	}
	for _, c := range s {
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' {
			return false
		}
	}
	return true
}
