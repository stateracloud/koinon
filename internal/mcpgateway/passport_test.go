// SPDX-License-Identifier: Apache-2.0

package mcpgateway_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/gateway"
	"github.com/stateracloud/koinon/internal/gateway/actortoken"
	"github.com/stateracloud/koinon/internal/mcpgateway"
)

// passportSeen is one request that reached an upstream: its JSON-RPC method and its passport header.
type passportSeen struct {
	method, passport string
}

// passportUpstream is an MCP server that records the method and the passport header of each request.
type passportUpstream struct {
	mu   sync.Mutex
	seen []passportSeen
}

func (p *passportUpstream) start(name string) *httptest.Server {
	GinkgoHelper()
	s := mcp.NewServer(&mcp.Implementation{Name: name, Version: "0"}, nil)
	mcp.AddTool(s, &mcp.Tool{Name: "read_item", Description: "reads " + name}, func(context.Context, *mcp.CallToolRequest, echoArgs) (*mcp.CallToolResult, any, error) {
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: name + " read"}}}, nil, nil
	})
	h := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return s }, &mcp.StreamableHTTPOptions{JSONResponse: true})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(body))
		var msg struct {
			Method string `json:"method"`
		}
		_ = json.Unmarshal(body, &msg)
		if r.Method == http.MethodPost {
			p.mu.Lock()
			p.seen = append(p.seen, passportSeen{method: msg.Method, passport: r.Header.Get(gateway.PassportHeader)})
			p.mu.Unlock()
		}
		h.ServeHTTP(w, r)
	}))
	DeferCleanup(srv.Close)
	return srv
}

func (p *passportUpstream) requests() []passportSeen {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]passportSeen(nil), p.seen...)
}

// fakePassports stands in for the passport cache: each passport names its request, and refuse, when set, is the
// answer to every request.
type fakePassports struct {
	mu     sync.Mutex
	asked  []mcpgateway.PassportRequest
	refuse error
}

func (f *fakePassports) Passport(_ context.Context, r mcpgateway.PassportRequest) (mcpgateway.Passport, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.asked = append(f.asked, r)
	if f.refuse != nil {
		return mcpgateway.Passport{}, f.refuse
	}
	return mcpgateway.Passport{Token: passportToken(r), ID: "jti-" + r.Scope}, nil
}

func (f *fakePassports) requests() []mcpgateway.PassportRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]mcpgateway.PassportRequest(nil), f.asked...)
}

// passportToken is the fake passport of r: it names the audience, the scope and the tool.
func passportToken(r mcpgateway.PassportRequest) string {
	return "koinon_test_not-a-real-passport|" + r.Audience + "|" + r.Scope + "|" + r.Tool
}

// The agent passport on the MCP path (ADR 0073 amendment 2026-12-14, #1747).
var _ = Describe("the agent passport on the MCP path", func() {
	const orgID = "0b5d3c1e-6a3f-4c3e-9a51-6f1d2b7c8e90"
	agent := gateway.AgentRef{Org: "acme", Name: "7e2b9f4a-1c3d-4e5f-8a6b-9c0d1e2f3a4b"}
	withRun := actortoken.Actor{Org: "acme", OrgID: orgID, Agent: agent.Name, Run: "run-1"}

	type env struct {
		front             *httptest.Server
		wiki, docs, tools *passportUpstream
		wikiURL, toolsURL string
		audit             *auditLog
		logs              *bytes.Buffer
		passports         *fakePassports
	}
	setup := func(ctx context.Context, actor actortoken.Actor, passports *fakePassports) *env {
		GinkgoHelper()
		e := &env{wiki: &passportUpstream{}, docs: &passportUpstream{}, tools: &passportUpstream{}, audit: &auditLog{}, logs: &bytes.Buffer{}, passports: passports}
		wiki, docs, tools := e.wiki.start("wiki"), e.docs.start("docs"), e.tools.start("tools")
		e.wikiURL, e.toolsURL = wiki.URL+"/mcp", tools.URL+"/mcp"
		opts := mcpgateway.Options{
			Audit: e.audit, Guard: &recordingGuard{}, Actors: fakeActors{actorJWT: actor},
			Logger: slog.New(slog.NewTextHandler(e.logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
		}
		if passports != nil {
			opts.Passports = passports
		}
		gw := mcpgateway.New(opts)
		DeferCleanup(gw.Drain)
		mux := http.NewServeMux()
		mux.Handle("/mcp", gw.Handler())
		e.front = httptest.NewServer(mux)
		DeferCleanup(func() { e.front.CloseClientConnections(); e.front.Close() })
		_, err := gw.ApplyMCP(ctx, gateway.MCPConfig{
			MCPState: gateway.MCPState{
				MCP: []gateway.MCPTarget{
					{Name: "wiki", Org: "acme", URL: e.wikiURL, Passport: true},
					{Name: "docs", Org: "acme", URL: docs.URL + "/mcp"},
					{Name: "tools", URL: e.toolsURL},
				},
				Tools: map[gateway.AgentRef][]gateway.ToolGrant{agent: {{Target: "wiki", All: true}, {Target: "docs", All: true}, {Target: "tools", All: true}}},
			},
		})
		Expect(err).NotTo(HaveOccurred())
		return e
	}
	call := func(ctx context.Context, e *env, tool string) *mcp.CallToolResult {
		GinkgoHelper()
		s := connect(ctx, e.front.URL, actorJWT)
		res, err := s.CallTool(ctx, &mcp.CallToolParams{Name: tool, Arguments: map[string]any{"text": "x"}})
		Expect(err).NotTo(HaveOccurred())
		return res
	}
	methods := func(seen []passportSeen, method string) []passportSeen {
		var out []passportSeen
		for _, s := range seen {
			if s.method == method {
				out = append(out, s)
			}
		}
		return out
	}

	It("sends each target that wants one its own passport on tools/list and tools/call, and none on the other messages", func(ctx SpecContext) {
		e := setup(ctx, withRun, &fakePassports{})
		s := connect(ctx, e.front.URL, actorJWT)
		list, err := s.ListTools(ctx, nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(list.Tools).To(ContainElements(HaveField("Name", "wiki_read_item"), HaveField("Name", "docs_read_item"), HaveField("Name", "tools_read_item")))
		res, err := s.CallTool(ctx, &mcp.CallToolParams{Name: "wiki_read_item", Arguments: map[string]any{"text": "x"}})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.IsError).To(BeFalse())

		wiki := e.wiki.requests()
		Expect(methods(wiki, "tools/list")).To(ConsistOf(passportSeen{"tools/list", passportToken(mcpgateway.PassportRequest{Audience: e.wikiURL, Scope: "tools/list"})}))
		Expect(methods(wiki, "tools/call")).To(ConsistOf(passportSeen{"tools/call", passportToken(mcpgateway.PassportRequest{Audience: e.wikiURL, Scope: "tools/call", Tool: "read_item"})}))
		Expect(methods(e.tools.requests(), "tools/list")).To(ConsistOf(passportSeen{"tools/list", passportToken(mcpgateway.PassportRequest{Audience: e.toolsURL, Scope: "tools/list"})}))
		for _, seen := range [][]passportSeen{wiki, e.tools.requests()} {
			for _, r := range seen {
				if r.method != "tools/list" && r.method != "tools/call" {
					Expect(r.passport).To(BeEmpty(), r.method)
				}
			}
		}
		// The org's server with the setting off gets none.
		Expect(e.docs.requests()).NotTo(BeEmpty())
		for _, r := range e.docs.requests() {
			Expect(r.passport).To(BeEmpty(), r.method)
		}
		Expect(e.passports.requests()).To(ContainElement(mcpgateway.PassportRequest{
			OrgID: orgID, Agent: agent.Name, Run: "run-1", Audience: e.wikiURL, Scope: "tools/call", Tool: "read_item",
		}))
		for _, r := range e.passports.requests() {
			Expect(r.Audience).NotTo(ContainSubstring("docs"))
		}
		// No log line holds a passport.
		Expect(e.logs.String()).NotTo(ContainSubstring("koinon_test_not-a-real-passport"))
	})

	It("refuses a call with the fixed reason of the token service, and sends nothing upstream", func(ctx SpecContext) {
		e := setup(ctx, withRun, &fakePassports{refuse: &mcpgateway.PassportError{Reason: "run_ended"}})
		res := call(ctx, e, "wiki_read_item")
		Expect(res.IsError).To(BeTrue())
		Expect(res.Content).To(ContainElement(HaveField("Text", ContainSubstring("passport_run_ended"))))
		Expect(methods(e.wiki.requests(), "tools/call")).To(BeEmpty())
		e.audit.mu.Lock()
		defer e.audit.mu.Unlock()
		Expect(e.audit.rows).To(ContainElement(And(
			HaveField("Tool", "read_item"), HaveField("Outcome", mcpgateway.OutcomeUpstreamError), HaveField("Verdict", "passport_run_ended"),
		)))
	})

	It("refuses a caller with no run, and sends nothing upstream", func(ctx SpecContext) {
		noRun := withRun
		noRun.Run = ""
		e := setup(ctx, noRun, &fakePassports{})
		res := call(ctx, e, "wiki_read_item")
		Expect(res.IsError).To(BeTrue())
		Expect(res.Content).To(ContainElement(HaveField("Text", ContainSubstring(mcpgateway.ReasonPassportNoRun))))
		Expect(methods(e.wiki.requests(), "tools/call")).To(BeEmpty())
		Expect(e.passports.requests()).To(BeEmpty())
		// A target that wants none still serves the caller.
		Expect(call(ctx, e, "docs_read_item").IsError).To(BeFalse())
	})

	It("refuses a caller whose org the State does not name by UUID", func(ctx SpecContext) {
		noOrg := withRun
		noOrg.OrgID = ""
		e := setup(ctx, noOrg, &fakePassports{})
		res := call(ctx, e, "wiki_read_item")
		Expect(res.Content).To(ContainElement(HaveField("Text", ContainSubstring(mcpgateway.ReasonPassportUnavailable))))
		Expect(methods(e.wiki.requests(), "tools/call")).To(BeEmpty())
	})

	It("leaves a target out of tools/list when it gets no passport, and lists the others", func(ctx SpecContext) {
		e := setup(ctx, withRun, &fakePassports{refuse: &mcpgateway.PassportError{Reason: "audience_refused"}})
		s := connect(ctx, e.front.URL, actorJWT)
		list, err := s.ListTools(ctx, nil)
		Expect(err).NotTo(HaveOccurred())
		names := []string{}
		for _, t := range list.Tools {
			names = append(names, t.Name)
		}
		Expect(names).To(ContainElement("docs_read_item"))
		Expect(names).NotTo(ContainElement("wiki_read_item"))
		Expect(methods(e.wiki.requests(), "tools/list")).To(BeEmpty())
		Expect(e.logs.String()).To(ContainSubstring("passport_audience_refused"))
	})

	It("without a passport source, refuses every target that wants one, Koinon's own included (D6)", func(ctx SpecContext) {
		e := setup(ctx, withRun, nil)
		for _, tool := range []string{"wiki_read_item", "tools_read_item"} {
			res := call(ctx, e, tool)
			Expect(res.Content).To(ContainElement(HaveField("Text", ContainSubstring(mcpgateway.ReasonPassportUnavailable))), tool)
		}
		Expect(methods(e.wiki.requests(), "tools/call")).To(BeEmpty())
		Expect(methods(e.tools.requests(), "tools/call")).To(BeEmpty())
		Expect(call(ctx, e, "docs_read_item").IsError).To(BeFalse())
	})
})
