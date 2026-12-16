// SPDX-License-Identifier: Apache-2.0

package mcpgateway_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/onsi/gomega/gstruct"

	"github.com/stateracloud/koinon/internal/gateway"
	"github.com/stateracloud/koinon/internal/mcpgateway"
	"github.com/stateracloud/koinon/internal/testing/racescale"
)

var _ = Describe("the tool surface of an agent (#1920)", func() {
	progressive := gateway.AgentRef{Org: "acme", Name: "finder"}
	full := gateway.AgentRef{Org: "acme", Name: "lister"}
	const query = "zebra-unique-query-word"
	var (
		met      *mcpgateway.Metrics
		gw       *mcpgateway.Gateway
		audit    *auditLog
		front    *httptest.Server
		keys     map[gateway.AgentRef]gateway.IssuedKey
		upCalls  atomic.Int32
		upLists  atomic.Int32
		upMu     sync.Mutex
		upNamed  []string
		gate     chan struct{}
		openGate func()
		targets  []gateway.MCPTarget
	)

	// upstream serves the tools of one target. The target "t" has tools that read and write issues; the target
	// "search" has a real tool "tools", whose full name is the fixed name search_tools.
	upstream := func(tools ...string) *httptest.Server {
		GinkgoHelper()
		srv := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server {
			s := mcp.NewServer(&mcp.Implementation{Name: "up", Version: "0"}, nil)
			s.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
				return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
					if method == "tools/list" {
						upLists.Add(1)
					}
					return next(ctx, method, req)
				}
			})
			for _, n := range tools {
				s.AddTool(&mcp.Tool{Name: n, Description: "the tool " + strings.ReplaceAll(n, "_", " ") + " of issues", InputSchema: map[string]any{"type": "object"}},
					func(ctx context.Context, r *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
						upCalls.Add(1)
						upMu.Lock()
						upNamed = append(upNamed, n)
						upMu.Unlock()
						if n == "hold" {
							select {
							case <-gate:
							case <-ctx.Done():
							}
						}
						return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: n + " ran"}}}, nil
					})
			}
			return s
		}, &mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true}))
		DeferCleanup(srv.Close)
		return srv
	}

	setup := func(ctx context.Context, perOrg int) {
		GinkgoHelper()
		upCalls.Store(0)
		upLists.Store(0)
		upNamed = nil
		gate = make(chan struct{})
		var once sync.Once
		openGate = func() { once.Do(func() { close(gate) }) }
		DeferCleanup(func() { openGate() })
		t := upstream("read_issue", "write_issue", "hold")
		search := upstream("tools")
		audit = &auditLog{}
		met = mcpgateway.NewMetrics(prometheus.NewRegistry())
		// The agents call with actor tokens that name a run, so Koinon's own targets get their passport (ADR 0073
		// amendment 2026-12-14).
		actors := fakeActors{}
		for _, a := range []gateway.AgentRef{progressive, full} {
			tok, actor := runActor(a)
			actors[tok] = actor
		}
		gw = mcpgateway.New(mcpgateway.Options{Guard: mcpgateway.AllowGuard{}, Audit: audit, Metrics: met, MaxCallsPerOrg: perOrg, MaxCalls: -1, Actors: actors, Passports: &fakePassports{}})
		DeferCleanup(gw.Drain)
		mux := http.NewServeMux()
		mux.Handle("/mcp", gw.Handler())
		front = httptest.NewServer(mux)
		DeferCleanup(func() { front.CloseClientConnections(); front.Close() })
		keys = map[gateway.AgentRef]gateway.IssuedKey{progressive: mustKey(progressive), full: mustKey(full)}
		targets = []gateway.MCPTarget{{Name: "t", URL: t.URL}, {Name: "search", URL: search.URL}}
		grants := []gateway.ToolGrant{{Target: "t", All: true}, {Target: "search", All: true}}
		_, err := gw.ApplyMCP(ctx, gateway.MCPConfig{
			Keys: []gateway.Key{keys[progressive].Key, keys[full].Key},
			MCPState: gateway.MCPState{
				MCP:         targets,
				Tools:       map[gateway.AgentRef][]gateway.ToolGrant{progressive: grants, full: grants},
				Progressive: map[gateway.AgentRef]bool{progressive: true},
			},
		})
		Expect(err).NotTo(HaveOccurred())
	}

	session := func(ctx context.Context, a gateway.AgentRef) *mcp.ClientSession {
		GinkgoHelper()
		tok, _ := runActor(a)
		return connect(ctx, front.URL, tok)
	}
	call := func(ctx context.Context, s *mcp.ClientSession, name string, args any) *mcp.CallToolResult {
		GinkgoHelper()
		res, err := s.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
		Expect(err).NotTo(HaveOccurred())
		return res
	}
	rows := func() []mcpgateway.AuditRow {
		audit.mu.Lock()
		defer audit.mu.Unlock()
		out := append([]mcpgateway.AuditRow(nil), audit.rows...)
		audit.rows = nil
		return out
	}
	named := func() []string {
		upMu.Lock()
		defer upMu.Unlock()
		out := upNamed
		upNamed = nil
		return out
	}

	It("lists exactly search_tools and call_tool to a progressive agent, each with an input schema", func(ctx SpecContext) {
		setup(ctx, -1)
		res, err := session(ctx, progressive).ListTools(ctx, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(res.Tools).To(HaveLen(2))
		Expect(res.Tools[0].Name).To(Equal(mcpgateway.CallToolName))
		Expect(res.Tools[1].Name).To(Equal(mcpgateway.SearchToolsName))
		for _, t := range res.Tools {
			Expect(t.Description).NotTo(BeEmpty())
			schema, err := json.Marshal(t.InputSchema)
			Expect(err).NotTo(HaveOccurred())
			Expect(string(schema)).To(ContainSubstring(`"type":"object"`))
		}
		Expect(rows()).To(BeEmpty(), "a list writes no audit row")
	})

	It("does not change the list of a full agent", func(ctx SpecContext) {
		setup(ctx, -1)
		Expect(toolNames(ctx, session(ctx, full))).To(Equal([]string{"search_tools", "t_hold", "t_read_issue", "t_write_issue"}))
	})

	It("finds granted tools for a progressive agent and writes one audit row with no query", func(ctx SpecContext) {
		setup(ctx, -1)
		res := call(ctx, session(ctx, progressive), mcpgateway.SearchToolsName, map[string]any{"query": "write issues " + query, "limit": 2})
		Expect(res.IsError).To(BeFalse())
		var found struct {
			Tools []struct {
				Name string `json:"name"`
			} `json:"tools"`
		}
		Expect(json.Unmarshal([]byte(text(res)), &found)).To(Succeed())
		Expect(found.Tools).To(HaveLen(2))
		Expect(found.Tools[0].Name).To(Equal("t_write_issue"))

		got := rows()
		Expect(got).To(HaveLen(1), "exactly one row for the search")
		Expect(got[0]).To(gstruct.MatchFields(gstruct.IgnoreExtras, gstruct.Fields{
			"Agent":   Equal(progressive),
			"Target":  BeEmpty(),
			"Tool":    Equal(mcpgateway.SearchToolsName),
			"Outcome": Equal(mcpgateway.OutcomeOK),
			"Matches": gstruct.PointTo(Equal(2)),
		}))
		b, err := json.Marshal(got[0])
		Expect(err).NotTo(HaveOccurred())
		Expect(string(b)).NotTo(ContainSubstring(query), "no field of the row holds the query")
		Expect(upCalls.Load()).To(BeZero(), "a search calls no tool")
	})

	It("records a refused search with its tool and no matches", func(ctx SpecContext) {
		setup(ctx, -1)
		res := call(ctx, session(ctx, progressive), mcpgateway.SearchToolsName, map[string]any{"query": query, "limit": 99})
		Expect(res.IsError).To(BeTrue())
		Expect(text(res)).NotTo(ContainSubstring(query))
		got := rows()
		Expect(got).To(HaveLen(1))
		Expect(got[0]).To(gstruct.MatchFields(gstruct.IgnoreExtras, gstruct.Fields{
			"Target":  BeEmpty(),
			"Tool":    Equal(mcpgateway.SearchToolsName),
			"Outcome": Equal(mcpgateway.OutcomeToolError),
			"Matches": gstruct.PointTo(BeZero()),
		}))
	})

	It("calls a tool through call_tool with the row of that tool only", func(ctx SpecContext) {
		setup(ctx, -1)
		res := call(ctx, session(ctx, progressive), mcpgateway.CallToolName, map[string]any{"name": "t_read_issue", "arguments": map[string]any{}})
		Expect(res.IsError).To(BeFalse())
		Expect(text(res)).To(Equal("read_issue ran"))
		got := rows()
		Expect(got).To(HaveLen(1), "no row of its own for the outer call_tool call")
		Expect(got[0]).To(gstruct.MatchFields(gstruct.IgnoreExtras, gstruct.Fields{
			"Target": Equal("t"), "Tool": Equal("read_issue"), "Outcome": Equal(mcpgateway.OutcomeOK), "Matches": BeNil(),
		}))
	})

	It("takes one slot of the cap on calls in flight for a call_tool call", func(ctx SpecContext) {
		setup(ctx, 1)
		s := session(ctx, progressive)
		held := make(chan *mcp.CallToolResult, 1)
		go func() {
			defer GinkgoRecover()
			held <- call(ctx, s, mcpgateway.CallToolName, map[string]any{"name": "t_hold"})
		}()
		Eventually(upCalls.Load, racescale.D(5*time.Second)).Should(BeEquivalentTo(1), "the held call reached the target: it holds the slot")
		busy := call(ctx, session(ctx, progressive), mcpgateway.CallToolName, map[string]any{"name": "t_read_issue"})
		Expect(busy.IsError).To(BeTrue(), "the org cap is 1 and the held call has it")
		openGate()
		var res *mcp.CallToolResult
		Eventually(held, racescale.D(5*time.Second)).Should(Receive(&res))
		Expect(res.IsError).To(BeFalse(), "the held call took one slot, not two")
		Expect(text(res)).To(Equal("hold ran"))
		Eventually(func() []mcpgateway.Outcome {
			out := []mcpgateway.Outcome{}
			audit.mu.Lock()
			defer audit.mu.Unlock()
			for _, r := range audit.rows {
				out = append(out, r.Outcome)
			}
			return out
		}, racescale.D(5*time.Second)).Should(ConsistOf(mcpgateway.OutcomeRefusedBusy, mcpgateway.OutcomeOK))
	})

	It("lets a progressive agent call a granted tool by its real name", func(ctx SpecContext) {
		setup(ctx, -1)
		res := call(ctx, session(ctx, progressive), "t_write_issue", map[string]any{})
		Expect(res.IsError).To(BeFalse())
		Expect(text(res)).To(Equal("write_issue ran"))
		Expect(rows()).To(HaveLen(1))
	})

	It("gives the fixed name to the fixed tool on a progressive surface, and the real tool to call_tool", func(ctx SpecContext) {
		setup(ctx, -1)
		s := session(ctx, progressive)
		res := call(ctx, s, "search_tools", map[string]any{"query": "read"})
		Expect(res.IsError).To(BeFalse())
		Expect(text(res)).To(HavePrefix(`{"tools":`))
		Expect(named()).To(BeEmpty(), "the real tool search_tools did not run")
		rows()
		Expect(testutil.ToFloat64(met.Calls.WithLabelValues(string(mcpgateway.OutcomeOK)))).To(Equal(1.0),
			"a search_tools call counts as a tool call, with the outcome of its audit row")

		res = call(ctx, s, mcpgateway.CallToolName, map[string]any{"name": "search_tools"})
		Expect(text(res)).To(Equal("tools ran"))
		Expect(named()).To(Equal([]string{"tools"}))
	})

	It("has no fixed tools on a full surface", func(ctx SpecContext) {
		setup(ctx, -1)
		s := session(ctx, full)
		Expect(text(call(ctx, s, "search_tools", map[string]any{"query": "read"}))).To(Equal("tools ran"), "the real tool of the target search")
		By("call_tool is a real name: the target call, which the agent has no grant for")
		res := call(ctx, s, mcpgateway.CallToolName, map[string]any{"name": "t_read_issue"})
		Expect(res.IsError).To(BeTrue())
		Expect(text(res)).To(Equal("refused: the tool is not granted to this agent"))
		Expect(named()).To(Equal([]string{"tools"}))
	})

	It("refuses a tool outside a partial grant the same way by its real name and through call_tool", func(ctx SpecContext) {
		setup(ctx, -1)
		_, err := gw.ApplyMCP(ctx, gateway.MCPConfig{
			Keys: []gateway.Key{keys[progressive].Key},
			MCPState: gateway.MCPState{
				MCP:         targets,
				Tools:       map[gateway.AgentRef][]gateway.ToolGrant{progressive: {{Target: "t", Tools: []string{"read_issue"}}}},
				Progressive: map[gateway.AgentRef]bool{progressive: true},
			},
		})
		Expect(err).NotTo(HaveOccurred())
		s := session(ctx, progressive)
		By("the granted tool runs through call_tool")
		Expect(text(call(ctx, s, mcpgateway.CallToolName, map[string]any{"name": "t_read_issue"}))).To(Equal("read_issue ran"))
		Expect(named()).To(Equal([]string{"read_issue"}))
		_ = rows()

		By("the tool outside the grant, by its real name")
		direct := call(ctx, s, "t_write_issue", map[string]any{})
		Expect(direct.IsError).To(BeTrue())
		Expect(text(direct)).To(Equal("refused: the tool is not granted to this agent"))
		byName := rows()
		Expect(byName).To(HaveLen(1))

		By("the same tool through call_tool")
		via := call(ctx, s, mcpgateway.CallToolName, map[string]any{"name": "t_write_issue", "arguments": map[string]any{}})
		Expect(via.IsError).To(BeTrue())
		Expect(text(via)).To(Equal(text(direct)))
		viaCall := rows()
		Expect(viaCall).To(HaveLen(1))
		Expect(viaCall[0]).To(gstruct.MatchFields(gstruct.IgnoreExtras, gstruct.Fields{
			"Agent":    Equal(byName[0].Agent),
			"Target":   Equal(byName[0].Target),
			"Tool":     Equal(byName[0].Tool),
			"Outcome":  Equal(mcpgateway.OutcomeRefusedGrant),
			"Verdict":  Equal(byName[0].Verdict),
			"CredKind": Equal(byName[0].CredKind),
			"Matches":  BeNil(),
		}))
		Expect(byName[0].Outcome).To(Equal(mcpgateway.OutcomeRefusedGrant))
		Expect(named()).To(BeEmpty(), "the target got no call of the tool outside the grant")
	})

	It("follows a change of the setting at the next apply", func(ctx SpecContext) {
		setup(ctx, -1)
		Expect(toolNames(ctx, session(ctx, full))).To(HaveLen(4))
		grants := []gateway.ToolGrant{{Target: "t", All: true}, {Target: "search", All: true}}
		cfg := gateway.MCPConfig{
			Keys: []gateway.Key{keys[progressive].Key, keys[full].Key},
			MCPState: gateway.MCPState{
				MCP:   targets,
				Tools: map[gateway.AgentRef][]gateway.ToolGrant{progressive: grants, full: grants},
			},
		}
		before := gw.Revision()
		cfg.Progressive = map[gateway.AgentRef]bool{full: true}
		_, err := gw.ApplyMCP(ctx, cfg)
		Expect(err).NotTo(HaveOccurred())
		Expect(gw.Revision()).NotTo(Equal(before), "the surface is part of the revision")
		Expect(toolNames(ctx, session(ctx, full))).To(Equal([]string{mcpgateway.CallToolName, mcpgateway.SearchToolsName}))
		Expect(toolNames(ctx, session(ctx, progressive))).To(HaveLen(4))
	})
})
