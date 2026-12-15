// SPDX-License-Identifier: Apache-2.0

package services

import (
	"context"

	"google.golang.org/protobuf/types/known/timestamppb"

	mcpserverv1alpha1 "github.com/stateracloud/koinon/internal/gen/koinon/mcpserver/v1alpha1"
	"github.com/stateracloud/koinon/internal/mcpservers"
)

// The sink catalog link of a server (#1930): the Connect face of the admin API's /sink-catalog and
// /mcp-servers/{id}/sink-catalog (#1065, ADR 0092 amendment 2026-12-14). The service layer does the checks and
// writes the audit events, so both faces act the same.

func sinkCatalogLinkProto(l mcpservers.SinkCatalogLink) *mcpserverv1alpha1.SinkCatalogLink {
	return &mcpserverv1alpha1.SinkCatalogLink{
		ServerId: l.ServerID, Entry: l.Entry, LinkedBy: l.LinkedBy, LinkedAt: timestamppb.New(l.LinkedAt), CatalogVersion: l.CatalogVersion,
	}
}

// GetSinkCatalog implements McpServerService. Admins and owners.
func (s *Server) GetSinkCatalog(ctx context.Context, req *mcpserverv1alpha1.GetSinkCatalogRequest) (*mcpserverv1alpha1.GetSinkCatalogResponse, error) {
	if _, err := s.mcpCaller(ctx, req.GetOrgId()); err != nil {
		return nil, err
	}
	c := s.mcp.SinkCatalog()
	out := &mcpserverv1alpha1.SinkCatalog{Version: c.Version, Entries: make([]*mcpserverv1alpha1.SinkCatalogEntry, 0, len(c.Servers))}
	for _, e := range c.Servers {
		entry := &mcpserverv1alpha1.SinkCatalogEntry{
			Id: e.ID, Title: e.Title, Source: e.Source, Releases: make([]string, 0, len(e.Releases)),
			RequiredUrls: append([]string{}, e.Requires.URLs...), Tools: make([]*mcpserverv1alpha1.SinkCatalogTool, 0, len(e.Tools)),
		}
		for _, r := range e.Releases {
			entry.Releases = append(entry.Releases, r.Version)
		}
		for _, t := range e.Tools {
			d := t.Declaration
			entry.Tools = append(entry.Tools, &mcpserverv1alpha1.SinkCatalogTool{
				Name: t.Name, Hashes: append([]string{}, t.Hashes...), Tier: mcpTierToProto[t.Tier],
				Sink: &mcpserverv1alpha1.ToolSink{
					SinkClass: string(d.Class), Derivation: string(d.Derivation), AddressArgs: append([]string{}, d.AddressArgs...),
					ResultUntrustedInput: d.ResultUntrustedInput, ResultPrivateData: d.ResultPrivateData,
				},
			})
		}
		out.Entries = append(out.Entries, entry)
	}
	return &mcpserverv1alpha1.GetSinkCatalogResponse{Catalog: out}, nil
}

// GetServerSinkCatalog implements McpServerService. Admins and owners. NOT_FOUND when the server has no link.
func (s *Server) GetServerSinkCatalog(ctx context.Context, req *mcpserverv1alpha1.GetServerSinkCatalogRequest) (*mcpserverv1alpha1.GetServerSinkCatalogResponse, error) {
	c, err := s.mcpCaller(ctx, req.GetOrgId())
	if err != nil {
		return nil, err
	}
	l, err := s.mcp.SinkCatalogLinkOf(requestCtx(ctx), c.org, req.GetServerId())
	if err != nil {
		return nil, s.mcpError(err)
	}
	return &mcpserverv1alpha1.GetServerSinkCatalogResponse{Link: sinkCatalogLinkProto(l)}, nil
}

// LinkServerSinkCatalog implements McpServerService. Admins and owners. Audited by the service.
func (s *Server) LinkServerSinkCatalog(ctx context.Context, req *mcpserverv1alpha1.LinkServerSinkCatalogRequest) (*mcpserverv1alpha1.LinkServerSinkCatalogResponse, error) {
	c, err := s.mcpCaller(ctx, req.GetOrgId())
	if err != nil {
		return nil, err
	}
	l, err := s.mcp.LinkSinkCatalog(requestCtx(ctx), c.org, c.auditActor(), req.GetServerId(), req.GetEntry())
	if err != nil {
		return nil, s.mcpError(err)
	}
	return &mcpserverv1alpha1.LinkServerSinkCatalogResponse{Link: sinkCatalogLinkProto(l)}, nil
}

// UnlinkServerSinkCatalog implements McpServerService. Admins and owners. Audited by the service. NOT_FOUND when the
// server has no link.
func (s *Server) UnlinkServerSinkCatalog(ctx context.Context, req *mcpserverv1alpha1.UnlinkServerSinkCatalogRequest) (*mcpserverv1alpha1.UnlinkServerSinkCatalogResponse, error) {
	c, err := s.mcpCaller(ctx, req.GetOrgId())
	if err != nil {
		return nil, err
	}
	if err := s.mcp.UnlinkSinkCatalog(requestCtx(ctx), c.org, c.auditActor(), req.GetServerId()); err != nil {
		return nil, s.mcpError(err)
	}
	return &mcpserverv1alpha1.UnlinkServerSinkCatalogResponse{}, nil
}
