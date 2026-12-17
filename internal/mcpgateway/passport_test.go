// SPDX-License-Identifier: Apache-2.0

package mcpgateway_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/gateway"
	"github.com/stateracloud/koinon/internal/gateway/actortoken"
	"github.com/stateracloud/koinon/internal/mcpargs"
	"github.com/stateracloud/koinon/internal/mcpgateway"
	"github.com/stateracloud/koinon/internal/mcpservers"
	"github.com/stateracloud/koinon/internal/mcptoolpin"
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
// answer to every request. refuseDiscovery, when set, is the answer to a request for a discovery passport only.
// refuseCall, when set, is the answer to each tools/call request after the first callsBefore of them.
type fakePassports struct {
	mu              sync.Mutex
	asked           []mcpgateway.PassportRequest
	refuse          error
	refuseDiscovery error
	refuseCall      error
	callsBefore     int
	calls           int
}

func (f *fakePassports) Passport(_ context.Context, r mcpgateway.PassportRequest) (mcpgateway.Passport, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.asked = append(f.asked, r)
	if f.refuse != nil {
		return mcpgateway.Passport{}, f.refuse
	}
	if r.Discovery && f.refuseDiscovery != nil {
		return mcpgateway.Passport{}, f.refuseDiscovery
	}
	if r.Scope == mcpgateway.PassportScopeCall {
		f.calls++
		if f.refuseCall != nil && f.calls > f.callsBefore {
			return mcpgateway.Passport{}, f.refuseCall
		}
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
		// exec is the org's executor key (D3): it names the org's UUID and no run.
		exec gateway.IssuedKey
		// probe is the prober's key of the org's server wiki (D5.2).
		probe gateway.IssuedKey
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
		e.exec = mustKey(gateway.AgentRef{Org: "acme", Name: gateway.MCPExecAgentName})
		e.exec.OrgID = orgID
		e.probe = mustKey(gateway.AgentRef{Org: "acme", Name: gateway.MCPProbeAgentPrefix + "wiki"})
		e.probe.OrgID = orgID
		_, err := gw.ApplyMCP(ctx, gateway.MCPConfig{
			Keys: []gateway.Key{e.exec.Key, e.probe.Key},
			MCPState: gateway.MCPState{
				MCP: []gateway.MCPTarget{
					{Name: "wiki", Org: "acme", URL: e.wikiURL, Passport: true},
					{Name: "docs", Org: "acme", URL: docs.URL + "/mcp"},
					{Name: "tools", URL: e.toolsURL},
				},
				Tools: map[gateway.AgentRef][]gateway.ToolGrant{
					agent:         {{Target: "wiki", All: true}, {Target: "docs", All: true}, {Target: "tools", All: true}},
					e.exec.Agent:  {{Target: "wiki", All: true}},
					e.probe.Agent: {{Target: "wiki", All: true}, {Target: "tools", All: true}},
				},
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

	call2 := func(ctx context.Context, e *env, tool string) *mcp.CallToolResult { return call(ctx, e, tool) }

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

	// A refusal on the passport step is a refusal of the gateway before anything is sent: the call log holds it as
	// refused_guard, with the fixed reason as verdict.
	It("refuses a call with the fixed reason of the token service, and sends nothing upstream", func(ctx SpecContext) {
		e := setup(ctx, withRun, &fakePassports{refuse: &mcpgateway.PassportError{Reason: "run_ended"}})
		res := call(ctx, e, "wiki_read_item")
		Expect(res.IsError).To(BeTrue())
		Expect(res.Content).To(ContainElement(HaveField("Text", ContainSubstring("passport_run_ended"))))
		Expect(methods(e.wiki.requests(), "tools/call")).To(BeEmpty())
		e.audit.mu.Lock()
		defer e.audit.mu.Unlock()
		Expect(e.audit.rows).To(ContainElement(And(
			HaveField("Tool", "read_item"), HaveField("Outcome", mcpgateway.OutcomeRefusedGuard), HaveField("Verdict", "passport_run_ended"),
		)))
	})

	It("refuses before the call check, so no person is asked to approve a call that cannot run", func(ctx SpecContext) {
		e := setup(ctx, withRun, &fakePassports{refuse: &mcpgateway.PassportError{Reason: "run_ended"}})
		checks := &callCounter{}
		// The same gateway with a guard that counts its call checks.
		gw := mcpgateway.New(mcpgateway.Options{
			Guard: checks, Audit: e.audit, Actors: fakeActors{actorJWT: withRun}, Passports: e.passports,
		})
		DeferCleanup(gw.Drain)
		_, err := gw.ApplyMCP(ctx, gateway.MCPConfig{MCPState: gateway.MCPState{
			MCP:   []gateway.MCPTarget{{Name: "wiki", Org: "acme", URL: e.wikiURL, Passport: true}},
			Tools: map[gateway.AgentRef][]gateway.ToolGrant{agent: {{Target: "wiki", All: true}}},
		}})
		Expect(err).NotTo(HaveOccurred())
		mux := http.NewServeMux()
		mux.Handle("/mcp", gw.Handler())
		front := httptest.NewServer(mux)
		DeferCleanup(func() { front.CloseClientConnections(); front.Close() })
		res, err := connect(ctx, front.URL, actorJWT).CallTool(ctx, &mcp.CallToolParams{Name: "wiki_read_item", Arguments: map[string]any{"text": "x"}})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.Content).To(ContainElement(HaveField("Text", ContainSubstring("passport_run_ended"))))
		Expect(checks.calls.Load()).To(BeZero())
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

	// The approval passport (D3): the executor names its approval in _meta; the gateway reads it from the executor key
	// only, and hashes the canonical arguments it received.
	Describe("the executor's call", func() {
		const approvalID = "5c2f0a4e-8d1b-4f6a-9e3c-7b2d1a0f9e8d"
		execCall := func(ctx context.Context, e *env, key string, args json.RawMessage, meta mcp.Meta) *mcp.CallToolResult {
			GinkgoHelper()
			s := connect(ctx, e.front.URL, key)
			params := &mcp.CallToolParams{Name: "wiki_read_item", Arguments: args}
			params.Meta = meta
			res, err := s.CallTool(ctx, params)
			Expect(err).NotTo(HaveOccurred())
			return res
		}

		It("asks for an approval passport with the approval and the hash of the canonical arguments, and no run", func(ctx SpecContext) {
			e := setup(ctx, withRun, &fakePassports{})
			res := execCall(ctx, e, e.exec.Material, json.RawMessage(`{"text":"x"}`), mcp.Meta{"dev.koinon/approval": approvalID})
			Expect(res.IsError).To(BeFalse())
			canonical, err := mcpargs.Canonical(json.RawMessage(`{"text":"x"}`))
			Expect(err).NotTo(HaveOccurred())
			// Asked before and after the call check; the cache of koinon-gateway makes it one Mint.
			Expect(e.passports.requests()).NotTo(BeEmpty())
			Expect(e.passports.requests()).To(HaveEach(mcpgateway.PassportRequest{
				OrgID: orgID, Audience: e.wikiURL, Scope: "tools/call", Tool: "read_item",
				Approval: approvalID, ArgsSHA256: mcpargs.Hash(canonical),
			}))
			Expect(methods(e.wiki.requests(), "tools/call")).To(HaveLen(1))
		})

		It("tells koinon-api's executor that a refusal is final and that no answer means not sent (D3.5)", func(ctx SpecContext) {
			call := func(e *env) error {
				_, err := mcpservers.CallTool(ctx, mcpservers.CallRequest{
					GatewayMCPURL: e.front.URL + "/mcp", Key: e.exec.Material, Target: "wiki", Tool: "read_item",
					Arguments: json.RawMessage(`{"text":"x"}`), Idempotency: approvalID,
				})
				return err
			}
			e := setup(ctx, withRun, &fakePassports{refuse: &mcpgateway.PassportError{Reason: "approval_refused"}})
			err := call(e)
			Expect(err).To(MatchError(mcpservers.ErrRefused))
			Expect(err).To(MatchError(ContainSubstring("passport_approval_refused")))

			e = setup(ctx, withRun, &fakePassports{refuse: errors.New("koinon-api did not answer")})
			Expect(call(e)).To(MatchError(mcpservers.ErrNotSent))
			Expect(methods(e.wiki.requests(), "tools/call")).To(BeEmpty())

			// An agent still gets a tool result that says why.
			Expect(call2(ctx, e, "wiki_read_item").IsError).To(BeTrue())
		})

		// The class of a refusal decides the answer to the executor: a transient refusal is a call that was not sent, and
		// every other refusal is final (D3.5).
		DescribeTable("answers the executor by the class of the refusal",
			func(ctx SpecContext, refusal error, want error) {
				e := setup(ctx, withRun, &fakePassports{refuse: refusal})
				_, err := mcpservers.CallTool(ctx, mcpservers.CallRequest{
					GatewayMCPURL: e.front.URL + "/mcp", Key: e.exec.Material, Target: "wiki", Tool: "read_item",
					Arguments: json.RawMessage(`{"text":"x"}`), Idempotency: approvalID,
				})
				Expect(err).To(MatchError(want))
				Expect(methods(e.wiki.requests(), "tools/call")).To(BeEmpty())
			},
			Entry("a transient refusal", &mcpgateway.PassportError{Reason: "no_signing_key", Transient: true}, mcpservers.ErrNotSent),
			Entry("a final refusal", &mcpgateway.PassportError{Reason: "run_ended"}, mcpservers.ErrRefused),
			Entry("no answer", errors.New("koinon-api did not answer"), mcpservers.ErrNotSent),
		)

		// An approved executor call re-checks the tool list of its target before it is sent. A target that wants a
		// passport gets the list with the discovery passport (ADR 0073 amendment 2026-12-15, D5.2).
		DescribeTable("re-checks the tool list of its target before an approved call is sent",
			func(ctx SpecContext, wantsPassport, changed bool) {
				e := setup(ctx, withRun, &fakePassports{})
				lists := &listGuard{}
				if changed {
					lists.left = []string{"read_item"}
				}
				gw := mcpgateway.New(mcpgateway.Options{Guard: lists, Audit: e.audit, Passports: e.passports})
				DeferCleanup(gw.Drain)
				_, err := gw.ApplyMCP(ctx, gateway.MCPConfig{
					Keys: []gateway.Key{e.exec.Key},
					MCPState: gateway.MCPState{
						MCP:   []gateway.MCPTarget{{Name: "wiki", Org: "acme", URL: e.wikiURL, Passport: wantsPassport}},
						Tools: map[gateway.AgentRef][]gateway.ToolGrant{e.exec.Agent: {{Target: "wiki", All: true}}},
					},
				})
				Expect(err).NotTo(HaveOccurred())
				mux := http.NewServeMux()
				mux.Handle("/mcp", gw.Handler())
				front := httptest.NewServer(mux)
				DeferCleanup(func() { front.CloseClientConnections(); front.Close() })
				res, err := mcpservers.CallTool(ctx, mcpservers.CallRequest{
					GatewayMCPURL: front.URL + "/mcp", Key: e.exec.Material, Target: "wiki", Tool: "read_item",
					Arguments: json.RawMessage(`{"text":"x"}`), Idempotency: approvalID,
				})
				Expect(err).NotTo(HaveOccurred())
				listed := methods(e.wiki.requests(), "tools/list")
				Expect(listed).NotTo(BeEmpty(), "the target's list was read before the call")
				if changed {
					Expect(res["isError"]).To(BeTrue())
					Expect(methods(e.wiki.requests(), "tools/call")).To(BeEmpty())
				} else {
					Expect(res["isError"]).To(BeFalse())
					Expect(methods(e.wiki.requests(), "tools/call")).To(HaveLen(1))
				}
				var approvals int
				for _, r := range e.passports.requests() {
					if r.Approval != "" {
						approvals++
					}
				}
				if wantsPassport {
					discovery := passportToken(mcpgateway.PassportRequest{Audience: e.wikiURL, Scope: "tools/list"})
					Expect(listed).To(HaveEach(passportSeen{"tools/list", discovery}), "the list carries the discovery passport")
					Expect(e.passports.requests()).To(ContainElement(mcpgateway.PassportRequest{
						OrgID: orgID, Audience: e.wikiURL, Scope: "tools/list", Discovery: true,
					}))
					Expect(approvals).To(Equal(1), "one approval passport for the call")
				} else {
					Expect(listed).To(HaveEach(passportSeen{"tools/list", ""}))
					Expect(e.passports.requests()).To(BeEmpty())
				}
			},
			Entry("a target that wants no passport, an unchanged tool", false, false),
			Entry("a target that wants no passport, a changed tool", false, true),
			Entry("a target that wants a passport, an unchanged tool", true, false),
			Entry("a target that wants a passport, a changed tool", true, true),
		)

		// The recheck of an approved call that gets no discovery passport sends nothing upstream. koinon-api learns the
		// refusal as a JSON-RPC error: a refusal with a fixed reason is final, and a passport that koinon-api did not
		// give is a call that was not sent, which it tries again (D3.5, D5.2).
		DescribeTable("answers an approved call whose recheck gets no discovery passport with a JSON-RPC error",
			func(ctx SpecContext, refusal error, want error, reason string) {
				e := setup(ctx, withRun, &fakePassports{refuseDiscovery: refusal})
				lists := &listGuard{}
				gw := mcpgateway.New(mcpgateway.Options{Guard: lists, Audit: e.audit, Passports: e.passports})
				DeferCleanup(gw.Drain)
				_, err := gw.ApplyMCP(ctx, gateway.MCPConfig{
					Keys: []gateway.Key{e.exec.Key},
					MCPState: gateway.MCPState{
						MCP:   []gateway.MCPTarget{{Name: "wiki", Org: "acme", URL: e.wikiURL, Passport: true}},
						Tools: map[gateway.AgentRef][]gateway.ToolGrant{e.exec.Agent: {{Target: "wiki", All: true}}},
					},
				})
				Expect(err).NotTo(HaveOccurred())
				mux := http.NewServeMux()
				mux.Handle("/mcp", gw.Handler())
				front := httptest.NewServer(mux)
				DeferCleanup(func() { front.CloseClientConnections(); front.Close() })
				_, err = mcpservers.CallTool(ctx, mcpservers.CallRequest{
					GatewayMCPURL: front.URL + "/mcp", Key: e.exec.Material, Target: "wiki", Tool: "read_item",
					Arguments: json.RawMessage(`{"text":"x"}`), Idempotency: approvalID,
				})
				Expect(err).To(MatchError(want))
				if reason != "" {
					Expect(err).To(MatchError(ContainSubstring(reason)))
				}
				Expect(e.wiki.requests()).To(BeEmpty(), "nothing went upstream")
			},
			Entry("a refusal with a fixed reason", &mcpgateway.PassportError{Reason: "audience_refused"},
				mcpservers.ErrRefused, "passport_audience_refused"),
			Entry("koinon-api did not answer", errors.New("koinon-api did not answer"), mcpservers.ErrNotSent, ""),
		)

		It("refuses the executor's call that names no approval, and sends nothing upstream (D5.1)", func(ctx SpecContext) {
			e := setup(ctx, withRun, &fakePassports{})
			_, err := mcpservers.CallTool(ctx, mcpservers.CallRequest{
				GatewayMCPURL: e.front.URL + "/mcp", Key: e.exec.Material, Target: "wiki", Tool: "read_item",
				Arguments: json.RawMessage(`{"text":"x"}`),
			})
			Expect(err).To(MatchError(mcpservers.ErrRefused))
			Expect(err).To(MatchError(ContainSubstring(mcpgateway.ReasonPassportNoRun)))
			Expect(methods(e.wiki.requests(), "tools/call")).To(BeEmpty())
		})

		It("ignores an approval that an agent names", func(ctx SpecContext) {
			e := setup(ctx, withRun, &fakePassports{})
			res := execCall(ctx, e, actorJWT, json.RawMessage(`{"text":"x"}`), mcp.Meta{"dev.koinon/approval": approvalID})
			Expect(res.IsError).To(BeFalse())
			for _, r := range e.passports.requests() {
				Expect(r.Approval).To(BeEmpty())
				Expect(r.Run).To(Equal("run-1"))
			}
		})
	})

	// The prober lists an org's server with a discovery passport (D5.2).
	It("gives the prober a discovery passport for the list of an org's server, and nothing else", func(ctx SpecContext) {
		e := setup(ctx, withRun, &fakePassports{})
		s := connect(ctx, e.front.URL, e.probe.Material)
		list, err := s.ListTools(ctx, nil)
		Expect(err).NotTo(HaveOccurred())
		names := []string{}
		for _, t := range list.Tools {
			names = append(names, t.Name)
		}
		Expect(names).To(ContainElement("wiki_read_item"))
		Expect(names).NotTo(ContainElement("tools_read_item"), "Koinon's own tool server gets no discovery passport")
		Expect(e.passports.requests()).To(ConsistOf(mcpgateway.PassportRequest{
			OrgID: orgID, Audience: e.wikiURL, Scope: "tools/list", Discovery: true,
		}))
		Expect(methods(e.wiki.requests(), "tools/list")).To(ConsistOf(passportSeen{"tools/list", passportToken(mcpgateway.PassportRequest{Audience: e.wikiURL, Scope: "tools/list"})}))

		res, err := s.CallTool(ctx, &mcp.CallToolParams{Name: "wiki_read_item", Arguments: map[string]any{"text": "x"}})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.Content).To(ContainElement(HaveField("Text", ContainSubstring(mcpgateway.ReasonPassportNoRun))))
	})
})

// callCounter is a guard that counts its call checks and allows each.
type callCounter struct {
	recordingGuard
	calls atomic.Int32
}

func (c *callCounter) CheckCall(context.Context, mcpgateway.Call) mcpgateway.Verdict {
	c.calls.Add(1)
	return mcpgateway.Verdict{}
}

// listGuard is a guard that checks tool lists and serves every tool as the target sent it.
type listGuard struct {
	recordingGuard
	// left are the tools that the check leaves out: their text is not the approved text.
	left []string
}

func (g *listGuard) CheckToolList(_ context.Context, l mcpgateway.ToolList) mcpgateway.ToolListVerdict {
	if len(g.left) == 0 {
		return mcpgateway.ToolListVerdict{Passthrough: true}
	}
	v := mcpgateway.ToolListVerdict{Left: g.left}
	for _, p := range l.Tools {
		if !slices.Contains(g.left, p.Name) {
			t, _, err := mcptoolpin.Normalise(p)
			if err == nil {
				v.Serve = append(v.Serve, t)
			}
		}
	}
	return v
}
