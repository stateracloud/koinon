// SPDX-License-Identifier: Apache-2.0

package services

import (
	"context"
	"errors"
	"net/url"

	connect "connectrpc.com/connect/v2"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/stateracloud/koinon/internal/catalog"
	"github.com/stateracloud/koinon/internal/db/store"
	"github.com/stateracloud/koinon/internal/gateway/signinroute"
	mcpserverv1alpha1 "github.com/stateracloud/koinon/internal/gen/koinon/mcpserver/v1alpha1"
	"github.com/stateracloud/koinon/internal/gen/koinon/mcpserver/v1alpha1/mcpserverv1alpha1connect"
	"github.com/stateracloud/koinon/internal/mcpsignin"
	"github.com/stateracloud/koinon/internal/passportkeys"
	"github.com/stateracloud/koinon/internal/probelimit"
)

// The McpOAuthClientService keeps the OAuth clients that an org admin enters for MCP sign-in (#1827; ADR 0096,
// amendment of 2026-12-09, A6.3 and A6.5). Every call needs the admin role. The client secret is write-only:
// mcpsignin.Clients seals it to the active gateway key at entry, and no response carries it.

var _ mcpserverv1alpha1connect.McpOAuthClientServiceHandler = (*Server)(nil)

// SignInDiscoverer reads the authorization server of a remote MCP server: it probes the server for its 401
// challenge first. mcpsignin.Discoverer is one.
type SignInDiscoverer interface {
	DiscoverServer(ctx context.Context, serverURL string) (mcpsignin.Discovery, error)
}

var clientAuthToProto = map[string]mcpserverv1alpha1.ClientAuthMethod{
	mcpsignin.AuthNone:              mcpserverv1alpha1.ClientAuthMethod_CLIENT_AUTH_METHOD_NONE,
	mcpsignin.AuthClientSecretBasic: mcpserverv1alpha1.ClientAuthMethod_CLIENT_AUTH_METHOD_CLIENT_SECRET_BASIC,
	mcpsignin.AuthClientSecretPost:  mcpserverv1alpha1.ClientAuthMethod_CLIENT_AUTH_METHOD_CLIENT_SECRET_POST,
	mcpsignin.AuthPrivateKeyJWT:     mcpserverv1alpha1.ClientAuthMethod_CLIENT_AUTH_METHOD_PRIVATE_KEY_JWT,
}

var clientAuthFromProto = map[mcpserverv1alpha1.ClientAuthMethod]string{
	mcpserverv1alpha1.ClientAuthMethod_CLIENT_AUTH_METHOD_UNSPECIFIED:         "",
	mcpserverv1alpha1.ClientAuthMethod_CLIENT_AUTH_METHOD_NONE:                mcpsignin.AuthNone,
	mcpserverv1alpha1.ClientAuthMethod_CLIENT_AUTH_METHOD_CLIENT_SECRET_BASIC: mcpsignin.AuthClientSecretBasic,
	mcpserverv1alpha1.ClientAuthMethod_CLIENT_AUTH_METHOD_CLIENT_SECRET_POST:  mcpsignin.AuthClientSecretPost,
	mcpserverv1alpha1.ClientAuthMethod_CLIENT_AUTH_METHOD_PRIVATE_KEY_JWT:     mcpsignin.AuthPrivateKeyJWT,
}

var audienceToProto = map[string]mcpserverv1alpha1.AssertionAudience{
	mcpsignin.AudienceIssuer:        mcpserverv1alpha1.AssertionAudience_ASSERTION_AUDIENCE_ISSUER,
	mcpsignin.AudienceTokenEndpoint: mcpserverv1alpha1.AssertionAudience_ASSERTION_AUDIENCE_TOKEN_ENDPOINT,
}

var audienceFromProto = map[mcpserverv1alpha1.AssertionAudience]string{
	mcpserverv1alpha1.AssertionAudience_ASSERTION_AUDIENCE_UNSPECIFIED:    "",
	mcpserverv1alpha1.AssertionAudience_ASSERTION_AUDIENCE_ISSUER:         mcpsignin.AudienceIssuer,
	mcpserverv1alpha1.AssertionAudience_ASSERTION_AUDIENCE_TOKEN_ENDPOINT: mcpsignin.AudienceTokenEndpoint,
}

var keyToProto = map[string]mcpserverv1alpha1.AssertionKey{
	mcpsignin.AssertionKeyEC:  mcpserverv1alpha1.AssertionKey_ASSERTION_KEY_EC,
	mcpsignin.AssertionKeyRSA: mcpserverv1alpha1.AssertionKey_ASSERTION_KEY_RSA,
}

var keyFromProto = map[mcpserverv1alpha1.AssertionKey]string{
	mcpserverv1alpha1.AssertionKey_ASSERTION_KEY_UNSPECIFIED: "",
	mcpserverv1alpha1.AssertionKey_ASSERTION_KEY_EC:          mcpsignin.AssertionKeyEC,
	mcpserverv1alpha1.AssertionKey_ASSERTION_KEY_RSA:         mcpsignin.AssertionKeyRSA,
}

// assertionKey maps the key type of a request. An unknown value is refused; UNSPECIFIED is EC.
func assertionKey(k mcpserverv1alpha1.AssertionKey) (string, error) {
	s, ok := keyFromProto[k]
	if !ok {
		return "", connect.NewError(connect.CodeInvalidArgument, "assertion_key must be EC or RSA")
	}
	return s, nil
}

// RSAKeySource gives the published RSA client-assertion keys in the forms that an admin uploads (#1931).
// passportkeys.Table is one.
type RSAKeySource interface {
	UploadKeys(ctx context.Context) ([]passportkeys.UploadKey, error)
}

func rsaKeyProto(k passportkeys.UploadKey) *mcpserverv1alpha1.RSAKey {
	out := &mcpserverv1alpha1.RSAKey{
		Kid: k.Kid, Alg: k.Alg, State: k.State, PublicKeyPem: k.PublicKeyPEM, CertificatePem: k.CertificatePEM,
		X5TS256: k.X5tS256, NotAfter: timestamppb.New(k.NotAfter), CreatedAt: timestamppb.New(k.CreatedAt),
	}
	if !k.EarliestCurrentAt.IsZero() {
		out.EarliestCurrentAt = timestamppb.New(k.EarliestCurrentAt)
	}
	return out
}

// assertionAudience maps the audience of a request. An unknown value is refused; UNSPECIFIED is the issuer.
func assertionAudience(a mcpserverv1alpha1.AssertionAudience) (string, error) {
	s, ok := audienceFromProto[a]
	if !ok {
		return "", connect.NewError(connect.CodeInvalidArgument, "assertion_audience must be ISSUER or TOKEN_ENDPOINT")
	}
	return s, nil
}

func oauthClientProto(c mcpsignin.Client) *mcpserverv1alpha1.OAuthClient {
	out := &mcpserverv1alpha1.OAuthClient{
		Id: c.ID, Issuer: c.Issuer, Source: c.Source, ClientId: c.ClientID, Auth: clientAuthToProto[c.AuthMethod], SecretSet: c.SecretSet,
		CreatedAt: timestamppb.New(c.CreatedAt), UpdatedAt: timestamppb.New(c.UpdatedAt), AssertionAudience: audienceToProto[c.AssertionAudience],
		AssertionKey: keyToProto[c.AssertionKey],
	}
	if c.SecretLostAt != nil {
		out.SecretLostAt = timestamppb.New(*c.SecretLostAt)
	}
	return out
}

// clientAuth maps the client authentication of a request. An unknown value is refused; UNSPECIFIED is "", which
// the store reads as "from the secret" at entry and refuses on a replace.
func clientAuth(m mcpserverv1alpha1.ClientAuthMethod) (string, error) {
	s, ok := clientAuthFromProto[m]
	if !ok {
		return "", connect.NewError(connect.CodeInvalidArgument, "auth must be NONE, CLIENT_SECRET_BASIC, CLIENT_SECRET_POST or PRIVATE_KEY_JWT")
	}
	return s, nil
}

// oauthClientCaller authorizes an admin call and checks the client store is wired.
func (s *Server) oauthClientCaller(ctx context.Context, orgID string) (caller, error) {
	c, err := authorize(ctx, orgID, store.OrgRoleAdmin)
	if err != nil {
		return caller{}, err
	}
	if s.oauthClients == nil {
		return caller{}, connect.NewError(connect.CodeUnimplemented, "OAuth clients for MCP sign-in are not configured")
	}
	return c, nil
}

// oauthClientError maps the errors of the client store. Their messages are safe to show.
func (s *Server) oauthClientError(err error) error {
	var inv *mcpsignin.InvalidError
	switch {
	case errors.As(err, &inv):
		return connect.NewError(connect.CodeInvalidArgument, inv.Msg)
	case errors.Is(err, mcpsignin.ErrNotFound):
		return connect.NewError(connect.CodeNotFound, "OAuth client not found")
	case errors.Is(err, mcpsignin.ErrClientOfAnotherOrg):
		return connect.NewError(connect.CodeAlreadyExists, err.Error())
	case errors.Is(err, mcpsignin.ErrConflict):
		return connect.NewError(connect.CodeAlreadyExists, "the org already has an OAuth client for this issuer: replace it or delete it")
	case errors.Is(err, catalog.ErrReadOnly):
		return connect.NewError(connect.CodeFailedPrecondition, mcpsignin.ErrRegisteredClient.Error())
	case errors.Is(err, mcpsignin.ErrNoGatewayKey):
		return connect.NewError(connect.CodeUnavailable, err.Error())
	}
	return s.dbError(err, "OAuth client")
}

// ListOAuthClients implements McpOAuthClientService. Admins and owners.
func (s *Server) ListOAuthClients(ctx context.Context, req *mcpserverv1alpha1.ListOAuthClientsRequest) (*mcpserverv1alpha1.ListOAuthClientsResponse, error) {
	c, err := s.oauthClientCaller(ctx, req.GetOrgId())
	if err != nil {
		return nil, err
	}
	list, err := s.oauthClients.List(ctx, c.org)
	if err != nil {
		return nil, s.oauthClientError(err)
	}
	out := make([]*mcpserverv1alpha1.OAuthClient, 0, len(list))
	for _, cl := range list {
		out = append(out, oauthClientProto(cl))
	}
	resp := &mcpserverv1alpha1.ListOAuthClientsResponse{Clients: out, ClientJwksUrl: s.clientJWKSURL}
	if s.rsaKeys != nil {
		keys, err := s.rsaKeys.UploadKeys(ctx)
		if err != nil {
			return nil, s.dbError(err, "RSA client-assertion keys")
		}
		for _, k := range keys {
			resp.RsaKeys = append(resp.RsaKeys, rsaKeyProto(k))
		}
	}
	return resp, nil
}

// CreateOAuthClient implements McpOAuthClientService. Admins and owners.
func (s *Server) CreateOAuthClient(ctx context.Context, req *mcpserverv1alpha1.CreateOAuthClientRequest) (*mcpserverv1alpha1.CreateOAuthClientResponse, error) {
	c, err := s.oauthClientCaller(ctx, req.GetOrgId())
	if err != nil {
		return nil, err
	}
	method, err := clientAuth(req.GetAuth())
	if err != nil {
		return nil, err
	}
	audience, err := assertionAudience(req.GetAssertionAudience())
	if err != nil {
		return nil, err
	}
	key, err := assertionKey(req.GetAssertionKey())
	if err != nil {
		return nil, err
	}
	cl, err := s.oauthClients.Enter(requestCtx(ctx), c.org, c.auditActor(), c.p.UserID, mcpsignin.ClientInput{
		Issuer: req.GetIssuer(), ClientID: req.GetClientId(), AuthMethod: method, ClientSecret: req.GetClientSecret(),
		AssertionAudience: audience, AssertionKey: key,
	})
	if err != nil {
		return nil, s.oauthClientError(err)
	}
	return &mcpserverv1alpha1.CreateOAuthClientResponse{Client: oauthClientProto(cl)}, nil
}

// ReplaceOAuthClient implements McpOAuthClientService. Admins and owners.
func (s *Server) ReplaceOAuthClient(ctx context.Context, req *mcpserverv1alpha1.ReplaceOAuthClientRequest) (*mcpserverv1alpha1.ReplaceOAuthClientResponse, error) {
	c, err := s.oauthClientCaller(ctx, req.GetOrgId())
	if err != nil {
		return nil, err
	}
	method, err := clientAuth(req.GetAuth())
	if err != nil {
		return nil, err
	}
	if method == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, "auth is required: NONE, CLIENT_SECRET_BASIC, CLIENT_SECRET_POST or PRIVATE_KEY_JWT")
	}
	audience, err := assertionAudience(req.GetAssertionAudience())
	if err != nil {
		return nil, err
	}
	key, err := assertionKey(req.GetAssertionKey())
	if err != nil {
		return nil, err
	}
	cl, err := s.oauthClients.Replace(requestCtx(ctx), c.org, c.auditActor(), req.GetId(), mcpsignin.Replacement{
		ClientID: req.GetClientId(), AuthMethod: method, ClientSecret: req.GetClientSecret(), AssertionAudience: audience,
		AssertionKey: key,
	})
	if err != nil {
		return nil, s.oauthClientError(err)
	}
	return &mcpserverv1alpha1.ReplaceOAuthClientResponse{Client: oauthClientProto(cl)}, nil
}

// DeleteOAuthClient implements McpOAuthClientService. Admins and owners.
func (s *Server) DeleteOAuthClient(ctx context.Context, req *mcpserverv1alpha1.DeleteOAuthClientRequest) (*mcpserverv1alpha1.DeleteOAuthClientResponse, error) {
	c, err := s.oauthClientCaller(ctx, req.GetOrgId())
	if err != nil {
		return nil, err
	}
	result, err := s.oauthClients.Delete(requestCtx(ctx), c.org, c.auditActor(), req.GetId())
	if err != nil {
		return nil, s.oauthClientError(err)
	}
	return &mcpserverv1alpha1.DeleteOAuthClientResponse{Deregistration: deregistrationProto(result)}, nil
}

// deregistrationProto maps the result of the delete of a DCR client at its authorization server; "" is a client
// that an admin entered.
func deregistrationProto(result string) mcpserverv1alpha1.ClientDeregistration {
	switch result {
	case "":
		return mcpserverv1alpha1.ClientDeregistration_CLIENT_DEREGISTRATION_UNSPECIFIED
	case signinroute.DeregisterDeleted:
		return mcpserverv1alpha1.ClientDeregistration_CLIENT_DEREGISTRATION_DELETED
	case signinroute.DeregisterNotOffered:
		return mcpserverv1alpha1.ClientDeregistration_CLIENT_DEREGISTRATION_NOT_OFFERED
	}
	return mcpserverv1alpha1.ClientDeregistration_CLIENT_DEREGISTRATION_FAILED
}

// discoveryReasons are the errors of a failed discovery whose text is safe to show (they quote nothing a
// server sent).
var discoveryReasons = []error{
	mcpsignin.ErrNotHTTPS, mcpsignin.ErrNoResourceMetadata, mcpsignin.ErrResourceMismatch, mcpsignin.ErrNoAuthServer,
	mcpsignin.ErrNoAuthServerMetadata, mcpsignin.ErrIssuerMismatch, mcpsignin.ErrNoPKCE, mcpsignin.ErrRedirect,
}

// httpsHost says the URL is an https URL with a host: the only URL that DiscoverServer sends a request to.
func httpsHost(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && u.Scheme == "https" && u.Hostname() != ""
}

// DiscoverOAuthClient implements McpOAuthClientService. Admins and owners. It reaches outward, so a restore
// hold refuses it, and it shares the per-org limit of outward probes (issue #1857).
func (s *Server) DiscoverOAuthClient(ctx context.Context, req *mcpserverv1alpha1.DiscoverOAuthClientRequest) (*mcpserverv1alpha1.DiscoverOAuthClientResponse, error) {
	c, err := s.oauthClientCaller(ctx, req.GetOrgId())
	if err != nil {
		return nil, err
	}
	if s.signInDiscovery == nil {
		return nil, connect.NewError(connect.CodeUnimplemented, "the discovery of MCP sign-in is not configured")
	}
	if err := s.refuseWhileHeld(); err != nil {
		return nil, err
	}
	// A URL that is not https gets the fixed reason here, before the limit: no request goes out for it.
	if !httpsHost(req.GetServerUrl()) {
		return &mcpserverv1alpha1.DiscoverOAuthClientResponse{
			Identity: mcpserverv1alpha1.SignInClientIdentity_SIGN_IN_CLIENT_IDENTITY_UNKNOWN, Reason: mcpsignin.ErrNotHTTPS.Error(),
		}, nil
	}
	// The discovery reaches outward: it shares the per-org limit of outward probes, and the limiter audits it
	// (issue #1857).
	if err := s.probes.Admit(ctx, probelimit.Probe{
		Org: c.org, Actor: c.auditActor(), Call: probelimit.CallDiscoverOAuthClient, URL: req.GetServerUrl(),
	}); err != nil {
		return nil, s.dbError(err, "outward probe")
	}
	d, err := s.signInDiscovery.DiscoverServer(ctx, req.GetServerUrl())
	if err != nil {
		reason := "the authorization server of this server could not be discovered"
		for _, r := range discoveryReasons {
			if errors.Is(err, r) {
				reason = r.Error()
				break
			}
		}
		return &mcpserverv1alpha1.DiscoverOAuthClientResponse{Identity: mcpserverv1alpha1.SignInClientIdentity_SIGN_IN_CLIENT_IDENTITY_UNKNOWN, Reason: reason}, nil
	}
	out := &mcpserverv1alpha1.DiscoverOAuthClientResponse{Issuer: d.Issuer}
	var stored *mcpsignin.Client
	switch cl, err := s.oauthClients.ForIssuer(ctx, c.org, d.Issuer); {
	case err == nil:
		stored = &cl
		out.Client = oauthClientProto(cl)
	case !errors.Is(err, mcpsignin.ErrNotFound):
		return nil, s.oauthClientError(err)
	}
	choice, err := mcpsignin.ChooseClient(d.AuthServer, stored, s.cimdClientID)
	switch {
	case errors.Is(err, mcpsignin.ErrNoClientIdentity):
		out.Identity, out.Reason = mcpserverv1alpha1.SignInClientIdentity_SIGN_IN_CLIENT_IDENTITY_NEEDS_CLIENT, err.Error()
	case err != nil:
		out.Identity, out.Reason = mcpserverv1alpha1.SignInClientIdentity_SIGN_IN_CLIENT_IDENTITY_NO_CLIENT_AUTH, err.Error()
	case choice.Kind == mcpsignin.ClientCIMD:
		out.Identity = mcpserverv1alpha1.SignInClientIdentity_SIGN_IN_CLIENT_IDENTITY_CIMD
	case choice.Kind == mcpsignin.ClientStored && stored != nil && stored.Source == mcpsignin.SourceAdmin:
		out.Identity = mcpserverv1alpha1.SignInClientIdentity_SIGN_IN_CLIENT_IDENTITY_ENTERED
	default:
		out.Identity = mcpserverv1alpha1.SignInClientIdentity_SIGN_IN_CLIENT_IDENTITY_DCR
	}
	return out, nil
}
