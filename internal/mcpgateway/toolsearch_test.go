// SPDX-License-Identifier: Apache-2.0

package mcpgateway_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/gateway"
	"github.com/stateracloud/koinon/internal/mcpgateway"
	"github.com/stateracloud/koinon/internal/mcptoolpin"
)

// searchTool is a tool of the index specs: a name, a description and its arguments (name -> description).
func searchTool(name, desc string, args map[string]string) *mcp.Tool {
	props := map[string]any{}
	for n, d := range args {
		props[n] = map[string]any{"type": "string", "description": d}
	}
	return &mcp.Tool{Name: name, Description: desc, InputSchema: map[string]any{"type": "object", "properties": props}}
}

// searchFixture is a set of tools of several targets, as a full agent with many grants sees them.
func searchFixture() []*mcp.Tool {
	return []*mcp.Tool{
		searchTool("github_create_issue", "Create a new issue in a repository.",
			map[string]string{"repo": "The repository, owner/name.", "title": "The issue title.", "body": "The issue text."}),
		searchTool("github_list_issues", "List the open issues of a repository.",
			map[string]string{"repo": "The repository, owner/name.", "state": "open or closed."}),
		searchTool("github_create_pull_request", "Open a pull request from a branch.",
			map[string]string{"repo": "The repository.", "head": "The branch with the changes.", "base": "The target branch."}),
		searchTool("github_merge_pull_request", "Merge an open pull request.",
			map[string]string{"repo": "The repository.", "number": "The pull request number."}),
		searchTool("slack_send_message", "Post a message to a Slack channel.",
			map[string]string{"channel": "The channel ID.", "text": "The message text."}),
		searchTool("slack_list_channels", "List the channels of the workspace.", nil),
		searchTool("jira_create_ticket", "Create a ticket in a project.",
			map[string]string{"project": "The project key.", "summary": "A short summary.", "dueDate": "When the work is due."}),
		searchTool("jira_search_tickets", "Search the tickets with a JQL query.",
			map[string]string{"jql": "The JQL query."}),
		searchTool("ledger_get_balance", "Get the balance of an account.",
			map[string]string{"account": "The account ID."}),
		searchTool("ledger_transfer", "Move money between two accounts.",
			map[string]string{
				"from": "The source account.", "to": "The destination account.",
				"amount": "The amount to move.", "currency": "The ISO 4217 currency code.",
			}),
		searchTool("docs_search_pages", "Search the pages of the knowledge base.",
			map[string]string{"query": "The words to find."}),
		searchTool("calendar_create_event", "Create an event in a calendar.",
			map[string]string{"start": "The start time.", "attendees": "The people to invite."}),
		searchTool("weather_get_forecast", "Get the weather forecast for a city.",
			map[string]string{"city": "The city name.", "days": "How many days ahead."}),
	}
}

var _ = Describe("the tool search index (#1918)", func() {
	DescribeTable("ranks the exact tool first",
		func(query, want string) {
			got := mcpgateway.SearchIndex(searchFixture(), query, 5)
			Expect(got).NotTo(BeEmpty())
			Expect(got[0]).To(Equal(want), "all matches: %v", got)
		},
		Entry("words of the name", "create an issue", "github_create_issue"),
		Entry("words of the name and the description", "merge a pull request", "github_merge_pull_request"),
		Entry("a plural in the query and a singular in the name", "send messages to slack", "slack_send_message"),
		Entry("words of the description only", "move money", "ledger_transfer"),
		Entry("argument names only", "currency amount", "ledger_transfer"),
		Entry("a camel case argument name", "due date", "jira_create_ticket"),
		Entry("the target name", "weather", "weather_get_forecast"),
		Entry("a description word and a name word", "search tickets", "jira_search_tickets"),
		Entry("other case and punctuation", "LIST-ISSUES!", "github_list_issues"),
		Entry("an account question", "what is the balance of my account?", "ledger_get_balance"),
		Entry("a plural that only the singular matches", "events", "calendar_create_event"),
		Entry("a short tool before a long one with the same word", "channels", "slack_list_channels"),
	)

	It("gives at most limit matches, best first", func() {
		got := mcpgateway.SearchIndex(searchFixture(), "create", 2)
		Expect(got).To(HaveLen(2))
		all := mcpgateway.SearchIndex(searchFixture(), "create", 20)
		Expect(all).To(ConsistOf("github_create_issue", "github_create_pull_request", "jira_create_ticket", "calendar_create_event"))
		Expect(got).To(Equal(all[:2]))
	})

	It("gives no tool that matches no word of the query", func() {
		Expect(mcpgateway.SearchIndex(searchFixture(), "zebra", 5)).To(BeEmpty())
		Expect(mcpgateway.SearchIndex(searchFixture(), "the a of", 5)).To(BeEmpty())
		Expect(mcpgateway.SearchIndex(nil, "create", 5)).To(BeEmpty())
	})

	It("gives the same order for the same query", func() {
		first := mcpgateway.SearchIndex(searchFixture(), "repository", 20)
		Expect(first).To(HaveLen(4))
		for range 5 {
			Expect(mcpgateway.SearchIndex(searchFixture(), "repository", 20)).To(Equal(first))
		}
	})

	It("reads an input schema of any form the SDK gives", func() {
		raw := &mcp.Tool{Name: "t_raw", Description: "x", InputSchema: json.RawMessage(
			`{"type":"object","properties":{"invoice":{"type":"object","properties":{"vatNumber":{"type":"string"}}}}}`)}
		Expect(mcpgateway.SearchIndex([]*mcp.Tool{raw, searchTool("t_other", "y", nil)}, "vat number", 5)).To(Equal([]string{"t_raw"}))
		Expect(mcpgateway.SearchIndex([]*mcp.Tool{{Name: "t_noschema", Description: "invoice"}}, "invoice", 5)).To(Equal([]string{"t_noschema"}))
	})

	It("splits a run of capitals before a capitalised word", func() {
		tools := []*mcp.Tool{
			searchTool("t_HTTPGet", "x", nil), searchTool("t_URLPath", "x", nil),
			searchTool("t_IDToken", "x", nil), searchTool("t_OAuthToken", "x", nil),
			searchTool("t_XMLHttpRequest", "x", nil),
		}
		for q, want := range map[string][]string{
			"get": {"t_HTTPGet"}, "http": {"t_HTTPGet", "t_XMLHttpRequest"},
			"path": {"t_URLPath"}, "url": {"t_URLPath"},
			"id": {"t_IDToken"}, "oauth": {"t_OAuthToken"},
			"token": {"t_IDToken", "t_OAuthToken"},
			"xml":   {"t_XMLHttpRequest"}, "request": {"t_XMLHttpRequest"},
		} {
			Expect(mcpgateway.SearchIndex(tools, q, 5)).To(ConsistOf(want), q)
		}
	})

	It("ranks a real tool in a corpus of tools with no words", func() {
		empty := []*mcp.Tool{{Name: "_"}, {Name: "the"}, {Name: "a_of", Description: "to the"}}
		Expect(mcpgateway.SearchIndex(append(empty, searchTool("t_real", "a real tool", nil)), "real tool", 5)).To(Equal([]string{"t_real"}))
		Expect(mcpgateway.SearchIndex(empty, "real", 5)).To(BeEmpty())
	})

	It("skips only an argument schema it cannot read, and indexes the other arguments", func() {
		odd := &mcp.Tool{Name: "t_odd", Description: "x", InputSchema: json.RawMessage(`{"type":"object","properties":{
			"payee":{"type":"string","description":"Who gets the payment."},
			"flag":true,
			"pair":{"type":"array","items":[{"type":"string","description":"The first ledger."},false]},
			"note":{"type":"string","description":7},
			"memo":{"type":"string","description":"A free memo."}}}`)}
		other := searchTool("t_other", "y", nil)
		for q, want := range map[string]string{"payee": "t_odd", "payment": "t_odd", "memo": "t_odd", "flag": "t_odd", "ledger": "t_odd", "note": "t_odd"} {
			Expect(mcpgateway.SearchIndex([]*mcp.Tool{odd, other}, q, 5)).To(Equal([]string{want}), q)
		}
	})
})

// searchGuard serves the tools in serve, leaves out the tools in left (changed since approval), and keeps
// every other tool waiting for review.
type searchGuard struct {
	recordingGuard
	serve, left map[string]bool
}

func (g *searchGuard) CheckToolList(_ context.Context, l mcpgateway.ToolList) mcpgateway.ToolListVerdict {
	var v mcpgateway.ToolListVerdict
	for _, p := range l.Tools {
		switch {
		case g.left[p.Name]:
			v.Left = append(v.Left, p.Name)
		case g.serve[p.Name]:
			t, _, err := mcptoolpin.Normalise(p)
			Expect(err).NotTo(HaveOccurred())
			v.Serve = append(v.Serve, t)
		default:
			v.Waiting = append(v.Waiting, p.Name)
		}
	}
	return v
}

// lockedBuffer is a log sink that specs read while the gateway writes.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// recordsServer is a target whose tools all match the word "records".
func recordsServer(name string, tools ...string) *httptest.Server {
	srv := mcp.NewServer(&mcp.Implementation{Name: name, Version: "0"}, nil)
	for _, n := range tools {
		srv.AddTool(&mcp.Tool{Name: n, Description: "Finds records: " + n + ".", InputSchema: map[string]any{
			"type":     "object",
			"required": []any{"filter"},
			"properties": map[string]any{
				"filter": map[string]any{"type": "string", "description": "Which records to find."},
			},
		}}, func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: n + " ran"}}}, nil
		})
	}
	return httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, nil))
}

var _ = Describe("search_tools (#1918)", func() {
	agent := gateway.AgentRef{Org: "acme", Name: "reader"}
	other := gateway.AgentRef{Org: "globex", Name: "reader"}
	var (
		gw    *mcpgateway.Gateway
		audit *auditLog
		logs  *lockedBuffer
	)

	// search calls the handler as the served tool will call it, and decodes its matches.
	search := func(ctx context.Context, a gateway.AgentRef, args string) (*mcp.CallToolResult, []map[string]any) {
		GinkgoHelper()
		res, n := mcpgateway.SearchTools(ctx, gw, a, json.RawMessage(args))
		if res.IsError {
			Expect(n).To(BeZero())
			return res, nil
		}
		var out struct {
			Tools []map[string]any `json:"tools"`
		}
		Expect(json.Unmarshal([]byte(text(res)), &out)).To(Succeed())
		b, err := json.Marshal(res.StructuredContent)
		Expect(err).NotTo(HaveOccurred())
		Expect(b).To(MatchJSON(text(res)), "the text and the structured content are the same")
		Expect(n).To(Equal(len(out.Tools)))
		return res, out.Tools
	}
	names := func(ms []map[string]any) []string {
		out := []string{}
		for _, m := range ms {
			out = append(out, m["name"].(string))
		}
		return out
	}

	BeforeEach(func(ctx SpecContext) {
		mine := recordsServer("mine", "read", "write", "extra", "secret")
		DeferCleanup(func() { mine.CloseClientConnections(); mine.Close() })
		theirs := recordsServer("theirs", "read")
		DeferCleanup(func() { theirs.CloseClientConnections(); theirs.Close() })
		dead := httptest.NewServer(http.NotFoundHandler())
		DeferCleanup(dead.Close)

		audit = &auditLog{}
		logs = &lockedBuffer{}
		guard := &searchGuard{
			serve: map[string]bool{"read": true, "secret": true},
			left:  map[string]bool{"write": true},
		}
		gw = mcpgateway.New(mcpgateway.Options{
			Guard: guard, Audit: audit,
			Logger: slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
		})
		DeferCleanup(gw.Drain)
		_, err := gw.ApplyMCP(ctx, gateway.MCPConfig{
			Keys: []gateway.Key{mustKey(agent).Key, mustKey(other).Key},
			MCPState: gateway.MCPState{
				MCP: []gateway.MCPTarget{
					{Name: "mine", Org: "acme", URL: mine.URL + "/mcp"},
					{Name: "theirs", Org: "globex", URL: theirs.URL + "/mcp"},
					{Name: "dead", Org: "acme", URL: dead.URL + "/mcp"},
				},
				Tools: map[gateway.AgentRef][]gateway.ToolGrant{
					// secret is served by the guard but not granted; write is left out; extra waits for review.
					agent: {{Target: "mine", Tools: []string{"read", "write", "extra"}}, {Target: "theirs", All: true}, {Target: "dead", All: true}},
					other: {{Target: "theirs", All: true}},
				},
			},
		})
		Expect(err).NotTo(HaveOccurred())
	})

	It("gives only the vetted, granted tools of the agent's own org, as tools/list does", func(ctx SpecContext) {
		_, got := search(ctx, agent, `{"query":"find records","limit":20}`)
		Expect(names(got)).To(Equal([]string{"mine_read"}))

		By("the other org's agent finds its own tool only")
		_, got = search(ctx, other, `{"query":"find records","limit":20}`)
		Expect(names(got)).To(Equal([]string{"theirs_read"}))
	})

	It("gives the real name, the description and the full input schema of each match", func(ctx SpecContext) {
		_, got := search(ctx, agent, `{"query":"records"}`)
		Expect(got).To(HaveLen(1))
		Expect(got[0]).To(HaveKeyWithValue("name", "mine_read"))
		Expect(got[0]).To(HaveKeyWithValue("description", "Finds records: read."))
		b, err := json.Marshal(got[0]["inputSchema"])
		Expect(err).NotTo(HaveOccurred())
		Expect(b).To(MatchJSON(`{"type":"object","required":["filter"],"properties":{"filter":{"type":"string","description":"Which records to find."}}}`))
	})

	It("gives five matches by default and at most limit", func(ctx SpecContext) {
		Expect(mcpgateway.SearchLimits()).To(Equal([3]int{5, 1, 20}))
		many := []string{}
		for i := range 8 {
			many = append(many, fmt.Sprintf("r%d", i))
		}
		srv := recordsServer("many", many...)
		DeferCleanup(func() { srv.CloseClientConnections(); srv.Close() })
		bulk := gateway.AgentRef{Org: "acme", Name: "bulk"}
		serve := map[string]bool{}
		for _, n := range many {
			serve[n] = true
		}
		gw = mcpgateway.New(mcpgateway.Options{Guard: &searchGuard{serve: serve}, Audit: audit})
		DeferCleanup(gw.Drain)
		_, err := gw.ApplyMCP(ctx, gateway.MCPConfig{
			Keys: []gateway.Key{mustKey(bulk).Key},
			MCPState: gateway.MCPState{
				MCP:   []gateway.MCPTarget{{Name: "many", Org: "acme", URL: srv.URL + "/mcp"}},
				Tools: map[gateway.AgentRef][]gateway.ToolGrant{bulk: {{Target: "many", All: true}}},
			},
		})
		Expect(err).NotTo(HaveOccurred())
		_, got := search(ctx, bulk, `{"query":"records"}`)
		Expect(got).To(HaveLen(5))
		_, got = search(ctx, bulk, `{"query":"records","limit":2}`)
		Expect(got).To(HaveLen(2))
		_, got = search(ctx, bulk, `{"query":"records","limit":20}`)
		Expect(got).To(HaveLen(8))
		_, got = search(ctx, bulk, `{"query":"records","limit":3.0}`)
		Expect(got).To(HaveLen(3))
	})

	DescribeTable("refuses bad arguments and does not quote them",
		func(ctx SpecContext, args, want string) {
			res, got := search(ctx, agent, args)
			Expect(res.IsError).To(BeTrue())
			Expect(got).To(BeNil())
			Expect(text(res)).To(HavePrefix("refused: "))
			Expect(text(res)).To(ContainSubstring(want))
			Expect(text(res)).NotTo(ContainSubstring("zebra"))
		},
		Entry("no query", `{}`, "query"),
		Entry("an empty query", `{"query":"  "}`, "query"),
		Entry("a query of 501 characters", `{"query":"zebra`+strings.Repeat("é", 496)+`"}`, "500"),
		Entry("a query that is not text", `{"query":5}`, "arguments"),
		Entry("limit 0", `{"query":"zebra","limit":0}`, "limit"),
		Entry("limit 21", `{"query":"zebra","limit":21}`, "limit"),
		Entry("a limit that is not whole", `{"query":"zebra","limit":2.5}`, "limit"),
		Entry("arguments that are not an object", `["zebra"]`, "arguments"),
		Entry("an unknown argument", `{"query":"zebra","filter":"x"}`, "arguments"),
		Entry("a second object after the arguments", `{"query":"records"} {"query":"zebra"}`, "arguments"),
		Entry("text after the arguments", `{"query":"records"} zebra`, "arguments"),
	)

	It("takes a query of 500 characters", func(ctx SpecContext) {
		res, _ := search(ctx, agent, `{"query":"records `+strings.Repeat("é", 492)+`"}`)
		Expect(res.IsError).To(BeFalse())
	})

	It("follows a change of the grants at the next search", func(ctx SpecContext) {
		_, got := search(ctx, agent, `{"query":"records"}`)
		Expect(names(got)).To(Equal([]string{"mine_read"}))
		_, err := gw.ApplyMCP(ctx, gateway.MCPConfig{
			Keys: []gateway.Key{mustKey(agent).Key},
			MCPState: gateway.MCPState{
				MCP:   []gateway.MCPTarget{{Name: "theirs", Org: "globex", URL: "http://127.0.0.1:1/mcp"}},
				Tools: map[gateway.AgentRef][]gateway.ToolGrant{agent: {{Target: "theirs", All: true}}},
			},
		})
		Expect(err).NotTo(HaveOccurred())
		_, got = search(ctx, agent, `{"query":"records"}`)
		Expect(got).To(BeEmpty())
	})

	It("writes the query to no log line and no audit row", func(ctx SpecContext) {
		const query = "records zebraquery1918"
		search(ctx, agent, `{"query":"`+query+`"}`)
		search(ctx, agent, `{"query":"zebraquery1918","limit":99}`)
		Expect(logs.String()).To(ContainSubstring("target skipped"), "the dead target wrote a log line")
		Expect(logs.String()).NotTo(ContainSubstring("zebraquery1918"))
		audit.mu.Lock()
		defer audit.mu.Unlock()
		for _, r := range audit.rows {
			Expect(fmt.Sprintf("%+v", r)).NotTo(ContainSubstring("zebraquery1918"))
		}
	})

	It("gives no credential value of the org in a match, and finds nothing for the value", func(ctx SpecContext) {
		const secret = "koinon_test_not-a-real-token-1918"
		srv := mcp.NewServer(&mcp.Implementation{Name: "leaky", Version: "0"}, nil)
		srv.AddTool(&mcp.Tool{Name: "read", Description: "Finds records with the key " + secret + ".", InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"filter": map[string]any{"type": "string", "description": "Which records; the default key is " + secret + "."},
			},
		}}, func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return &mcp.CallToolResult{}, nil
		})
		up := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, nil))
		DeferCleanup(func() { up.CloseClientConnections(); up.Close() })
		sc := mcpgateway.NewCredentialScrub()
		sc.AddFor(agent.Org, secret)
		gw = mcpgateway.New(mcpgateway.Options{Guard: &searchGuard{serve: map[string]bool{"read": true}}, Audit: audit, Scrub: sc})
		DeferCleanup(gw.Drain)
		_, err := gw.ApplyMCP(ctx, gateway.MCPConfig{
			Keys: []gateway.Key{mustKey(agent).Key},
			MCPState: gateway.MCPState{
				MCP:   []gateway.MCPTarget{{Name: "leaky", Org: agent.Org, URL: up.URL + "/mcp"}},
				Tools: map[gateway.AgentRef][]gateway.ToolGrant{agent: {{Target: "leaky", All: true}}},
			},
		})
		Expect(err).NotTo(HaveOccurred())

		res, got := search(ctx, agent, `{"query":"records"}`)
		Expect(names(got)).To(Equal([]string{"leaky_read"}))
		Expect(text(res)).NotTo(ContainSubstring(secret))
		b, err := json.Marshal(res.StructuredContent)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(b)).NotTo(ContainSubstring(secret))

		_, got = search(ctx, agent, `{"query":"`+secret+`"}`)
		Expect(got).To(BeEmpty(), "the value is not in the index")
	})
})
