// SPDX-License-Identifier: Apache-2.0

package adminapi

import (
	"context"
	"encoding/json"
	"net/http"

	"github.com/jackc/pgx/v5/pgtype"
	openapi_types "github.com/oapi-codegen/runtime/types"

	"github.com/stateracloud/koinon/internal/audit"
	"github.com/stateracloud/koinon/internal/mcpservers"
	"github.com/stateracloud/koinon/internal/mcpsignin"
	"github.com/stateracloud/koinon/internal/sinkcatalog"
	"github.com/stateracloud/koinon/internal/sinkclass"
)

// WithMCP sets the service behind the remote MCP server endpoints (plan item MC1). Without it they
// answer 503.
func (s *Server) WithMCP(m *mcpservers.Service) *Server {
	s.mcp = m
	return s
}

var errNoMCP = &mcpservers.InvalidError{Msg: "remote MCP servers are not configured"}

func (s *Server) noMCP() (int, Error) {
	_, e := s.problem(errNoMCP)
	return http.StatusServiceUnavailable, e
}

func toMcpServer(m mcpservers.Server) McpServer {
	out := McpServer{
		CreatedAt: m.CreatedAt, UpdatedAt: m.UpdatedAt, Id: openapi_types.UUID(pgUUID(m.ID).Bytes), Name: m.Name, Url: m.URL,
		Transport: McpServerTransport(m.Transport), HasCredential: m.HasCredential, Source: Source(m.Source),
		Health: McpServerHealth(m.Health), HealthCheckedAt: m.HealthCheckedAt, HealthSince: m.HealthSince, ToolsSyncedAt: m.ToolsSyncedAt,
		Kind: McpServerKind(m.Kind), DataClass: append([]string{}, m.DataClass...),
	}
	if m.CodeHostConnectionID != "" {
		id := openapi_types.UUID(pgUUID(m.CodeHostConnectionID).Bytes)
		out.CodeHostConnectionId = &id
	}
	str := func(s string) *string {
		if s == "" {
			return nil
		}
		return &s
	}
	out.CredentialHeader, out.CredentialPrefix, out.CaBundle = str(m.CredentialHeader), str(m.CredentialPrefix), str(m.CABundle)
	if m.InsecureSkipVerify {
		t := true
		out.InsecureSkipVerify = &t
	}
	if m.ShowUnreviewedTools {
		t := true
		out.ShowUnreviewedTools = &t
	}
	if m.SignInRequired {
		t := true
		out.SignInRequired = &t
	}
	out.DisabledReason, out.ManagedBySecret, out.HealthReason = str(m.DisabledReason), str(m.ManagedBySecret), str(m.HealthReason)
	if m.Removed {
		t := true
		out.Removed = &t
	}
	out.CredentialLostAt = m.CredentialLostAt
	out.AdminDisabled = adminDisabledJSON(m.AdminDisabled)
	return out
}

func toMcpTool(t mcpservers.Tool) McpTool {
	out := McpTool{
		ServerId: openapi_types.UUID(pgUUID(t.ServerID).Bytes), Name: t.Name, Description: t.Description, ReadOnlyHint: t.ReadOnlyHint,
		Tier: McpToolTier(t.Tier), Present: t.Present, ContentHash: t.ContentHash, DescriptionOriginalLength: t.DescriptionOriginalLength, DescriptionCapped: t.DescriptionCapped, DescriptionCleaned: t.DescriptionCleaned, RequiresTwoApprovers: &t.RequiresTwoApprovers, FirstSeenAt: t.FirstSeenAt, LastSeenAt: t.LastSeenAt, TierSetAt: t.TierSetAt,
		Sink: McpToolSink{
			SinkClass: string(t.Sink.Class), Derivation: string(t.Sink.Derivation), AddressArgs: append([]string{}, t.Sink.AddressArgs...),
			ResultUntrustedInput: t.Sink.ResultUntrustedInput, ResultPrivateData: t.Sink.ResultPrivateData,
		},
	}
	if t.ReviewReason != "" {
		out.ReviewReason = &t.ReviewReason
	}
	if t.Unavailable != "" {
		out.Unavailable = &t.Unavailable
	}
	if t.TierSetBy != "" {
		out.TierSetBy = &t.TierSetBy
	}
	if t.SinkSource != "" {
		src := McpToolSinkSource(t.SinkSource)
		out.SinkSource = &src
	}
	if t.ToolHash != "" {
		out.ToolHash = &t.ToolHash
	}
	if t.ApprovedHash != "" {
		out.ApprovedHash = &t.ApprovedHash
	}
	if len(t.ToolJSON) > 0 {
		var m map[string]any
		if json.Unmarshal(t.ToolJSON, &m) == nil {
			out.ToolJson = &m
		}
	}
	return out
}

// ListMcpServers implements StrictServerInterface.
func (s *Server) ListMcpServers(ctx context.Context, _ ListMcpServersRequestObject) (ListMcpServersResponseObject, error) {
	if s.mcp == nil {
		st, e := s.noMCP()
		return ListMcpServersdefaultJSONResponse{Body: e, StatusCode: st}, nil
	}
	p, _ := s.actor(ctx)
	list, err := s.mcp.List(ctx, p.Org)
	if err != nil {
		st, e := s.problem(err)
		return ListMcpServersdefaultJSONResponse{Body: e, StatusCode: st}, nil
	}
	out := ListMcpServers200JSONResponse{Servers: []McpServer{}}
	for _, x := range list {
		out.Servers = append(out.Servers, toMcpServer(x))
	}
	return out, nil
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// CreateMcpServer implements StrictServerInterface.
func (s *Server) CreateMcpServer(ctx context.Context, req CreateMcpServerRequestObject) (CreateMcpServerResponseObject, error) {
	if s.mcp == nil {
		st, e := s.noMCP()
		return CreateMcpServerdefaultJSONResponse{Body: e, StatusCode: st}, nil
	}
	p, actor := s.actor(ctx)
	in := mcpservers.Input{
		Name: req.Body.Name, URL: req.Body.Url, CredentialHeader: deref(req.Body.CredentialHeader),
		CredentialPrefix: deref(req.Body.CredentialPrefix), CredentialValue: deref(req.Body.CredentialValue),
		CABundle: deref(req.Body.CaBundle), InsecureSkipVerify: req.Body.InsecureSkipVerify != nil && *req.Body.InsecureSkipVerify,
		ShowUnreviewedTools: req.Body.ShowUnreviewedTools != nil && *req.Body.ShowUnreviewedTools,
	}
	if req.Body.Transport != nil {
		in.Transport = string(*req.Body.Transport)
	}
	if req.Body.Kind != nil || req.Body.DataClass != nil {
		d := mcpservers.DefaultDeclaration()
		if req.Body.Kind != nil {
			d.Kind = string(*req.Body.Kind)
		}
		if req.Body.DataClass != nil {
			d.Legs = *req.Body.DataClass
		}
		in.Class = &d
	}
	got, err := s.mcp.Create(ctx, p.Org, actor, pgtype.UUID{}, in)
	if err != nil {
		st, e := s.problem(err)
		return CreateMcpServerdefaultJSONResponse{Body: e, StatusCode: st}, nil
	}
	return CreateMcpServer201JSONResponse(toMcpServer(got)), nil
}

// GetMcpServer implements StrictServerInterface.
func (s *Server) GetMcpServer(ctx context.Context, req GetMcpServerRequestObject) (GetMcpServerResponseObject, error) {
	if s.mcp == nil {
		st, e := s.noMCP()
		return GetMcpServerdefaultJSONResponse{Body: e, StatusCode: st}, nil
	}
	p, _ := s.actor(ctx)
	got, err := s.mcp.Get(ctx, p.Org, uid(req.ServerId))
	if err != nil {
		st, e := s.problem(err)
		return GetMcpServerdefaultJSONResponse{Body: e, StatusCode: st}, nil
	}
	return GetMcpServer200JSONResponse(toMcpServer(got)), nil
}

// UpdateMcpServer implements StrictServerInterface.
func (s *Server) UpdateMcpServer(ctx context.Context, req UpdateMcpServerRequestObject) (UpdateMcpServerResponseObject, error) {
	if s.mcp == nil {
		st, e := s.noMCP()
		return UpdateMcpServerdefaultJSONResponse{Body: e, StatusCode: st}, nil
	}
	p, actor := s.actor(ctx)
	b := req.Body
	patch := mcpservers.Patch{URL: b.Url, CABundle: b.CaBundle, InsecureSkipVerify: b.InsecureSkipVerify, ShowUnreviewedTools: b.ShowUnreviewedTools, RemoveCredential: b.RemoveCredential != nil && *b.RemoveCredential}
	if b.Transport != nil {
		t := string(*b.Transport)
		patch.Transport = &t
	}
	if b.CredentialHeader != nil || b.CredentialPrefix != nil || b.CredentialValue != nil {
		patch.Credential = &mcpservers.CredentialPatch{Header: deref(b.CredentialHeader), Prefix: deref(b.CredentialPrefix), Value: b.CredentialValue}
	}
	got, err := s.mcp.Update(ctx, p.Org, actor, uid(req.ServerId), patch)
	if err != nil {
		st, e := s.problem(err)
		return UpdateMcpServerdefaultJSONResponse{Body: e, StatusCode: st}, nil
	}
	return UpdateMcpServer200JSONResponse(toMcpServer(got)), nil
}

// DeleteMcpServer implements StrictServerInterface.
func (s *Server) DeleteMcpServer(ctx context.Context, req DeleteMcpServerRequestObject) (DeleteMcpServerResponseObject, error) {
	if s.mcp == nil {
		st, e := s.noMCP()
		return DeleteMcpServerdefaultJSONResponse{Body: e, StatusCode: st}, nil
	}
	p, actor := s.actor(ctx)
	// The shared delete revokes the sign-in of the server first (ADR 0096 A4.1). A warning of a revocation that
	// the provider did not confirm is kept, ListSignIns gives it, and the answer of the delete carries it too.
	var warning *mcpsignin.RevocationWarning
	var err error
	if s.deleter != nil {
		warning, err = s.deleter.DeleteMCPServer(ctx, p.Org, actor, uid(req.ServerId))
	} else {
		err = s.mcp.Delete(ctx, p.Org, actor, uid(req.ServerId))
	}
	if err != nil {
		st, e := s.problem(err)
		return DeleteMcpServerdefaultJSONResponse{Body: e, StatusCode: st}, nil
	}
	if warning != nil {
		return DeleteMcpServer200JSONResponse{RevocationWarning: RevocationWarning{
			ServerName: warning.ServerName, Issuer: warning.Issuer, IssuerHost: warning.IssuerHost,
			Reason: RevocationWarningReason(warning.Reason), Text: warning.Text,
		}}, nil
	}
	return DeleteMcpServer204Response{}, nil
}

// ListMcpTools implements StrictServerInterface.
func (s *Server) ListMcpTools(ctx context.Context, req ListMcpToolsRequestObject) (ListMcpToolsResponseObject, error) {
	if s.mcp == nil {
		st, e := s.noMCP()
		return ListMcpToolsdefaultJSONResponse{Body: e, StatusCode: st}, nil
	}
	p, _ := s.actor(ctx)
	list, err := s.mcp.Tools(ctx, p.Org, uid(req.ServerId))
	if err != nil {
		st, e := s.problem(err)
		return ListMcpToolsdefaultJSONResponse{Body: e, StatusCode: st}, nil
	}
	out := ListMcpTools200JSONResponse{Tools: []McpTool{}}
	for _, t := range list {
		out.Tools = append(out.Tools, toMcpTool(t))
	}
	return out, nil
}

// SetMcpToolTier implements StrictServerInterface.
func (s *Server) SetMcpToolTier(ctx context.Context, req SetMcpToolTierRequestObject) (SetMcpToolTierResponseObject, error) {
	if s.mcp == nil {
		st, e := s.noMCP()
		return SetMcpToolTierdefaultJSONResponse{Body: e, StatusCode: st}, nil
	}
	p, actor := s.actor(ctx)
	got, err := s.mcp.SetTier(ctx, p.Org, actor, uid(req.ServerId), req.ToolName, string(req.Body.Tier), deref(req.Body.ToolHash))
	if err != nil {
		st, e := s.problem(err)
		return SetMcpToolTierdefaultJSONResponse{Body: e, StatusCode: st}, nil
	}
	return SetMcpToolTier200JSONResponse(toMcpTool(got)), nil
}

// SetMcpToolSink implements StrictServerInterface.
func (s *Server) SetMcpToolSink(ctx context.Context, req SetMcpToolSinkRequestObject) (SetMcpToolSinkResponseObject, error) {
	if s.mcp == nil {
		st, e := s.noMCP()
		return SetMcpToolSinkdefaultJSONResponse{Body: e, StatusCode: st}, nil
	}
	p, actor := s.actor(ctx)
	b := req.Body
	got, err := s.mcp.SetToolDeclaration(ctx, p.Org, actor, uid(req.ServerId), req.ToolName, b.ContentHash, sinkclass.Declaration{
		Class: sinkclass.Class(b.Sink.SinkClass), Derivation: sinkclass.Derivation(b.Sink.Derivation), AddressArgs: b.Sink.AddressArgs,
		ResultUntrustedInput: b.Sink.ResultUntrustedInput, ResultPrivateData: b.Sink.ResultPrivateData,
	})
	if err != nil {
		st, e := s.problem(err)
		return SetMcpToolSinkdefaultJSONResponse{Body: e, StatusCode: st}, nil
	}
	return SetMcpToolSink200JSONResponse(toMcpTool(got)), nil
}

// GetSinkCatalog implements StrictServerInterface.
func (s *Server) GetSinkCatalog(_ context.Context, _ GetSinkCatalogRequestObject) (GetSinkCatalogResponseObject, error) {
	c := sinkcatalog.Default()
	out := SinkCatalog{Version: c.Version, Entries: []SinkCatalogEntry{}}
	for _, e := range c.Servers {
		entry := SinkCatalogEntry{Id: e.ID, Title: e.Title, Source: e.Source, Releases: []string{}, RequiredUrls: append([]string{}, e.Requires.URLs...), Tools: []SinkCatalogTool{}}
		for _, r := range e.Releases {
			entry.Releases = append(entry.Releases, r.Version)
		}
		for _, t := range e.Tools {
			entry.Tools = append(entry.Tools, SinkCatalogTool{
				Name: t.Name, Hashes: append([]string{}, t.Hashes...), Tier: SinkCatalogToolTier(t.Tier),
				Sink: McpToolSink{
					SinkClass: string(t.Declaration.Class), Derivation: string(t.Declaration.Derivation), AddressArgs: append([]string{}, t.Declaration.AddressArgs...),
					ResultUntrustedInput: t.Declaration.ResultUntrustedInput, ResultPrivateData: t.Declaration.ResultPrivateData,
				},
			})
		}
		out.Entries = append(out.Entries, entry)
	}
	return GetSinkCatalog200JSONResponse(out), nil
}

func toSinkCatalogLink(l mcpservers.SinkCatalogLink) McpServerSinkCatalogLink {
	return McpServerSinkCatalogLink{
		ServerId: openapi_types.UUID(pgUUID(l.ServerID).Bytes), Entry: l.Entry, LinkedBy: l.LinkedBy, LinkedAt: l.LinkedAt, CatalogVersion: l.CatalogVersion,
	}
}

// GetMcpServerSinkCatalog implements StrictServerInterface.
func (s *Server) GetMcpServerSinkCatalog(ctx context.Context, req GetMcpServerSinkCatalogRequestObject) (GetMcpServerSinkCatalogResponseObject, error) {
	if s.mcp == nil {
		st, e := s.noMCP()
		return GetMcpServerSinkCatalogdefaultJSONResponse{Body: e, StatusCode: st}, nil
	}
	p, _ := s.actor(ctx)
	got, err := s.mcp.SinkCatalogLinkOf(ctx, p.Org, uid(req.ServerId))
	if err != nil {
		st, e := s.problem(err)
		return GetMcpServerSinkCatalogdefaultJSONResponse{Body: e, StatusCode: st}, nil
	}
	return GetMcpServerSinkCatalog200JSONResponse(toSinkCatalogLink(got)), nil
}

// LinkMcpServerSinkCatalog implements StrictServerInterface.
func (s *Server) LinkMcpServerSinkCatalog(ctx context.Context, req LinkMcpServerSinkCatalogRequestObject) (LinkMcpServerSinkCatalogResponseObject, error) {
	if s.mcp == nil {
		st, e := s.noMCP()
		return LinkMcpServerSinkCatalogdefaultJSONResponse{Body: e, StatusCode: st}, nil
	}
	p, actor := s.actor(ctx)
	got, err := s.mcp.LinkSinkCatalog(ctx, p.Org, actor, uid(req.ServerId), req.Body.Entry)
	if err != nil {
		st, e := s.problem(err)
		return LinkMcpServerSinkCatalogdefaultJSONResponse{Body: e, StatusCode: st}, nil
	}
	return LinkMcpServerSinkCatalog200JSONResponse(toSinkCatalogLink(got)), nil
}

// UnlinkMcpServerSinkCatalog implements StrictServerInterface.
func (s *Server) UnlinkMcpServerSinkCatalog(ctx context.Context, req UnlinkMcpServerSinkCatalogRequestObject) (UnlinkMcpServerSinkCatalogResponseObject, error) {
	if s.mcp == nil {
		st, e := s.noMCP()
		return UnlinkMcpServerSinkCatalogdefaultJSONResponse{Body: e, StatusCode: st}, nil
	}
	p, actor := s.actor(ctx)
	if err := s.mcp.UnlinkSinkCatalog(ctx, p.Org, actor, uid(req.ServerId)); err != nil {
		st, e := s.problem(err)
		return UnlinkMcpServerSinkCatalogdefaultJSONResponse{Body: e, StatusCode: st}, nil
	}
	return UnlinkMcpServerSinkCatalog204Response{}, nil
}

// SetMcpToolTwoApprovers implements StrictServerInterface.
func (s *Server) SetMcpToolTwoApprovers(ctx context.Context, req SetMcpToolTwoApproversRequestObject) (SetMcpToolTwoApproversResponseObject, error) {
	if s.mcp == nil {
		st, e := s.noMCP()
		return SetMcpToolTwoApproversdefaultJSONResponse{Body: e, StatusCode: st}, nil
	}
	p, actor := s.actor(ctx)
	got, err := s.mcp.SetTwoApprovers(ctx, p.Org, actor, uid(req.ServerId), req.ToolName, req.Body.Required)
	if err != nil {
		st, e := s.problem(err)
		return SetMcpToolTwoApproversdefaultJSONResponse{Body: e, StatusCode: st}, nil
	}
	return SetMcpToolTwoApprovers200JSONResponse(toMcpTool(got)), nil
}

// AcknowledgeMcpToolReview implements StrictServerInterface.
func (s *Server) AcknowledgeMcpToolReview(ctx context.Context, req AcknowledgeMcpToolReviewRequestObject) (AcknowledgeMcpToolReviewResponseObject, error) {
	if s.mcp == nil {
		st, e := s.noMCP()
		return AcknowledgeMcpToolReviewdefaultJSONResponse{Body: e, StatusCode: st}, nil
	}
	p, actor := s.actor(ctx)
	var hash string
	if req.Body != nil {
		hash = deref(req.Body.ToolHash)
	}
	got, err := s.mcp.AcknowledgeReview(ctx, p.Org, actor, uid(req.ServerId), req.ToolName, hash)
	if err != nil {
		st, e := s.problem(err)
		return AcknowledgeMcpToolReviewdefaultJSONResponse{Body: e, StatusCode: st}, nil
	}
	return AcknowledgeMcpToolReview200JSONResponse(toMcpTool(got)), nil
}

func toAgentMcp(list []mcpservers.Allowance) AgentMcpServers {
	out := AgentMcpServers{Servers: []struct {
		ServerId openapi_types.UUID `json:"serverId"`
		Tools    *[]string          `json:"tools,omitempty"`
	}{}}
	for _, a := range list {
		e := struct {
			ServerId openapi_types.UUID `json:"serverId"`
			Tools    *[]string          `json:"tools,omitempty"`
		}{ServerId: openapi_types.UUID(pgUUID(a.ServerID).Bytes)}
		if a.Tools != nil {
			t := a.Tools
			e.Tools = &t
		}
		out.Servers = append(out.Servers, e)
	}
	return out
}

// GetAgentMcpServers implements StrictServerInterface.
func (s *Server) GetAgentMcpServers(ctx context.Context, req GetAgentMcpServersRequestObject) (GetAgentMcpServersResponseObject, error) {
	if s.mcp == nil {
		st, e := s.noMCP()
		return GetAgentMcpServersdefaultJSONResponse{Body: e, StatusCode: st}, nil
	}
	p, _ := s.actor(ctx)
	list, err := s.mcp.AgentServers(ctx, p.Org, pgUUID(uid(req.AgentId)))
	if err != nil {
		st, e := s.problem(err)
		return GetAgentMcpServersdefaultJSONResponse{Body: e, StatusCode: st}, nil
	}
	return GetAgentMcpServers200JSONResponse(toAgentMcp(list)), nil
}

// SetAgentMcpServers implements StrictServerInterface.
func (s *Server) SetAgentMcpServers(ctx context.Context, req SetAgentMcpServersRequestObject) (SetAgentMcpServersResponseObject, error) {
	if s.mcp == nil {
		st, e := s.noMCP()
		return SetAgentMcpServersdefaultJSONResponse{Body: e, StatusCode: st}, nil
	}
	p, actor := s.actor(ctx)
	allow := make([]mcpservers.Allowance, 0, len(req.Body.Servers))
	for _, a := range req.Body.Servers {
		al := mcpservers.Allowance{ServerID: uid(a.ServerId)}
		if a.Tools != nil {
			al.Tools = append([]string{}, *a.Tools...)
		}
		allow = append(allow, al)
	}
	list, err := s.mcp.SetAgentServers(ctx, p.Org, actor, pgUUID(uid(req.AgentId)), allow)
	if err != nil {
		st, e := s.problem(err)
		return SetAgentMcpServersdefaultJSONResponse{Body: e, StatusCode: st}, nil
	}
	return SetAgentMcpServers200JSONResponse(toAgentMcp(list)), nil
}

// SetMcpServerDataClass implements StrictServerInterface.
func (s *Server) SetMcpServerDataClass(ctx context.Context, req SetMcpServerDataClassRequestObject) (SetMcpServerDataClassResponseObject, error) {
	if s.mcp == nil {
		st, e := s.noMCP()
		return SetMcpServerDataClassdefaultJSONResponse{Body: e, StatusCode: st}, nil
	}
	p, actor := s.actor(ctx)
	d := mcpservers.Declaration{Kind: string(req.Body.Kind), Legs: req.Body.DataClass}
	if req.Body.CodeHostConnectionId != nil {
		d.CodeHostConnection = uid(*req.Body.CodeHostConnectionId)
	}
	got, err := s.mcp.SetDataClass(ctx, p.Org, actor, uid(req.ServerId), d)
	if err != nil {
		st, e := s.problem(err)
		return SetMcpServerDataClassdefaultJSONResponse{Body: e, StatusCode: st}, nil
	}
	return SetMcpServerDataClass200JSONResponse(toMcpServer(got)), nil
}

// ServerDeleter deletes an org's MCP server, and revokes its sign-in at the provider first (ADR 0096 A4.1):
// services.Server.DeleteMCPServer, the same step as the delete of McpServerService.
type ServerDeleter interface {
	DeleteMCPServer(ctx context.Context, org pgtype.UUID, actor audit.Actor, id string) (*mcpsignin.RevocationWarning, error)
}

// WithServerDeleter sets d. Without it, a delete does not revoke the sign-in of the server.
func (s *Server) WithServerDeleter(d ServerDeleter) *Server {
	s.deleter = d
	return s
}
