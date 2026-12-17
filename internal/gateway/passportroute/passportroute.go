// SPDX-License-Identifier: Apache-2.0

// Package passportroute is the GatewayPassportService of koinon-api (ADR 0073, amendment of 2026-12-10, P2): a
// gateway copy asks here for the payload of a passport, and koinon-api's token service (package passportmint)
// checks the request against its records, writes the mint row and returns the payload. The service never signs:
// koinon-gateway checks the payload and signs it.
//
// The service mounts on the internal listener of the State stream and takes the projected token of a gateway pod
// (internal/gateway/podauth). Each call binds its copy_id to the pod of the token (podauth.BindCopy), as the
// other gateway routes do.
//
// A refusal of the token service is an answer, not an error: the response holds its fixed reason and no payload.
// No log line, metric or error of this package holds a payload.
//
// Each call passes three checks before it gets a payload: the projected token of a gateway pod, the copy_id bound
// to the pod of that token, and koinon-api's own records of the agent, the run, the approval scope, the budgets
// and the audience (package passportmint).
package passportroute

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	connect "connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/stateracloud/koinon/internal/gateway/podauth"
	gwv1 "github.com/stateracloud/koinon/internal/gen/koinon/gateway/v1alpha1"
	"github.com/stateracloud/koinon/internal/gen/koinon/gateway/v1alpha1/gatewayv1alpha1connect"
	"github.com/stateracloud/koinon/internal/passportmint"
)

const (
	// Prefix is the URL path prefix of the service's procedures.
	Prefix = "/koinon.gateway.v1alpha1.GatewayPassportService/"
	// MaxCopyIDLen is the longest copy id (the State service has the same bound).
	MaxCopyIDLen = 253
	// maxMessageBytes bounds one message: a request holds IDs, an audience of at most 2 KiB and a scope of at
	// most 1 KiB; a response holds one payload.
	maxMessageBytes = 16 << 10
)

// Minter is the token service. *passportmint.Service is one.
type Minter interface {
	Mint(ctx context.Context, r passportmint.MintRequest) (passportmint.Minted, error)
}

// ServerConfig configures a Server.
type ServerConfig struct {
	// Mint is the token service. Required.
	Mint Minter
	// Auth checks the gateway pod's token and puts its identity in the request context (podauth.Middleware).
	// Required: the route is never served open.
	Auth    func(http.Handler) http.Handler
	Metrics *Metrics
	Log     *slog.Logger
}

// Server is koinon-api's side of the route.
type Server struct {
	mint    Minter
	m       *Metrics
	log     *slog.Logger
	handler http.Handler
}

// NewServer returns a Server.
func NewServer(cfg ServerConfig) (*Server, error) {
	switch {
	case cfg.Mint == nil:
		return nil, errors.New("passportroute: a token service is required")
	case cfg.Auth == nil:
		return nil, errors.New("passportroute: an authentication wrapper is required: the route is never served open")
	}
	log := cfg.Log
	if log == nil {
		log = slog.Default()
	}
	m := cfg.Metrics
	if m == nil {
		m = NewMetrics(nil)
	}
	s := &Server{mint: cfg.Mint, m: m, log: log}
	srv := connect.NewServer()
	gatewayv1alpha1connect.RegisterGatewayPassportServiceHandler(srv, rpcHandler{s})
	mux := http.NewServeMux()
	connecthttp.Mount(mux, srv, connecthttp.WithReadMaxBytes(maxMessageBytes))
	s.handler = cfg.Auth(mux)
	return s, nil
}

// Mount returns a wrapper for the internal listener: requests under Prefix go to the service, behind
// ServerConfig.Auth; every other request goes to next, untouched.
func (s *Server) Mount() func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasPrefix(r.URL.Path, Prefix) {
				s.handler.ServeHTTP(w, r)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

type rpcHandler struct{ s *Server }

var _ gatewayv1alpha1connect.GatewayPassportServiceHandler = rpcHandler{}

// refusals maps each fixed reason of the token service to its code.
var refusals = map[string]gwv1.MintRefusal{
	passportmint.AgentArchived:   gwv1.MintRefusal_MINT_REFUSAL_AGENT_ARCHIVED,
	passportmint.AgentPaused:     gwv1.MintRefusal_MINT_REFUSAL_AGENT_PAUSED,
	passportmint.OverBudget:      gwv1.MintRefusal_MINT_REFUSAL_OVER_BUDGET,
	passportmint.RunEnded:        gwv1.MintRefusal_MINT_REFUSAL_RUN_ENDED,
	passportmint.ScopeRevoked:    gwv1.MintRefusal_MINT_REFUSAL_SCOPE_REVOKED,
	passportmint.AudienceRefused: gwv1.MintRefusal_MINT_REFUSAL_AUDIENCE_REFUSED,
	passportmint.ApprovalRefused: gwv1.MintRefusal_MINT_REFUSAL_APPROVAL_REFUSED,
}

func validCopyID(id string) error {
	if id == "" || len(id) > MaxCopyIDLen {
		return fmt.Errorf("copy_id must be 1 to %d characters", MaxCopyIDLen)
	}
	for _, r := range id {
		if r < 0x20 || r == 0x7f {
			return errors.New("copy_id must not hold control characters")
		}
	}
	return nil
}

func (h rpcHandler) Mint(ctx context.Context, req *gwv1.MintRequest) (*gwv1.MintResponse, error) {
	s := h.s
	if err := validCopyID(req.GetCopyId()); err != nil {
		s.m.Calls.WithLabelValues(resultRejected).Inc()
		return nil, connect.NewError(connect.CodeInvalidArgument, err.Error())
	}
	// The pod identity first: a token for pod A cannot ask as a copy of pod B.
	switch err := podauth.BindCopy(ctx, req.GetCopyId()); {
	case err == nil:
	case errors.Is(err, podauth.ErrNoIdentity):
		s.m.Calls.WithLabelValues(resultRejected).Inc()
		return nil, connect.NewError(connect.CodeUnauthenticated, "the call carries no gateway pod identity")
	default:
		s.m.Calls.WithLabelValues(resultRejected).Inc()
		return nil, connect.NewError(connect.CodePermissionDenied, "copy_id does not belong to the calling pod")
	}
	m, err := s.mint.Mint(ctx, passportmint.MintRequest{
		Org: req.GetOrgId(), Agent: req.GetAgentId(), Run: req.GetRunId(),
		Audience: req.GetAudience(), Scope: req.GetScope(), ApprovalScope: req.GetApprovalScopeId(), Tool: req.GetTool(),
		Approval: req.GetApprovalId(), ArgsSHA256: req.GetArgsSha256(), Discovery: req.GetDiscovery(),
	})
	switch reason := passportmint.Reason(err); {
	case err == nil:
		s.m.Calls.WithLabelValues(resultOK).Inc()
		return &gwv1.MintResponse{Payload: m.Payload}, nil
	case reason != "":
		code, ok := refusals[reason]
		if !ok {
			return nil, s.internal(fmt.Errorf("a refusal with no code: %s", reason))
		}
		s.m.Calls.WithLabelValues(resultRefused).Inc()
		s.m.Refusals.WithLabelValues(reason).Inc()
		return &gwv1.MintResponse{Refusal: code}, nil
	case errors.Is(err, passportmint.ErrInvalidRequest), errors.Is(err, passportmint.ErrScopeTooLong):
		s.m.Calls.WithLabelValues(resultRejected).Inc()
		return nil, connect.NewError(connect.CodeInvalidArgument, err.Error())
	default:
		return nil, s.internal(err)
	}
}

func (s *Server) internal(err error) error {
	s.m.Calls.WithLabelValues(resultError).Inc()
	// The error holds no payload: the token service builds it only on success.
	s.log.Error("minting a passport payload for a gateway copy failed", "err", err)
	return connect.NewError(connect.CodeInternal, "internal error")
}

// Fixed label values: no copy, org, agent, run or audience in any label (ADR 0023).
const (
	resultOK       = "ok"
	resultRefused  = "refused"
	resultRejected = "rejected"
	resultError    = "error"
)

// Metrics are the server's metrics, all with fixed label sets.
type Metrics struct {
	Calls    *prometheus.CounterVec
	Refusals *prometheus.CounterVec
}

// NewMetrics creates the metrics and registers them with reg (nil: not registered).
func NewMetrics(reg prometheus.Registerer) *Metrics {
	m := &Metrics{
		Calls: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "koinon_api_passport_mint_calls_total",
			Help: "Mint calls of the passport token service by result (ok, refused, rejected, error).",
		}, []string{"result"}),
		Refusals: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "koinon_api_passport_mint_refusals_total",
			Help: "Refused Mint calls by the fixed reason of the refusal.",
		}, []string{"reason"}),
	}
	for _, r := range []string{resultOK, resultRefused, resultRejected, resultError} {
		m.Calls.WithLabelValues(r)
	}
	for r := range refusals {
		m.Refusals.WithLabelValues(r)
	}
	if reg != nil {
		reg.MustRegister(m.Calls, m.Refusals)
	}
	return m
}
