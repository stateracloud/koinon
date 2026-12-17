// SPDX-License-Identifier: Apache-2.0

package mcpsignin

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/modelcontextprotocol/go-sdk/oauthex"

	"github.com/stateracloud/koinon/internal/catalog"
	"github.com/stateracloud/koinon/internal/db/store"
	"github.com/stateracloud/koinon/internal/gatewaykeys"
	"github.com/stateracloud/koinon/internal/mcpgateway"
	"github.com/stateracloud/koinon/internal/secretstore"
)

// DeliveryConfig configures the delivery and the refresh of sign-in tokens in koinon-gateway.
type DeliveryConfig struct {
	// DB is the gateway's own database login (role koinon_gateway). It reads a sign-in and updates only its refresh
	// columns (A1.4).
	DB *pgxpool.Pool
	// Keys open the tokens and the client secrets.
	Keys *secretstore.RecipientKeyring
	// AssertionKeys holds the current client-assertion key of a private_key_jwt client (#1806). With nil, the
	// refresh of such a client fails.
	AssertionKeys AssertionKeys
	// Recipient is the active gateway key that refreshed tokens are sealed to.
	Recipient RecipientSource
	// Policy and TLS make the client of every OAuth request (NewHTTPClient): the URL policy, no proxy and no
	// redirect.
	Policy catalog.URLPolicy
	TLS    *tls.Config
	// Holder names this copy in the refresh lease: the pod name and a boot nonce, at most 253 bytes.
	Holder string
	// Lease is the length of the refresh lease. Zero is DefaultLease.
	Lease time.Duration
	// OnRefresh counts each refresh that this copy runs by its fixed outcome (the Refresh* constants). It may be
	// nil.
	OnRefresh func(outcome string)
	Log       *slog.Logger
}

const (
	// DefaultLease is the length of the refresh lease (A1.6): longer than RefreshTimeout, so a copy that holds
	// the lease ends its token request before another copy can take the lease.
	DefaultLease = 30 * time.Second
	// RefreshTimeout bounds the token request of a refresh.
	RefreshTimeout = 10 * time.Second
	// RefreshBefore is how long before the expiry of the access token a copy refreshes it (ADR 0096 section 3).
	RefreshBefore = 5 * time.Minute
	// leasePoll is how often a copy that waits for the lease of another copy reads the sign-in again.
	leasePoll = 250 * time.Millisecond
	// maxExpiresIn is the longest expires_in, in seconds, that the gateway takes: one year.
	maxExpiresIn = 365 * 24 * 60 * 60
	// maxTokenAnswer is the most of a token answer that the gateway reads.
	maxTokenAnswer = 64 << 10
)

// The fixed outcomes of a refresh, the only values of the metric label.
const (
	RefreshOK            = "ok"
	RefreshInvalidGrant  = "invalid_grant"
	RefreshError         = "error"
	RefreshNotStored     = "not_stored"
	RefreshClientChanged = "client_changed"
)

// Delivery gives the token of a server's sign-in for each upstream request of koinon-gateway (ADR 0096 A1.5,
// A1.6). It reads the status, the resource and the refresh version of the row on each request, and opens the
// token envelopes again only when the version changed: after one copy refreshes, the next request on every copy
// uses the new token. It refreshes a token that is due under the lease of the row, and writes the new tokens
// before it uses them.
type Delivery struct {
	db        *pgxpool.Pool
	keys      *secretstore.RecipientKeyring
	assertion AssertionKeys
	recipient RecipientSource
	client    *http.Client
	disc      Discoverer
	holder    string
	lease     time.Duration
	onRefresh func(string)
	log       *slog.Logger
	now       func() time.Time

	mu      sync.Mutex
	opened  map[signInKey]opened
	flights map[flightKey]*flight
}

var _ mcpgateway.SignInTokens = (*Delivery)(nil)

// signInKey names the sign-in of a server of an org.
type signInKey struct{ org, server pgtype.UUID }

// flightKey names one kind of refresh of a sign-in in this copy: a refresh that may serve the current token while
// another copy holds the lease, and one that must wait (after a 401, or for an expired token), do not share a flight.
// The resource is part of the key: a refresh serves only calls for the URL that its row was read for.
type flightKey struct {
	signInKey
	resource string
	canServe bool
}

// opened is the opened tokens of one refresh version of a sign-in row. It lives in memory only, and it is dropped
// when the sign-in is not active, is gone, or names another URL.
type opened struct {
	id              pgtype.UUID
	version         int64
	resource        string // the resource of the row that the tokens were opened from
	access, refresh string
	keyID           string
}

// flight is one refresh of a sign-in in this copy: other requests of the copy wait for it.
type flight struct {
	done chan struct{}
	tok  mcpgateway.SignInToken
	err  error
}

// NewDelivery returns the delivery of sign-in tokens.
func NewDelivery(cfg DeliveryConfig) (*Delivery, error) {
	if cfg.DB == nil || cfg.Keys == nil || cfg.Recipient == nil {
		return nil, errors.New("mcpsignin: the delivery of sign-in tokens needs its database login and its keys")
	}
	if cfg.Holder == "" || len(cfg.Holder) > 253 {
		return nil, errors.New("mcpsignin: the delivery of sign-in tokens needs a lease holder name of 1 to 253 bytes")
	}
	if cfg.Lease <= 0 {
		cfg.Lease = DefaultLease
	}
	if cfg.Log == nil {
		cfg.Log = slog.New(slog.DiscardHandler)
	}
	if cfg.OnRefresh == nil {
		cfg.OnRefresh = func(string) {}
	}
	c := NewHTTPClient(cfg.Policy, cfg.TLS)
	return &Delivery{
		db: cfg.DB, keys: cfg.Keys, assertion: cfg.AssertionKeys, recipient: cfg.Recipient, client: c, disc: Discoverer{client: c},
		holder: cfg.Holder, lease: cfg.Lease, onRefresh: cfg.OnRefresh, log: cfg.Log, now: time.Now,
		opened: map[signInKey]opened{}, flights: map[flightKey]*flight{},
	}, nil
}

// refused is the clean error of a sign-in that cannot be used.
func refused(detail string) error { return &mcpgateway.SignInError{Detail: detail} }

// Token implements mcpgateway.SignInTokens.
func (d *Delivery) Token(ctx context.Context, org, server, resource string) (mcpgateway.SignInToken, error) {
	st, err := d.usable(ctx, org, server, resource)
	if err != nil {
		return mcpgateway.SignInToken{}, err
	}
	o, err := d.open(ctx, st)
	if err != nil {
		return mcpgateway.SignInToken{}, err
	}
	if !st.ExpiresAt.Valid || d.now().Add(RefreshBefore).Before(st.ExpiresAt.Time) {
		return o.token(), nil
	}
	return d.renew(ctx, st, o, false)
}

// Unauthorized implements mcpgateway.SignInTokens. The server answered 401 to rejected: the copy reads the row
// again and takes a newer token that another copy stored, or refreshes once (A1.5).
func (d *Delivery) Unauthorized(ctx context.Context, org, server, resource string, rejected mcpgateway.SignInToken) (mcpgateway.SignInToken, error) {
	st, err := d.usable(ctx, org, server, resource)
	if err != nil {
		return mcpgateway.SignInToken{}, err
	}
	o, err := d.open(ctx, st)
	if err != nil {
		return mcpgateway.SignInToken{}, err
	}
	if o.version > rejected.Version && o.access != rejected.Access {
		return o.token(), nil
	}
	return d.renew(ctx, st, o, true)
}

// Refused implements mcpgateway.SignInTokens: the server refused rejected for good, so a person must sign in again.
// The sign-in becomes `needs_sign_in` only while it is the row, the version and the resource of rejected (ADR 0096 A3.1).
func (d *Delivery) Refused(ctx context.Context, org, server, resource string, rejected mcpgateway.SignInToken, detail string) {
	var orgID, serverID, id pgtype.UUID
	if orgID.Scan(org) != nil || !orgID.Valid || serverID.Scan(server) != nil || !serverID.Valid || id.Scan(rejected.SignInID) != nil || !id.Valid {
		return
	}
	n, err := store.New(d.db).MarkMCPSignInRefused(context.WithoutCancel(ctx), store.MarkMCPSignInRefusedParams{
		OrgID: orgID, ID: id, McpServerID: serverID, RefreshVersion: rejected.Version, Resource: resource,
		LastError: pgtype.Text{String: detail, Valid: true},
	})
	switch {
	case err != nil:
		d.log.Error("mcp sign-in: the sign-in could not be set needs_sign_in", "org", org, "server", server, "error", err.Error())
	case n > 0:
		d.forget(signInKey{org: orgID, server: serverID})
		d.log.Info("mcp sign-in: a person must sign in again", "org", org, "server", server, "reason", detail)
	default:
		// The row is a newer sign-in, a newer version or another resource, or it is gone: it stays as it is.
		d.log.Info("mcp sign-in: the refused token is not the stored sign-in; the sign-in stays as it is",
			"org", org, "server", server, "reason", detail)
	}
}

func (o opened) token() mcpgateway.SignInToken {
	return mcpgateway.SignInToken{Access: o.access, Refresh: o.refresh, SignInID: o.id.String(), Version: o.version, KeyID: o.keyID}
}

// usable reads the state of the server's sign-in and checks that a token may be sent: the row is `active`, and its
// resource is the URL of the target (A1.5). On a changed URL it sets the sign-in `needs_sign_in`.
func (d *Delivery) usable(ctx context.Context, org, server, resource string) (store.GetMCPSignInStateForGatewayRow, error) {
	var orgID, serverID pgtype.UUID
	if orgID.Scan(org) != nil || !orgID.Valid || serverID.Scan(server) != nil || !serverID.Valid {
		return store.GetMCPSignInStateForGatewayRow{}, mcpgateway.ErrNoSignIn
	}
	k := signInKey{org: orgID, server: serverID}
	st, err := store.New(d.db).GetMCPSignInStateForGateway(ctx, store.GetMCPSignInStateForGatewayParams{OrgID: orgID, McpServerID: serverID})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		d.forget(k)
		return st, mcpgateway.ErrNoSignIn
	case err != nil:
		return st, fmt.Errorf("mcpsignin: read the sign-in of the server: %w", err)
	case st.Status != "active":
		d.forget(k)
		return st, refused(mcpgateway.SignInNotActive)
	case st.Resource != resource:
		// The token is for another URL (RFC 8707): it goes nowhere, and a person signs in again (A1.5).
		d.forget(k)
		d.markNeedsSignIn(ctx, orgID, st.ID, mcpgateway.SignInURLChanged)
		return st, refused(mcpgateway.SignInURLChanged)
	}
	return st, nil
}

// keyOf is the key of the sign-in of st.
func keyOf(st store.GetMCPSignInStateForGatewayRow) signInKey {
	return signInKey{org: st.OrgID, server: st.McpServerID}
}

// forget drops the opened tokens of k from memory.
func (d *Delivery) forget(k signInKey) {
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.opened, k)
}

// open gives the opened tokens of the version of st, from memory when this copy opened that version already.
func (d *Delivery) open(ctx context.Context, st store.GetMCPSignInStateForGatewayRow) (opened, error) {
	return d.openRow(ctx, st, st.RefreshVersion)
}

// openRow gives the opened tokens of the sign-in row of st at version, and reads and opens the row when this copy
// has not opened that version. The row can hold a newer version than asked for: the caller compares. Every token
// that it gives is of a row whose resource is the resource of st, which usable matched to the URL of the call
// (A1.5): a row that names another resource gives the clean error and no token.
func (d *Delivery) openRow(ctx context.Context, st store.GetMCPSignInStateForGatewayRow, version int64) (opened, error) {
	org, id, k := st.OrgID, st.ID, keyOf(st)
	d.mu.Lock()
	o, ok := d.opened[k]
	d.mu.Unlock()
	if ok && o.id == id && o.version == version && o.resource == st.Resource {
		return o, nil
	}
	row, err := store.New(d.db).GetMCPSignInTokensForGateway(ctx, store.GetMCPSignInTokensForGatewayParams{OrgID: org, ID: id})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return opened{}, refused(mcpgateway.SignInNotActive)
	case err != nil:
		return opened{}, fmt.Errorf("mcpsignin: read the tokens of the sign-in: %w", err)
	case row.Status != "active":
		return opened{}, refused(mcpgateway.SignInNotActive)
	case row.Resource != st.Resource:
		return opened{}, refused(mcpgateway.SignInURLChanged)
	}
	access, keyID, err := d.openToken(AccessTokenBinding(org.String(), id.String()), row.AccessToken)
	if err != nil {
		d.log.Warn("mcp sign-in: the access token does not open with the gateway keys", "org", org.String(), "sign_in", id.String())
		return opened{}, refused(mcpgateway.SignInUnreadable)
	}
	o = opened{id: id, version: row.RefreshVersion, resource: row.Resource, access: access, keyID: keyID}
	if len(row.RefreshToken) > 0 {
		if o.refresh, _, err = d.openToken(RefreshTokenBinding(org.String(), id.String()), row.RefreshToken); err != nil {
			d.log.Warn("mcp sign-in: the refresh token does not open with the gateway keys", "org", org.String(), "sign_in", id.String())
			return opened{}, refused(mcpgateway.SignInUnreadable)
		}
	}
	d.keep(k, o)
	return o, nil
}

// keep keeps o as the opened tokens of k, unless this copy holds a newer version already.
func (d *Delivery) keep(k signInKey, o opened) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if cur, ok := d.opened[k]; !ok || cur.id != o.id || cur.version <= o.version {
		d.opened[k] = o
	}
}

// openToken opens an envelope v2 of a sign-in token. The error names no byte of the envelope.
func (d *Delivery) openToken(b secretstore.Binding, raw []byte) (string, string, error) {
	var env secretstore.EnvelopeV2
	if len(raw) == 0 || json.Unmarshal(raw, &env) != nil {
		return "", "", errors.New("the token is not an envelope v2")
	}
	plain, err := d.keys.Open(b, env)
	if err != nil {
		return "", "", errors.New("the token does not open with the gateway keys")
	}
	keyID := env.RecipientKeyID
	if !secretstore.ValidRecipientKeyID(keyID) {
		keyID = ""
	}
	return string(plain), keyID, nil
}

// renew refreshes the token of st, or takes the token of a refresh of another copy. force is a refresh after a 401:
// the current token is not served again. Without force, a token that is still valid is served when the refresh
// cannot finish now (another copy holds the lease, the AS cannot be reached).
func (d *Delivery) renew(ctx context.Context, st store.GetMCPSignInStateForGatewayRow, cur opened, force bool) (mcpgateway.SignInToken, error) {
	valid := !force && (!st.ExpiresAt.Valid || d.now().Before(st.ExpiresAt.Time))
	if !st.HasRefreshToken.Bool {
		switch {
		case valid:
			return cur.token(), nil
		case force:
			return mcpgateway.SignInToken{}, refused(mcpgateway.SignInNoOther)
		}
		// The AS gave no refresh token, and the access token expired: runs park until a person signs in again (A2.2).
		d.markNeedsSignIn(ctx, st.OrgID, st.ID, mcpgateway.SignInExpired)
		return mcpgateway.SignInToken{}, refused(mcpgateway.SignInExpired)
	}
	tok, err := d.single(ctx, st, valid)
	var se *mcpgateway.SignInError
	switch {
	case err == nil:
		return tok, nil
	case errors.As(err, &se):
		return mcpgateway.SignInToken{}, err
	case valid:
		if !errors.Is(err, errLeaseBusy) {
			d.log.Warn("mcp sign-in: the refresh failed; the current token is served while it is valid", "org", st.OrgID.String(), "sign_in", st.ID.String(), "reason", err.Error())
		}
		return cur.token(), nil
	}
	d.log.Warn("mcp sign-in: the refresh failed", "org", st.OrgID.String(), "sign_in", st.ID.String(), "reason", err.Error())
	return mcpgateway.SignInToken{}, refused(mcpgateway.SignInRefreshFailed)
}

// errLeaseBusy is a refresh that another copy runs while this copy may serve its current token.
var errLeaseBusy = errors.New("another copy holds the refresh lease")

// single runs one refresh of the sign-in in this copy: a request that comes while it runs waits for it and takes
// its result.
func (d *Delivery) single(ctx context.Context, st store.GetMCPSignInStateForGatewayRow, canServe bool) (mcpgateway.SignInToken, error) {
	k := flightKey{signInKey: keyOf(st), resource: st.Resource, canServe: canServe}
	d.mu.Lock()
	f, running := d.flights[k]
	if !running {
		f = &flight{done: make(chan struct{})}
		d.flights[k] = f
	}
	d.mu.Unlock()
	if !running {
		go func() {
			// The refresh does not end with the request that started it: the other requests wait for it, and a
			// token that the AS sent is stored or revoked.
			f.tok, f.err = d.refresh(context.WithoutCancel(ctx), st, canServe)
			d.mu.Lock()
			delete(d.flights, k)
			d.mu.Unlock()
			close(f.done)
		}()
	}
	select {
	case <-f.done:
		return f.tok, f.err
	case <-ctx.Done():
		return mcpgateway.SignInToken{}, ctx.Err()
	}
}

// refresh takes the lease of the row and refreshes, or waits for the refresh of the copy that holds the lease and
// takes its token (A1.6). The metadata of the AS and the client are read before the lease, so the lease covers only
// the token request and the write. A copy waits at most the lease and the token request; a copy that may serve its
// current token does not wait.
func (d *Delivery) refresh(ctx context.Context, st store.GetMCPSignInStateForGatewayRow, canServe bool) (mcpgateway.SignInToken, error) {
	if canServe && d.leasedByOther(st) {
		return mcpgateway.SignInToken{}, errLeaseBusy
	}
	// The refresh token of the version that the lease is taken on: the lease UPDATE matches only that version, so
	// a copy never sends the refresh token of a newer sign-in.
	o, err := d.openRow(ctx, st, st.RefreshVersion)
	switch {
	case err != nil:
		return mcpgateway.SignInToken{}, err
	case o.version != st.RefreshVersion:
		return o.token(), nil // another copy or a sign-in again stored newer tokens
	case o.refresh == "":
		d.markNeedsSignIn(ctx, st.OrgID, st.ID, mcpgateway.SignInExpired)
		return mcpgateway.SignInToken{}, refused(mcpgateway.SignInExpired)
	}
	meta, err := d.disc.AuthServerMetadata(ctx, st.Issuer)
	if err != nil {
		d.onRefresh(RefreshError)
		return mcpgateway.SignInToken{}, fmt.Errorf("the metadata of the authorization server: %w", err)
	}
	cl, err := d.refreshClient(ctx, st, meta)
	if errors.Is(err, errClientChanged) {
		d.onRefresh(RefreshClientChanged)
		d.markNeedsSignIn(ctx, st.OrgID, st.ID, mcpgateway.SignInClientChanged)
		return mcpgateway.SignInToken{}, refused(mcpgateway.SignInClientChanged)
	} else if err != nil {
		d.onRefresh(RefreshError)
		return mcpgateway.SignInToken{}, err
	}
	q := store.New(d.db)
	deadline := d.now().Add(d.lease + RefreshTimeout)
	for {
		_, err := q.TakeMCPSignInLease(ctx, store.TakeMCPSignInLeaseParams{
			Holder: pgtype.Text{String: d.holder, Valid: true}, LeaseSeconds: d.lease.Seconds(),
			OrgID: st.OrgID, ID: st.ID, RefreshVersion: st.RefreshVersion,
		})
		if err == nil {
			return d.refreshHeld(ctx, st, o, meta, cl)
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return mcpgateway.SignInToken{}, fmt.Errorf("take the refresh lease: %w", err)
		}
		// No lease: the row changed, or another copy holds the lease.
		cur, err := q.GetMCPSignInStateForGateway(ctx, store.GetMCPSignInStateForGatewayParams{OrgID: st.OrgID, McpServerID: st.McpServerID})
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			return mcpgateway.SignInToken{}, refused(mcpgateway.SignInNotActive)
		case err != nil:
			return mcpgateway.SignInToken{}, fmt.Errorf("read the sign-in again: %w", err)
		case cur.Status != "active" || cur.ID != st.ID:
			return mcpgateway.SignInToken{}, refused(mcpgateway.SignInNotActive)
		case cur.Resource != st.Resource:
			// A sign-in for another URL: its tokens go only to that URL (A1.5).
			return mcpgateway.SignInToken{}, refused(mcpgateway.SignInURLChanged)
		case cur.RefreshVersion != st.RefreshVersion:
			// Another copy stored new tokens, or a person signed in again: use them.
			o, err := d.openRow(ctx, cur, cur.RefreshVersion)
			if err != nil {
				return mcpgateway.SignInToken{}, err
			}
			return o.token(), nil
		case canServe:
			return mcpgateway.SignInToken{}, errLeaseBusy
		case d.now().After(deadline):
			return mcpgateway.SignInToken{}, errors.New("the refresh lease of another copy did not end")
		}
		t := time.NewTimer(leasePoll)
		select {
		case <-t.C:
		case <-ctx.Done():
			t.Stop()
			return mcpgateway.SignInToken{}, ctx.Err()
		}
	}
}

// leasedByOther says the row of st has a lease of another copy that has not run out.
func (d *Delivery) leasedByOther(st store.GetMCPSignInStateForGatewayRow) bool {
	return st.LeaseHolder.Valid && st.LeaseHolder.String != d.holder && st.LeaseUntil.Valid && d.now().Before(st.LeaseUntil.Time)
}

// heldLimit bounds the token request under the lease: at most RefreshTimeout, and less than the lease, so the copy
// writes before another copy can take the lease.
func (d *Delivery) heldLimit() time.Duration {
	return min(RefreshTimeout, d.lease-d.lease/4)
}

// refreshHeld refreshes the sign-in under the lease that this copy holds: the token request outside any
// transaction, then one UPDATE that stores the new tokens only while the row is `active` and this copy still holds
// the lease. New tokens that are not stored are revoked and not used (A1.6).
func (d *Delivery) refreshHeld(ctx context.Context, st store.GetMCPSignInStateForGatewayRow, o opened, meta *oauthex.AuthServerMeta, cl gatewayClient) (tok mcpgateway.SignInToken, err error) {
	q := store.New(d.db)
	held := true
	defer func() {
		if held {
			// The lease is given back, so another copy can refresh at once.
			_ = q.ReleaseMCPSignInLease(context.WithoutCancel(ctx), store.ReleaseMCPSignInLeaseParams{
				OrgID: st.OrgID, ID: st.ID, Holder: pgtype.Text{String: d.holder, Valid: true},
			})
		}
	}()
	got, oauthErr, err := d.tokenRequest(ctx, meta, cl, o.refresh, st.Resource)
	switch {
	case oauthErr == "invalid_grant":
		// The refresh token is spent or the grant ended (OAuth 2.1 section 4.3.1): a person signs in again.
		held = false
		d.onRefresh(RefreshInvalidGrant)
		d.markNeedsSignIn(ctx, st.OrgID, st.ID, mcpgateway.SignInGrantEnded)
		return tok, refused(mcpgateway.SignInGrantEnded)
	case err != nil:
		d.onRefresh(RefreshError)
		if ce, ok := errors.AsType[*clientRefusedError](err); ok && ce.key != "" {
			// No person waits for a refresh: the log names the RSA key that the AS does not have (#1964).
			d.log.Warn("mcp sign-in: the authorization server refused the client assertion of an RSA key",
				"org", st.OrgID.String(), "sign_in", st.ID.String(), "x5t_s256", ce.key)
		}
		return tok, err
	}
	version, err := d.storeRefresh(ctx, q, st, got)
	if errors.Is(err, pgx.ErrNoRows) {
		// The row is gone, not `active`, or another copy or a sign-in again took the lease: the new tokens are not
		// used, and they are revoked (A1.6).
		held = false
		d.onRefresh(RefreshNotStored)
		d.log.Warn("mcp sign-in: a refresh was not stored; its tokens are revoked", "org", st.OrgID.String(), "sign_in", st.ID.String())
		revokeTokens(ctx, d.client, d.log, meta, cl, got)
		return d.after(ctx, st)
	} else if err != nil {
		d.onRefresh(RefreshError)
		d.log.Warn("mcp sign-in: a refresh could not be stored; its tokens are revoked", "org", st.OrgID.String(), "sign_in", st.ID.String())
		revokeTokens(ctx, d.client, d.log, meta, cl, got)
		return tok, err
	}
	held = false
	d.onRefresh(RefreshOK)
	n := opened{id: st.ID, version: version, resource: st.Resource, access: got.access, refresh: got.refresh, keyID: o.keyID}
	if n.refresh == "" {
		n.refresh = o.refresh // the AS did not rotate it, and the row keeps it
	}
	if pub, perr := d.recipient.Current(); perr == nil {
		n.keyID = pub.ID()
	}
	d.keep(keyOf(st), n)
	return n.token(), nil
}

// after is the token of the sign-in after a refresh of this copy was not stored: the token that another copy or a
// sign-in again stored, or the clean error.
func (d *Delivery) after(ctx context.Context, st store.GetMCPSignInStateForGatewayRow) (mcpgateway.SignInToken, error) {
	cur, err := store.New(d.db).GetMCPSignInStateForGateway(ctx, store.GetMCPSignInStateForGatewayParams{OrgID: st.OrgID, McpServerID: st.McpServerID})
	switch {
	case err != nil || cur.Status != "active" || cur.ID != st.ID || cur.RefreshVersion == st.RefreshVersion:
		return mcpgateway.SignInToken{}, refused(mcpgateway.SignInNotActive)
	case cur.Resource != st.Resource:
		return mcpgateway.SignInToken{}, refused(mcpgateway.SignInURLChanged)
	}
	o, err := d.openRow(ctx, cur, cur.RefreshVersion)
	if err != nil {
		return mcpgateway.SignInToken{}, err
	}
	return o.token(), nil
}

// storeRefresh seals the new tokens to the active gateway key for the row and writes them with the lease check.
func (d *Delivery) storeRefresh(ctx context.Context, q *store.Queries, st store.GetMCPSignInStateForGatewayRow, got token) (int64, error) {
	pub, err := d.recipient.Current()
	if errors.Is(err, gatewaykeys.ErrNoActiveKey) {
		return 0, errors.New("no active gateway key to seal the refreshed tokens to")
	} else if err != nil {
		return 0, fmt.Errorf("gateway recipient key: %w", err)
	}
	org, id := st.OrgID.String(), st.ID.String()
	access, err := sealJSON(pub, AccessTokenBinding(org, id), got.access)
	if err != nil {
		return 0, err
	}
	p := store.StoreMCPSignInRefreshParams{
		AccessToken: access, OrgID: st.OrgID, ID: st.ID, Holder: pgtype.Text{String: d.holder, Valid: true},
	}
	if got.refresh != "" {
		if p.RefreshToken, err = sealJSON(pub, RefreshTokenBinding(org, id), got.refresh); err != nil {
			return 0, err
		}
	}
	if !got.expiry.IsZero() {
		p.ExpiresAt = pgtype.Timestamptz{Time: got.expiry, Valid: true}
	}
	if len(got.scopes) > 0 {
		p.Scopes = got.scopes
	}
	return q.StoreMCPSignInRefresh(ctx, p)
}

// errClientChanged is a sign-in whose OAuth client is not the client of the org at the issuer any more.
var errClientChanged = errors.New("the OAuth client of the sign-in is not the client of the org any more")

// refreshClient is the client that the refresh token of st was issued to (signInClient).
func (d *Delivery) refreshClient(ctx context.Context, st store.GetMCPSignInStateForGatewayRow, meta *oauthex.AuthServerMeta) (gatewayClient, error) {
	return signInClient(ctx, d.db, d.keys, d.assertion, st.OrgID, st.ClientID, meta)
}

// signInClient is the client that the tokens of a sign-in were issued to (RFC 6749 section 6): the client ID that the
// sign-in stored. It is the org's client of the issuer when that client has the same client ID, with its method and
// its secret; else the install's CIMD client, a public client. Another client ID is errClientChanged.
func signInClient(ctx context.Context, db store.DBTX, keys *secretstore.RecipientKeyring, assertion AssertionKeys, org pgtype.UUID, clientID pgtype.Text,
	meta *oauthex.AuthServerMeta,
) (gatewayClient, error) {
	if !clientID.Valid || clientID.String == "" {
		return gatewayClient{}, errClientChanged
	}
	row, err := store.New(db).GetMCPOAuthClientForGateway(ctx, store.GetMCPOAuthClientForGatewayParams{OrgID: org, Issuer: meta.Issuer})
	switch {
	case err == nil && row.ClientID == clientID.String && row.TokenEndpointAuthMethod == AuthPrivateKeyJWT && !accepts(meta, AuthPrivateKeyJWT):
		// As at the start (storedChoice): no assertion to a server that does not list private_key_jwt any more.
		return gatewayClient{}, errors.New("the authorization server does not list private_key_jwt any more")
	case err == nil && row.ClientID == clientID.String:
		cl := gatewayClient{
			ClientChoice: ClientChoice{Kind: ClientStored, ClientID: row.ClientID, AuthMethod: row.TokenEndpointAuthMethod},
			keys:         assertion, audience: row.AssertionAudience, keyType: row.AssertionKey,
		}
		if secretMethod(row.TokenEndpointAuthMethod) {
			var env secretstore.EnvelopeV2
			if len(row.ClientSecret) == 0 || json.Unmarshal(row.ClientSecret, &env) != nil {
				return gatewayClient{}, errors.New("the client has no usable secret")
			}
			plain, err := keys.Open(ClientSecretBinding(org.String(), row.ID.String()), env)
			if err != nil {
				return gatewayClient{}, errors.New("the client secret does not open with the gateway keys")
			}
			cl.secret = string(plain)
		}
		return cl, nil
	case err != nil && !errors.Is(err, pgx.ErrNoRows):
		return gatewayClient{}, fmt.Errorf("read the client of the issuer: %w", err)
	case cimdClientID(clientID.String):
		return gatewayClient{ClientChoice: ClientChoice{Kind: ClientCIMD, ClientID: clientID.String, AuthMethod: AuthNone}}, nil
	}
	return gatewayClient{}, errClientChanged
}

// cimdClientID says id is the CIMD client ID of an install: the document URL under an https origin (CIMDClientID).
func cimdClientID(id string) bool {
	u, err := url.Parse(id)
	return err == nil && u.Scheme == "https" && u.Host != "" && u.Path == CIMDPath && u.RawQuery == "" && u.Fragment == "" &&
		u.User == nil && CIMDClientID("https://"+u.Host) == id
}

// tokenAnswer is the answer of a token endpoint (RFC 6749 sections 5.1 and 5.2).
type tokenAnswer struct {
	AccessToken  string `json:"access_token"`
	TokenType    string `json:"token_type"`
	RefreshToken string `json:"refresh_token"`
	ExpiresIn    int64  `json:"expires_in"`
	Scope        string `json:"scope"`
	Error        string `json:"error"`
}

// tokenRequest sends the refresh request (RFC 6749 section 6) with the resource (RFC 8707) and the client
// authentication of cl. It returns the error code of an error answer (RFC 6749 section 5.2) apart. No error quotes
// the answer.
func (d *Delivery) tokenRequest(ctx context.Context, meta *oauthex.AuthServerMeta, cl gatewayClient, refresh, resource string) (token, string, error) {
	form := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refresh}, "resource": {resource}}
	basic, err := cl.authenticate(form, meta)
	if err != nil {
		return token{}, "", fmt.Errorf("the client authentication cannot be made: %w", err)
	}
	rctx, cancel := context.WithTimeout(ctx, d.heldLimit())
	defer cancel()
	// The endpoint is from the checked metadata of the issuer, and the client dials through the URL policy.
	req, err := http.NewRequestWithContext(rctx, http.MethodPost, meta.TokenEndpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return token{}, "", errors.New("the refresh request could not be made")
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	if basic {
		cl.basicAuth(req)
	}
	resp, err := d.client.Do(req)
	if err != nil {
		return token{}, "", errors.New("the token endpoint could not be reached")
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxTokenAnswer+1))
	if err != nil || len(raw) > maxTokenAnswer {
		return token{}, "", errors.New("the answer of the token endpoint could not be read")
	}
	defer clear(raw)
	var a tokenAnswer
	jsonErr := json.Unmarshal(raw, &a)
	if resp.StatusCode != http.StatusOK {
		if jsonErr == nil && (resp.StatusCode == http.StatusBadRequest || resp.StatusCode == http.StatusUnauthorized) && a.Error != "" {
			code := a.Error
			if code == "invalid_client" {
				return token{}, "other", &clientRefusedError{status: resp.StatusCode, key: assertionX5t(form.Get("client_assertion"))}
			}
			if code != "invalid_grant" {
				code = "other"
			}
			return token{}, code, fmt.Errorf("the token endpoint answered %d", resp.StatusCode)
		}
		return token{}, "", fmt.Errorf("the token endpoint answered %d", resp.StatusCode)
	}
	if mt, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type")); err != nil || mt != "application/json" {
		return token{}, "", errors.New("the answer of the token endpoint is not application/json")
	}
	switch {
	case jsonErr != nil:
		return token{}, "", errors.New("the answer of the token endpoint is not a token answer")
	case a.AccessToken == "" || hasControl(a.AccessToken) || hasControl(a.RefreshToken):
		return token{}, "", errors.New("the token endpoint gave no usable access token")
	case !strings.EqualFold(a.TokenType, "bearer"):
		// token_type is required (RFC 6749 section 5.1).
		return token{}, "", errors.New("the token endpoint gave no bearer access token")
	}
	out := token{access: a.AccessToken, refresh: a.RefreshToken, scopes: strings.Fields(a.Scope)}
	if a.ExpiresIn > 0 {
		// Held to one year, so a large value cannot overflow the duration.
		out.expiry = d.now().Add(time.Duration(min(a.ExpiresIn, maxExpiresIn)) * time.Second)
	}
	return out, "", nil
}

// markNeedsSignIn sets an `active` sign-in `needs_sign_in` with a fixed last error: a person must sign in again. A
// failure is logged; the call gets the clean error all the same.
func (d *Delivery) markNeedsSignIn(ctx context.Context, org, id pgtype.UUID, detail string) {
	_, err := store.New(d.db).MarkMCPSignInNeedsSignIn(context.WithoutCancel(ctx), store.MarkMCPSignInNeedsSignInParams{
		OrgID: org, ID: id, LastError: pgtype.Text{String: detail, Valid: true},
	})
	if err != nil {
		d.log.Error("mcp sign-in: the sign-in could not be set needs_sign_in", "org", org.String(), "sign_in", id.String(), "error", err.Error())
		return
	}
	d.log.Info("mcp sign-in: a person must sign in again", "org", org.String(), "sign_in", id.String(), "reason", detail)
}
