// SPDX-License-Identifier: Apache-2.0

package mcpsignin

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/modelcontextprotocol/go-sdk/oauthex"
	"golang.org/x/oauth2"

	"github.com/stateracloud/koinon/internal/catalog"
	"github.com/stateracloud/koinon/internal/db/store"
	"github.com/stateracloud/koinon/internal/gateway/signinroute"
	"github.com/stateracloud/koinon/internal/gatewaykeys"
	"github.com/stateracloud/koinon/internal/jws"
	"github.com/stateracloud/koinon/internal/secretstore"
)

// GatewayConfig configures the gateway's side of a sign-in.
type GatewayConfig struct {
	// DB is the gateway's own database login (role koinon_gateway). It reads the inputs of the token request of
	// a pending flow, the client of an issuer, and stores only through mcp_sign_in_store and
	// mcp_oauth_client_store_dcr.
	DB *pgxpool.Pool
	// Keys open the client secrets, which are sealed to the gateway key (A6.3).
	Keys *secretstore.RecipientKeyring
	// Recipient is the active gateway key that the tokens, a DCR client secret and a registration access token
	// are sealed to.
	Recipient RecipientSource
	// AssertionKeys holds the current client-assertion key of a private_key_jwt client (#1806). With nil, the
	// requests of such a client fail, and DCR does not ask for private_key_jwt.
	AssertionKeys AssertionKeys
	// Policy and TLS make the client of every OAuth request (NewHTTPClient): the URL policy, no proxy and no
	// redirect.
	Policy catalog.URLPolicy
	TLS    *tls.Config
	Log    *slog.Logger
	// RevokeLimit bounds a revocation when koinon-api's call has no deadline. Zero is
	// signinroute.DefaultRevokeTimeout.
	RevokeLimit time.Duration
}

// Gateway is the gateway's side of a sign-in (ADR 0096 A6.2, A6.3; issue #1799): it redeems the authorization
// code of a pending flow and registers a client by DCR. It is the signinroute.Backend of koinon-gateway. Every
// token, client secret and registration access token that it gets is sealed to the gateway key before it is
// stored, and none goes back to koinon-api, into a log or into an error.
type Gateway struct {
	db        *pgxpool.Pool
	keys      *secretstore.RecipientKeyring
	recipient RecipientSource
	assertion AssertionKeys
	client    *http.Client
	// revokeLimit bounds a revocation whose call has no deadline.
	revokeLimit time.Duration
	disc        Discoverer
	log         *slog.Logger
}

var _ signinroute.Backend = (*Gateway)(nil)

// NewGateway returns the gateway's side of a sign-in.
func NewGateway(cfg GatewayConfig) (*Gateway, error) {
	if cfg.DB == nil || cfg.Keys == nil || cfg.Recipient == nil {
		return nil, errors.New("mcpsignin: the gateway's side of a sign-in needs its database login and its keys")
	}
	if cfg.Log == nil {
		cfg.Log = slog.New(slog.DiscardHandler)
	}
	c := NewHTTPClient(cfg.Policy, cfg.TLS)
	if cfg.RevokeLimit <= 0 {
		cfg.RevokeLimit = signinroute.DefaultRevokeTimeout
	}
	return &Gateway{
		db: cfg.DB, keys: cfg.Keys, recipient: cfg.Recipient, assertion: cfg.AssertionKeys, client: c, disc: Discoverer{client: c},
		log: cfg.Log, revokeLimit: cfg.RevokeLimit,
	}, nil
}

// AccessTokenBinding is the AAD binding of the access token of a sign-in: the org, the table, the row and the
// column (A1.1). An envelope copied into another row, column or org does not open.
func AccessTokenBinding(org, signIn string) secretstore.Binding {
	return secretstore.Binding{OrgID: org, Table: SignInsTable, RowID: signIn, Column: AccessTokenColumn}
}

// RefreshTokenBinding is the AAD binding of the refresh token of a sign-in, as AccessTokenBinding.
func RefreshTokenBinding(org, signIn string) secretstore.Binding {
	return secretstore.Binding{OrgID: org, Table: SignInsTable, RowID: signIn, Column: RefreshTokenColumn}
}

// RegistrationAccessTokenBinding is the AAD binding of the registration access token of a DCR client.
func RegistrationAccessTokenBinding(org, client string) secretstore.Binding {
	return secretstore.Binding{OrgID: org, Table: ClientsTable, RowID: client, Column: RegistrationAccessTokenColumn}
}

// The refusals of the gateway's side, by fixed reason.
var (
	refuseBadRequest  = &signinroute.Refusal{Status: http.StatusBadRequest, Reason: signinroute.ReasonBadRequest}
	refuseFlow        = &signinroute.Refusal{Status: http.StatusGone, Reason: signinroute.ReasonFlowNotFound}
	refuseRevoked     = &signinroute.Refusal{Status: http.StatusConflict, Reason: signinroute.ReasonRevoked}
	refuseAuthServer  = &signinroute.Refusal{Status: http.StatusBadGateway, Reason: signinroute.ReasonAuthServer}
	refuseNoClient    = &signinroute.Refusal{Status: http.StatusConflict, Reason: signinroute.ReasonNoClient}
	refuseNoKey       = &signinroute.Refusal{Status: http.StatusServiceUnavailable, Reason: signinroute.ReasonNoGatewayKey}
	verifierPattern   = regexp.MustCompile(`^[A-Za-z0-9._~-]{43,128}$`)
	maxCode           = 4096
	tokenRequestLimit = 20 * time.Second
	// storeLimit bounds the store of a redeemed sign-in and of a registered client, which run without the
	// deadline of the call (Redeem, Register).
	storeLimit = 30 * time.Second
)

// Redeem exchanges the code of a pending flow (A6.2). The inputs of the token request come from the flow row: the
// issuer, the resource, the redirect URI. The token endpoint comes only from the checked metadata of that issuer.
// The client is the org's client of the issuer, chosen as koinon-api chose it when the sign-in started. The tokens
// are sealed to the gateway key and stored through mcp_sign_in_store, which checks the flow again.
func (g *Gateway) Redeem(ctx context.Context, in signinroute.RedeemRequest) (signinroute.RedeemResponse, error) {
	var org, flowID pgtype.UUID
	if org.Scan(in.OrgID) != nil || !org.Valid || flowID.Scan(in.FlowID) != nil || !flowID.Valid || in.Code == "" || len(in.Code) > maxCode || hasControl(in.Code) ||
		!verifierPattern.MatchString(in.CodeVerifier) {
		return signinroute.RedeemResponse{}, refuseBadRequest
	}
	q := store.New(g.db)
	flow, err := q.GetMCPSignInFlowForGateway(ctx, store.GetMCPSignInFlowForGatewayParams{OrgID: org, ID: flowID})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return signinroute.RedeemResponse{}, refuseFlow
	case err != nil:
		return signinroute.RedeemResponse{}, fmt.Errorf("mcpsignin: read the pending flow: %w", err)
	case !flow.ExpiresAt.Valid || !flow.ExpiresAt.Time.After(time.Now()):
		return signinroute.RedeemResponse{}, refuseFlow
	}
	log := g.log.With("org", flow.OrgID.String(), "flow", flow.ID.String())
	meta, err := g.disc.AuthServerMetadata(ctx, flow.Issuer)
	if err != nil {
		log.Warn("mcp sign-in: the metadata of the authorization server cannot be used", "reason", err.Error())
		return signinroute.RedeemResponse{}, refuseAuthServer
	}
	cl, err := g.chooseClient(ctx, q, flow.OrgID, meta, cimdClientIDForRedirect(flow.RedirectUri))
	if err != nil {
		log.Warn("mcp sign-in: no client for the authorization server", "reason", err.Error())
		return signinroute.RedeemResponse{}, refuseNoClient
	}
	// From the token request on, the work does not depend on the call of koinon-api: the AS spends the code when
	// it answers, so the gateway stores the tokens, or revokes them, also when koinon-api stopped waiting. When
	// koinon-api gets no answer, it deletes the flow: a store after that finds no flow, and the tokens are revoked.
	// A store before that left its audit event, which koinon-api writes. Each step has its own time limit.
	ctx = context.WithoutCancel(ctx)
	tok, err := g.exchange(ctx, meta, cl, flow.RedirectUri, flow.Resource, in.Code, in.CodeVerifier)
	if err != nil {
		log.Warn("mcp sign-in: the token request failed", "reason", err.Error())
		if localAssertionError(err) {
			// No request went out: the cause is the client or the key of Koinon, not the AS.
			return signinroute.RedeemResponse{}, refuseNoClient
		}
		if ce, ok := errors.AsType[*clientRefusedError](err); ok && ce.key != "" {
			// The AS refused the client assertion of an RSA key, which an admin uploads by hand: the answer names the
			// key that signed it, so that the admin uploads that key (#1964).
			log.Warn("mcp sign-in: the authorization server refused the client assertion of an RSA key", "x5t_s256", ce.key)
			return signinroute.RedeemResponse{}, &signinroute.Refusal{
				Status: http.StatusBadGateway, Reason: signinroute.ReasonClientKeyRefused, Key: ce.key,
			}
		}
		return signinroute.RedeemResponse{}, refuseAuthServer
	}
	sctx, cancel := context.WithTimeout(ctx, storeLimit)
	id, err := g.store(sctx, q, flow, cl.ClientID, tok)
	cancel()
	if err != nil {
		// The tokens are not stored, so they are revoked at the AS (A1.4).
		g.revoke(ctx, meta, cl, tok)
		var ref *signinroute.Refusal
		if errors.As(err, &ref) {
			log.Warn("mcp sign-in: the sign-in was not stored", "reason", ref.Reason)
			return signinroute.RedeemResponse{}, ref
		}
		return signinroute.RedeemResponse{}, err
	}
	log.Info("mcp sign-in: stored", "sign_in", id)
	return signinroute.RedeemResponse{SignInID: id}, nil
}

// gatewayClient is the org's client of an issuer, with the client secret opened, or with the client-assertion keys
// of a private_key_jwt client.
type gatewayClient struct {
	ClientChoice
	secret string
	keys   AssertionKeys
	// audience is the audience mode of the client assertions (AudienceIssuer or AudienceTokenEndpoint).
	audience string
	// keyType is the key type of the client assertions (AssertionKeyEC or AssertionKeyRSA).
	keyType string
}

// AssertionKeys holds the current client-assertion key of each algorithm: in koinon-gateway, one
// *passportkeys.AssertionKeeper for each of ES256, PS256 and RS256 (ADR 0096, amendments for #1806 and #1931).
type AssertionKeys interface {
	// Signer is the current key of the algorithm alg, or nil.
	Signer(alg string) jws.AssertionSigner
}

// authenticate adds the client authentication of cl to the form of a request to an endpoint of the authorization
// server meta (A6.5): the client ID for none, the client ID and the secret for client_secret_post, and the client
// ID with a new client assertion for private_key_jwt (RFC 7523 section 2.2; ClientAssertionFor). It returns true
// for client_secret_basic: the caller then sends the secret in the Authorization header (basicAuth).
func (cl gatewayClient) authenticate(form url.Values, meta *oauthex.AuthServerMeta) (bool, error) {
	switch cl.AuthMethod {
	case AuthClientSecretBasic:
		return true, nil
	case AuthClientSecretPost:
		form.Set("client_id", cl.ClientID)
		form.Set("client_secret", cl.secret)
	case AuthPrivateKeyJWT:
		a, err := ClientAssertionFor(cl.keys, cl.keyType, cl.ClientID, cl.audience, meta, time.Now())
		if err != nil {
			return false, err
		}
		form.Set("client_id", cl.ClientID)
		form.Set("client_assertion_type", ClientAssertionType)
		form.Set("client_assertion", a)
	default:
		form.Set("client_id", cl.ClientID)
	}
	return false, nil
}

// clientRefusedError is a token endpoint that answered invalid_client (RFC 6749 section 5.2): it did not take the
// client authentication. key is the x5t#S256 of the RSA key that signed the client assertion of the request, or "".
type clientRefusedError struct {
	status int
	key    string
}

func (e *clientRefusedError) Error() string {
	return fmt.Sprintf("the token endpoint refused the client authentication (invalid_client, %d)", e.status)
}

// assertionX5t is the x5t#S256 in the header of the client assertion jwt, which only an RSA key sets, or "". It
// reads the assertion that was sent, so it names the key that signed it, also when a rotation came after.
func assertionX5t(jwt string) string {
	head, _, ok := strings.Cut(jwt, ".")
	if !ok {
		return ""
	}
	raw, err := base64.RawURLEncoding.DecodeString(head)
	if err != nil {
		return ""
	}
	var h struct {
		X5t string `json:"x5t#S256"`
	}
	if json.Unmarshal(raw, &h) != nil || !x5tPattern.MatchString(h.X5t) {
		return ""
	}
	return h.X5t
}

// localAssertionError says err is a client assertion that Koinon did not make, so no request was sent: no current
// key, a token endpoint audience on another origin, or a server without an algorithm of the key.
func localAssertionError(err error) bool {
	return errors.Is(err, ErrNoAssertionKey) || errors.Is(err, ErrAudienceOrigin) || errors.Is(err, ErrAssertionAlg)
}

// basicAuth sets the client_secret_basic header of cl (RFC 6749 section 2.3.1: each part form-encoded).
func (cl gatewayClient) basicAuth(req *http.Request) {
	req.SetBasicAuth(url.QueryEscape(cl.ClientID), url.QueryEscape(cl.secret))
}

// chooseClient chooses the client of a token request as koinon-api chose it at the start (ChooseClient), and opens a
// client secret. cimdClientID is the install's CIMD client ID, or "".
func (g *Gateway) chooseClient(ctx context.Context, q *store.Queries, org pgtype.UUID, meta *oauthex.AuthServerMeta, cimdClientID string) (gatewayClient, error) {
	row, err := q.GetMCPOAuthClientForGateway(ctx, store.GetMCPOAuthClientForGatewayParams{OrgID: org, Issuer: meta.Issuer})
	var stored *Client
	switch {
	case errors.Is(err, pgx.ErrNoRows):
	case err != nil:
		return gatewayClient{}, err
	default:
		stored = &Client{
			ID: row.ID.String(), Issuer: row.Issuer, Source: row.Source, ClientID: row.ClientID, AuthMethod: row.TokenEndpointAuthMethod,
			AssertionAudience: row.AssertionAudience, AssertionKey: row.AssertionKey,
		}
	}
	choice, err := ChooseClient(meta, stored, cimdClientID)
	if err != nil {
		return gatewayClient{}, err
	}
	if choice.Kind == ClientRegister {
		return gatewayClient{}, ErrNoClientIdentity
	}
	out := gatewayClient{ClientChoice: choice, keys: g.assertion}
	if choice.Kind == ClientStored {
		out.audience, out.keyType = stored.AssertionAudience, stored.AssertionKey
	}
	if choice.Kind == ClientStored && stored.HasSecret() {
		plain, err := g.open(ClientSecretBinding(org.String(), stored.ID), row.ClientSecret)
		if err != nil {
			return gatewayClient{}, err
		}
		out.secret = string(plain)
	}
	return out, nil
}

// cimdClientIDForRedirect is the CIMD client ID of the install whose callback is redirectURI: the document under
// the same origin (CIMD). It is "" when the redirect URI is not the https callback of an install.
func cimdClientIDForRedirect(redirectURI string) string {
	u, err := url.Parse(redirectURI)
	if err != nil || u.Path != CallbackPath || u.RawQuery != "" {
		return ""
	}
	return CIMDClientID(u.Scheme + "://" + u.Host)
}

// open opens an envelope v2 of a client.
func (g *Gateway) open(b secretstore.Binding, raw []byte) ([]byte, error) {
	if len(raw) == 0 {
		return nil, errors.New("the client has no secret")
	}
	var env secretstore.EnvelopeV2
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, errors.New("the client secret is not an envelope v2")
	}
	plain, err := g.keys.Open(b, env)
	if err != nil {
		return nil, errors.New("the client secret does not open with the gateway keys")
	}
	return plain, nil
}

// token is what the token endpoint gave.
type token struct {
	access, refresh string
	expiry          time.Time
	scopes          []string
}

// exchange sends the token request (RFC 6749 section 4.1.3) with the PKCE verifier (RFC 7636) and the resource
// (RFC 8707). An error never quotes the answer of the AS: the error of x/oauth2 can hold its body.
func (g *Gateway) exchange(ctx context.Context, meta *oauthex.AuthServerMeta, cl gatewayClient, redirectURI, resource, code, verifier string) (token, error) {
	auth := url.Values{}
	basic, err := cl.authenticate(auth, meta)
	if err != nil {
		return token{}, fmt.Errorf("the client authentication cannot be made: %w", err)
	}
	cfg := oauth2.Config{ClientID: cl.ClientID, RedirectURL: redirectURI, Endpoint: oauth2.Endpoint{TokenURL: meta.TokenEndpoint, AuthStyle: oauth2.AuthStyleInParams}}
	if basic {
		cfg.ClientSecret, cfg.Endpoint.AuthStyle = cl.secret, oauth2.AuthStyleInHeader
	}
	opts := []oauth2.AuthCodeOption{oauth2.VerifierOption(verifier), oauth2.SetAuthURLParam("resource", resource)}
	for k := range auth {
		// x/oauth2 sets client_id itself.
		if k != "client_id" {
			opts = append(opts, oauth2.SetAuthURLParam(k, auth.Get(k)))
		}
	}
	ctx, cancel := context.WithTimeout(ctx, tokenRequestLimit)
	defer cancel()
	ctx = context.WithValue(ctx, oauth2.HTTPClient, g.client)
	t, err := cfg.Exchange(ctx, code, opts...)
	if err != nil {
		var re *oauth2.RetrieveError
		if errors.As(err, &re) && re.Response != nil {
			if re.ErrorCode == "invalid_client" {
				return token{}, &clientRefusedError{status: re.Response.StatusCode, key: assertionX5t(auth.Get("client_assertion"))}
			}
			return token{}, fmt.Errorf("the token endpoint answered %d", re.Response.StatusCode)
		}
		return token{}, errors.New("the token endpoint could not be reached or its answer could not be read")
	}
	// token_type is required (RFC 6749 section 5.1). t.Type() would give "Bearer" for a missing one.
	if t.AccessToken == "" || !strings.EqualFold(t.TokenType, "bearer") {
		return token{}, errors.New("the token endpoint gave no bearer access token")
	}
	out := token{access: t.AccessToken, refresh: t.RefreshToken, expiry: t.Expiry}
	if s, ok := t.Extra("scope").(string); ok {
		out.scopes = strings.Fields(s)
	}
	return out, nil
}

// store seals the tokens to the gateway key for the row they go to and stores them with mcp_sign_in_store, with the
// client ID of the token request: a refresh authenticates as that client (RFC 6749 section 6). The row
// is the server's sign-in, or a new one. When a sign-in to the same server stored a row in between, the function
// refuses (40001), and store seals again for that row once.
func (g *Gateway) store(ctx context.Context, q *store.Queries, flow store.GetMCPSignInFlowForGatewayRow, clientID string, tok token) (string, error) {
	pub, err := g.recipient.Current()
	if errors.Is(err, gatewaykeys.ErrNoActiveKey) {
		return "", refuseNoKey
	} else if err != nil {
		return "", fmt.Errorf("mcpsignin: gateway recipient key: %w", err)
	}
	for attempt := 0; ; attempt++ {
		id, err := q.GetMCPSignInIDOfServer(ctx, store.GetMCPSignInIDOfServerParams{OrgID: flow.OrgID, McpServerID: flow.McpServerID})
		if errors.Is(err, pgx.ErrNoRows) {
			u, uerr := uuid.NewV7()
			if uerr != nil {
				return "", uerr
			}
			id, err = pgtype.UUID{Bytes: u, Valid: true}, nil
		}
		if err != nil {
			return "", fmt.Errorf("mcpsignin: read the sign-in of the server: %w", err)
		}
		access, err := sealJSON(pub, AccessTokenBinding(flow.OrgID.String(), id.String()), tok.access)
		if err != nil {
			return "", err
		}
		var refresh []byte
		if tok.refresh != "" {
			if refresh, err = sealJSON(pub, RefreshTokenBinding(flow.OrgID.String(), id.String()), tok.refresh); err != nil {
				return "", err
			}
		}
		var expires pgtype.Timestamptz
		if !tok.expiry.IsZero() {
			expires = pgtype.Timestamptz{Time: tok.expiry, Valid: true}
		}
		got, err := q.StoreMCPSignIn(ctx, store.StoreMCPSignInParams{
			ID: id, FlowID: flow.ID, OrgID: flow.OrgID, McpServerID: flow.McpServerID, Issuer: flow.Issuer, Resource: flow.Resource,
			AccessToken: access, RefreshToken: refresh, ExpiresAt: expires, Scopes: tok.scopes, ClientID: clientID,
		})
		var pg *pgconn.PgError
		switch {
		case err == nil:
			return got.String(), nil
		case errors.As(err, &pg) && pg.Code == "40001" && attempt == 0:
			continue
		case errors.As(err, &pg) && pg.Code == "P0002":
			return "", refuseFlow
		case errors.As(err, &pg) && pg.Code == "55000":
			return "", refuseRevoked
		case errors.As(err, &pg) && pg.Code == "22023":
			// koinon-api changed the flow after the gateway read it.
			return "", refuseFlow
		}
		return "", fmt.Errorf("mcpsignin: store the sign-in: %w", err)
	}
}

// sealJSON seals a value to the gateway key and returns the envelope as JSON.
func sealJSON(pub secretstore.RecipientPublicKey, b secretstore.Binding, value string) ([]byte, error) {
	env, err := secretstore.SealV2(pub, b, []byte(value))
	if err != nil {
		return nil, fmt.Errorf("mcpsignin: seal to the gateway recipient key: %w", err)
	}
	return json.Marshal(env)
}

// revoke revokes tokens that were not stored at the AS (RFC 7009), the refresh token first: a revoked refresh
// token can end the grant. It is best effort: a failure is logged by class and nothing else happens.
func (g *Gateway) revoke(ctx context.Context, meta *oauthex.AuthServerMeta, cl gatewayClient, tok token) {
	revokeTokens(ctx, g.client, g.log, meta, cl, tok)
}

// revokeTokens is the RFC 7009 request of revoke, with the OAuth client of client and the log of log. It is best
// effort for tokens that were not stored: a failure is logged by class and nothing else happens.
func revokeTokens(ctx context.Context, client *http.Client, log *slog.Logger, meta *oauthex.AuthServerMeta, cl gatewayClient, tok token) {
	switch revokeAt(ctx, client, meta, cl, tok) {
	case signinroute.RevokeNoEndpoint:
		log.Warn("mcp sign-in: tokens that were not stored cannot be revoked: the authorization server has no revocation endpoint")
	case signinroute.RevokeUnreachable:
		log.Warn("mcp sign-in: the revocation of tokens that were not stored did not reach the authorization server")
	case signinroute.RevokeErrorResponse:
		log.Warn("mcp sign-in: the authorization server refused the revocation of tokens that were not stored")
	}
}

// revokeAt sends an RFC 7009 request for the refresh token and then for the access token of tok (a revoked refresh
// token can end the grant), with token_type_hint, and gives the result class of signinroute: RevokeConfirmed when
// the AS answered 200 to each request, else the class of the first failure. It sends both requests also after a
// failure: Koinon does not try again. No result quotes the answer.
func revokeAt(ctx context.Context, client *http.Client, meta *oauthex.AuthServerMeta, cl gatewayClient, tok token) string {
	if meta.RevocationEndpoint == "" {
		return signinroute.RevokeNoEndpoint
	}
	result := signinroute.RevokeConfirmed
	fail := func(class string) {
		if result == signinroute.RevokeConfirmed {
			result = class
		}
	}
	for _, t := range []struct{ value, hint string }{{tok.refresh, "refresh_token"}, {tok.access, "access_token"}} {
		if t.value == "" {
			continue
		}
		form := url.Values{"token": {t.value}, "token_type_hint": {t.hint}}
		// A new assertion for each request: an AS may refuse a jti that it has seen (RFC 7523 section 3).
		basic, err := cl.authenticate(form, meta)
		if err != nil {
			fail(signinroute.RevokeUnreachable)
			continue
		}
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), tokenRequestLimit)
		// The endpoint is from the checked metadata of the issuer, and the client dials through the URL policy.
		req, err := http.NewRequestWithContext(rctx, http.MethodPost, meta.RevocationEndpoint, strings.NewReader(form.Encode())) //nolint:gosec // G704: see above
		if err != nil {
			cancel()
			fail(signinroute.RevokeUnreachable)
			continue
		}
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if basic {
			cl.basicAuth(req)
		}
		resp, err := client.Do(req) //nolint:gosec // G704: see above
		if err != nil {
			cancel()
			fail(signinroute.RevokeUnreachable)
			continue
		}
		_, _ = io.CopyN(io.Discard, resp.Body, 1<<16)
		_ = resp.Body.Close()
		cancel()
		if resp.StatusCode != http.StatusOK {
			fail(signinroute.RevokeErrorResponse)
		}
	}
	return result
}

// Register gives the org's client at the issuer, and registers one by DCR when the org has none (RFC 7591, A6.3).
// The client secret and the registration access token that the AS returns are sealed to the gateway key and
// stored in mcp_oauth_clients with source dcr, through mcp_oauth_client_store_dcr; the answer holds neither.
func (g *Gateway) Register(ctx context.Context, in signinroute.RegisterRequest) (signinroute.RegisterResponse, error) {
	var org, flowID pgtype.UUID
	if org.Scan(in.OrgID) != nil || !org.Valid || flowID.Scan(in.FlowID) != nil || !flowID.Valid {
		return signinroute.RegisterResponse{}, refuseBadRequest
	}
	q := store.New(g.db)
	// The issuer and the redirect URI come from the flow row of the org, as for a redemption.
	flow, err := q.GetMCPSignInFlowForGateway(ctx, store.GetMCPSignInFlowForGatewayParams{OrgID: org, ID: flowID})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return signinroute.RegisterResponse{}, refuseFlow
	case err != nil:
		return signinroute.RegisterResponse{}, fmt.Errorf("mcpsignin: read the pending flow: %w", err)
	case !flow.ExpiresAt.Valid || !flow.ExpiresAt.Time.After(time.Now()):
		return signinroute.RegisterResponse{}, refuseFlow
	case !httpsURL(flow.Issuer) || !CallbackURL(flow.RedirectUri):
		return signinroute.RegisterResponse{}, refuseBadRequest
	}
	log := g.log.With("org", in.OrgID, "flow", in.FlowID)
	if out, ok, err := g.storedClient(ctx, q, org, flow.Issuer); err != nil || ok {
		return out, err
	}
	meta, err := g.disc.AuthServerMetadata(ctx, flow.Issuer)
	if err != nil {
		log.Warn("mcp sign-in: the metadata of the authorization server cannot be used", "reason", err.Error())
		return signinroute.RegisterResponse{}, refuseAuthServer
	}
	if meta.RegistrationEndpoint == "" {
		return signinroute.RegisterResponse{}, refuseNoClient
	}
	jwksURI := ""
	if g.assertion != nil {
		jwksURI = clientJWKSURLForRedirect(flow.RedirectUri)
	}
	method := dcrMethod(meta, jwksURI)
	if method == "" {
		return signinroute.RegisterResponse{}, refuseNoClient
	}
	// From the registration request on, the work does not depend on the call of koinon-api: the AS made a client,
	// so the gateway stores it also when koinon-api stopped waiting, as long as the flow of the start exists. When
	// koinon-api gets no answer, it deletes that flow: a store after that finds no flow. A store before that left
	// its audit event, which koinon-api writes.
	ctx = context.WithoutCancel(ctx)
	reg, err := g.registerAt(ctx, meta.RegistrationEndpoint, flow.RedirectUri, method, jwksURI)
	if err != nil {
		log.Warn("mcp sign-in: the registration failed", "reason", err.Error())
		return signinroute.RegisterResponse{}, refuseAuthServer
	}
	pub, err := g.recipient.Current()
	if errors.Is(err, gatewaykeys.ErrNoActiveKey) {
		return signinroute.RegisterResponse{}, refuseNoKey
	} else if err != nil {
		return signinroute.RegisterResponse{}, fmt.Errorf("mcpsignin: gateway recipient key: %w", err)
	}
	u, err := uuid.NewV7()
	if err != nil {
		return signinroute.RegisterResponse{}, err
	}
	id := pgtype.UUID{Bytes: u, Valid: true}
	p := store.StoreDCRMCPOAuthClientParams{
		FlowID: flowID, OrgID: org, ID: id, Issuer: flow.Issuer, ClientID: reg.ClientID, TokenEndpointAuthMethod: reg.method,
	}
	if reg.ClientSecret != "" {
		if p.ClientSecret, err = sealJSON(pub, ClientSecretBinding(org.String(), id.String()), reg.ClientSecret); err != nil {
			return signinroute.RegisterResponse{}, err
		}
		if reg.ClientSecretExpiresAt > 0 {
			p.ClientSecretExpiresAt = pgtype.Timestamptz{Time: time.Unix(reg.ClientSecretExpiresAt, 0), Valid: true}
		}
	}
	if reg.RegistrationAccessToken != "" {
		if p.RegistrationAccessToken, err = sealJSON(pub, RegistrationAccessTokenBinding(org.String(), id.String()), reg.RegistrationAccessToken); err != nil {
			return signinroute.RegisterResponse{}, err
		}
	}
	if httpsURL(reg.RegistrationClientURI) && len(reg.RegistrationClientURI) <= maxClientField {
		p.RegistrationClientUri = pgtype.Text{String: reg.RegistrationClientURI, Valid: true}
	}
	sctx, cancel := context.WithTimeout(ctx, storeLimit)
	defer cancel()
	if err := q.StoreDCRMCPOAuthClient(sctx, p); err != nil {
		var pg *pgconn.PgError
		switch {
		case errors.As(err, &pg) && pg.Code == "23505" && pg.ConstraintName == ConstraintIssuerClientID:
			// An OAuth client's issuer and client ID belong to one org: this registration is not stored.
			log.Warn("mcp sign-in: a DCR client was not stored: an OAuth client's issuer and client ID belong to one org")
			return signinroute.RegisterResponse{}, fmt.Errorf("mcpsignin: store the DCR client: %w", ErrClientOfAnotherOrg)
		case errors.As(err, &pg) && pg.Code == "23505":
			// Another registration of the org at the issuer won; its client is the org's.
			out, _, err := g.storedClient(sctx, q, org, flow.Issuer)
			return out, err
		case errors.As(err, &pg) && (pg.Code == "P0002" || pg.Code == "22023"):
			// The start ended (koinon-api gave up and deleted its flow): the client at the AS stays unused.
			log.Warn("mcp sign-in: a DCR client was not stored: the flow of the start is gone")
			return signinroute.RegisterResponse{}, refuseFlow
		}
		return signinroute.RegisterResponse{}, fmt.Errorf("mcpsignin: store the DCR client: %w", err)
	}
	log.Info("mcp sign-in: registered a client by DCR", "client", id.String())
	return signinroute.RegisterResponse{ClientRowID: id.String(), ClientID: reg.ClientID, AuthMethod: reg.method, Created: true}, nil
}

// dcrMethod is the client authentication that a DCR registration asks for (ADR 0096, amendment of 2026-12-14 for
// #1806, item 5): none when the AS accepts it; else private_key_jwt when the AS accepts it with AssertionAlg and the
// install has a jwks_uri; else client_secret_basic; else client_secret_post. A key-based method comes before a
// shared secret, so no secret is stored. It is "" when the AS accepts none of them.
func dcrMethod(meta *oauthex.AuthServerMeta, jwksURI string) string {
	switch {
	case accepts(meta, AuthNone):
		return AuthNone
	case jwksURI != "" && acceptsAssertion(meta):
		return AuthPrivateKeyJWT
	case accepts(meta, AuthClientSecretBasic):
		return AuthClientSecretBasic
	case accepts(meta, AuthClientSecretPost):
		return AuthClientSecretPost
	}
	return ""
}

// clientJWKSURLForRedirect is the jwks_uri of the install whose callback is redirectURI (ClientJWKSURL), or "" when
// the redirect URI is not the https callback of an install.
func clientJWKSURLForRedirect(redirectURI string) string {
	u, err := url.Parse(redirectURI)
	if err != nil || u.Path != CallbackPath || u.RawQuery != "" {
		return ""
	}
	return ClientJWKSURL(u.Scheme + "://" + u.Host)
}

// storedClient is the org's client of the issuer, when it has one.
func (g *Gateway) storedClient(ctx context.Context, q *store.Queries, org pgtype.UUID, issuer string) (signinroute.RegisterResponse, bool, error) {
	row, err := q.GetMCPOAuthClientForGateway(ctx, store.GetMCPOAuthClientForGatewayParams{OrgID: org, Issuer: issuer})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return signinroute.RegisterResponse{}, false, nil
	case err != nil:
		return signinroute.RegisterResponse{}, false, fmt.Errorf("mcpsignin: read the client of the issuer: %w", err)
	}
	return signinroute.RegisterResponse{ClientRowID: row.ID.String(), ClientID: row.ClientID, AuthMethod: row.TokenEndpointAuthMethod}, true, nil
}

// registration is the answer of a DCR endpoint (RFC 7591 section 3.2.1, RFC 7592 section 3).
type registration struct {
	ClientID                string `json:"client_id"`
	ClientSecret            string `json:"client_secret"`
	ClientSecretExpiresAt   int64  `json:"client_secret_expires_at"`
	RegistrationAccessToken string `json:"registration_access_token"`
	RegistrationClientURI   string `json:"registration_client_uri"`
	TokenEndpointAuthMethod string `json:"token_endpoint_auth_method"`
	TokenEndpointAuthAlg    string `json:"token_endpoint_auth_signing_alg"`
	method                  string
}

// maxRegistration is the most of a DCR answer that the gateway reads.
const maxRegistration = 64 << 10

// registerAt sends the registration request. Koinon sends it itself, not with oauthex.RegisterClient: that
// function drops the registration access token and the configuration URI of RFC 7592, and quotes the answer, with
// the client secret in it, in its errors. No error here quotes the answer.
func (g *Gateway) registerAt(ctx context.Context, endpoint, redirectURI, method, jwksURI string) (registration, error) {
	meta := map[string]any{
		"redirect_uris": []string{redirectURI}, "client_name": ClientName, "token_endpoint_auth_method": method,
		"grant_types": []string{"authorization_code", "refresh_token"}, "response_types": []string{"code"},
	}
	if method == AuthPrivateKeyJWT {
		// RFC 7591 section 2: the keys by reference, and the algorithm of the assertions.
		meta["jwks_uri"], meta["token_endpoint_auth_signing_alg"] = jwksURI, AssertionAlg
	}
	body, _ := json.Marshal(meta)
	ctx, cancel := context.WithTimeout(ctx, tokenRequestLimit)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return registration{}, errors.New("the registration request could not be made")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	resp, err := g.client.Do(req)
	if err != nil {
		return registration{}, errors.New("the registration endpoint could not be reached")
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		return registration{}, fmt.Errorf("the registration endpoint answered %d", resp.StatusCode)
	}
	if mt, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type")); err != nil || mt != "application/json" {
		return registration{}, errors.New("the registration answer is not application/json")
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxRegistration+1))
	if err != nil || len(raw) > maxRegistration {
		return registration{}, errors.New("the registration answer could not be read")
	}
	var r registration
	if err := json.Unmarshal(raw, &r); err != nil {
		return registration{}, errors.New("the registration answer is not a client registration")
	}
	clear(raw)
	switch {
	case r.ClientID == "" || len(r.ClientID) > maxClientField || hasControl(r.ClientID):
		return registration{}, errors.New("the registration answer has no usable client_id")
	case len(r.ClientSecret) > maxClientField || hasControl(r.ClientSecret):
		return registration{}, errors.New("the registration answer has an unusable client_secret")
	}
	// The AS may change the method (RFC 7591 section 3.2.1). Koinon keeps a method of A6.5 that the AS returns, and
	// the method it asked for when the AS returns none. It refuses another method, private_key_jwt when it did not
	// send its keys, and an answer whose secret does not fit its method: it does not change the method of a client
	// by itself.
	r.method = r.TokenEndpointAuthMethod
	if r.method == "" {
		r.method = method
	}
	switch {
	case !slices.Contains([]string{AuthNone, AuthClientSecretBasic, AuthClientSecretPost, AuthPrivateKeyJWT}, r.method):
		return registration{}, errors.New("the registration answer has a client authentication method that Koinon does not use")
	case r.method == AuthPrivateKeyJWT && method != AuthPrivateKeyJWT:
		return registration{}, errors.New("the registration answer has private_key_jwt, which Koinon did not ask for")
	case r.method == AuthPrivateKeyJWT && r.TokenEndpointAuthAlg != "" && r.TokenEndpointAuthAlg != AssertionAlg:
		return registration{}, errors.New("the registration answer has a signing algorithm other than ES256, which Koinon does not sign with")
	case r.ClientSecret == "" && secretMethod(r.method):
		return registration{}, errors.New("the registration answer has no client_secret for a client of a secret method")
	case r.ClientSecret != "" && !secretMethod(r.method):
		return registration{}, errors.New("the registration answer has a client_secret for a client of no secret method")
	}
	return r, nil
}

// CallbackURL says s can be the redirect URI of a sign-in: an https URL, or an http URL on localhost (A5.4; the
// MCP specification, "All redirect URIs MUST be either localhost or use HTTPS").
func CallbackURL(s string) bool {
	u, err := url.Parse(s)
	if err != nil || u.Host == "" || u.User != nil || u.Fragment != "" {
		return false
	}
	switch u.Scheme {
	case "https":
		return true
	case "http":
		h := u.Hostname()
		return h == "localhost" || h == "127.0.0.1" || h == "::1"
	}
	return false
}
