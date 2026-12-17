// SPDX-License-Identifier: Apache-2.0

package mcpsignin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"
	"unicode"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/stateracloud/koinon/internal/audit"
	"github.com/stateracloud/koinon/internal/catalog"
	"github.com/stateracloud/koinon/internal/db/store"
	"github.com/stateracloud/koinon/internal/gateway/signinroute"
	"github.com/stateracloud/koinon/internal/gatewaykeys"
	"github.com/stateracloud/koinon/internal/secretstore"
)

// Errors of the client store.
var (
	ErrNotFound = catalog.ErrNotFound
	ErrConflict = catalog.ErrConflict
	// ErrClientOfAnotherOrg: an OAuth client's issuer and client ID belong to one org. A client registration is one
	// org's: the authorization server gave the client ID to that org, and a sign-in with it acts for that org.
	ErrClientOfAnotherOrg = errors.New("an OAuth client's issuer and client ID belong to one org: " +
		"enter the client ID that the authorization server registered for this org")
	// ErrNoGatewayKey: no gateway recipient key is active, so nothing can be sealed to the gateway: not a client
	// secret, and not the tokens of a sign-in. Neither is ever stored in another form, so a client with a secret
	// cannot be entered and a sign-in cannot start.
	ErrNoGatewayKey = errors.New("no gateway recipient key is active, so nothing can be sealed to koinon-gateway; " +
		"after an install, the gateway recipient key Job activates one within minutes: try again then")
	// ErrRegisteredClient: the client was registered by the gateway (DCR), so an admin cannot replace it. It
	// wraps catalog.ErrReadOnly.
	ErrRegisteredClient = fmt.Errorf("the gateway registered this client by dynamic client registration, so it cannot be replaced here; "+
		"delete it, and the next sign-in registers a new one (%w)", catalog.ErrReadOnly)
)

// InvalidError is a validation failure. Its message is safe to show.
type InvalidError = catalog.InvalidError

// RecipientSource gives the public key of the gateway to seal client secrets to: the newest `active` one.
// *gatewaykeys.PublicKeys is one.
type RecipientSource interface {
	Current() (secretstore.RecipientPublicKey, error)
}

// Client is an OAuth client of an org at one authorization server. It never holds the client secret:
// koinon-api writes the secret once, sealed to the gateway key, and cannot read it back.
type Client struct {
	ID         string
	Issuer     string
	Source     string
	ClientID   string
	AuthMethod string
	// AssertionAudience is the audience mode of a private_key_jwt client: AudienceIssuer or AudienceTokenEndpoint.
	AssertionAudience string
	// AssertionKey is the key type of a private_key_jwt client: AssertionKeyEC or AssertionKeyRSA (#1931).
	AssertionKey string
	// SecretSet says the client has a client secret. The secret itself never leaves the database to koinon-api.
	SecretSet bool
	// SecretLostAt is set when the client secret was cleared because the gateway key that sealed it is lost (ADR
	// 0097, amendment of 2026-12-17). A replace with a new secret clears it.
	SecretLostAt *time.Time
	CreatedAt    time.Time
	UpdatedAt    time.Time
}

// Confidential says the client is not a public client: it has a client secret, or it signs client assertions.
func (c Client) Confidential() bool { return c.AuthMethod != AuthNone }

// HasSecret says the client authenticates with a client secret.
func (c Client) HasSecret() bool { return secretMethod(c.AuthMethod) }

// ClientInput is a client that an org admin entered for an authorization server that offers neither CIMD nor
// DCR, or whose client the admin registered by hand.
type ClientInput struct {
	// Issuer is the issuer identifier of the authorization server, exactly as its metadata names it.
	Issuer string
	// ClientID is the client ID that the authorization server issued.
	ClientID string
	// AuthMethod is the client authentication: AuthNone, AuthClientSecretBasic, AuthClientSecretPost (ADR 0096
	// A6.5) or AuthPrivateKeyJWT (#1806). Empty is AuthClientSecretBasic with a secret and AuthNone without one.
	AuthMethod string
	// ClientSecret is the client secret of a client_secret_basic or client_secret_post client; empty for the
	// others.
	ClientSecret string
	// AssertionAudience is the audience mode of a private_key_jwt client: AudienceIssuer (also when empty) or
	// AudienceTokenEndpoint.
	AssertionAudience string
	// AssertionKey is the key type of a private_key_jwt client: AssertionKeyEC (also when empty) or
	// AssertionKeyRSA, for an authorization server that takes an uploaded RSA key or certificate (#1931).
	AssertionKey string
}

// Replacement is what an admin changes of a client: everything but the issuer. A client of another issuer is a
// new client.
type Replacement struct {
	// ClientID is the client ID that the authorization server issued.
	ClientID string
	// AuthMethod is the client authentication: AuthNone, AuthClientSecretBasic, AuthClientSecretPost or
	// AuthPrivateKeyJWT.
	AuthMethod string
	// ClientSecret is a new client secret. Empty keeps the stored secret of a client that has one; a client of
	// the other methods keeps none.
	ClientSecret string
	// AssertionAudience is the audience mode of a private_key_jwt client, as in ClientInput.
	AssertionAudience string
	// AssertionKey is the key type of a private_key_jwt client, as in ClientInput.
	AssertionKey string
}

// Clients keeps the OAuth clients that org admins enter (mcp_oauth_clients, source `admin`).
type Clients struct {
	pool      *pgxpool.Pool
	recipient RecipientSource
	// gateway deletes a DCR client at its authorization server (Delete). Nil: Delete deletes only the row.
	gateway GatewayCalls
}

// NewClients returns the client store. recipient is the gateway key that client secrets are sealed to; with
// nil, only public clients can be entered.
func NewClients(pool *pgxpool.Pool, recipient RecipientSource) *Clients {
	return &Clients{pool: pool, recipient: recipient}
}

// WithGateway sets the calls to the gateway that Delete uses to delete a DCR client at its authorization server.
func (c *Clients) WithGateway(g GatewayCalls) *Clients {
	c.gateway = g
	return c
}

// Enter stores a client that an admin entered. Its secret is sealed to the gateway key here, at entry, and the
// plaintext goes nowhere else (ADR 0096, amendment of 2026-12-09, A6.3). A client with a secret authenticates
// with it (client_secret_basic, or client_secret_post when the server lists only that); one without is public
// (none, with PKCE). The org has one client for each issuer: a second one is ErrConflict.
func (c *Clients) Enter(ctx context.Context, org pgtype.UUID, actor audit.Actor, creator pgtype.UUID, in ClientInput) (Client, error) {
	if err := validateClient(in); err != nil {
		return Client{}, err
	}
	uid, err := uuid.NewV7()
	if err != nil {
		return Client{}, err
	}
	id := pgtype.UUID{Bytes: uid, Valid: true}
	method := entryMethod(in.AuthMethod, in.ClientSecret)
	var sealedSecret []byte
	if in.ClientSecret != "" {
		if sealedSecret, err = c.seal(org, id, in.ClientSecret); err != nil {
			return Client{}, err
		}
	}
	var row store.CreateAdminMCPOAuthClientRow
	_, err = audit.InTx(ctx, c.pool, func(q *store.Queries, b audit.Batch) error {
		var err error
		row, err = q.CreateAdminMCPOAuthClient(ctx, store.CreateAdminMCPOAuthClientParams{
			OrgID: org, ID: id, Issuer: in.Issuer, ClientID: in.ClientID, TokenEndpointAuthMethod: method,
			AssertionAudience: audienceOf(in.AssertionAudience), AssertionKey: assertionKeyOf(in.AssertionKey),
			ClientSecret: sealedSecret, CreatedBy: creator,
		})
		if err != nil {
			return err
		}
		b.Org(audit.Event{
			Org: org, Actor: actor, Action: "mcp_oauth_client.create", TargetKind: "mcp_oauth_client", TargetID: id.String(),
			After: summary(clientRow(row)),
		})
		return nil
	})
	if err != nil {
		return Client{}, mapErr(err)
	}
	return toClient(clientRow(row)), nil
}

// Replace changes the client ID, the client authentication and the secret of a client that an admin entered
// (#1827). The issuer stays: a client of another issuer is a new client. A new secret is sealed to the gateway
// key here, as in Enter. With no new secret, a confidential client keeps its stored one, and a public client
// keeps none. A client that the gateway registered by DCR is ErrRegisteredClient.
func (c *Clients) Replace(ctx context.Context, org pgtype.UUID, actor audit.Actor, id string, in Replacement) (Client, error) {
	var cid pgtype.UUID
	if err := cid.Scan(id); err != nil || !cid.Valid {
		return Client{}, ErrNotFound
	}
	if err := validateMethod(in.AuthMethod, in.ClientSecret, true); err != nil {
		return Client{}, err
	}
	if err := validateAudience(in.AuthMethod, in.AssertionAudience); err != nil {
		return Client{}, err
	}
	if err := validateKey(in.AuthMethod, in.AssertionKey); err != nil {
		return Client{}, err
	}
	if err := validateClientFields(in.ClientID, in.ClientSecret); err != nil {
		return Client{}, err
	}
	var sealedSecret []byte
	if in.ClientSecret != "" {
		var err error
		if sealedSecret, err = c.seal(org, cid, in.ClientSecret); err != nil {
			return Client{}, err
		}
	}
	var out clientRow
	_, err := audit.InTx(ctx, c.pool, func(q *store.Queries, b audit.Batch) error {
		cur, err := q.GetMCPOAuthClientForUpdate(ctx, store.GetMCPOAuthClientForUpdateParams{OrgID: org, ID: cid})
		if err != nil {
			return err
		}
		if cur.Source != SourceAdmin {
			return ErrRegisteredClient
		}
		keep := secretMethod(in.AuthMethod) && in.ClientSecret == ""
		switch {
		case keep && !secretMethod(cur.TokenEndpointAuthMethod):
			return &InvalidError{Msg: "the client has no client secret yet: enter one, or choose the client authentication none or private_key_jwt"}
		case keep && cur.SecretLostAt.Valid:
			return &InvalidError{Msg: "the client secret is lost with a lost gateway key: enter it again"}
		case keep:
			row, err := q.ReplaceAdminMCPOAuthClientKeepSecret(ctx, store.ReplaceAdminMCPOAuthClientKeepSecretParams{
				OrgID: org, ID: cid, ClientID: in.ClientID, TokenEndpointAuthMethod: in.AuthMethod,
				AssertionAudience: audienceOf(in.AssertionAudience), AssertionKey: assertionKeyOf(in.AssertionKey),
			})
			if err != nil {
				return err
			}
			out = clientRow(row)
		default:
			row, err := q.ReplaceAdminMCPOAuthClient(ctx, store.ReplaceAdminMCPOAuthClientParams{
				OrgID: org, ID: cid, ClientID: in.ClientID, TokenEndpointAuthMethod: in.AuthMethod, ClientSecret: sealedSecret,
				AssertionAudience: audienceOf(in.AssertionAudience), AssertionKey: assertionKeyOf(in.AssertionKey),
			})
			if err != nil {
				return err
			}
			out = clientRow(row)
		}
		after := summary(out)
		// credentialChanged says the secret changed: a new one, or none any more. It names no value.
		after["credentialChanged"] = in.ClientSecret != "" || (secretMethod(cur.TokenEndpointAuthMethod) && !secretMethod(in.AuthMethod))
		b.Org(audit.Event{
			Org: org, Actor: actor, Action: "mcp_oauth_client.replace", TargetKind: "mcp_oauth_client", TargetID: id,
			Before: summary(clientRow(cur)), After: after,
		})
		return nil
	})
	if err != nil {
		return Client{}, mapErr(err)
	}
	return toClient(out), nil
}

// List returns the org's clients of every source.
func (c *Clients) List(ctx context.Context, org pgtype.UUID) ([]Client, error) {
	rows, err := store.New(c.pool).ListMCPOAuthClients(ctx, org)
	if err != nil {
		return nil, err
	}
	out := make([]Client, 0, len(rows))
	for _, r := range rows {
		out = append(out, toClient(clientRow(r)))
	}
	return out, nil
}

// ForIssuer returns the org's client for issuer, or ErrNotFound.
func (c *Clients) ForIssuer(ctx context.Context, org pgtype.UUID, issuer string) (Client, error) {
	row, err := store.New(c.pool).GetMCPOAuthClientByIssuer(ctx, store.GetMCPOAuthClientByIssuerParams{OrgID: org, Issuer: issuer})
	if err != nil {
		return Client{}, mapErr(err)
	}
	return toClient(clientRow(row)), nil
}

// deregisterCallLimit bounds the deregistration call to the gateway: one RFC 7592 request and a margin.
const deregisterCallLimit = signinroute.DefaultTimeout

// Delete removes a client of either source (A1.4): a changed issuer, a client an admin no longer wants, or a DCR
// client that the authorization server no longer takes. The next sign-in at the issuer of a deleted DCR client
// registers a new client. Before it deletes a DCR client, koinon-api asks the gateway to delete it at its
// authorization server (RFC 7592; ADR 0096, amendment of 2026-12-16 for #1856), and it deletes the row whatever the
// result. The result is signinroute's, DeregisterGatewayUnavailable, or "" for a client that an admin entered.
func (c *Clients) Delete(ctx context.Context, org pgtype.UUID, actor audit.Actor, id string) (string, error) {
	var cid pgtype.UUID
	if err := cid.Scan(id); err != nil || !cid.Valid {
		return "", ErrNotFound
	}
	source, err := store.New(c.pool).GetMCPOAuthClientSource(ctx, store.GetMCPOAuthClientSourceParams{OrgID: org, ID: cid})
	if err != nil {
		return "", mapErr(err)
	}
	var result string
	if source == "dcr" {
		result = c.deregister(ctx, org, id)
	}
	// The delete of the row does not depend on the caller: after a delete at the authorization server, the row and
	// its audit event go too. When another delete took the row meanwhile, that delete has the audit event, and this
	// call answers ErrNotFound.
	ctx = context.WithoutCancel(ctx)
	_, err = audit.InTx(ctx, c.pool, func(q *store.Queries, b audit.Batch) error {
		row, err := q.DeleteMCPOAuthClient(ctx, store.DeleteMCPOAuthClientParams{OrgID: org, ID: cid})
		if err != nil {
			return err
		}
		ev := audit.Event{
			Org: org, Actor: actor, Action: "mcp_oauth_client.delete", TargetKind: "mcp_oauth_client", TargetID: id,
			Before: summary(clientRow(row)),
		}
		if row.Source == "dcr" {
			ev.After = map[string]any{"deregistration": result}
		}
		b.Org(ev)
		return nil
	})
	if err != nil {
		return "", mapErr(err)
	}
	return result, nil
}

// deregister asks the gateway to delete the DCR client id at its authorization server. The call does not depend on
// the caller and has its own time limit.
func (c *Clients) deregister(ctx context.Context, org pgtype.UUID, id string) string {
	if c.gateway == nil {
		return DeregisterGatewayUnavailable
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), deregisterCallLimit)
	defer cancel()
	r, err := c.gateway.Deregister(ctx, signinroute.DeregisterRequest{OrgID: org.String(), ClientRowID: id})
	if err != nil {
		return DeregisterGatewayUnavailable
	}
	switch r.Result {
	case signinroute.DeregisterDeleted, signinroute.DeregisterNotOffered, signinroute.DeregisterUnreachable, signinroute.DeregisterErrorResponse:
		return r.Result
	}
	return DeregisterGatewayUnavailable
}

// seal seals a client secret to the active gateway key. With no active key it refuses: no other form is stored.
func (c *Clients) seal(org, id pgtype.UUID, secret string) ([]byte, error) {
	if c.recipient == nil {
		return nil, ErrNoGatewayKey
	}
	pub, err := c.recipient.Current()
	switch {
	case errors.Is(err, gatewaykeys.ErrNoActiveKey):
		return nil, ErrNoGatewayKey
	case err != nil:
		return nil, fmt.Errorf("mcpsignin: gateway recipient key: %w", err)
	}
	env, err := secretstore.SealV2(pub, ClientSecretBinding(org.String(), id.String()), []byte(secret))
	if err != nil {
		return nil, fmt.Errorf("mcpsignin: seal client secret to the gateway recipient key: %w", err)
	}
	return json.Marshal(env)
}

// ClientSecretBinding is the AAD binding of the client secret of a client: the org, the table, the row and the
// column. An envelope copied into another row, column or org does not open.
func ClientSecretBinding(org, client string) secretstore.Binding {
	return secretstore.Binding{OrgID: org, Table: ClientsTable, RowID: client, Column: ClientSecretColumn}
}

// maxClientField is the longest client ID, issuer or client secret (the column checks of migration 00135).
const maxClientField = 2048

// entryMethod is the client authentication of a new client: the one the admin chose, or else the one its secret
// implies.
func entryMethod(method, secret string) string {
	switch {
	case method != "":
		return method
	case secret != "":
		return AuthClientSecretBasic
	}
	return AuthNone
}

// validateMethod checks the client authentication against the secret. With keep, an empty secret of a client
// secret method keeps the stored one (Replace); otherwise such a method needs a secret.
func validateMethod(method, secret string, keep bool) error {
	switch method {
	case AuthNone:
		if secret != "" {
			return &InvalidError{Msg: "a public client (client authentication none) has no client secret: leave the secret empty, or choose client_secret_basic or client_secret_post"}
		}
	case AuthClientSecretBasic, AuthClientSecretPost:
		if secret == "" && !keep {
			return &InvalidError{Msg: "the client authentication " + method + " needs the client secret"}
		}
	case AuthPrivateKeyJWT:
		if secret != "" {
			return &InvalidError{Msg: "a private_key_jwt client signs with a key of Koinon and has no client secret: leave the secret empty"}
		}
	default:
		return &InvalidError{Msg: "the client authentication must be none, client_secret_basic, client_secret_post or private_key_jwt (ADR 0096 A6.5)"}
	}
	return nil
}

func validateClient(in ClientInput) error {
	if err := validateMethod(entryMethod(in.AuthMethod, in.ClientSecret), in.ClientSecret, false); err != nil {
		return err
	}
	if err := validateAudience(entryMethod(in.AuthMethod, in.ClientSecret), in.AssertionAudience); err != nil {
		return err
	}
	if err := validateKey(entryMethod(in.AuthMethod, in.ClientSecret), in.AssertionKey); err != nil {
		return err
	}
	u, err := url.Parse(in.Issuer)
	switch {
	case err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" ||
		strings.ContainsAny(in.Issuer, " \t\r\n#") || len(in.Issuer) > maxClientField:
		// RFC 8414 section 2: an https URL with no query and no fragment.
		return &InvalidError{Msg: "the issuer must be the https URL of the authorization server, with no query or fragment, exactly as its metadata names it"}
	}
	return validateClientFields(in.ClientID, in.ClientSecret)
}

func validateClientFields(clientID, secret string) error {
	switch {
	case clientID == "" || len(clientID) > maxClientField || hasControl(clientID):
		return &InvalidError{Msg: fmt.Sprintf("the client ID must be 1 to %d characters, without control characters", maxClientField)}
	case len(secret) > maxClientField || hasControl(secret):
		return &InvalidError{Msg: fmt.Sprintf("the client secret must be at most %d characters, without control characters", maxClientField)}
	}
	return nil
}

func hasControl(s string) bool {
	return strings.ContainsFunc(s, unicode.IsControl)
}

// clientRow is the row of every query of a client: the columns koinon-api may read.
type clientRow store.ListMCPOAuthClientsRow

func toClient(r clientRow) Client {
	c := Client{
		ID: r.ID.String(), Issuer: r.Issuer, Source: r.Source, ClientID: r.ClientID, AuthMethod: r.TokenEndpointAuthMethod,
		AssertionAudience: r.AssertionAudience, AssertionKey: r.AssertionKey,
		// The column constraints keep a client of none or private_key_jwt without a secret; koinon-api never writes
		// a client of a secret method without a secret, and the gateway stores the secret of such a DCR client.
		SecretSet: secretMethod(r.TokenEndpointAuthMethod) && !r.SecretLostAt.Valid,
		CreatedAt: r.CreatedAt.Time, UpdatedAt: r.UpdatedAt.Time,
	}
	if r.SecretLostAt.Valid {
		t := r.SecretLostAt.Time
		c.SecretLostAt = &t
	}
	return c
}

// summary is the audit view of a client. It names no secret.
func summary(r clientRow) map[string]any {
	return map[string]any{
		"issuer": r.Issuer, "source": r.Source, "clientId": r.ClientID, "authMethod": r.TokenEndpointAuthMethod,
		"assertionAudience": r.AssertionAudience, "assertionKey": r.AssertionKey,
	}
}

// assertionKeyOf is the stored key type: AssertionKeyEC when none is given.
func assertionKeyOf(k string) string {
	if k == "" {
		return AssertionKeyEC
	}
	return k
}

// validateKey checks the key type of a client of the method: AssertionKeyRSA only for private_key_jwt (ADR 0096,
// amendment of 2026-12-15 for #1931).
func validateKey(method, key string) error {
	switch key {
	case "", AssertionKeyEC:
		return nil
	case AssertionKeyRSA:
		if method != AuthPrivateKeyJWT {
			return &InvalidError{Msg: "only a private_key_jwt client signs with an RSA key"}
		}
		return nil
	}
	return &InvalidError{Msg: "the key type of the client assertions must be ec or rsa"}
}

// audienceOf is the stored audience mode: AudienceIssuer when none is given.
func audienceOf(a string) string {
	if a == "" {
		return AudienceIssuer
	}
	return a
}

// validateAudience checks the audience mode of a client of the method: AudienceTokenEndpoint only for
// private_key_jwt (ADR 0096, amendment of 2026-12-14, item 4).
func validateAudience(method, audience string) error {
	switch audienceOf(audience) {
	case AudienceIssuer:
		return nil
	case AudienceTokenEndpoint:
		if method != AuthPrivateKeyJWT {
			return &InvalidError{Msg: "the audience token_endpoint is for a private_key_jwt client only"}
		}
		return nil
	}
	return &InvalidError{Msg: "the audience of the client assertions must be issuer or token_endpoint"}
}

// ConstraintIssuerClientID is the constraint that keeps an OAuth client's issuer and client ID to one org.
const ConstraintIssuerClientID = "mcp_oauth_clients_issuer_client_id"

// mapErr maps a store error to an error of this package. Any other database error gets a fixed text, so the
// message of a check or a trigger does not reach an API caller; the cause stays in the chain for the log.
func mapErr(err error) error {
	var pg *pgconn.PgError
	switch {
	case err == nil:
		return nil
	case errors.Is(err, pgx.ErrNoRows):
		return ErrNotFound
	case errors.As(err, &pg) && pg.Code == "23505" && pg.ConstraintName == ConstraintIssuerClientID:
		return ErrClientOfAnotherOrg
	case errors.As(err, &pg) && pg.Code == "23505":
		return ErrConflict
	case errors.As(err, &pg):
		return &storeError{err: err}
	}
	return err
}

// storeError is a database error that the store refused for a reason it does not name to a caller.
type storeError struct{ err error }

func (e *storeError) Error() string {
	return "mcpsignin: the database refused the change of the OAuth client"
}
func (e *storeError) Unwrap() error { return e.err }
