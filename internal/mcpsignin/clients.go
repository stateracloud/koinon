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
	"github.com/stateracloud/koinon/internal/gatewaykeys"
	"github.com/stateracloud/koinon/internal/secretstore"
)

// Errors of the client store.
var (
	ErrNotFound = catalog.ErrNotFound
	ErrConflict = catalog.ErrConflict
	// ErrNoGatewayKey: no gateway recipient key is active, so a client secret cannot be sealed. It is never
	// stored in another form.
	ErrNoGatewayKey = errors.New("no gateway recipient key is active, so a client secret cannot be stored; " +
		"after an install, the gateway recipient key Job activates one within minutes: try again then")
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
	CreatedAt  time.Time
}

// Confidential says the client has a client secret.
func (c Client) Confidential() bool { return c.AuthMethod != AuthNone }

// ClientInput is a client that an org admin entered for an authorization server that offers neither CIMD nor
// DCR, or whose client the admin registered by hand.
type ClientInput struct {
	// Issuer is the issuer identifier of the authorization server, exactly as its metadata names it.
	Issuer string
	// ClientID is the client ID that the authorization server issued.
	ClientID string
	// ClientSecret is the client secret of a confidential client; empty for a public client.
	ClientSecret string
}

// Clients keeps the OAuth clients that org admins enter (mcp_oauth_clients, source `admin`).
type Clients struct {
	pool      *pgxpool.Pool
	recipient RecipientSource
}

// NewClients returns the client store. recipient is the gateway key that client secrets are sealed to; with
// nil, only public clients can be entered.
func NewClients(pool *pgxpool.Pool, recipient RecipientSource) *Clients {
	return &Clients{pool: pool, recipient: recipient}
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
	method := AuthNone
	var sealedSecret []byte
	if in.ClientSecret != "" {
		method = AuthClientSecretBasic
		if sealedSecret, err = c.seal(org, id, in.ClientSecret); err != nil {
			return Client{}, err
		}
	}
	var row store.CreateAdminMCPOAuthClientRow
	_, err = audit.InTx(ctx, c.pool, func(q *store.Queries, b audit.Batch) error {
		var err error
		row, err = q.CreateAdminMCPOAuthClient(ctx, store.CreateAdminMCPOAuthClientParams{
			OrgID: org, ID: id, Issuer: in.Issuer, ClientID: in.ClientID, TokenEndpointAuthMethod: method,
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

// Delete removes a client of either source (A1.4): a changed issuer, or a client an admin no longer wants.
func (c *Clients) Delete(ctx context.Context, org pgtype.UUID, actor audit.Actor, id string) error {
	var cid pgtype.UUID
	if err := cid.Scan(id); err != nil || !cid.Valid {
		return ErrNotFound
	}
	_, err := audit.InTx(ctx, c.pool, func(q *store.Queries, b audit.Batch) error {
		row, err := q.DeleteMCPOAuthClient(ctx, store.DeleteMCPOAuthClientParams{OrgID: org, ID: cid})
		if err != nil {
			return err
		}
		b.Org(audit.Event{
			Org: org, Actor: actor, Action: "mcp_oauth_client.delete", TargetKind: "mcp_oauth_client", TargetID: id,
			Before: summary(clientRow(row)),
		})
		return nil
	})
	return mapErr(err)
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

func validateClient(in ClientInput) error {
	u, err := url.Parse(in.Issuer)
	switch {
	case err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" ||
		strings.ContainsAny(in.Issuer, " \t\r\n#") || len(in.Issuer) > maxClientField:
		// RFC 8414 section 2: an https URL with no query and no fragment.
		return &InvalidError{Msg: "the issuer must be the https URL of the authorization server, with no query or fragment, exactly as its metadata names it"}
	case in.ClientID == "" || len(in.ClientID) > maxClientField || hasControl(in.ClientID):
		return &InvalidError{Msg: fmt.Sprintf("the client ID must be 1 to %d characters, without control characters", maxClientField)}
	case len(in.ClientSecret) > maxClientField || hasControl(in.ClientSecret):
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
	return Client{
		ID: r.ID.String(), Issuer: r.Issuer, Source: r.Source, ClientID: r.ClientID, AuthMethod: r.TokenEndpointAuthMethod,
		CreatedAt: r.CreatedAt.Time,
	}
}

// summary is the audit view of a client. It names no secret.
func summary(r clientRow) map[string]any {
	return map[string]any{"issuer": r.Issuer, "source": r.Source, "clientId": r.ClientID, "authMethod": r.TokenEndpointAuthMethod}
}

// mapErr maps a store error to an error of this package. Any other database error gets a fixed text, so the
// message of a check or a trigger does not reach an API caller; the cause stays in the chain for the log.
func mapErr(err error) error {
	var pg *pgconn.PgError
	switch {
	case err == nil:
		return nil
	case errors.Is(err, pgx.ErrNoRows):
		return ErrNotFound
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
