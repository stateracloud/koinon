// SPDX-License-Identifier: Apache-2.0

package services

import (
	"context"
	"encoding/json"
	"slices"

	connect "connectrpc.com/connect/v2"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/auth"
	"github.com/stateracloud/koinon/internal/catalog"
	"github.com/stateracloud/koinon/internal/db/store"
	mcpserverv1alpha1 "github.com/stateracloud/koinon/internal/gen/koinon/mcpserver/v1alpha1"
	"github.com/stateracloud/koinon/internal/mcpservers"
	"github.com/stateracloud/koinon/internal/mcpservers/mcpserverstest"
	"github.com/stateracloud/koinon/internal/sinkcatalog"
	"github.com/stateracloud/koinon/internal/testing/pgtest"
	"github.com/stateracloud/koinon/internal/testing/testenv"
)

// The sink catalog link of a server on McpServerService (#1930): the same service calls, checks and audit events as
// the admin API's /sink-catalog and /mcp-servers/{id}/sink-catalog (#1065, ADR 0092 amendment 2026-12-14).
var _ = Describe("McpServerService sink catalog", func() {
	var (
		pool  *pgxpool.Pool
		s     *Server
		org   pgtype.UUID
		user  pgtype.UUID
		orgID string
	)
	BeforeEach(func(ctx SpecContext) {
		testenv.Require(testenv.Docker)
		pool = pgtest.StartTemplate(ctx).NewDB(ctx)
		org, user, _ = pgtest.NewOrg(ctx, pool)
		orgID = org.String()
		s = &Server{pool: pool, q: store.New(pool), mcp: mcpservers.New(pool, nil).WithURLPolicy(catalog.URLPolicy{Namespace: "koinon", Resolver: pgtest.PublicResolver}).WithRecipient(mcpserverstest.NewRecipient(ctx, pool))}
	})
	// rctx is a call by the org's owner. Each spec sets it from its own context: the context of a setup node ends
	// with the node.
	var rctx context.Context
	asOwner := func(ctx SpecContext) {
		rctx = auth.WithPrincipal(context.Context(ctx), &auth.Principal{UserID: user, Memberships: []auth.Membership{{OrgID: org, Role: store.OrgRoleOwner}}})
	}
	events := func(ctx SpecContext, action string) []store.AuditEvent {
		GinkgoHelper()
		rows, err := store.New(pool).ListAuditEvents(ctx, store.ListAuditEventsParams{OrgID: org, PageSize: 500})
		Expect(err).NotTo(HaveOccurred())
		var out []store.AuditEvent
		for _, r := range rows {
			if r.Action == action {
				out = append(out, r)
			}
		}
		return out
	}
	summary := func(e store.AuditEvent) (before, after map[string]any) {
		GinkgoHelper()
		var sum struct{ Before, After map[string]any }
		Expect(json.Unmarshal(e.Summary, &sum)).To(Succeed())
		return sum.Before, sum.After
	}
	// promServer adds a server and syncs the recorded tool list of the catalog's Prometheus entry to it.
	promServer := func(ctx SpecContext) string {
		GinkgoHelper()
		created, err := s.CreateServer(rctx, &mcpserverv1alpha1.CreateServerRequest{OrgId: orgID, Name: "prom", Url: "https://prom.example.com/mcp"})
		Expect(err).NotTo(HaveOccurred())
		raw, err := sinkcatalog.ToolLists.ReadFile("toollists/prometheus-mcp-server-1.6.2.json")
		Expect(err).NotTo(HaveOccurred())
		listed, err := mcpservers.ToolListOf(raw)
		Expect(err).NotTo(HaveOccurred())
		var id pgtype.UUID
		Expect(id.Scan(created.GetServer().GetId())).To(Succeed())
		_, err = s.mcp.SyncTools(ctx, org, id, listed)
		Expect(err).NotTo(HaveOccurred())
		return created.GetServer().GetId()
	}
	sources := func(serverID string) map[string]string {
		GinkgoHelper()
		got, err := s.ListTools(rctx, &mcpserverv1alpha1.ListToolsRequest{OrgId: orgID, ServerId: serverID})
		Expect(err).NotTo(HaveOccurred())
		Expect(got.GetTools()).NotTo(BeEmpty())
		out := map[string]string{}
		for _, t := range got.GetTools() {
			out[t.GetName()] = t.GetSinkSource()
		}
		return out
	}
	all := func(m map[string]string, v string) bool {
		for _, x := range m {
			if x != v {
				return false
			}
		}
		return true
	}

	It("lists the built-in catalog with its entries, reviewed tools, declarations and tiers", func(ctx SpecContext) {
		asOwner(ctx)
		got, err := s.GetSinkCatalog(rctx, &mcpserverv1alpha1.GetSinkCatalogRequest{OrgId: orgID})
		Expect(err).NotTo(HaveOccurred())
		want := sinkcatalog.Default()
		c := got.GetCatalog()
		Expect(c.GetVersion()).To(Equal(want.Version))
		Expect(c.GetEntries()).To(HaveLen(len(want.Servers)))
		for i, e := range want.Servers {
			pe := c.GetEntries()[i]
			Expect(pe.GetId()).To(Equal(e.ID))
			Expect(pe.GetTitle()).To(Equal(e.Title))
			Expect(pe.GetSource()).To(Equal(e.Source))
			Expect(pe.GetReleases()).To(HaveLen(len(e.Releases)))
			Expect(pe.GetTools()).To(HaveLen(len(e.Tools)))
			for j, t := range e.Tools {
				pt := pe.GetTools()[j]
				Expect(pt.GetName()).To(Equal(t.Name))
				Expect(pt.GetHashes()).To(Equal(t.Hashes))
				Expect(pt.GetSink().GetSinkClass()).To(Equal(string(t.Declaration.Class)))
				Expect(pt.GetSink().GetDerivation()).To(Equal(string(t.Declaration.Derivation)))
				Expect(pt.GetTier()).To(Equal(mcpTierToProto[t.Tier]), t.Name)
			}
		}
	})

	It("links, changes and unlinks a server, applies the entry to its tools, and audits each step", func(ctx SpecContext) {
		asOwner(ctx)
		id := promServer(ctx)
		Expect(all(sources(id), "")).To(BeTrue(), "the default before a link")
		_, err := s.GetServerSinkCatalog(rctx, &mcpserverv1alpha1.GetServerSinkCatalogRequest{OrgId: orgID, ServerId: id})
		Expect(connect.CodeOf(err)).To(Equal(connect.CodeNotFound), "no link yet")

		By("link")
		linked, err := s.LinkServerSinkCatalog(rctx, &mcpserverv1alpha1.LinkServerSinkCatalogRequest{OrgId: orgID, ServerId: id, Entry: "prometheus-mcp-server"})
		Expect(err).NotTo(HaveOccurred())
		l := linked.GetLink()
		Expect(l.GetServerId()).To(Equal(id))
		Expect(l.GetEntry()).To(Equal("prometheus-mcp-server"))
		Expect(l.GetLinkedBy()).To(Equal("user "+user.String()), "as the audit log names the owner")
		Expect(l.GetLinkedAt().IsValid()).To(BeTrue())
		Expect(l.GetCatalogVersion()).To(Equal(sinkcatalog.Default().Version))
		got, err := s.GetServerSinkCatalog(rctx, &mcpserverv1alpha1.GetServerSinkCatalogRequest{OrgId: orgID, ServerId: id})
		Expect(err).NotTo(HaveOccurred())
		Expect(got.GetLink().GetEntry()).To(Equal("prometheus-mcp-server"))
		Expect(all(sources(id), mcpservers.SinkSourceCatalog)).To(BeTrue(), "%v", sources(id))
		e, _ := sinkcatalog.Default().Entry("prometheus-mcp-server")
		listed, err := s.ListTools(rctx, &mcpserverv1alpha1.ListToolsRequest{OrgId: orgID, ServerId: id})
		Expect(err).NotTo(HaveOccurred())
		for _, t := range listed.GetTools() {
			i := slices.IndexFunc(e.Tools, func(ct sinkcatalog.Tool) bool { return ct.Name == t.GetName() })
			Expect(i).To(BeNumerically(">=", 0), t.GetName())
			Expect(t.GetTier()).To(Equal(mcpTierToProto[e.Tools[i].Tier]), "the entry's suggested tier: %s", t.GetName())
			Expect(t.GetApprovedHash()).To(Equal(t.GetToolHash()), "the link approves the current text: %s", t.GetName())
		}
		ev := events(ctx, "mcp_server.sink_catalog.link")
		Expect(ev).To(HaveLen(1))
		Expect(ev[0].TargetID).To(Equal(id))
		Expect(ev[0].ActorID).To(Equal(user.String()))
		_, after := summary(ev[0])
		Expect(after).To(HaveKeyWithValue("entry", "prometheus-mcp-server"))

		By("change to another entry: what the first one set goes back first")
		changed, err := s.LinkServerSinkCatalog(rctx, &mcpserverv1alpha1.LinkServerSinkCatalogRequest{OrgId: orgID, ServerId: id, Entry: "mcp-searxng"})
		Expect(err).NotTo(HaveOccurred())
		Expect(changed.GetLink().GetEntry()).To(Equal("mcp-searxng"))
		Expect(all(sources(id), "")).To(BeTrue(), "the SearXNG entry names none of these tools: %v", sources(id))
		ev = events(ctx, "mcp_server.sink_catalog.link")
		Expect(ev).To(HaveLen(2))
		before, after := summary(ev[0])
		Expect(before).To(HaveKeyWithValue("entry", "prometheus-mcp-server"))
		Expect(after).To(HaveKeyWithValue("entry", "mcp-searxng"))

		By("unlink")
		_, err = s.UnlinkServerSinkCatalog(rctx, &mcpserverv1alpha1.UnlinkServerSinkCatalogRequest{OrgId: orgID, ServerId: id})
		Expect(err).NotTo(HaveOccurred())
		ev = events(ctx, "mcp_server.sink_catalog.unlink")
		Expect(ev).To(HaveLen(1))
		before, _ = summary(ev[0])
		Expect(before).To(HaveKeyWithValue("entry", "mcp-searxng"))
		_, err = s.GetServerSinkCatalog(rctx, &mcpserverv1alpha1.GetServerSinkCatalogRequest{OrgId: orgID, ServerId: id})
		Expect(connect.CodeOf(err)).To(Equal(connect.CodeNotFound))
		_, err = s.UnlinkServerSinkCatalog(rctx, &mcpserverv1alpha1.UnlinkServerSinkCatalogRequest{OrgId: orgID, ServerId: id})
		Expect(connect.CodeOf(err)).To(Equal(connect.CodeNotFound), "no link to remove")
		Expect(events(ctx, "mcp_server.sink_catalog.unlink")).To(HaveLen(1))
	})

	It("refuses an unknown entry and writes nothing", func(ctx SpecContext) {
		asOwner(ctx)
		id := promServer(ctx)
		_, err := s.LinkServerSinkCatalog(rctx, &mcpserverv1alpha1.LinkServerSinkCatalogRequest{OrgId: orgID, ServerId: id, Entry: "no-such-entry"})
		Expect(connect.CodeOf(err)).To(Equal(connect.CodeInvalidArgument))
		Expect(events(ctx, "mcp_server.sink_catalog.link")).To(BeEmpty())
		Expect(all(sources(id), "")).To(BeTrue())
	})

	It("refuses an entry that requires another server URL and writes nothing", func(ctx SpecContext) {
		asOwner(ctx)
		c := sinkcatalog.Default()
		c.Servers = append([]sinkcatalog.Server{}, c.Servers...)
		for i := range c.Servers {
			if c.Servers[i].ID == "prometheus-mcp-server" {
				c.Servers[i].Requires.URLs = []string{"https://other.example.com/mcp"}
			}
		}
		s.mcp = s.mcp.WithSinkCatalog(c)
		id := promServer(ctx)
		_, err := s.LinkServerSinkCatalog(rctx, &mcpserverv1alpha1.LinkServerSinkCatalogRequest{OrgId: orgID, ServerId: id, Entry: "prometheus-mcp-server"})
		Expect(connect.CodeOf(err)).To(Equal(connect.CodeInvalidArgument))
		Expect(err.Error()).To(ContainSubstring("applies only to a server at one of its URLs"))
		Expect(events(ctx, "mcp_server.sink_catalog.link")).To(BeEmpty())
		Expect(all(sources(id), "")).To(BeTrue())
	})

	It("does not find or link a server of another org", func(ctx SpecContext) {
		asOwner(ctx)
		id := promServer(ctx)
		other, otherUser, _ := pgtest.NewOrg(ctx, pool)
		octx := auth.WithPrincipal(context.Context(ctx), &auth.Principal{UserID: otherUser, Memberships: []auth.Membership{{OrgID: other, Role: store.OrgRoleOwner}}})
		_, err := s.LinkServerSinkCatalog(octx, &mcpserverv1alpha1.LinkServerSinkCatalogRequest{OrgId: other.String(), ServerId: id, Entry: "prometheus-mcp-server"})
		Expect(connect.CodeOf(err)).To(Equal(connect.CodeNotFound))
		Expect(all(sources(id), "")).To(BeTrue())
	})

	It("refuses a member on each call", func(ctx SpecContext) {
		asOwner(ctx)
		id := promServer(ctx)
		mctx := auth.WithPrincipal(context.Context(ctx), &auth.Principal{UserID: user, Memberships: []auth.Membership{{OrgID: org, Role: store.OrgRoleMember}}})
		_, err := s.GetSinkCatalog(mctx, &mcpserverv1alpha1.GetSinkCatalogRequest{OrgId: orgID})
		Expect(connect.CodeOf(err)).To(Equal(connect.CodePermissionDenied))
		_, err = s.GetServerSinkCatalog(mctx, &mcpserverv1alpha1.GetServerSinkCatalogRequest{OrgId: orgID, ServerId: id})
		Expect(connect.CodeOf(err)).To(Equal(connect.CodePermissionDenied))
		_, err = s.LinkServerSinkCatalog(mctx, &mcpserverv1alpha1.LinkServerSinkCatalogRequest{OrgId: orgID, ServerId: id, Entry: "prometheus-mcp-server"})
		Expect(connect.CodeOf(err)).To(Equal(connect.CodePermissionDenied))
		_, err = s.UnlinkServerSinkCatalog(mctx, &mcpserverv1alpha1.UnlinkServerSinkCatalogRequest{OrgId: orgID, ServerId: id})
		Expect(connect.CodeOf(err)).To(Equal(connect.CodePermissionDenied))
		Expect(events(ctx, "mcp_server.sink_catalog.link")).To(BeEmpty())
	})
})
