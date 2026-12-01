// SPDX-License-Identifier: Apache-2.0

// Package environmentroute is the environment route of Koinon's own gateway (ADR 0129 decision 4, #616).
//
// The gateway runs the MCP tool environment_request (package envtools). It does not decide the request and
// does not write the environment spec: its database login has no right on those tables. Client is the
// tool's Requester in the gateway: it asks koinon-api over Koinon RPC. Server is koinon-api's side: it reads
// the org and the agent again and gives the request to agentenv.Service, which applies the policy of ADR 0129
// decision 5 (the Koinon API decides, never the guest) and parks an ask in the approval flow.
//
// The route shares the internal listener of the State stream and its token, as the approval route does. Any
// failure fails the call closed.
package environmentroute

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
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/stateracloud/koinon/internal/agentenv"
	"github.com/stateracloud/koinon/internal/db/store"
	gwv1 "github.com/stateracloud/koinon/internal/gen/koinon/gateway/v1alpha1"
	"github.com/stateracloud/koinon/internal/gen/koinon/gateway/v1alpha1/gatewayv1alpha1connect"
)

const (
	// Prefix is the URL path prefix of the service's procedures.
	Prefix = "/koinon.gateway.v1alpha1.GatewayEnvironmentService/"
	// DefaultTimeout bounds one request of the Client.
	DefaultTimeout = 15 * time.Second
	maxNameLen     = 256
	maxMessage     = agentenv.MaxToolArgsBytes + 4<<10
)

// ServerConfig configures a Server.
type ServerConfig struct {
	// DB reads the org and agent rows. Required.
	DB store.DBTX
	// Service decides and records the request. Required.
	Service agentenv.Service
	// Auth checks the gateway's token. Required: the route is never served open.
	Auth func(http.Handler) http.Handler
	Log  *slog.Logger
}

// Server is koinon-api's side of the route.
type Server struct {
	q       *store.Queries
	svc     agentenv.Service
	log     *slog.Logger
	handler http.Handler
}

// NewServer returns a Server.
func NewServer(cfg ServerConfig) (*Server, error) {
	switch {
	case cfg.DB == nil:
		return nil, errors.New("environmentroute: a database is required")
	case cfg.Service.Q == nil:
		return nil, errors.New("environmentroute: an environment service is required")
	case cfg.Auth == nil:
		return nil, errors.New("environmentroute: an authentication wrapper is required: the route is never served open")
	}
	log := cfg.Log
	if log == nil {
		log = slog.Default()
	}
	s := &Server{q: store.New(cfg.DB), svc: cfg.Service, log: log}
	srv := connect.NewServer()
	gatewayv1alpha1connect.RegisterGatewayEnvironmentServiceHandler(srv, rpcHandler{s})
	mux := http.NewServeMux()
	connecthttp.Mount(mux, srv, connecthttp.WithReadMaxBytes(maxMessage))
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

var _ gatewayv1alpha1connect.GatewayEnvironmentServiceHandler = rpcHandler{}

// errNotMatched is the one answer for a call that does not match koinon-api's rows. It does not say which
// row: the caller learns nothing about other orgs.
var errNotMatched = connect.NewError(connect.CodePermissionDenied, "the call does not match an active agent")

func (h rpcHandler) RequestEnvironment(ctx context.Context, req *gwv1.RequestEnvironmentRequest) (*gwv1.RequestEnvironmentResponse, error) {
	s := h.s
	slug := req.GetOrg()
	if slug == "" || len(slug) > maxNameLen {
		return nil, connect.NewError(connect.CodeInvalidArgument, "org must be 1 to 256 characters")
	}
	var agentID pgtype.UUID
	if agentID.Scan(req.GetAgentId()) != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, "agent_id must be a UUID")
	}
	parsed, err := agentenv.ParseToolArgs(req.GetArguments())
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err.Error())
	}
	org, err := s.q.GetOrgBySlug(ctx, slug)
	if err != nil {
		return nil, s.lookupErr(err, "org")
	}
	agent, err := s.q.GetAgent(ctx, store.GetAgentParams{OrgID: org.ID, ID: agentID})
	if err != nil {
		return nil, s.lookupErr(err, "agent")
	}
	if agent.Status != store.AgentStatusActive {
		return nil, errNotMatched
	}
	items, err := s.svc.RequestAll(ctx, agent, parsed)
	switch {
	case errors.Is(err, agentenv.ErrNoRun):
		return nil, connect.NewError(connect.CodeFailedPrecondition, err.Error())
	case err != nil:
		s.log.Warn("gateway environment route: recording the request failed", "org", org.Slug, "agent", agent.ID.String(), "kind", string(parsed.Kind), "err", err)
		return nil, connect.NewError(connect.CodeInternal, "the request could not be recorded")
	}
	out := &gwv1.RequestEnvironmentResponse{}
	for _, it := range items {
		x := &gwv1.EnvironmentItem{Subject: it.Subject, Status: string(it.Status), Reason: string(it.Reason), Detail: it.Detail}
		if it.ApprovalID.Valid {
			x.ApprovalId = it.ApprovalID.String()
		}
		out.Items = append(out.Items, x)
	}
	return out, nil
}

func (s *Server) lookupErr(err error, what string) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return errNotMatched
	}
	s.log.Error("gateway environment route: reading a row failed", "what", what, "err", err)
	return connect.NewError(connect.CodeInternal, "internal error")
}

// ClientConfig configures a Client.
type ClientConfig struct {
	// URL is the base URL of koinon-api's internal listener (the State stream's).
	URL string
	// Token returns the gateway's bearer token; it is read on every request.
	Token func() (string, error)
	// HTTP is the base client; nil is a plain one.
	HTTP *http.Client
	// Timeout bounds one request (DefaultTimeout when <= 0).
	Timeout time.Duration
}

// Client is the gateway's side of the route.
type Client struct {
	api     gatewayv1alpha1connect.GatewayEnvironmentServiceClient
	timeout time.Duration
}

// NewClient returns a Client.
func NewClient(cfg ClientConfig) (*Client, error) {
	if cfg.URL == "" {
		return nil, errors.New("environmentroute: the URL of koinon-api is required")
	}
	if cfg.Token == nil {
		return nil, errors.New("environmentroute: a token source is required")
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = DefaultTimeout
	}
	hc := &http.Client{}
	if cfg.HTTP != nil {
		c := *cfg.HTTP
		hc = &c
	}
	// The token goes to koinon-api only: never follow a redirect to another host.
	hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	base := hc.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	hc.Transport = bearer{base: base, token: cfg.Token}
	return &Client{
		api:     gatewayv1alpha1connect.NewGatewayEnvironmentServiceClient(connect.NewClient(connecthttp.NewTransport(hc, cfg.URL, connecthttp.WithSendMaxBytes(maxMessage)))),
		timeout: cfg.Timeout,
	}, nil
}

// Refused is the error of a request that koinon-api refused for a reason the agent can read (no running
// run, a bad argument). Message is fixed text.
type Refused struct{ Message string }

func (e *Refused) Error() string { return e.Message }

// Request asks koinon-api to decide one request of the agent (org slug and agent id as the actor identity
// names them).
func (c *Client) Request(ctx context.Context, org, agentID string, args []byte) ([]agentenv.Item, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	res, err := c.api.RequestEnvironment(ctx, &gwv1.RequestEnvironmentRequest{Org: org, AgentId: agentID, Arguments: args})
	if err != nil {
		var ce *connect.Error
		if errors.As(err, &ce) && (ce.Code() == connect.CodeFailedPrecondition || ce.Code() == connect.CodeInvalidArgument) {
			return nil, &Refused{Message: ce.Message()}
		}
		return nil, fmt.Errorf("environmentroute: koinon-api did not decide the request: %w", err)
	}
	var out []agentenv.Item
	for _, x := range res.GetItems() {
		it := agentenv.Item{Subject: x.GetSubject(), Status: agentenv.Status(x.GetStatus()), Reason: agentenv.Reason(x.GetReason()), Detail: x.GetDetail()}
		if x.GetApprovalId() != "" {
			_ = it.ApprovalID.Scan(x.GetApprovalId())
		}
		out = append(out, it)
	}
	return out, nil
}

type bearer struct {
	base  http.RoundTripper
	token func() (string, error)
}

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	tok, err := b.token()
	if err != nil {
		return nil, err
	}
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+tok)
	return b.base.RoundTrip(r)
}
