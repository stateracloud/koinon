// SPDX-License-Identifier: Apache-2.0

package mcpservers

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/stateracloud/koinon/internal/audit"
	"github.com/stateracloud/koinon/internal/db/store"
	"github.com/stateracloud/koinon/internal/sinkcatalog"
	"github.com/stateracloud/koinon/internal/sinkclass"
)

// The sink catalog link (ADR 0092 amendment 2026-12-14, #1065). An admin links a server to an entry
// of the catalog built into the binary (internal/sinkcatalog), once. The rules:
//
//   - Linking and unlinking are audited (mcp_server.sink_catalog.link, mcp_server.sink_catalog.unlink).
//   - A tool of a linked server that the entry names, with a catalog key (catalogKey, the pin hash)
//     the entry reviewed, gets the entry's declaration (audited as mcp_tool.declaration.catalog),
//     unless an admin declared the tool: an admin's declaration wins. A result leg that the admin
//     set on the server's data class stays set: the entry's legs only add to it.
//   - Its tier becomes the entry's suggested tier only when its declaration came from the catalog,
//     no admin set a tier for it, and it does not require two approvers. That approves the tool's
//     current text, as an admin's tier does; the tier is set by CatalogTierSetBy. When an admin
//     declares the tool or makes it require two approvers, a tier the catalog set goes back to ask,
//     with no approved text.
//   - Any other tool keeps the default: external-high, the server's legs, ask. A tool whose
//     declaration or tier came from the catalog and that no longer matches (its text changed, or the
//     catalog of a new release dropped its hash) goes back to the default declaration and to ask.
//   - A text change: see the rule "A text change" in docs/dev/sink-catalog.md. The
//     UpdateMCPToolContent and ResetMCPToolCatalogTier queries and unapplyTier follow it.
//   - Unlinking, and a change of the server's URL, put every tool the catalog declared back to the
//     default, and every tier it set back to ask with no approved text: the tool is unreviewed again.
//
// The catalog is applied when the server is linked, after each sync of its tools, and after a
// change of the server's data class, of a tool's two-approver setting or of a tool's declaration by
// an admin, in the same transaction as the change.

// Sources of a tool's declaration (Tool.SinkSource).
const (
	SinkSourceAdmin   = "admin"
	SinkSourceCatalog = "catalog"
)

// CatalogTierSetBy is the tier_set_by of a tier the sink catalog set. A tier with another value was
// set by an admin, and the catalog does not change it.
const CatalogTierSetBy = "koinon (sink catalog)"

// Reasons of a catalog reset (the reason of mcp_tool.declaration.reset and of the unlink event).
const (
	ReasonCatalogUnmatched = "catalog_unmatched"
	ReasonCatalogUnlinked  = "catalog_unlinked"
)

// SinkCatalogLink is a server's link to a catalog entry.
type SinkCatalogLink struct {
	ServerID string    `json:"serverId"`
	Entry    string    `json:"entry"`
	LinkedBy string    `json:"linkedBy"`
	LinkedAt time.Time `json:"linkedAt"`
	// CatalogVersion is the version of the built-in catalog.
	CatalogVersion string `json:"catalogVersion"`
}

// WithSinkCatalog sets the catalog the service applies, for tests. Without it the service uses the
// catalog built into the binary (sinkcatalog.Default).
func (s *Service) WithSinkCatalog(c sinkcatalog.Catalog) *Service {
	s.sinkCatalog = &c
	return s
}

// SinkCatalog returns the catalog the service applies: the built-in one, or the one WithSinkCatalog set.
func (s *Service) SinkCatalog() sinkcatalog.Catalog { return s.catalog() }

func (s *Service) catalog() sinkcatalog.Catalog {
	if s.sinkCatalog != nil {
		return *s.sinkCatalog
	}
	return sinkcatalog.Default()
}

func (s *Service) toLink(r store.McpServerSinkCatalog) SinkCatalogLink {
	return SinkCatalogLink{
		ServerID: r.ServerID.String(), Entry: r.Entry, LinkedBy: r.LinkedBy, LinkedAt: r.LinkedAt.Time,
		CatalogVersion: s.catalog().Version,
	}
}

// SinkCatalogLinkOf returns the server's link, or ErrNotFound when it has none.
func (s *Service) SinkCatalogLinkOf(ctx context.Context, org pgtype.UUID, serverID string) (SinkCatalogLink, error) {
	sid, err := parseID(serverID)
	if err != nil {
		return SinkCatalogLink{}, err
	}
	r, err := store.New(s.pool).GetMCPServerSinkCatalog(ctx, store.GetMCPServerSinkCatalogParams{OrgID: org, ServerID: sid})
	if err != nil {
		return SinkCatalogLink{}, mapErr(err)
	}
	return s.toLink(r), nil
}

// LinkSinkCatalog links a server to a catalog entry and applies the entry to its tools. Audited. An
// unknown entry, or a server without the config the entry requires, is invalid. Linking a server to
// the entry it is linked to already applies the entry again and writes no link event.
func (s *Service) LinkSinkCatalog(ctx context.Context, org pgtype.UUID, actor audit.Actor, serverID, entry string) (SinkCatalogLink, error) {
	sid, err := parseID(serverID)
	if err != nil {
		return SinkCatalogLink{}, err
	}
	e, ok := s.catalog().Entry(entry)
	if !ok {
		return SinkCatalogLink{}, invalid("%q is not an entry of the sink catalog %s", entry, s.catalog().Version)
	}
	var out store.McpServerSinkCatalog
	err = s.tx(ctx, func(q *store.Queries, b audit.Batch) error {
		srv, err := q.LockMCPServerForToolSync(ctx, store.LockMCPServerForToolSyncParams{OrgID: org, ID: sid})
		if err != nil {
			return err
		}
		if !e.Allows(srv.Url) {
			return invalid("the sink catalog entry %q applies only to a server at one of its URLs: %v", entry, e.Requires.URLs)
		}
		cur, err := q.GetMCPServerSinkCatalog(ctx, store.GetMCPServerSinkCatalogParams{OrgID: org, ServerID: sid})
		had := err == nil
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if had && cur.Entry == entry {
			out = cur
		} else {
			if had {
				// Another entry: what the old one set goes first.
				if err := unapplyCatalog(ctx, q, b, org, actor, srv, ReasonCatalogUnlinked); err != nil {
					return err
				}
			}
			out, err = q.UpsertMCPServerSinkCatalog(ctx, store.UpsertMCPServerSinkCatalogParams{OrgID: org, ServerID: sid, Entry: entry, LinkedBy: actor.String()})
			if err != nil {
				return err
			}
			before := map[string]any{"server": srv.Name}
			if had {
				before["entry"] = cur.Entry
			}
			b.Org(audit.Event{
				Org: org, Actor: actor, Action: "mcp_server.sink_catalog.link", TargetKind: "mcp_server", TargetID: serverID,
				Before: before, After: map[string]any{"server": srv.Name, "entry": entry, "catalogVersion": s.catalog().Version},
			})
		}
		return applyCatalog(ctx, q, b, org, srv, e)
	})
	if err != nil {
		return SinkCatalogLink{}, mapErr(err)
	}
	return s.toLink(out), nil
}

// UnlinkSinkCatalog removes a server's link and puts back what the catalog set. Audited. A server
// with no link is ErrNotFound.
func (s *Service) UnlinkSinkCatalog(ctx context.Context, org pgtype.UUID, actor audit.Actor, serverID string) error {
	sid, err := parseID(serverID)
	if err != nil {
		return err
	}
	err = s.tx(ctx, func(q *store.Queries, b audit.Batch) error {
		srv, err := q.LockMCPServerForToolSync(ctx, store.LockMCPServerForToolSyncParams{OrgID: org, ID: sid})
		if err != nil {
			return err
		}
		return unlinkCatalog(ctx, q, b, org, actor, srv, "")
	})
	return mapErr(err)
}

// unlinkCatalog deletes the link (pgx.ErrNoRows when there is none), audits it and puts back what the
// catalog set. reason is empty for an admin's unlink.
func unlinkCatalog(ctx context.Context, q *store.Queries, b audit.Batch, org pgtype.UUID, actor audit.Actor, srv store.McpServer, reason string) error {
	old, err := q.DeleteMCPServerSinkCatalog(ctx, store.DeleteMCPServerSinkCatalogParams{OrgID: org, ServerID: srv.ID})
	if err != nil {
		return err
	}
	after := map[string]any{"server": srv.Name}
	if reason != "" {
		after["reason"] = reason
	}
	b.Org(audit.Event{
		Org: org, Actor: actor, Action: "mcp_server.sink_catalog.unlink", TargetKind: "mcp_server", TargetID: srv.ID.String(),
		Before: map[string]any{"server": srv.Name, "entry": old.Entry}, After: after,
	})
	return unapplyCatalog(ctx, q, b, org, actor, srv, ReasonCatalogUnlinked)
}

// unlinkOnURLChange removes the link of a server whose URL changed: the entry was linked to the
// server at the old URL. It does nothing when the server has no link.
func unlinkOnURLChange(ctx context.Context, q *store.Queries, b audit.Batch, org pgtype.UUID, actor audit.Actor, srv store.McpServer) error {
	err := unlinkCatalog(ctx, q, b, org, actor, srv, ReasonURLChanged)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	return err
}

// applyCatalogAfterSync applies the server's linked entry, if it has one, after a sync of its tools.
func (s *Service) applyCatalogAfterSync(ctx context.Context, q *store.Queries, b audit.Batch, org pgtype.UUID, srv store.McpServer) error {
	link, err := q.GetMCPServerSinkCatalog(ctx, store.GetMCPServerSinkCatalogParams{OrgID: org, ServerID: srv.ID})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	e, ok := s.catalog().Entry(link.Entry)
	if !ok {
		// The entry left the catalog in a new release: the tools are unmatched.
		e = sinkcatalog.Server{ID: link.Entry}
	}
	return applyCatalog(ctx, q, b, org, srv, e)
}

var catalogActor = audit.System("koinon-api:sink-catalog")

// catalogKey is the hash of a stored tool that an entry's reviewed hashes match: the pin hash
// (ADR 0092 decision 3). It and listedCatalogKey are the only places that select the key, and
// they must select the same hash.
func catalogKey(t store.McpTool) pgtype.Text { return t.ToolHash }

// listedCatalogKey is catalogKey for a listed tool: the hash the sync stores for it.
func listedCatalogKey(lt ListedTool) (string, error) {
	pin, err := PinOf(lt)
	if err != nil {
		return "", err
	}
	return pin.Hash(), nil
}

// applyCatalog sets the entry's declaration and tier on each matching tool of the server, and puts
// back what the catalog set on each tool that no longer matches. The caller holds the server lock.
func applyCatalog(ctx context.Context, q *store.Queries, b audit.Batch, org pgtype.UUID, srv store.McpServer, e sinkcatalog.Server) error {
	tools, err := q.ListMCPToolsOfServer(ctx, store.ListMCPToolsOfServerParams{OrgID: org, ServerID: srv.ID})
	if err != nil {
		return err
	}
	for _, t := range tools {
		key := catalogKey(t)
		ct, ok := e.Match(t.Name, key.String)
		if !ok || !key.Valid {
			if err := unapplyTool(ctx, q, b, org, catalogActor, srv, t, ReasonCatalogUnmatched); err != nil {
				return err
			}
			continue
		}
		fromCatalog := t.DeclarationSource.String == SinkSourceCatalog
		if !t.DeclarationSource.Valid || fromCatalog {
			d := catalogDeclaration(ct.Declaration, srv)
			if !fromCatalog || !sinkOf(t).Equal(d) {
				out, err := q.SetMCPToolCatalogDeclaration(ctx, store.SetMCPToolCatalogDeclarationParams{
					OrgID: org, ServerID: srv.ID, Name: t.Name, SinkClass: store.McpSinkClass(d.Class), SinkDerivation: store.McpSinkDerivation(d.Derivation),
					AddressArgs: d.AddressArgs, ResultUntrustedInput: pgBool(d.ResultUntrustedInput), ResultPrivateData: pgBool(d.ResultPrivateData),
				})
				switch {
				case errors.Is(err, pgx.ErrNoRows):
					// An admin declared the tool since it was read: the admin's declaration wins.
					fromCatalog = false
				case err != nil:
					return err
				default:
					fromCatalog = true
					after := sinkSummary(srv.Name, t.Name, sinkOf(out))
					after["entry"], after["toolHash"] = e.ID, key.String
					b.Org(audit.Event{
						Org: org, Actor: catalogActor, Action: "mcp_tool.declaration.catalog", TargetKind: "mcp_tool", TargetID: srv.ID.String() + "/" + t.Name,
						Before: sinkSummary(srv.Name, t.Name, sinkOf(t)), After: after,
					})
				}
			}
		}
		// The catalog sets a tier only with its own declaration, only when no admin set the tier, and
		// never on a tool that requires two approvers. Otherwise a tier it set before goes.
		if !fromCatalog || t.RequiresTwoApprovers {
			if err := unapplyTier(ctx, q, b, org, catalogActor, srv, t, ReasonCatalogUnmatched); err != nil {
				return err
			}
			continue
		}
		catalogTier := !t.TierSetBy.Valid || t.TierSetBy.String == CatalogTierSetBy
		approved := t.ApprovedHash.Valid && t.ApprovedHash.String == t.ToolHash.String && !t.ReviewReason.Valid
		if catalogTier && (string(t.Tier) != ct.Tier || !approved || !t.TierSetBy.Valid) {
			out, err := q.SetMCPToolTier(ctx, store.SetMCPToolTierParams{
				OrgID: org, ServerID: srv.ID, Name: t.Name, Tier: store.McpTier(ct.Tier), SetBy: pgtype.Text{String: CatalogTierSetBy, Valid: true},
			})
			if err != nil {
				return err
			}
			b.Org(audit.Event{
				Org: org, Actor: catalogActor, Action: "mcp_tool.tier", TargetKind: "mcp_tool", TargetID: srv.ID.String() + "/" + t.Name,
				Before: map[string]any{"server": srv.Name, "tool": t.Name, "tier": string(t.Tier), "reviewFlag": t.ReviewReason.Valid},
				After:  map[string]any{"server": srv.Name, "tool": t.Name, "tier": ct.Tier, "approvedHash": out.ApprovedHash.String, "entry": e.ID},
			})
		}
	}
	return nil
}

// catalogDeclaration is the entry's declaration for a tool of srv. An entry's result leg only adds a
// leg: a leg that an admin set on the server's data class stays. A server with both legs has the
// default reading (nobody narrowed it), and the entry's legs apply as they are.
func catalogDeclaration(d sinkclass.Declaration, srv store.McpServer) sinkclass.Declaration {
	if srv.ExposesUntrustedInput && srv.ExposesPrivateData {
		return d
	}
	or := func(entry *bool, server bool) *bool {
		v := server || (entry != nil && *entry)
		return &v
	}
	d.AddressArgs = append([]string{}, d.AddressArgs...)
	d.ResultUntrustedInput = or(d.ResultUntrustedInput, srv.ExposesUntrustedInput)
	d.ResultPrivateData = or(d.ResultPrivateData, srv.ExposesPrivateData)
	return d
}

// unapplyCatalog puts back what the catalog set on every tool of the server.
func unapplyCatalog(ctx context.Context, q *store.Queries, b audit.Batch, org pgtype.UUID, actor audit.Actor, srv store.McpServer, reason string) error {
	tools, err := q.ListMCPToolsOfServer(ctx, store.ListMCPToolsOfServerParams{OrgID: org, ServerID: srv.ID})
	if err != nil {
		return err
	}
	for _, t := range tools {
		if err := unapplyTool(ctx, q, b, org, actor, srv, t, reason); err != nil {
			return err
		}
	}
	return nil
}

// unapplyTool puts one tool's catalog declaration back to the default and its catalog tier back to
// what it was before the link, each audited. A declaration or tier an admin set is not touched.
func unapplyTool(ctx context.Context, q *store.Queries, b audit.Batch, org pgtype.UUID, actor audit.Actor, srv store.McpServer, t store.McpTool, reason string) error {
	if t.DeclarationSource.String == SinkSourceCatalog {
		_, err := q.ResetMCPToolCatalogDeclaration(ctx, store.ResetMCPToolCatalogDeclarationParams{OrgID: org, ServerID: srv.ID, Name: t.Name})
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			// An admin declared the tool since it was read: nothing of the catalog's is left.
		case err != nil:
			return err
		default:
			after := sinkSummary(srv.Name, t.Name, sinkclass.Default())
			after["reason"] = reason
			b.Org(audit.Event{
				Org: org, Actor: actor, Action: "mcp_tool.declaration.reset", TargetKind: "mcp_tool", TargetID: srv.ID.String() + "/" + t.Name,
				Before: sinkSummary(srv.Name, t.Name, sinkOf(t)), After: after,
			})
		}
	}
	return unapplyTier(ctx, q, b, org, actor, srv, t, reason)
}

// unapplyTier takes back a tier the catalog set: the tool goes to ask. Audited. A tier an admin set
// is not touched. On unlink (ReasonCatalogUnlinked, also for a change of the URL) the approved text
// and the tier mark go too: the tool is unreviewed, as before the link. Otherwise the rule "A text
// change" in docs/dev/sink-catalog.md applies: a changed tool (catalogChanged) keeps the mark, the
// mark's time and the approved text, and waits for a new review; any other tool is unreviewed.
func unapplyTier(ctx context.Context, q *store.Queries, b audit.Batch, org pgtype.UUID, actor audit.Actor, srv store.McpServer, t store.McpTool, reason string) error {
	if t.TierSetBy.String != CatalogTierSetBy {
		return nil
	}
	keep := reason != ReasonCatalogUnlinked
	if keep && catalogChanged(t) && t.Tier == store.McpTierAsk {
		return nil // it waits for a new review already: nothing to change
	}
	out, err := q.ResetMCPToolCatalogTier(ctx, store.ResetMCPToolCatalogTierParams{
		OrgID: org, ServerID: srv.ID, Name: t.Name, KeepChanged: keep,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil // an admin set the tier since it was read
	}
	if err != nil {
		return err
	}
	b.Org(audit.Event{
		Org: org, Actor: actor, Action: "mcp_tool.tier", TargetKind: "mcp_tool", TargetID: srv.ID.String() + "/" + t.Name,
		Before: map[string]any{"server": srv.Name, "tool": t.Name, "tier": string(t.Tier), "approvedHash": t.ApprovedHash.String},
		After:  map[string]any{"server": srv.Name, "tool": t.Name, "tier": TierAsk, "approvedHash": out.ApprovedHash.String, "reason": reason},
	})
	return nil
}

// catalogChanged reports whether t has an approved text and a current text, and they differ. It is
// the keep_changed test of the ResetMCPToolCatalogTier query.
func catalogChanged(t store.McpTool) bool {
	return t.ApprovedHash.Valid && t.ToolHash.Valid && t.ApprovedHash.String != t.ToolHash.String
}
