// SPDX-License-Identifier: Apache-2.0

package mcpsignin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/stateracloud/koinon/internal/audit"
	"github.com/stateracloud/koinon/internal/db/store"
	"github.com/stateracloud/koinon/internal/gateway/signinroute"
	"github.com/stateracloud/koinon/internal/secretstore"
)

// Revocation and delete of a sign-in (ADR 0096 A4; issue #1803). koinon-api sets the row `revoked`, asks the
// gateway to revoke the tokens at the authorization server (RFC 7009), and deletes the row whatever the result. A
// failed revocation is audited and leaves a warning that the Servers page shows until an admin dismisses it.

// The reason class of a failed revocation when koinon-api did not get a result from the gateway (A4.3). The other
// classes are the results of signinroute.
const RevokeGatewayUnavailable = "gateway_unavailable"

// revokeCallLimit bounds the revocation call to the gateway: the discovery of the AS metadata and two RFC 7009
// requests. The client of the call has the same limit (signinroute.DefaultRevokeTimeout).
const revokeCallLimit = signinroute.DefaultRevokeTimeout

// refuseNotRevoked is a revocation of a sign-in that koinon-api did not set `revoked` first.
var refuseNotRevoked = &signinroute.Refusal{Status: http.StatusConflict, Reason: signinroute.ReasonBadRequest}

// refuseNoSignIn is a revocation of a sign-in that does not exist.
var refuseNoSignIn = &signinroute.Refusal{Status: http.StatusNotFound, Reason: signinroute.ReasonNotFound}

// Revoke revokes the tokens of a `revoked` sign-in at its authorization server (A4.1). The gateway does not take the
// lease: the status `revoked` already keeps every refresh from storing tokens (A1.6). It sends an RFC 7009 request
// for the refresh token, then for the access token, as the client that the sign-in stored, to the
// revocation_endpoint of the checked metadata of the stored issuer. The answer is a result class, never a token or a
// text of the AS. It deletes nothing: koinon-api deletes the row.
func (g *Gateway) Revoke(ctx context.Context, in signinroute.RevokeRequest) (signinroute.RevokeResponse, error) {
	var org, id pgtype.UUID
	if org.Scan(in.OrgID) != nil || !org.Valid || id.Scan(in.SignInID) != nil || !id.Valid {
		return signinroute.RevokeResponse{}, refuseBadRequest
	}
	row, err := store.New(g.db).GetMCPSignInForRevocation(ctx, store.GetMCPSignInForRevocationParams{OrgID: org, ID: id})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return signinroute.RevokeResponse{}, refuseNoSignIn
	case err != nil:
		return signinroute.RevokeResponse{}, fmt.Errorf("mcpsignin: read the sign-in to revoke: %w", err)
	case row.Status != "revoked":
		return signinroute.RevokeResponse{}, refuseNotRevoked
	}
	log := g.log.With("org", org.String(), "sign_in", id.String())
	result := func(r string) (signinroute.RevokeResponse, error) {
		log.Info("mcp sign-in: revocation", "result", r)
		return signinroute.RevokeResponse{Result: r}, nil
	}
	if len(row.AccessToken) == 0 && len(row.RefreshToken) == 0 {
		return result(signinroute.RevokeConfirmed) // nothing to revoke
	}
	var tok token
	if tok.access, err = g.openSignInToken(AccessTokenBinding(org.String(), id.String()), row.AccessToken); err == nil {
		tok.refresh, err = g.openSignInToken(RefreshTokenBinding(org.String(), id.String()), row.RefreshToken)
	}
	if err != nil {
		log.Warn("mcp sign-in: the tokens to revoke do not open with the gateway keys")
		return result(signinroute.RevokeUnreachable)
	}
	// The revocation does not stop when koinon-api leaves the call (it deletes the row in every case), but it ends
	// at the deadline of that call, or at the revoke limit when the call has none.
	deadline, ok := ctx.Deadline()
	if !ok {
		deadline = time.Now().Add(g.revokeLimit)
	}
	ctx, cancel := context.WithDeadline(context.WithoutCancel(ctx), deadline)
	defer cancel()
	meta, err := g.disc.AuthServerMetadata(ctx, row.Issuer)
	if err != nil {
		log.Warn("mcp sign-in: the metadata of the authorization server cannot be used for the revocation", "reason", err.Error())
		return result(signinroute.RevokeUnreachable)
	}
	cl, err := signInClient(ctx, g.db, g.keys, g.assertion, org, row.ClientID, meta)
	if err != nil {
		log.Warn("mcp sign-in: the client of the sign-in cannot be used for the revocation", "reason", err.Error())
		return result(signinroute.RevokeUnreachable)
	}
	return result(revokeAt(ctx, g.client, meta, cl, tok))
}

// openSignInToken opens the envelope v2 of a sign-in token; an empty column is "".
func (g *Gateway) openSignInToken(b secretstore.Binding, raw []byte) (string, error) {
	if len(raw) == 0 {
		return "", nil
	}
	var env secretstore.EnvelopeV2
	if err := json.Unmarshal(raw, &env); err != nil {
		return "", errors.New("the token is not an envelope v2")
	}
	plain, err := g.keys.Open(b, env)
	if err != nil {
		return "", errors.New("the token does not open with the gateway keys")
	}
	return string(plain), nil
}

// Revocation is the result of the revocation and delete of a sign-in in koinon-api.
type Revocation struct {
	SignInID, ServerID, Issuer string
	// Result is signinroute.RevokeConfirmed, a failed class of signinroute, or RevokeGatewayUnavailable.
	Result string
	// Warning is set when the AS did not confirm the revocation (A4.3).
	Warning *RevocationWarning
}

// Confirmed says the AS confirmed the revocation.
func (r Revocation) Confirmed() bool { return r.Result == signinroute.RevokeConfirmed }

// RevocationWarning is a failed revocation that the Servers page shows until an admin dismisses it (A4.3). It names
// no token.
type RevocationWarning struct {
	ID, ServerID, ServerName, Issuer, IssuerHost, Reason string
	CreatedAt                                            time.Time
	// Text is the warning for the operator, with the provider named.
	Text string
}

// WarningText is the text of A4.3 for a failed revocation at issuer.
func WarningText(issuer string) string {
	return "Koinon deleted its copy of this sign-in, but " + issuer + " did not confirm the revocation. Revoke Koinon's access at " +
		issuer + " by hand."
}

func warningOf(r store.McpSignInRevocationWarning) RevocationWarning {
	w := RevocationWarning{
		ID: r.ID.String(), ServerID: r.McpServerID.String(), ServerName: r.ServerName, Issuer: r.Issuer, Reason: r.Reason,
		CreatedAt: r.CreatedAt.Time, Text: WarningText(r.Issuer),
	}
	if u, err := url.Parse(r.Issuer); err == nil {
		w.IssuerHost = u.Host
	}
	return w
}

// Revoke revokes and deletes a sign-in of the org (A4.1, A4.2): it sets the row `revoked`, asks the gateway to revoke
// the tokens, and deletes the row whatever the result, with the audit events and, on a failure, the warning. A
// sign-in that does not exist is ErrNotFound.
func (f *Flows) Revoke(ctx context.Context, org pgtype.UUID, actor audit.Actor, signInID string) (Revocation, error) {
	var id pgtype.UUID
	if id.Scan(signInID) != nil || !id.Valid {
		return Revocation{}, ErrNotFound
	}
	return f.revoke(ctx, org, actor, id)
}

// RevokeServer revokes and deletes every sign-in of a server: a deleted server revokes at the provider first (A4.1).
// ok is false when the server has no sign-in.
func (f *Flows) RevokeServer(ctx context.Context, org pgtype.UUID, actor audit.Actor, serverID string) (r Revocation, ok bool, err error) {
	var server pgtype.UUID
	if server.Scan(serverID) != nil || !server.Valid {
		return Revocation{}, false, nil
	}
	ids, err := store.New(f.cfg.DB).ListMCPSignInIDsOfServer(ctx, store.ListMCPSignInIDsOfServerParams{OrgID: org, McpServerID: server})
	if err != nil {
		return Revocation{}, false, err
	}
	// Every sign-in to the server is revoked: the delete of the server removes each row. The first failure stops the
	// delete. The result is the first revocation with a warning, else the first one; every warning is also kept.
	for _, id := range ids {
		one, err := f.revoke(ctx, org, actor, id)
		switch {
		case errors.Is(err, ErrNotFound):
			continue // another revocation deleted it in between
		case err != nil:
			return Revocation{}, false, err
		}
		if !ok || (r.Warning == nil && one.Warning != nil) {
			r = one
		}
		ok = true
	}
	return r, ok, nil
}

// RevokeAll revokes and deletes every sign-in of the org: the "revoke all sign-ins" step of the compromise runbook
// (section 4, A4.2). It goes on after a failure and returns the first error with the results it has.
func (f *Flows) RevokeAll(ctx context.Context, org pgtype.UUID, actor audit.Actor) ([]Revocation, error) {
	ids, err := store.New(f.cfg.DB).ListMCPSignInIDs(ctx, org)
	if err != nil {
		return nil, err
	}
	var (
		out   []Revocation
		first error
	)
	for _, id := range ids {
		r, err := f.revoke(ctx, org, actor, id)
		switch {
		case errors.Is(err, ErrNotFound):
		case err != nil && first == nil:
			first = err
		case err == nil:
			out = append(out, r)
		}
	}
	return out, first
}

func (f *Flows) revoke(ctx context.Context, org pgtype.UUID, actor audit.Actor, id pgtype.UUID) (Revocation, error) {
	q := store.New(f.cfg.DB)
	// From now on no refresh starts, and a refresh or a sign-in in flight cannot store its tokens (A1.6, A4.1).
	row, err := q.MarkMCPSignInRevoked(ctx, store.MarkMCPSignInRevokedParams{OrgID: org, ID: id})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return Revocation{}, ErrNotFound
	case err != nil:
		return Revocation{}, err
	}
	name, err := q.GetMCPServerNameForSignIn(context.WithoutCancel(ctx), store.GetMCPServerNameForSignInParams{OrgID: org, ID: row.McpServerID})
	if err != nil {
		f.cfg.Log.WarnContext(ctx, "mcp sign-in: the name of the server of a revoked sign-in could not be read", "org", org.String(), "sign_in", id.String(), "err", err)
		name = "unknown"
	}
	out := Revocation{SignInID: id.String(), ServerID: row.McpServerID.String(), Issuer: row.Issuer, Result: RevokeGatewayUnavailable}
	if f.cfg.Gateway != nil {
		// The call and the delete do not end with the request: the row is deleted in every case.
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), revokeCallLimit)
		res, err := f.cfg.Gateway.Revoke(cctx, signinroute.RevokeRequest{OrgID: org.String(), SignInID: id.String()})
		cancel()
		switch {
		case err != nil:
			f.cfg.Log.WarnContext(ctx, "mcp sign-in: the gateway did not revoke the sign-in", "org", org.String(), "sign_in", id.String())
		case validRevokeResult(res.Result):
			out.Result = res.Result
		}
	}
	before := map[string]any{
		"serverId": row.McpServerID.String(), "issuer": row.Issuer, "resource": row.Resource, "scopes": row.Scopes,
		"renewable": row.HasRefreshToken.Bool,
	}
	if row.SignedInBy.Valid {
		before["signedInBy"] = row.SignedInBy.String()
	}
	var removedBy pgtype.UUID
	if actor.Kind == audit.KindUser {
		_ = removedBy.Scan(actor.ID)
	}
	dctx := context.WithoutCancel(ctx)
	_, err = audit.InTx(dctx, f.cfg.DB, func(q *store.Queries, b audit.Batch) error {
		n, err := q.DeleteMCPSignIn(dctx, store.DeleteMCPSignInParams{OrgID: org, ID: id})
		if err != nil {
			return err
		}
		if n == 0 {
			return ErrNotFound // another revocation deleted it first, and wrote the events
		}
		b.Org(audit.Event{
			Org: org, Actor: actor, Action: "mcp_sign_in.revoke", TargetKind: "mcp_sign_in", TargetID: id.String(),
			Before: before, After: map[string]any{"revocation": out.Result},
		})
		if out.Confirmed() {
			return nil
		}
		w, err := q.CreateMCPSignInRevocationWarning(dctx, store.CreateMCPSignInRevocationWarningParams{
			OrgID: org, McpServerID: row.McpServerID, ServerName: name, Issuer: row.Issuer, Reason: out.Result, RemovedBy: removedBy,
		})
		if err != nil {
			return err
		}
		ww := warningOf(w)
		out.Warning = &ww
		b.Org(audit.Event{
			Org: org, Actor: actor, Action: "mcp_sign_in.revocation_failed", TargetKind: "mcp_sign_in", TargetID: id.String(),
			After: map[string]any{"serverId": row.McpServerID.String(), "issuer": row.Issuer, "reason": out.Result},
		})
		return nil
	})
	if errors.Is(err, ErrNotFound) {
		return Revocation{}, ErrNotFound
	} else if err != nil {
		return Revocation{}, fmt.Errorf("mcpsignin: delete the sign-in: %w", err)
	}
	return out, nil
}

// validRevokeResult says r is a result of the gateway.
func validRevokeResult(r string) bool {
	switch r {
	case signinroute.RevokeConfirmed, signinroute.RevokeNoEndpoint, signinroute.RevokeUnreachable, signinroute.RevokeErrorResponse:
		return true
	}
	return false
}

// Warnings are the warnings of failed revocations of the org, newest first.
func (f *Flows) Warnings(ctx context.Context, org pgtype.UUID) ([]RevocationWarning, error) {
	rows, err := store.New(f.cfg.DB).ListMCPSignInRevocationWarnings(ctx, org)
	if err != nil {
		return nil, err
	}
	out := make([]RevocationWarning, 0, len(rows))
	for _, r := range rows {
		out = append(out, warningOf(r))
	}
	return out, nil
}

// DismissWarning deletes a warning of the org, with its audit event. A warning that does not exist is ErrNotFound.
func (f *Flows) DismissWarning(ctx context.Context, org pgtype.UUID, actor audit.Actor, warningID string) error {
	var id pgtype.UUID
	if id.Scan(warningID) != nil || !id.Valid {
		return ErrNotFound
	}
	_, err := audit.InTx(ctx, f.cfg.DB, func(q *store.Queries, b audit.Batch) error {
		w, err := q.DeleteMCPSignInRevocationWarning(ctx, store.DeleteMCPSignInRevocationWarningParams{OrgID: org, ID: id})
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		} else if err != nil {
			return err
		}
		b.Org(audit.Event{
			Org: org, Actor: actor, Action: "mcp_sign_in.revocation_warning.dismiss", TargetKind: "mcp_sign_in_revocation_warning",
			TargetID: id.String(), Before: map[string]any{"serverId": w.McpServerID.String(), "issuer": w.Issuer, "reason": w.Reason},
		})
		return nil
	})
	return err
}
