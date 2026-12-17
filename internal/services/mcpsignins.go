// SPDX-License-Identifier: Apache-2.0

package services

import (
	"context"
	"errors"

	connect "connectrpc.com/connect/v2"
	"google.golang.org/protobuf/types/known/timestamppb"

	mcpserverv1alpha1 "github.com/stateracloud/koinon/internal/gen/koinon/mcpserver/v1alpha1"
	"github.com/stateracloud/koinon/internal/mcpservers"
	"github.com/stateracloud/koinon/internal/mcpsignin"
)

// The sign-in RPCs of McpServerService (ADR 0096 A2, issue #1799). An org admin signs the org in; koinon-gateway
// redeems the code, so no token passes here.

// signInReasons are the refusals of a start that the person can act on. Each text is safe to show: none quotes
// what a server sent.
var signInReasons = []error{
	mcpsignin.ErrServerRemoved, mcpsignin.ErrCallbackURL, mcpsignin.ErrAuthorizationURL, mcpsignin.ErrNoCodeFlow,
	mcpsignin.ErrGatewayRefused, mcpsignin.ErrClientSecretLost, mcpsignin.ErrNotHTTPS, mcpsignin.ErrNoResourceMetadata, mcpsignin.ErrResourceMismatch,
	mcpsignin.ErrNoAuthServer, mcpsignin.ErrNoAuthServerMetadata, mcpsignin.ErrIssuerMismatch, mcpsignin.ErrNoPKCE,
}

// signInError maps an error of mcpsignin to its connect code.
func (s *Server) signInError(err error) error {
	switch {
	case errors.Is(err, mcpsignin.ErrSignInOff):
		// Refused as an OAuth MCP server is refused when it is added, until slice 9 of #237 turns both on.
		return s.mcpError(&mcpservers.InvalidError{Msg: mcpservers.OAuthMessage})
	case errors.Is(err, mcpsignin.ErrNotFound):
		return connect.NewError(connect.CodeNotFound, "not found")
	case errors.Is(err, mcpsignin.ErrNoGateway), errors.Is(err, mcpsignin.ErrNoKEK), errors.Is(err, mcpsignin.ErrNoGatewayKey):
		return connect.NewError(connect.CodeUnavailable, err.Error())
	}
	for _, r := range signInReasons {
		if errors.Is(err, r) {
			return connect.NewError(connect.CodeFailedPrecondition, r.Error())
		}
	}
	return s.dbError(err, "MCP sign-in")
}

// StartSignIn implements McpServerService. Admins and owners.
func (s *Server) StartSignIn(ctx context.Context, req *mcpserverv1alpha1.StartSignInRequest) (*mcpserverv1alpha1.StartSignInResponse, error) {
	c, err := s.mcpCaller(ctx, req.GetOrgId())
	if err != nil {
		return nil, err
	}
	if s.signIns == nil {
		return nil, connect.NewError(connect.CodeUnimplemented, "MCP sign-in is not configured")
	}
	st, err := s.signIns.Start(requestCtx(ctx), c.org, c.actor(), req.GetServerId())
	if err != nil {
		return nil, s.signInError(err)
	}
	return &mcpserverv1alpha1.StartSignInResponse{AuthorizationUrl: st.AuthorizationURL, Issuer: st.Issuer, IssuerHost: st.IssuerHost}, nil
}

// ListSignIns implements McpServerService. Admins and owners.
func (s *Server) ListSignIns(ctx context.Context, req *mcpserverv1alpha1.ListSignInsRequest) (*mcpserverv1alpha1.ListSignInsResponse, error) {
	c, err := s.mcpCaller(ctx, req.GetOrgId())
	if err != nil {
		return nil, err
	}
	res := &mcpserverv1alpha1.ListSignInsResponse{}
	if s.signIns == nil {
		return res, nil
	}
	list, err := s.signIns.List(ctx, c.org)
	if err != nil {
		return nil, s.signInError(err)
	}
	for _, si := range list {
		res.SignIns = append(res.SignIns, &mcpserverv1alpha1.SignIn{
			Id: si.ID, ServerId: si.ServerID, Issuer: si.Issuer, IssuerHost: si.IssuerHost, SignerName: si.SignerName,
			SignedInAt: timestamppb.New(si.SignedInAt), ExpiresAt: optTime(si.ExpiresAt), Scopes: si.Scopes,
			Status: si.Status, Renewable: si.HasRefreshToken, SignerLeft: si.SignerLeft,
		})
	}
	waits, err := s.signIns.Waits(ctx, c.org)
	if err != nil {
		return nil, s.signInError(err)
	}
	for _, w := range waits {
		pw := &mcpserverv1alpha1.SignInWait{ServerId: w.ServerID, Runs: w.Runs, Since: timestamppb.New(w.Since)}
		for _, h := range w.Held {
			pw.HeldTriggers = append(pw.HeldTriggers, &mcpserverv1alpha1.HeldTrigger{
				AgentId: h.AgentID, AgentName: h.AgentName, TriggerId: h.TriggerID, Skipped: h.Skipped,
			})
		}
		res.Waits = append(res.Waits, pw)
	}
	warnings, err := s.signIns.Warnings(ctx, c.org)
	if err != nil {
		return nil, s.signInError(err)
	}
	for _, w := range warnings {
		res.RevocationWarnings = append(res.RevocationWarnings, revocationWarningProto(w))
	}
	return res, nil
}

// RevokeSignIn implements McpServerService. Admins and owners. The sign-in is deleted in every case (ADR 0096 A4.2);
// a failed revocation comes back as a warning, not as an error.
func (s *Server) RevokeSignIn(ctx context.Context, req *mcpserverv1alpha1.RevokeSignInRequest) (*mcpserverv1alpha1.RevokeSignInResponse, error) {
	c, err := s.mcpCaller(ctx, req.GetOrgId())
	if err != nil {
		return nil, err
	}
	if s.signIns == nil {
		return nil, connect.NewError(connect.CodeNotFound, "not found")
	}
	r, err := s.signIns.Revoke(requestCtx(ctx), c.org, c.auditActor(), req.GetSignInId())
	if err != nil {
		return nil, s.signInError(err)
	}
	res := &mcpserverv1alpha1.RevokeSignInResponse{}
	if r.Warning != nil {
		res.RevocationWarning = revocationWarningProto(*r.Warning)
	}
	return res, nil
}

// DismissRevocationWarning implements McpServerService. Admins and owners.
func (s *Server) DismissRevocationWarning(ctx context.Context, req *mcpserverv1alpha1.DismissRevocationWarningRequest) (*mcpserverv1alpha1.DismissRevocationWarningResponse, error) {
	c, err := s.mcpCaller(ctx, req.GetOrgId())
	if err != nil {
		return nil, err
	}
	if s.signIns == nil {
		return nil, connect.NewError(connect.CodeNotFound, "not found")
	}
	if err := s.signIns.DismissWarning(requestCtx(ctx), c.org, c.auditActor(), req.GetWarningId()); err != nil {
		return nil, s.signInError(err)
	}
	return &mcpserverv1alpha1.DismissRevocationWarningResponse{}, nil
}

func revocationWarningProto(w mcpsignin.RevocationWarning) *mcpserverv1alpha1.RevocationWarning {
	return &mcpserverv1alpha1.RevocationWarning{
		Id: w.ID, ServerId: w.ServerID, ServerName: w.ServerName, Issuer: w.Issuer, IssuerHost: w.IssuerHost,
		Reason: w.Reason, CreatedAt: timestamppb.New(w.CreatedAt), Text: w.Text,
	}
}
