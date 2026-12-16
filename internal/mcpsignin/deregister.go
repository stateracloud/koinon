// SPDX-License-Identifier: Apache-2.0

package mcpsignin

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/stateracloud/koinon/internal/db/store"
	"github.com/stateracloud/koinon/internal/gateway/signinroute"
)

// The delete of a DCR client (ADR 0096, amendment of 2026-12-16 for #1856). koinon-api asks the gateway to delete
// the client at its authorization server (RFC 7592 section 2.3), then deletes its row whatever the result. Only
// the gateway opens the registration access token.

// DeregisterGatewayUnavailable is the result of a deregistration when koinon-api did not get a result from the
// gateway. The other results are those of signinroute.
const DeregisterGatewayUnavailable = "gateway_unavailable"

// refuseNoClientRow is a deregistration of a client that does not exist.
var refuseNoClientRow = &signinroute.Refusal{Status: http.StatusNotFound, Reason: signinroute.ReasonNotFound}

// refuseNotDCR is a deregistration of a client that an admin entered: the gateway did not register it.
var refuseNotDCR = &signinroute.Refusal{Status: http.StatusConflict, Reason: signinroute.ReasonBadRequest}

// maxDeregisterAnswer is the most of the answer of a client configuration endpoint that the gateway reads. It reads
// the answer only to end the request.
const maxDeregisterAnswer = 4 << 10

// Deregister deletes a client that the gateway registered by DCR at its authorization server: an RFC 7592 DELETE to
// the client configuration endpoint, with the registration access token as a bearer token. A client without a
// registration access token or a client configuration endpoint gives DeregisterNotOffered and no request. The
// answer is a result class, never a token or a text of the AS. It deletes nothing: koinon-api deletes the row.
func (g *Gateway) Deregister(ctx context.Context, in signinroute.DeregisterRequest) (signinroute.DeregisterResponse, error) {
	var org, id pgtype.UUID
	if org.Scan(in.OrgID) != nil || !org.Valid || id.Scan(in.ClientRowID) != nil || !id.Valid {
		return signinroute.DeregisterResponse{}, refuseBadRequest
	}
	row, err := store.New(g.db).GetMCPOAuthClientForDeregistration(ctx, store.GetMCPOAuthClientForDeregistrationParams{OrgID: org, ID: id})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return signinroute.DeregisterResponse{}, refuseNoClientRow
	case err != nil:
		return signinroute.DeregisterResponse{}, fmt.Errorf("mcpsignin: read the client to deregister: %w", err)
	case row.Source != "dcr":
		return signinroute.DeregisterResponse{}, refuseNotDCR
	}
	log := g.log.With("org", org.String(), "client", id.String())
	result := func(r string) (signinroute.DeregisterResponse, error) {
		log.Info("mcp sign-in: deregistration", "result", r)
		return signinroute.DeregisterResponse{Result: r}, nil
	}
	if len(row.RegistrationAccessToken) == 0 || !row.RegistrationClientUri.Valid || !httpsURL(row.RegistrationClientUri.String) {
		return result(signinroute.DeregisterNotOffered)
	}
	rat, err := g.open(RegistrationAccessTokenBinding(org.String(), id.String()), row.RegistrationAccessToken)
	if err != nil {
		log.Warn("mcp sign-in: the registration access token does not open with the gateway keys")
		return result(signinroute.DeregisterUnreachable)
	}
	defer clear(rat)
	// The delete does not stop when koinon-api leaves the call (it deletes the row in every case). It ends at the
	// token request limit, or earlier at the deadline of the call when the call has a shorter one.
	deadline, ok := ctx.Deadline()
	if !ok || time.Until(deadline) > tokenRequestLimit {
		deadline = time.Now().Add(tokenRequestLimit)
	}
	ctx, cancel := context.WithDeadline(context.WithoutCancel(ctx), deadline)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, row.RegistrationClientUri.String, nil)
	if err != nil {
		return result(signinroute.DeregisterUnreachable)
	}
	req.Header.Set("Authorization", "Bearer "+string(rat))
	resp, err := g.client.Do(req)
	if err != nil {
		log.Warn("mcp sign-in: the client configuration endpoint could not be reached")
		return result(signinroute.DeregisterUnreachable)
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxDeregisterAnswer))
	_ = resp.Body.Close()
	// RFC 7592 section 2.3: 204 No Content. Some servers answer 200.
	if resp.StatusCode != http.StatusNoContent && resp.StatusCode != http.StatusOK {
		log.Warn("mcp sign-in: the client configuration endpoint refused the delete", "status", resp.StatusCode)
		return result(signinroute.DeregisterErrorResponse)
	}
	return result(signinroute.DeregisterDeleted)
}
