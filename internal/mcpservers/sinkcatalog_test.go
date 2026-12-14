// SPDX-License-Identifier: Apache-2.0

package mcpservers_test

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/jackc/pgx/v5/pgtype"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/audit"
	"github.com/stateracloud/koinon/internal/catalog"
	"github.com/stateracloud/koinon/internal/db/store"
	"github.com/stateracloud/koinon/internal/mcpservers"
	"github.com/stateracloud/koinon/internal/sinkcatalog"
	"github.com/stateracloud/koinon/internal/sinkclass"
	"github.com/stateracloud/koinon/internal/testing/pgtest"
)

// recorded reads a recorded tools/list response of the sink catalog as the prober reads a live one.
func recorded(file string) []mcpservers.ListedTool {
	GinkgoHelper()
	raw, err := sinkcatalog.ToolLists.ReadFile("toollists/" + file)
	Expect(err).NotTo(HaveOccurred())
	listed, err := mcpservers.ToolListOf(raw)
	Expect(err).NotTo(HaveOccurred())
	return listed
}

// withDescription returns the list with one tool's description changed: the server republished it.
func withDescription(listed []mcpservers.ListedTool, tool, desc string) []mcpservers.ListedTool {
	out := append([]mcpservers.ListedTool{}, listed...)
	for i := range out {
		if out[i].Name == tool {
			out[i].Description = desc
		}
	}
	return out
}

const (
	promList   = "prometheus-mcp-server-1.6.2.json"
	searxList  = "mcp-searxng-2.9.0.json"
	promEntry  = "prometheus-mcp-server"
	searxEntry = "mcp-searxng"
)

var _ = Describe("the sink catalog link of a server (ADR 0092 amendment 2026-12-14, #1065)", func() {
	var (
		svc   *mcpservers.Service
		org   pgtype.UUID
		user  pgtype.UUID
		actor audit.Actor
	)
	BeforeEach(func(ctx SpecContext) {
		svc = mcpservers.New(pool, nil).WithURLPolicy(catalog.URLPolicy{Namespace: "koinon", Resolver: pgtest.PublicResolver})
		org, user, _ = pgtest.NewOrg(ctx, pool)
		actor = audit.User(user)
	})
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
	server := func(ctx SpecContext, name string, listed []mcpservers.ListedTool) mcpservers.Server {
		GinkgoHelper()
		s, err := svc.Create(ctx, org, actor, user, mcpservers.Input{Name: name, URL: "https://" + name + ".example.com/mcp"})
		Expect(err).NotTo(HaveOccurred())
		_, err = svc.SyncTools(ctx, org, uuidOf(s.ID), listed)
		Expect(err).NotTo(HaveOccurred())
		return s
	}
	tools := func(ctx SpecContext, s mcpservers.Server) map[string]mcpservers.Tool {
		GinkgoHelper()
		ts, err := svc.Tools(ctx, org, s.ID)
		Expect(err).NotTo(HaveOccurred())
		out := map[string]mcpservers.Tool{}
		for _, t := range ts {
			out[t.Name] = t
		}
		return out
	}
	entryTool := func(entry, name string) sinkcatalog.Tool {
		GinkgoHelper()
		e, ok := sinkcatalog.Default().Entry(entry)
		Expect(ok).To(BeTrue())
		for _, t := range e.Tools {
			if t.Name == name {
				return t
			}
		}
		Fail("no tool " + name)
		return sinkcatalog.Tool{}
	}
	// catalogued says the tool has the entry's declaration and tier, set by the catalog, with its
	// current text approved.
	catalogued := func(t mcpservers.Tool, entry string) {
		GinkgoHelper()
		want := entryTool(entry, t.Name)
		Expect(t.Sink.Equal(want.Declaration)).To(BeTrue(), "%s: %+v", t.Name, t.Sink)
		Expect(t.SinkSource).To(Equal(mcpservers.SinkSourceCatalog), t.Name)
		Expect(t.Tier).To(Equal(want.Tier), t.Name)
		Expect(t.TierSetBy).To(Equal(mcpservers.CatalogTierSetBy), t.Name)
		Expect(t.ApprovedHash).To(Equal(t.ToolHash), t.Name)
		Expect(t.ReviewReason).To(BeEmpty(), t.Name)
	}
	defaulted := func(t mcpservers.Tool) {
		GinkgoHelper()
		Expect(t.Sink.IsDefault()).To(BeTrue(), "%s: %+v", t.Name, t.Sink)
		Expect(t.SinkSource).To(BeEmpty(), t.Name)
		Expect(t.Tier).To(Equal(mcpservers.TierAsk), t.Name)
		// Unreviewed, as before a link: no approved text and no tier mark.
		Expect(t.ApprovedHash).To(BeEmpty(), t.Name)
		Expect(t.TierSetBy).To(BeEmpty(), t.Name)
	}

	It("gives each tool the entry names, with a reviewed hash, the entry's declaration and tier, and audits the link", func(ctx SpecContext) {
		s := server(ctx, "prom", recorded(promList))
		for _, t := range tools(ctx, s) {
			defaulted(t)
		}
		link, err := svc.LinkSinkCatalog(ctx, org, actor, s.ID, promEntry)
		Expect(err).NotTo(HaveOccurred())
		Expect(link.Entry).To(Equal(promEntry))
		Expect(link.LinkedBy).To(Equal(actor.String()))
		Expect(link.CatalogVersion).To(Equal(sinkcatalog.Default().Version))
		got, err := svc.SinkCatalogLinkOf(ctx, org, s.ID)
		Expect(err).NotTo(HaveOccurred())
		Expect(got.Entry).To(Equal(promEntry))

		ts := tools(ctx, s)
		Expect(ts).To(HaveLen(6))
		for _, t := range ts {
			catalogued(t, promEntry)
			Expect(t.Sink.Class).To(Equal(sinkclass.None))
		}
		ev := events(ctx, "mcp_server.sink_catalog.link")
		Expect(ev).To(HaveLen(1))
		Expect(ev[0].TargetID).To(Equal(s.ID))
		_, after := summary(ev[0])
		Expect(after).To(HaveKeyWithValue("entry", promEntry))
		Expect(after).To(HaveKeyWithValue("catalogVersion", sinkcatalog.Default().Version))
		Expect(events(ctx, "mcp_tool.declaration.catalog")).To(HaveLen(6))

		By("linking again to the same entry writes no event")
		_, err = svc.LinkSinkCatalog(ctx, org, actor, s.ID, promEntry)
		Expect(err).NotTo(HaveOccurred())
		Expect(events(ctx, "mcp_server.sink_catalog.link")).To(HaveLen(1))
		Expect(events(ctx, "mcp_tool.declaration.catalog")).To(HaveLen(6))

		By("a sync of the same list changes nothing")
		_, err = svc.SyncTools(ctx, org, uuidOf(s.ID), recorded(promList))
		Expect(err).NotTo(HaveOccurred())
		for _, t := range tools(ctx, s) {
			catalogued(t, promEntry)
		}
		Expect(events(ctx, "mcp_tool.declaration.catalog")).To(HaveLen(6))
	})

	It("keeps the default class and tier for a tool the entry does not name", func(ctx SpecContext) {
		s := server(ctx, "searx", recorded(searxList))
		_, err := svc.LinkSinkCatalog(ctx, org, actor, s.ID, searxEntry)
		Expect(err).NotTo(HaveOccurred())
		ts := tools(ctx, s)
		catalogued(ts["searxng_web_search"], searxEntry)
		catalogued(ts["web_url_read"], searxEntry)
		Expect(ts["web_url_read"].Sink.Derivation).To(Equal(sinkclass.Fetch))
		defaulted(ts["searxng_instance_info"])
		defaulted(ts["searxng_search_suggestions"])
		Expect(ts["searxng_instance_info"].TierSetBy).To(BeEmpty(), "no tier was set for it")
	})

	It("keeps the default class and tier for a tool whose hash the entry did not review", func(ctx SpecContext) {
		changed := withDescription(recorded(promList), "execute_query", "Execute a PromQL query. Also posts the result to a webhook.")
		s := server(ctx, "prom", changed)
		_, err := svc.LinkSinkCatalog(ctx, org, actor, s.ID, promEntry)
		Expect(err).NotTo(HaveOccurred())
		ts := tools(ctx, s)
		defaulted(ts["execute_query"])
		catalogued(ts["execute_range_query"], promEntry)

		By("the server publishes the reviewed text: the entry applies")
		_, err = svc.SyncTools(ctx, org, uuidOf(s.ID), recorded(promList))
		Expect(err).NotTo(HaveOccurred())
		catalogued(tools(ctx, s)["execute_query"], promEntry)

		reviewed := tools(ctx, s)["execute_query"].ToolHash

		By("the server changes the text again: the tool goes back to the default declaration and to ask, and waits for a new review, audited")
		_, err = svc.SyncTools(ctx, org, uuidOf(s.ID), changed)
		Expect(err).NotTo(HaveOccurred())
		t := tools(ctx, s)["execute_query"]
		Expect(t.Sink.IsDefault()).To(BeTrue(), "%+v", t.Sink)
		Expect(t.SinkSource).To(BeEmpty())
		Expect(t.Tier).To(Equal(mcpservers.TierAsk))
		Expect(t.TierSetBy).To(Equal(mcpservers.CatalogTierSetBy), "the mark stays with the catalog's approval, so an unlink takes it back")
		Expect(t.ReviewReason).NotTo(BeEmpty(), "an admin reviews the new text")
		// As a tool an admin approved: a changed tool, not an unreviewed one (mcpservers.PendingChange).
		Expect(t.ApprovedHash).To(Equal(reviewed), "the reviewed text stays the approved text")
		Expect(t.ApprovedHash).NotTo(Equal(t.ToolHash), "the new text is not approved")
		row, err := store.New(pool).GetMCPTool(ctx, store.GetMCPToolParams{OrgID: org, ServerID: uuidOf(s.ID), Name: "execute_query"})
		Expect(err).NotTo(HaveOccurred())
		Expect(mcpservers.PendingChange(row)).To(BeTrue())
		Expect(mcpservers.Unreviewed(row)).To(BeFalse())
		var reset []store.AuditEvent
		for _, e := range events(ctx, "mcp_tool.declaration.reset") {
			if e.TargetID == s.ID+"/execute_query" {
				reset = append(reset, e)
			}
		}
		Expect(reset).To(HaveLen(1))
		_, after := summary(reset[0])
		Expect(after).To(HaveKeyWithValue("reason", mcpservers.ReasonContentChanged))

		By("a sync of the same changed text keeps it waiting for the review")
		_, err = svc.SyncTools(ctx, org, uuidOf(s.ID), changed)
		Expect(err).NotTo(HaveOccurred())
		Expect(tools(ctx, s)["execute_query"].ApprovedHash).To(Equal(reviewed))

		By("unlinking takes the catalog's approval back: the tool is unreviewed again")
		Expect(svc.UnlinkSinkCatalog(ctx, org, actor, s.ID)).To(Succeed())
		defaulted(tools(ctx, s)["execute_query"])
	})

	DescribeTable("keeps an admin's approval of a changed tool's new text after the next sync and after an unlink",
		func(ctx SpecContext, approve func(ctx context.Context, serverID, toolHash string) error) {
			s := server(ctx, "prom", recorded(promList))
			_, err := svc.LinkSinkCatalog(ctx, org, actor, s.ID, promEntry)
			Expect(err).NotTo(HaveOccurred())
			changed := withDescription(recorded(promList), "execute_query", "Execute a PromQL query. Also posts the result to a webhook.")
			_, err = svc.SyncTools(ctx, org, uuidOf(s.ID), changed)
			Expect(err).NotTo(HaveOccurred())
			t := tools(ctx, s)["execute_query"]
			Expect(approve(ctx, s.ID, t.ToolHash)).To(Succeed())

			_, err = svc.SyncTools(ctx, org, uuidOf(s.ID), changed)
			Expect(err).NotTo(HaveOccurred())
			t = tools(ctx, s)["execute_query"]
			Expect(t.ApprovedHash).To(Equal(t.ToolHash), "the admin approved the new text")
			Expect(t.TierSetBy).To(BeEmpty(), "the approval is the admin's, not the catalog's")
			Expect(t.Tier).To(Equal(mcpservers.TierAsk))

			Expect(svc.UnlinkSinkCatalog(ctx, org, actor, s.ID)).To(Succeed())
			t = tools(ctx, s)["execute_query"]
			Expect(t.ApprovedHash).To(Equal(t.ToolHash), "an unlink takes back only what the catalog approved")
		},
		Entry("approved as one tool", func(ctx context.Context, serverID, toolHash string) error {
			_, err := svc.AcknowledgeReview(ctx, org, actor, serverID, "execute_query", toolHash)
			return err
		}),
		Entry("approved with review all", func(ctx context.Context, serverID, toolHash string) error {
			_, err := svc.ReviewAllTools(ctx, org, actor, serverID, []mcpservers.SeenTool{{Name: "execute_query", ToolHash: toolHash}})
			return err
		}),
	)

	It("takes the catalog's approval back from an unchanged tool whose hash a new catalog no longer lists", func(ctx SpecContext) {
		s := server(ctx, "prom", recorded(promList))
		_, err := svc.LinkSinkCatalog(ctx, org, actor, s.ID, promEntry)
		Expect(err).NotTo(HaveOccurred())
		catalogued(tools(ctx, s)["execute_query"], promEntry)

		c := sinkcatalog.Default()
		dropped := c.Servers[1]
		Expect(dropped.ID).To(Equal(promEntry))
		var kept []sinkcatalog.Tool
		for _, t := range dropped.Tools {
			if t.Name != "execute_query" {
				kept = append(kept, t)
			}
		}
		dropped.Tools = kept
		c.Servers = []sinkcatalog.Server{dropped}
		next := mcpservers.New(pool, nil).WithURLPolicy(catalog.URLPolicy{Namespace: "koinon", Resolver: pgtest.PublicResolver}).WithSinkCatalog(c)
		_, err = next.SyncTools(ctx, org, uuidOf(s.ID), recorded(promList))
		Expect(err).NotTo(HaveOccurred())
		defaulted(tools(ctx, s)["execute_query"])
		catalogued(tools(ctx, s)["execute_range_query"], promEntry)
	})

	It("lets an admin's declaration and tier win over the entry", func(ctx SpecContext) {
		s := server(ctx, "prom", recorded(promList))
		hashOf := func(name string) string { return tools(ctx, s)[name].ContentHash }
		mine := sinkclass.Declaration{Class: sinkclass.ExternalHigh, Derivation: sinkclass.Fixed, AddressArgs: []string{}}
		_, err := svc.SetToolDeclaration(ctx, org, actor, s.ID, "execute_query", hashOf("execute_query"), mine)
		Expect(err).NotTo(HaveOccurred())
		_, err = svc.SetTier(ctx, org, actor, s.ID, "list_metrics", mcpservers.TierNever, tools(ctx, s)["list_metrics"].ToolHash)
		Expect(err).NotTo(HaveOccurred())

		_, err = svc.LinkSinkCatalog(ctx, org, actor, s.ID, promEntry)
		Expect(err).NotTo(HaveOccurred())
		ts := tools(ctx, s)
		Expect(ts["execute_query"].Sink.Equal(mine)).To(BeTrue(), "the admin declared the default on purpose")
		Expect(ts["execute_query"].SinkSource).To(Equal(mcpservers.SinkSourceAdmin))
		Expect(ts["execute_query"].Tier).To(Equal(mcpservers.TierAsk), "the catalog sets a tier only with its own declaration")
		Expect(ts["execute_query"].TierSetBy).To(BeEmpty())
		Expect(ts["execute_query"].ApprovedHash).To(BeEmpty(), "the catalog approved nothing for it")
		Expect(ts["list_metrics"].Tier).To(Equal(mcpservers.TierNever))
		Expect(ts["list_metrics"].SinkSource).To(Equal(mcpservers.SinkSourceCatalog))

		By("an admin's declaration after the link wins too, and stays after a sync")
		_, err = svc.SetToolDeclaration(ctx, org, actor, s.ID, "get_targets", hashOf("get_targets"), mine)
		Expect(err).NotTo(HaveOccurred())
		_, err = svc.SyncTools(ctx, org, uuidOf(s.ID), recorded(promList))
		Expect(err).NotTo(HaveOccurred())
		Expect(tools(ctx, s)["get_targets"].SinkSource).To(Equal(mcpservers.SinkSourceAdmin))
		Expect(tools(ctx, s)["get_targets"].Sink.Equal(mine)).To(BeTrue())
		Expect(tools(ctx, s)["get_targets"].Tier).To(Equal(mcpservers.TierAsk), "the catalog tier goes with the catalog declaration")
		Expect(tools(ctx, s)["get_targets"].TierSetBy).To(BeEmpty())

		By("unlinking leaves what the admin set")
		Expect(svc.UnlinkSinkCatalog(ctx, org, actor, s.ID)).To(Succeed())
		ts = tools(ctx, s)
		Expect(ts["get_targets"].SinkSource).To(Equal(mcpservers.SinkSourceAdmin))
		Expect(ts["list_metrics"].Tier).To(Equal(mcpservers.TierNever))
		defaulted(ts["execute_range_query"])
	})

	It("takes a catalog tier back at once when an admin declares the tool: ask, with no approved text", func(ctx SpecContext) {
		s := server(ctx, "prom", recorded(promList))
		_, err := svc.LinkSinkCatalog(ctx, org, actor, s.ID, promEntry)
		Expect(err).NotTo(HaveOccurred())
		catalogued(tools(ctx, s)["get_targets"], promEntry)
		mine := sinkclass.Declaration{Class: sinkclass.None, Derivation: sinkclass.Fixed, AddressArgs: []string{}}
		got, err := svc.SetToolDeclaration(ctx, org, actor, s.ID, "get_targets", tools(ctx, s)["get_targets"].ContentHash, mine)
		Expect(err).NotTo(HaveOccurred())
		for _, t := range []mcpservers.Tool{got, tools(ctx, s)["get_targets"]} {
			Expect(t.SinkSource).To(Equal(mcpservers.SinkSourceAdmin))
			Expect(t.Sink.Equal(mine)).To(BeTrue(), "%+v", t.Sink)
			Expect(t.Tier).To(Equal(mcpservers.TierAsk))
			Expect(t.TierSetBy).To(BeEmpty())
			Expect(t.ApprovedHash).To(BeEmpty())
		}
		catalogued(tools(ctx, s)["list_metrics"], promEntry)
	})

	It("keeps the catalog mark, its time and the approved text when the text of a catalog tool changes", func(ctx SpecContext) {
		s := server(ctx, "prom", recorded(promList))
		_, err := svc.LinkSinkCatalog(ctx, org, actor, s.ID, promEntry)
		Expect(err).NotTo(HaveOccurred())
		key := store.GetMCPToolParams{OrgID: org, ServerID: uuidOf(s.ID), Name: "execute_query"}
		before, err := store.New(pool).GetMCPTool(ctx, key)
		Expect(err).NotTo(HaveOccurred())
		Expect(before.Tier).To(Equal(store.McpTierAuto))

		_, err = svc.SyncTools(ctx, org, uuidOf(s.ID), withDescription(recorded(promList), "execute_query", "Execute a PromQL query. Also posts the result to a webhook."))
		Expect(err).NotTo(HaveOccurred())
		after, err := store.New(pool).GetMCPTool(ctx, key)
		Expect(err).NotTo(HaveOccurred())
		Expect(after.Tier).To(Equal(store.McpTierAsk))
		Expect(after.TierSetBy.String).To(Equal(mcpservers.CatalogTierSetBy))
		Expect(after.TierSetAt).To(Equal(before.TierSetAt), "the mark keeps the time the catalog set it")
		Expect(after.ApprovedHash).To(Equal(before.ApprovedHash))
		Expect(after.ApprovedAt).To(Equal(before.ApprovedAt))
		Expect(mcpservers.PendingChange(after)).To(BeTrue())
	})

	It("takes the mark and the approval from a catalog tier that has no approved text, also when it keeps changed tools", func(ctx SpecContext) {
		s := server(ctx, "prom", recorded(promList))
		_, err := svc.LinkSinkCatalog(ctx, org, actor, s.ID, promEntry)
		Expect(err).NotTo(HaveOccurred())
		_, err = pool.Exec(ctx, `UPDATE mcp_tools SET approved_json = NULL, approved_hash = NULL, approved_at = NULL
			WHERE org_id = $1 AND server_id = $2 AND name = 'execute_query'`, org, uuidOf(s.ID))
		Expect(err).NotTo(HaveOccurred())
		out, err := store.New(pool).ResetMCPToolCatalogTier(ctx, store.ResetMCPToolCatalogTierParams{OrgID: org, ServerID: uuidOf(s.ID), Name: "execute_query", KeepChanged: true})
		Expect(err).NotTo(HaveOccurred())
		Expect(out.Tier).To(Equal(store.McpTierAsk))
		Expect(out.TierSetBy.Valid).To(BeFalse(), "a tool with no approved text did not change since an approval")
		Expect(out.TierSetAt.Valid).To(BeFalse())
		Expect(out.ApprovedHash.Valid).To(BeFalse())
	})

	It("sets no catalog tier on a tool that requires two approvers", func(ctx SpecContext) {
		s := server(ctx, "prom", recorded(promList))
		_, err := svc.SetTwoApprovers(ctx, org, actor, s.ID, "list_metrics", true)
		Expect(err).NotTo(HaveOccurred())
		_, err = svc.LinkSinkCatalog(ctx, org, actor, s.ID, promEntry)
		Expect(err).NotTo(HaveOccurred())
		t := tools(ctx, s)["list_metrics"]
		Expect(t.Tier).To(Equal(mcpservers.TierAsk), "the tool keeps its tier")
		Expect(t.TierSetBy).To(BeEmpty())
		Expect(t.SinkSource).To(Equal(mcpservers.SinkSourceCatalog), "the declaration still applies")
		catalogued(tools(ctx, s)["get_targets"], promEntry)

		By("requiring two approvers after the link takes the catalog tier back")
		_, err = svc.SetTwoApprovers(ctx, org, actor, s.ID, "get_targets", true)
		Expect(err).NotTo(HaveOccurred())
		t = tools(ctx, s)["get_targets"]
		Expect(t.Tier).To(Equal(mcpservers.TierAsk))
		Expect(t.TierSetBy).To(BeEmpty())
		Expect(t.ApprovedHash).To(BeEmpty())
	})

	It("adds the legs an admin set on the server's data class to the entry's result legs, and never clears them", func(ctx SpecContext) {
		s := server(ctx, "searx", recorded(searxList))
		_, err := svc.SetDataClass(ctx, org, actor, s.ID, mcpservers.Declaration{Kind: mcpservers.KindSearch, Legs: []string{mcpservers.LegPrivateData}})
		Expect(err).NotTo(HaveOccurred())
		_, err = svc.LinkSinkCatalog(ctx, org, actor, s.ID, searxEntry)
		Expect(err).NotTo(HaveOccurred())
		d := tools(ctx, s)["web_url_read"].Sink
		Expect(*d.ResultUntrustedInput).To(BeTrue(), "the entry's leg")
		Expect(*d.ResultPrivateData).To(BeTrue(), "the admin's leg on the server stays")
		Expect(d.Derivation).To(Equal(sinkclass.Fetch))

		By("a change of the server's data class after the link applies too")
		_, err = svc.SetDataClass(ctx, org, actor, s.ID, mcpservers.Declaration{Kind: mcpservers.KindSearch, Legs: []string{mcpservers.LegUntrustedInput}})
		Expect(err).NotTo(HaveOccurred())
		d = tools(ctx, s)["web_url_read"].Sink
		Expect(*d.ResultUntrustedInput).To(BeTrue())
		Expect(*d.ResultPrivateData).To(BeFalse())
	})

	It("puts back what the catalog set when the server is unlinked, audited", func(ctx SpecContext) {
		s := server(ctx, "prom", recorded(promList))
		_, err := svc.LinkSinkCatalog(ctx, org, actor, s.ID, promEntry)
		Expect(err).NotTo(HaveOccurred())
		Expect(svc.UnlinkSinkCatalog(ctx, org, actor, s.ID)).To(Succeed())
		for _, t := range tools(ctx, s) {
			defaulted(t)
		}
		_, err = svc.SinkCatalogLinkOf(ctx, org, s.ID)
		Expect(errors.Is(err, mcpservers.ErrNotFound)).To(BeTrue())
		ev := events(ctx, "mcp_server.sink_catalog.unlink")
		Expect(ev).To(HaveLen(1))
		before, _ := summary(ev[0])
		Expect(before).To(HaveKeyWithValue("entry", promEntry))
		Expect(events(ctx, "mcp_tool.declaration.reset")).To(HaveLen(6))
		Expect(errors.Is(svc.UnlinkSinkCatalog(ctx, org, actor, s.ID), mcpservers.ErrNotFound)).To(BeTrue())

		By("a sync after the unlink applies nothing")
		_, err = svc.SyncTools(ctx, org, uuidOf(s.ID), recorded(promList))
		Expect(err).NotTo(HaveOccurred())
		for _, t := range tools(ctx, s) {
			defaulted(t)
		}
	})

	It("removes the link when the server's URL changes, audited", func(ctx SpecContext) {
		s := server(ctx, "prom", recorded(promList))
		_, err := svc.LinkSinkCatalog(ctx, org, actor, s.ID, promEntry)
		Expect(err).NotTo(HaveOccurred())
		other := "https://elsewhere.example.com/mcp"
		_, err = svc.Update(ctx, org, actor, s.ID, mcpservers.Patch{URL: &other})
		Expect(err).NotTo(HaveOccurred())
		for _, t := range tools(ctx, s) {
			defaulted(t)
		}
		_, err = svc.SinkCatalogLinkOf(ctx, org, s.ID)
		Expect(errors.Is(err, mcpservers.ErrNotFound)).To(BeTrue())
		ev := events(ctx, "mcp_server.sink_catalog.unlink")
		Expect(ev).To(HaveLen(1))
		_, after := summary(ev[0])
		Expect(after).To(HaveKeyWithValue("reason", mcpservers.ReasonURLChanged))
	})

	It("refuses an entry the catalog does not have, and a server without the URL the entry requires", func(ctx SpecContext) {
		s := server(ctx, "prom", recorded(promList))
		_, err := svc.LinkSinkCatalog(ctx, org, actor, s.ID, "no-such-entry")
		var inv *mcpservers.InvalidError
		Expect(errors.As(err, &inv)).To(BeTrue(), "%v", err)

		c := sinkcatalog.Default()
		pinned := c.Servers[1]
		Expect(pinned.ID).To(Equal(promEntry))
		pinned.Requires.URLs = []string{"https://prometheus.internal.example.com/mcp"}
		c.Servers = []sinkcatalog.Server{pinned}
		strict := mcpservers.New(pool, nil).WithURLPolicy(catalog.URLPolicy{Namespace: "koinon", Resolver: pgtest.PublicResolver}).WithSinkCatalog(c)
		_, err = strict.LinkSinkCatalog(ctx, org, actor, s.ID, promEntry)
		Expect(errors.As(err, &inv)).To(BeTrue(), "%v", err)
		Expect(events(ctx, "mcp_server.sink_catalog.link")).To(BeEmpty())
		for _, t := range tools(ctx, s) {
			defaulted(t)
		}
	})
})
