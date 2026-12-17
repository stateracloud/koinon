// SPDX-License-Identifier: Apache-2.0

package mcpsignin

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/oauth2"

	"github.com/stateracloud/koinon/internal/audit"
	"github.com/stateracloud/koinon/internal/auth"
	"github.com/stateracloud/koinon/internal/catalog"
	"github.com/stateracloud/koinon/internal/db/store"
	"github.com/stateracloud/koinon/internal/gateway/signinroute"
	"github.com/stateracloud/koinon/internal/restorehold"
	"github.com/stateracloud/koinon/internal/runpark"
	"github.com/stateracloud/koinon/internal/secretstore"
)

// FlowTTL is how long a started sign-in waits for its callback (A6.1). The database sets the same default.
const FlowTTL = 10 * time.Minute

// ResultPage is the page that the callback sends the browser back to, with the result in ResultParam.
const (
	ResultPage  = "/mcp-servers"
	ResultParam = "mcp_sign_in"
	// KeyParam holds, with ResultKeyRefused, the x5t#S256 of the RSA client-assertion key that the authorization
	// server refused (issue #1964). The admin uploads that key.
	KeyParam = "mcp_sign_in_key"
)

// Result is the outcome of a callback. The set is fixed; the page shows a text for each.
type Result string

// The results of a callback.
const (
	ResultSignedIn Result = "signed_in"
	// ResultSignIn: the browser has no Koinon session.
	ResultSignIn Result = "signin"
	// ResultExpired: an unknown, spent or expired state, or a state that another person started.
	ResultExpired Result = "expired"
	// ResultDenied: the person or the authorization server did not authorize.
	ResultDenied Result = "denied"
	// ResultIssuerMismatch: the iss of the callback is not the recorded issuer, or is missing although the AS
	// said that it sends one (RFC 9207 section 2.4).
	ResultIssuerMismatch Result = "issuer_mismatch"
	// ResultRevoked: the sign-in of the server is revoked; it is deleted first.
	ResultRevoked Result = "revoked"
	// ResultRefused: the authorization server refused the code, or Koinon has no usable client there.
	ResultRefused Result = "refused"
	// ResultFailed: Koinon or the gateway failed.
	ResultFailed Result = "failed"
	// ResultKeyRefused: the token endpoint refused the client assertion of an RSA key with invalid_client: the
	// authorization server does not have that key. KeyParam names it (issue #1964).
	ResultKeyRefused Result = "key_refused"
)

// Errors of Start. Each is safe to show.
var (
	// ErrNoGateway: koinon-api has no sign-in call to koinon-gateway (--gateway-signin-url), so no code can be
	// redeemed.
	ErrNoGateway = errors.New("MCP sign-in needs the sign-in listener of koinon-gateway, which this install does not configure")
	// ErrNoKEK: koinon-api has no key-encryption key, so it cannot keep the PKCE verifier of a pending flow.
	ErrNoKEK = errors.New("MCP sign-in needs the key-encryption key of koinon-api, which this install does not configure")
	// ErrCallbackURL: browsers do not reach koinon-api at an https URL or on localhost, so the callback cannot be
	// a redirect URI (A5.4).
	ErrCallbackURL = errors.New("MCP sign-in needs the public URL of Koinon to be https (or localhost): set publicUrl")
	// ErrServerRemoved: the server is removed.
	ErrServerRemoved = errors.New("the MCP server is removed")
	// ErrGatewayRefused: the gateway could not give a client for the authorization server.
	ErrGatewayRefused = errors.New("koinon-gateway could not register a client at the authorization server")
	// ErrClientSecretLost: the admin-entered client of the issuer lost its client secret with a lost gateway key
	// (ADR 0097, amendment of 2026-12-17).
	ErrClientSecretLost = errors.New("the gateway key that sealed the client secret of the OAuth client of this authorization server is lost: " +
		"an org admin enters the client secret again on the OAuth clients page")
	// ErrSignInOff: MCP sign-in is off in this build. An OAuth MCP server is refused when it is added, and a
	// sign-in cannot start, until slice 9 of issue #237 turns both on (FlowConfig.Enabled).
	ErrSignInOff = errors.New("MCP sign-in is not turned on yet")
)

// KEK seals and opens the PKCE verifier of a pending flow under the KEK (A6.1). *secretstore.Keyring is one.
type KEK interface {
	Seal(b secretstore.Binding, plaintext []byte) (secretstore.Envelope, error)
	Open(b secretstore.Binding, env secretstore.Envelope) ([]byte, error)
}

// GatewayCalls are the sign-in calls of koinon-gateway. *signinroute.Client is one.
type GatewayCalls interface {
	Redeem(ctx context.Context, in signinroute.RedeemRequest) (signinroute.RedeemResponse, error)
	Register(ctx context.Context, in signinroute.RegisterRequest) (signinroute.RegisterResponse, error)
	Revoke(ctx context.Context, in signinroute.RevokeRequest) (signinroute.RevokeResponse, error)
	Deregister(ctx context.Context, in signinroute.DeregisterRequest) (signinroute.DeregisterResponse, error)
}

// Authenticator finds the signed-in person of a browser request. *auth.Service is one.
type Authenticator interface {
	AuthenticateRequest(r *http.Request) (*auth.Principal, error)
}

// FlowConfig configures koinon-api's side of a sign-in.
type FlowConfig struct {
	// DB is koinon-api's database login (role koinon_app): it reads no token column.
	DB *pgxpool.Pool
	// KEK seals the PKCE verifier of a pending flow.
	KEK KEK
	// Policy and TLS make the client of discovery (NewHTTPClient).
	Policy catalog.URLPolicy
	TLS    *tls.Config
	// Gateway redeems the code and registers a client. Nil: Start refuses with ErrNoGateway.
	Gateway GatewayCalls
	// RestoreHold is the install's restore-hold guard (issue #462). While it is held, SweepLeftAudits writes
	// nothing. Nil means not held.
	RestoreHold *restorehold.Guard
	// Recipient is the active gateway key. Start refuses with ErrNoGatewayKey when none is active (A1.1): the
	// gateway could not seal the tokens of the sign-in. Nil refuses every start.
	Recipient RecipientSource
	// Enabled turns MCP sign-in on. Off, Start refuses with ErrSignInOff and the callback answers ResultFailed.
	// koinon-api sets it from the setting that also lets an OAuth MCP server be added (apiassembly.Settings.MCPSignIn);
	// slice 9 of issue #237 turns that on.
	Enabled bool
	// PublicURL is the URL that browsers reach Koinon at (publicUrl); the callback is under its origin.
	PublicURL string
	// Auth finds the person of the callback.
	Auth Authenticator
	Log  *slog.Logger
	Now  func() time.Time
}

// Flows is koinon-api's side of a sign-in (ADR 0096 A6.1; issue #1799): it starts the sign-in, keeps the pending
// flow, and checks the callback (state, session, iss) before it hands the code and the verifier to the gateway. It
// never holds a token: the gateway redeems the code and answers with the ID of the sign-in only.
type Flows struct {
	cfg  FlowConfig
	disc Discoverer
}

// NewFlows returns koinon-api's side of a sign-in.
func NewFlows(cfg FlowConfig) *Flows {
	if cfg.Log == nil {
		cfg.Log = slog.New(slog.DiscardHandler)
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &Flows{cfg: cfg, disc: NewDiscoverer(cfg.Policy, cfg.TLS)}
}

// Mount serves the callback on GET CallbackPath. It is outside the session middleware: the callback finds the
// person itself.
func (f *Flows) Mount(mux *http.ServeMux) { mux.HandleFunc("GET "+CallbackPath, f.Callback) }

// redirectURI is the callback of the install, under the origin of the public URL. It must be https or localhost.
func (f *Flows) redirectURI() (string, error) {
	u, err := url.Parse(f.cfg.PublicURL)
	if err != nil || u.Host == "" {
		return "", ErrCallbackURL
	}
	r := u.Scheme + "://" + u.Host + CallbackPath
	if !CallbackURL(r) {
		return "", ErrCallbackURL
	}
	return r, nil
}

// Started is a started sign-in: the URL to send the browser to, and the issuer to name before the redirect ("You
// are signing in at {issuer host}", A7).
type Started struct {
	AuthorizationURL string
	Issuer           string
	IssuerHost       string
}

// Start starts an org sign-in of a person to the MCP server serverID (A2.1). It discovers the authorization server,
// records the pending flow with the PKCE verifier under the KEK, picks the client identity (asking the gateway to
// register one by DCR when that is the only way), and returns the authorization URL after the checks of A7. The
// caller has checked that the person may sign the org in (an org admin). A start that fails keeps no flow.
func (f *Flows) Start(ctx context.Context, org pgtype.UUID, person pgtype.UUID, serverID string) (_ Started, err error) {
	var sid pgtype.UUID
	if sid.Scan(serverID) != nil || !sid.Valid {
		return Started{}, ErrNotFound
	}
	q := store.New(f.cfg.DB)
	srv, err := q.GetMCPServer(ctx, store.GetMCPServerParams{OrgID: org, ID: sid})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return Started{}, ErrNotFound
	case err != nil:
		return Started{}, err
	case srv.RemovedAt.Valid:
		return Started{}, ErrServerRemoved
	}
	// The server is looked up first: a server of another org is not found, whatever this install configures.
	if !f.cfg.Enabled {
		return Started{}, ErrSignInOff
	}
	if f.cfg.Gateway == nil {
		return Started{}, ErrNoGateway
	}
	if f.cfg.KEK == nil {
		return Started{}, ErrNoKEK
	}
	if f.cfg.Recipient == nil {
		return Started{}, ErrNoGatewayKey
	}
	if _, err := f.cfg.Recipient.Current(); err != nil {
		return Started{}, ErrNoGatewayKey
	}
	redirect, err := f.redirectURI()
	if err != nil {
		return Started{}, err
	}
	if err := q.DeleteExpiredMCPSignInFlows(ctx, org); err != nil {
		return Started{}, err
	}
	d, err := f.disc.DiscoverServer(ctx, srv.Url)
	if err != nil {
		return Started{}, err
	}

	secret := make([]byte, 32)
	if _, err := rand.Read(secret); err != nil {
		return Started{}, err
	}
	// The state names the org, so the callback knows where to look.
	state := org.String() + "." + base64.RawURLEncoding.EncodeToString(secret)
	verifier := oauth2.GenerateVerifier()
	scopes := requestedScopes(d)
	u, err := uuid.NewV7()
	if err != nil {
		return Started{}, err
	}
	flowID := pgtype.UUID{Bytes: u, Valid: true}
	env, err := f.cfg.KEK.Seal(verifierBinding(org, flowID), []byte(verifier))
	if err != nil {
		return Started{}, fmt.Errorf("mcpsignin: seal the PKCE verifier: %w", err)
	}
	sealed, err := json.Marshal(env)
	if err != nil {
		return Started{}, err
	}
	// The flow is recorded before the client is chosen: a DCR client is stored only while the flow of its start
	// exists (client).
	err = q.CreateMCPSignInFlow(ctx, store.CreateMCPSignInFlowParams{
		OrgID: org, ID: flowID, State: state, StartedBy: person, McpServerID: sid, Issuer: d.Issuer, Resource: srv.Url,
		RedirectUri: redirect, Scopes: scopes, CodeVerifier: sealed,
		IssRequired: d.AuthServer.AuthorizationResponseIssParameterSupported,
		ExpiresAt:   pgtype.Timestamptz{Time: f.cfg.Now().Add(FlowTTL), Valid: true},
	})
	if err != nil {
		return Started{}, err
	}
	defer func() {
		if err != nil {
			f.spend(ctx, org, flowID)
		}
	}()
	choice, err := f.client(ctx, org, flowID, d, redirect)
	if err != nil {
		return Started{}, err
	}
	authURL, err := authorizationURL(d.AuthServer, authorizationRequest{
		ClientID: choice.ClientID, RedirectURI: redirect, State: state, Challenge: oauth2.S256ChallengeFromVerifier(verifier),
		Resource: srv.Url, Scopes: scopes,
	})
	if err != nil {
		return Started{}, err
	}
	iu, _ := url.Parse(d.Issuer)
	return Started{AuthorizationURL: authURL, Issuer: d.Issuer, IssuerHost: iu.Host}, nil
}

// client picks the client identity of the sign-in (ChooseClient). When DCR is the only way, the gateway registers
// a client for the start of flowID: the secret and the registration access token stay there (A6.3).
func (f *Flows) client(ctx context.Context, org, flowID pgtype.UUID, d Discovery, redirect string) (ClientChoice, error) {
	var stored *Client
	c, err := NewClients(f.cfg.DB, nil).ForIssuer(ctx, org, d.Issuer)
	switch {
	case err == nil && c.SecretLostAt != nil && c.HasSecret():
		return ClientChoice{}, ErrClientSecretLost
	case err == nil:
		stored = &c
	case !errors.Is(err, ErrNotFound):
		return ClientChoice{}, err
	}
	choice, err := ChooseClient(d.AuthServer, stored, CIMDClientID(f.cfg.PublicURL))
	if err != nil || choice.Kind != ClientRegister {
		return choice, err
	}
	reg, err := f.cfg.Gateway.Register(ctx, signinroute.RegisterRequest{OrgID: org.String(), FlowID: flowID.String()})
	// The gateway stores a new client with its audit event (mcp_sign_in_pending_audits); koinon-api writes the
	// event. The delete of the flow and the write do not depend on the caller.
	if err != nil {
		f.cfg.Log.WarnContext(ctx, "mcp sign-in: the gateway did not register a client", "org", org.String(), "err", err)
		if answerLost(err) {
			// The gateway may have stored a client before the answer was lost. The flow goes first: the delete
			// waits for a store that holds it, and a store after it finds no flow. So the event of a client of this
			// start is there now, or no such client is ever stored.
			f.spend(ctx, org, flowID)
			f.auditFlow(ctx, org, flowID)
		}
		return ClientChoice{}, ErrGatewayRefused
	}
	f.auditFlow(ctx, org, flowID)
	return ClientChoice{Kind: ClientStored, ClientID: reg.ClientID, AuthMethod: reg.AuthMethod}, nil
}

// answerLost says that a call to the gateway failed in a way that does not tell whether the gateway stored
// something: no answer (a timeout, a cut connection), an answer that cannot be read, or the gateway's own failure.
// A refusal with one of the fixed reasons is definite: the gateway stored nothing.
func answerLost(err error) bool {
	var ce *signinroute.CallError
	if !errors.As(err, &ce) {
		return true
	}
	return ce.Status == 0 || ce.Reason == "" || ce.Reason == signinroute.ReasonFailed
}

// spend deletes a flow. The delete waits for a store function that holds the flow (it locks the flow row), and a
// store function after it finds no flow. The delete does not depend on the caller and has its own time limit.
func (f *Flows) spend(ctx context.Context, org, flowID pgtype.UUID) {
	ctx, cancel := detached(ctx)
	defer cancel()
	if err := store.New(f.cfg.DB).DeleteMCPSignInFlow(ctx, store.DeleteMCPSignInFlowParams{OrgID: org, ID: flowID}); err != nil {
		f.cfg.Log.WarnContext(ctx, "mcp sign-in: delete the flow", "org", org.String(), "flow", flowID.String(), "err", err)
	}
}

// detachedLimit is the time limit of the delete of a flow (spend) and, on its own, of the audit write of the flow
// (auditFlow): they do not depend on the caller. The delete waits for a store function that holds the flow, so the
// limit is above the store limit of the gateway (storeLimit). Each limit is well under the two minutes after which
// a pending audit event counts as left behind (TakeStaleMCPSignInPendingAudits), so the sweep does not take the
// event of a call that is still running.
var detachedLimit = storeLimit + 15*time.Second

// detached is ctx without its cancel, with detachedLimit.
func detached(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), detachedLimit)
}

// auditFlow writes the pending audit events of the flow flowID and reports whether one of them is a sign-in. An
// event that cannot be written stays pending: the periodic sweep writes it (SweepLeftAudits).
func (f *Flows) auditFlow(ctx context.Context, org, flowID pgtype.UUID) bool {
	ctx, cancel := detached(ctx)
	defer cancel()
	rows, err := f.audit(ctx, func(q *store.Queries) ([]store.McpSignInPendingAudit, error) {
		return q.TakeMCPSignInPendingAuditsOfFlow(ctx, store.TakeMCPSignInPendingAuditsOfFlowParams{OrgID: org, FlowID: flowID})
	})
	if err != nil {
		f.cfg.Log.ErrorContext(ctx, "mcp sign-in: audit", "org", org.String(), "flow", flowID.String(), "err", err)
		return false
	}
	return slices.ContainsFunc(rows, func(r store.McpSignInPendingAudit) bool { return r.TargetKind == "mcp_sign_in" })
}

// SweepLeftAudits writes the pending audit events that their own start or callback did not write, because
// koinon-api stopped or the write failed (ADR 0096, amendment for #1799, item 11): in every org with such events,
// those older than two minutes, at most 100 for each org and pass. Each org is one transaction. An error in one
// org is logged and the sweep goes on with the next org; the first error is returned. Two sweeps at one time (more
// than one replica) write each event once: the DELETE of the second waits for the first and then finds no row.
// While the install is in restore-hold it writes nothing. It returns the number of events written.
func (f *Flows) SweepLeftAudits(ctx context.Context) (int, error) {
	if f.cfg.RestoreHold.Held() {
		return 0, nil
	}
	orgs, err := store.New(f.cfg.DB).ListOrgIDsWithLeftSignInAudits(ctx)
	if err != nil {
		return 0, fmt.Errorf("mcpsignin: list the orgs with left audit events: %w", err)
	}
	var (
		n        int
		firstErr error
	)
	for _, org := range orgs {
		rows, err := f.sweepOrg(ctx, org)
		if err != nil {
			f.cfg.Log.ErrorContext(ctx, "mcp sign-in: write the audit events that were left", "org", org.String(), "err", err)
			if firstErr == nil {
				firstErr = fmt.Errorf("%w: %w", errOrgSweep, err)
			}
			continue
		}
		n += rows
	}
	return n, firstErr
}

// errOrgSweep marks an error of the sweep of one org, which SweepLeftAudits logs with its org.
var errOrgSweep = errors.New("mcpsignin: the sweep of an org failed")

// sweepOrg writes the left audit events of one org, with detachedLimit as its time limit, so that one org cannot
// hold the sweep.
func (f *Flows) sweepOrg(ctx context.Context, org pgtype.UUID) (int, error) {
	ctx, cancel := context.WithTimeout(ctx, detachedLimit)
	defer cancel()
	rows, err := f.audit(ctx, func(q *store.Queries) ([]store.McpSignInPendingAudit, error) {
		return q.TakeStaleMCPSignInPendingAudits(ctx, org)
	})
	return len(rows), err
}

// LeftAuditSweeper runs SweepLeftAudits every interval until ctx ends. It also runs while MCP sign-in is off
// (FlowConfig.Enabled): the events of the time when it was on must still reach the audit log. With no left event, a
// pass is one query.
func (f *Flows) LeftAuditSweeper(ctx context.Context, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		n, err := f.SweepLeftAudits(ctx)
		if err != nil && ctx.Err() == nil && !errors.Is(err, errOrgSweep) {
			// The error of an org is logged with its org already.
			f.cfg.Log.ErrorContext(ctx, "mcp sign-in: the sweep of left audit events failed", "err", err)
		}
		if n > 0 {
			f.cfg.Log.InfoContext(ctx, "mcp sign-in: wrote left audit events", "events", n)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// audit takes pending audit events and writes them in one transaction: an event is written and its row deleted
// together, so each stored sign-in and DCR client gets one event. The actor is the person who started the flow.
func (f *Flows) audit(ctx context.Context, take func(q *store.Queries) ([]store.McpSignInPendingAudit, error)) ([]store.McpSignInPendingAudit, error) {
	var rows []store.McpSignInPendingAudit
	_, err := audit.InTx(ctx, f.cfg.DB, func(q *store.Queries, b audit.Batch) error {
		var err error
		if rows, err = take(q); err != nil {
			return err
		}
		slices.SortFunc(rows, func(a, b store.McpSignInPendingAudit) int { return bytes.Compare(a.ID.Bytes[:], b.ID.Bytes[:]) })
		for _, r := range rows {
			ev := audit.Event{
				Org: r.OrgID, Actor: audit.User(r.ActorID), Action: r.Action, TargetKind: r.TargetKind, TargetID: r.TargetID.String(),
			}
			if r.Before != nil {
				var m map[string]any
				if err := json.Unmarshal(r.Before, &m); err != nil {
					return fmt.Errorf("mcpsignin: the summary of a pending audit event: %w", err)
				}
				ev.Before = m
			}
			var m map[string]any
			if err := json.Unmarshal(r.After, &m); err != nil {
				return fmt.Errorf("mcpsignin: the summary of a pending audit event: %w", err)
			}
			ev.After = m
			b.Org(ev)
			if r.TargetKind != "mcp_sign_in" {
				continue
			}
			// A stored sign-in resumes the runs that wait for its server, in the transaction of its audit event
			// (ADR 0096 A3.3). A sign-in that is not active any more resumes nothing.
			server, err := q.GetActiveMCPSignInServer(ctx, store.GetActiveMCPSignInServerParams{OrgID: r.OrgID, ID: r.TargetID})
			if errors.Is(err, pgx.ErrNoRows) {
				continue
			} else if err != nil {
				return err
			}
			if _, err := runpark.ResolveServer(ctx, q, b, r.OrgID, server, "sign_in"); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return rows, nil
}

// requestedScopes are the scopes of the authorization request: the scope of the 401, else the scopes that the
// resource metadata names, and offline_access when the AS lists it, because unattended runs need a refresh token
// (section 3, "The flow").
func requestedScopes(d Discovery) []string {
	scopes := slices.Clone(d.Scopes)
	if len(scopes) == 0 && d.ResourceMetadata != nil {
		scopes = slices.Clone(d.ResourceMetadata.ScopesSupported)
	}
	if slices.Contains(d.AuthServer.ScopesSupported, "offline_access") && !slices.Contains(scopes, "offline_access") {
		scopes = append(scopes, "offline_access")
	}
	if scopes == nil {
		scopes = []string{}
	}
	return scopes
}

// verifierBinding is the AAD binding of the PKCE verifier of a pending flow.
func verifierBinding(org, flow pgtype.UUID) secretstore.Binding {
	return secretstore.Binding{OrgID: org.String(), Table: FlowsTable, RowID: flow.String(), Column: CodeVerifierColumn}
}

// Callback is where the authorization server sends the browser back. It always redirects to ResultPage with the
// result; details go to the log, never to the browser.
func (f *Flows) Callback(w http.ResponseWriter, r *http.Request) {
	var key string
	res := f.callback(r, &key)
	q := url.Values{ResultParam: {string(res)}}
	if res == ResultKeyRefused && x5tPattern.MatchString(key) {
		q.Set(KeyParam, key)
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	http.Redirect(w, r, ResultPage+"?"+q.Encode(), http.StatusSeeOther)
}

// x5tPattern is an x5t#S256: the base64url SHA-256 of a certificate, with no padding.
var x5tPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)

// callback runs the callback and returns its result. With ResultKeyRefused, key is the x5t#S256 of the refused RSA
// key.
func (f *Flows) callback(r *http.Request, key *string) Result {
	ctx := r.Context()
	if !f.cfg.Enabled || f.cfg.Auth == nil || f.cfg.KEK == nil || f.cfg.Gateway == nil {
		// No sign-in can have started without these (Start refuses), so there is nothing to finish.
		return ResultFailed
	}
	p, err := f.cfg.Auth.AuthenticateRequest(r)
	if err != nil || p == nil {
		return ResultSignIn
	}
	q := r.URL.Query()
	state := q.Get("state")
	orgPart, _, ok := strings.Cut(state, ".")
	var org pgtype.UUID
	if !ok || org.Scan(orgPart) != nil || !org.Valid {
		return ResultExpired
	}
	// The person may have left the org, or lost the admin role, since the flow started.
	if !p.HasRole(org, store.OrgRoleAdmin) {
		return ResultExpired
	}
	db := store.New(f.cfg.DB)
	// The claim is one statement: of two callbacks with the same state, only one gets the flow, so a code goes to a
	// token endpoint at most once. The state is bound to the session of the person who started (A7, login CSRF):
	// the flow of another person is not claimed and stays theirs.
	flow, err := db.ClaimMCPSignInFlow(ctx, store.ClaimMCPSignInFlowParams{OrgID: org, State: state, StartedBy: p.UserID})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		f.cfg.Log.WarnContext(ctx, "mcp sign-in: no flow to claim: an unknown or used state, or the flow of another person", "org", org.String())
		return ResultExpired
	case err != nil:
		f.cfg.Log.ErrorContext(ctx, "mcp sign-in: claim the flow", "org", org.String(), "err", err)
		return ResultFailed
	}
	log := f.cfg.Log.With("org", org.String(), "flow", flow.ID.String())
	// From here the flow is spent, whatever the result: every result deletes it.
	spend := func() { f.spend(ctx, org, flow.ID) }
	if !flow.ExpiresAt.Valid || !flow.ExpiresAt.Time.After(f.cfg.Now()) || flow.CodeVerifier == nil {
		spend()
		return ResultExpired
	}
	// RFC 9207 section 2.4, before the code goes to any token endpoint.
	if iss := q.Get("iss"); (q.Has("iss") && iss != flow.Issuer) || (!q.Has("iss") && flow.IssRequired) {
		log.WarnContext(ctx, "mcp sign-in: the iss of the callback is not the recorded issuer", "present", q.Has("iss"))
		spend()
		return ResultIssuerMismatch
	}
	code := q.Get("code")
	if q.Get("error") != "" || code == "" {
		spend()
		return ResultDenied
	}
	var env secretstore.Envelope
	if err := json.Unmarshal(flow.CodeVerifier, &env); err != nil {
		spend()
		return ResultExpired
	}
	verifier, err := f.cfg.KEK.Open(verifierBinding(org, flow.ID), env)
	if err != nil {
		log.WarnContext(ctx, "mcp sign-in: the PKCE verifier does not open", "err", err)
		spend()
		return ResultExpired
	}
	_, err = f.cfg.Gateway.Redeem(ctx, signinroute.RedeemRequest{OrgID: org.String(), FlowID: flow.ID.String(), Code: code, CodeVerifier: string(verifier)})
	clear(verifier)
	// The rest does not depend on the browser. The store deleted the flow; after any other answer the flow goes
	// now. The delete waits for a store that holds the flow, and a store after it finds no flow (the gateway then
	// revokes the tokens). So the audit event of a sign-in of this flow is there now, or no such sign-in is ever
	// stored. The event names the person who started the flow.
	ctx = context.WithoutCancel(ctx)
	spend()
	if err != nil && !answerLost(err) {
		return f.redeemFailed(ctx, log, err, key)
	}
	signedIn := f.auditFlow(ctx, org, flow.ID)
	switch {
	case err == nil:
		return ResultSignedIn
	case signedIn:
		log.WarnContext(ctx, "mcp sign-in: the answer of the gateway was lost, but the sign-in is stored", "err", err)
		return ResultSignedIn
	}
	return f.redeemFailed(ctx, log, err, key)
}

// redeemFailed maps a failed redemption to a result. The error names a fixed reason of the gateway, never a token.
func (f *Flows) redeemFailed(ctx context.Context, log *slog.Logger, err error, key *string) Result {
	var ce *signinroute.CallError
	if errors.As(err, &ce) {
		log.WarnContext(ctx, "mcp sign-in: the gateway did not redeem the code", "status", ce.Status, "reason", ce.Reason)
		switch ce.Reason {
		case signinroute.ReasonFlowNotFound:
			return ResultExpired
		case signinroute.ReasonRevoked:
			return ResultRevoked
		case signinroute.ReasonAuthServer, signinroute.ReasonNoClient:
			return ResultRefused
		case signinroute.ReasonClientKeyRefused:
			*key = ce.Key
			return ResultKeyRefused
		}
		return ResultFailed
	}
	log.WarnContext(ctx, "mcp sign-in: the gateway did not redeem the code", "err", err)
	return ResultFailed
}

// SignIn is a stored sign-in as koinon-api sees it: never a token.
type SignIn struct {
	ID              string
	ServerID        string
	Issuer          string
	IssuerHost      string
	SignerName      string
	SignedInAt      time.Time
	ExpiresAt       *time.Time
	Scopes          []string
	Status          string
	HasRefreshToken bool
	// SignerLeft says the person who signed in is no longer a member of the org (section 4): the sign-in is
	// flagged, and an admin decides whether to revoke it.
	SignerLeft bool
}

// SignInWait is a server that parked runs wait for a sign-in to (ADR 0096 A3.1).
type SignInWait struct {
	ServerID string
	// Runs is the number of parked runs that wait; it does not count the held triggers (Held).
	Runs int32
	// Since is the start of the first wait for the sign-in: the earliest park of a run or hold of a trigger.
	Since time.Time
	// Held are the triggers that are held until the sign-in (ADR 0096 A3.2).
	Held []HeldTrigger
}

// HeldTrigger is a trigger that is held until a sign-in, with the due times that it skipped.
type HeldTrigger struct {
	AgentID, AgentName, TriggerID string
	Skipped                       int32
}

// Waits returns the servers that parked runs or held triggers of the org wait for a sign-in to, the longest wait
// first. A hold whose trigger is no longer in the agent's active version is left out; the sweep releases it.
func (f *Flows) Waits(ctx context.Context, org pgtype.UUID) ([]SignInWait, error) {
	q := store.New(f.cfg.DB)
	rows, err := q.ListMCPSignInWaits(ctx, org)
	if err != nil {
		return nil, err
	}
	out := make([]SignInWait, 0, len(rows))
	at := map[string]int{}
	for _, r := range rows {
		at[r.McpServerID.String()] = len(out)
		out = append(out, SignInWait{ServerID: r.McpServerID.String(), Runs: r.Runs, Since: r.Since.Time})
	}
	holds, err := q.ListTriggerHoldsOfOrg(ctx, org)
	if err != nil {
		return nil, err
	}
	names := map[pgtype.UUID]map[pgtype.UUID]string{}
	for _, h := range holds {
		ids, ok := names[h.AgentID]
		if !ok {
			ids, err = runpark.TriggerIDs(ctx, q, org, h.AgentID)
			if errors.Is(err, runpark.ErrUnknownTriggers) {
				ids = map[pgtype.UUID]string{} // a version that does not parse names no trigger
			} else if err != nil {
				return nil, err
			}
			names[h.AgentID] = ids
		}
		trigger, ok := ids[h.TriggerID]
		if !ok {
			continue
		}
		server := h.McpServerID.String()
		i, ok := at[server]
		if !ok {
			i = len(out)
			at[server] = i
			out = append(out, SignInWait{ServerID: server, Since: h.HeldAt.Time})
		}
		if h.HeldAt.Time.Before(out[i].Since) {
			out[i].Since = h.HeldAt.Time
		}
		out[i].Held = append(out[i].Held, HeldTrigger{
			AgentID: h.AgentID.String(), AgentName: h.AgentName, TriggerID: trigger, Skipped: h.Skipped,
		})
	}
	slices.SortStableFunc(out, func(a, b SignInWait) int { return a.Since.Compare(b.Since) })
	return out, nil
}

// List returns the org's sign-ins with the name of the person who signed in (A2.2).
func (f *Flows) List(ctx context.Context, org pgtype.UUID) ([]SignIn, error) {
	rows, err := store.New(f.cfg.DB).ListMCPSignIns(ctx, org)
	if err != nil {
		return nil, err
	}
	out := make([]SignIn, 0, len(rows))
	for _, r := range rows {
		s := SignIn{
			ID: r.ID.String(), ServerID: r.McpServerID.String(), Issuer: r.Issuer, SignerName: r.SignerName,
			SignedInAt: r.SignedInAt.Time, Scopes: r.Scopes, Status: r.Status, HasRefreshToken: r.HasRefreshToken.Bool,
			SignerLeft: r.SignerLeft,
		}
		if s.SignerName == "" {
			s.SignerName = r.SignerEmail
		}
		if u, err := url.Parse(r.Issuer); err == nil {
			s.IssuerHost = u.Host
		}
		if r.ExpiresAt.Valid {
			t := r.ExpiresAt.Time
			s.ExpiresAt = &t
		}
		out = append(out, s)
	}
	return out, nil
}
