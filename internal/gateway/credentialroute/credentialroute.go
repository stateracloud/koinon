// SPDX-License-Identifier: Apache-2.0

// Package credentialroute is the delivery of sealed credentials to a gateway copy (ADR 0132 decision 6, slice
// 1d of #1610): the GatewayCredentialService of koinon-api and its client in koinon-gateway. The State names a
// credential by (org ID, ID, hash). The copy asks here for the sealed envelope, checks its hash, opens it and
// only then acknowledges the revision that names it.
//
// The service mounts on the internal listener of the State stream and takes the projected token of a gateway
// pod (internal/gateway/podauth, issue 1623). Each call binds its copy_id to the pod of the token
// (podauth.BindCopy), as StreamState, AckRevision and Report do.
//
// An envelope is ciphertext that only the gateway key opens, but koinon-api still gives it only to a copy that
// may have it. The server checks three things for each credential: a stored State revision names it (the table
// gateway_state_revision_envelopes), or named it until less than staterev.EnvelopeGrace ago; the calling copy
// serves the half that the kind belongs to (the row that its last Report wrote); and the org ID, the ID and the
// hash are well formed. It gives one answer for every refusal (NOT_FOUND), so the call tells a copy nothing
// about what other orgs hold.
//
// The half check is defence in depth, not authorisation: serves_mcp is what the copy itself reported, and all
// gateway pods share one ServiceAccount and one gateway key. What keeps the value safe is that the envelope is
// ciphertext that only the gateway key opens; the half check only keeps a copy from holding envelopes it has
// no use for.
package credentialroute

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	connect "connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"github.com/jackc/pgx/v5"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/stateracloud/koinon/internal/db/store"
	"github.com/stateracloud/koinon/internal/gateway"
	"github.com/stateracloud/koinon/internal/gateway/podauth"
	"github.com/stateracloud/koinon/internal/gateway/staterev"
	gwv1 "github.com/stateracloud/koinon/internal/gen/koinon/gateway/v1alpha1"
	"github.com/stateracloud/koinon/internal/gen/koinon/gateway/v1alpha1/gatewayv1alpha1connect"
)

const (
	// Prefix is the URL path prefix of the service's procedures.
	Prefix = "/koinon.gateway.v1alpha1.GatewayCredentialService/"
	// MaxCopyIDLen is the longest copy id (the State service has the same bound).
	MaxCopyIDLen = 253
	// DefaultTimeout bounds one request of the Client.
	DefaultTimeout = 10 * time.Second
	// maxMessageBytes bounds one message: MaxFetchRefs envelopes of at most staterev.MaxEnvelopeBytes.
	maxMessageBytes = gateway.MaxFetchRefs*(staterev.MaxEnvelopeBytes+1<<10) + 4<<10
	// queryTimeout bounds the reads of one call.
	queryTimeout = 5 * time.Second
)

// ServerConfig configures a Server.
type ServerConfig struct {
	// DB reads the envelope tables and the live row of the copy. Required.
	DB store.DBTX
	// Auth checks the gateway pod's token and puts its identity in the request context (podauth.Middleware).
	// Required: the route is never served open.
	Auth    func(http.Handler) http.Handler
	Metrics *Metrics
	Log     *slog.Logger
}

// Server is koinon-api's side of the route.
type Server struct {
	q       *store.Queries
	m       *Metrics
	log     *slog.Logger
	handler http.Handler
}

// NewServer returns a Server.
func NewServer(cfg ServerConfig) (*Server, error) {
	switch {
	case cfg.DB == nil:
		return nil, errors.New("credentialroute: a database is required")
	case cfg.Auth == nil:
		return nil, errors.New("credentialroute: an authentication wrapper is required: the route is never served open")
	}
	log := cfg.Log
	if log == nil {
		log = slog.Default()
	}
	m := cfg.Metrics
	if m == nil {
		m = NewMetrics(nil)
	}
	s := &Server{q: store.New(cfg.DB), m: m, log: log}
	srv := connect.NewServer()
	gatewayv1alpha1connect.RegisterGatewayCredentialServiceHandler(srv, rpcHandler{s})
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

var _ gatewayv1alpha1connect.GatewayCredentialServiceHandler = rpcHandler{}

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

// kindServed says whether a copy may fetch a credential of kind, by the halves it serves. A forge credential belongs
// to the MCP half, with the egress routes. No other kind is stored with the State: a registry login stays in
// registry_connections, where the gateway reads it with its own role (migration 00163). A kind that this build does
// not know is never served.
func kindServed(kind string, servesMCP bool) bool {
	return kind == gateway.KindForge && servesMCP
}

func (h rpcHandler) FetchCredentials(ctx context.Context, req *gwv1.FetchCredentialsRequest) (*gwv1.FetchCredentialsResponse, error) {
	s := h.s
	reject := func(msg string) error {
		s.m.Calls.WithLabelValues(resultRejected).Inc()
		return connect.NewError(connect.CodeInvalidArgument, msg)
	}
	if err := validCopyID(req.GetCopyId()); err != nil {
		return nil, reject(err.Error())
	}
	// The pod identity first: a token for pod A cannot fetch as a copy of pod B (issue 1623).
	switch err := podauth.BindCopy(ctx, req.GetCopyId()); {
	case err == nil:
	case errors.Is(err, podauth.ErrNoIdentity):
		s.m.Calls.WithLabelValues(resultRejected).Inc()
		return nil, connect.NewError(connect.CodeUnauthenticated, "the call carries no gateway pod identity")
	default:
		s.m.Calls.WithLabelValues(resultRejected).Inc()
		return nil, connect.NewError(connect.CodePermissionDenied, "copy_id does not belong to the calling pod")
	}
	refs := req.GetRefs()
	if len(refs) == 0 || len(refs) > gateway.MaxFetchRefs {
		return nil, reject(fmt.Sprintf("refs must hold 1 to %d credentials", gateway.MaxFetchRefs))
	}
	want := make([]gateway.SealedRef, len(refs))
	keys := make([]string, len(refs))
	for i, r := range refs {
		want[i] = gateway.SealedRef{OrgID: r.GetOrgId(), ID: r.GetId(), Hash: r.GetHash()}
		if err := staterev.ValidRef(want[i]); err != nil {
			return nil, reject("a ref is not a well formed credential name")
		}
		keys[i] = staterev.RefKey(want[i])
	}
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	// The halves of the copy, from its last Report. A copy that has not reported yet (a new pod) gets a
	// transient answer: it asks again, and its first Report is 2 s away at most.
	halves, err := s.q.GetGatewayStateCopyHalves(ctx, req.GetCopyId())
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		s.m.Calls.WithLabelValues(resultUnknownCopy).Inc()
		return nil, connect.NewError(connect.CodeFailedPrecondition, "the copy has not reported yet; ask again")
	case err != nil:
		return nil, s.internal(err)
	}
	rows, err := s.q.ListNamedGatewaySealedEnvelopes(ctx, store.ListNamedGatewaySealedEnvelopesParams{
		Refs: keys, GraceSeconds: staterev.EnvelopeGrace,
	})
	if err != nil {
		return nil, s.internal(err)
	}
	byKey := make(map[string]store.ListNamedGatewaySealedEnvelopesRow, len(rows))
	for _, r := range rows {
		byKey[r.OrgID.String()+" "+r.ID+" "+r.Hash] = r
	}
	out := &gwv1.FetchCredentialsResponse{Credentials: make([]*gwv1.FetchedCredential, len(refs))}
	for i, r := range refs {
		fc := &gwv1.FetchedCredential{Ref: r, Status: gwv1.FetchStatus_FETCH_STATUS_NOT_FOUND}
		// One answer for "no such envelope", "no stored revision names it" and "your half does not serve it".
		if row, ok := byKey[keys[i]]; ok && kindServed(row.Kind, halves.ServesMcp) {
			fc.Status, fc.Envelope = gwv1.FetchStatus_FETCH_STATUS_OK, row.Envelope
		}
		s.m.Credentials.WithLabelValues(statusLabel(fc.GetStatus())).Inc()
		out.Credentials[i] = fc
	}
	s.m.Calls.WithLabelValues(resultOK).Inc()
	return out, nil
}

func (s *Server) internal(err error) error {
	s.m.Calls.WithLabelValues(resultError).Inc()
	// The text names no envelope: a read error carries a query and its arguments at most.
	s.log.Error("reading sealed credentials for a gateway copy failed", "err", err)
	return connect.NewError(connect.CodeInternal, "internal error")
}

// Fixed label values: no copy, org or credential ids in any label (ADR 0023).
const (
	resultOK          = "ok"
	resultRejected    = "rejected"
	resultUnknownCopy = "unknown_copy"
	resultError       = "error"
)

func statusLabel(s gwv1.FetchStatus) string {
	if s == gwv1.FetchStatus_FETCH_STATUS_OK {
		return "ok"
	}
	return "not_found"
}

// Metrics are the server's metrics, all with fixed label sets.
type Metrics struct {
	Calls       *prometheus.CounterVec
	Credentials *prometheus.CounterVec
}

// NewMetrics creates the metrics and registers them with reg (nil: not registered).
func NewMetrics(reg prometheus.Registerer) *Metrics {
	m := &Metrics{
		Calls: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "koinon_api_gateway_credential_fetch_calls_total",
			Help: "FetchCredentials calls by result (ok, rejected, unknown_copy, error).",
		}, []string{"result"}),
		Credentials: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "koinon_api_gateway_credential_fetches_total",
			Help: "Credentials asked for in FetchCredentials by status (ok, not_found).",
		}, []string{"status"}),
	}
	for _, r := range []string{resultOK, resultRejected, resultUnknownCopy, resultError} {
		m.Calls.WithLabelValues(r)
	}
	m.Credentials.WithLabelValues("ok")
	m.Credentials.WithLabelValues("not_found")
	if reg != nil {
		reg.MustRegister(m.Calls, m.Credentials)
	}
	return m
}
