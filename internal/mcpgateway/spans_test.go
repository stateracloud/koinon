// SPDX-License-Identifier: Apache-2.0

package mcpgateway_test

import (
	"net/http"
	"net/http/httptest"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"

	"github.com/stateracloud/koinon/internal/gateway"
	"github.com/stateracloud/koinon/internal/mcpgateway"
)

// issue #1838: the span of a tool call follows the MCP conventions and names the agent and the run by their IDs,
// never the org slug or the target's name.
var _ = Describe("the span of an MCP tool call", func() {
	agent := gateway.AgentRef{Org: "acme-span-org", Name: "agent-1838"}
	open := gateway.AgentRef{Org: "acme-span-org", Name: "agent-all"}
	probe := gateway.AgentRef{Org: "acme-span-org", Name: gateway.MCPProbeAgentPrefix + "wikitarget"}
	var (
		rec               *tracetest.SpanRecorder
		front             *httptest.Server
		openKey, probeKey gateway.IssuedKey
	)

	BeforeEach(func(ctx SpecContext) {
		openKey, probeKey = mustKey(open), mustKey(probe)
		up := fakeUpstream("wikitarget", &upstreamLog{})
		DeferCleanup(up.Close)
		rec = tracetest.NewSpanRecorder()
		gw := mcpgateway.New(mcpgateway.Options{
			Audit: &auditLog{}, Guard: &recordingGuard{},
			Tracer: sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec)).Tracer("t"),
			Actors: fakeActors{actorJWT: {Org: agent.Org, Agent: agent.Name, Run: "run-1838"}},
		})
		DeferCleanup(gw.Drain)
		mux := http.NewServeMux()
		mux.Handle("/mcp", gw.Handler())
		front = httptest.NewServer(mux)
		DeferCleanup(func() { front.CloseClientConnections(); front.Close() })
		_, err := gw.ApplyMCP(ctx, gateway.MCPConfig{
			Keys: []gateway.Key{mustKey(agent).Key, openKey.Key, probeKey.Key},
			MCPState: gateway.MCPState{
				MCP: []gateway.MCPTarget{{Name: "wikitarget", Org: agent.Org, URL: up.URL + "/mcp"}},
				Tools: map[gateway.AgentRef][]gateway.ToolGrant{
					agent: {{Target: "wikitarget", Tools: []string{"read_item"}}},
					open:  {{Target: "wikitarget", All: true}},
					probe: {{Target: "wikitarget", All: true}},
				},
			},
		})
		Expect(err).NotTo(HaveOccurred())
	})

	span := func() sdktrace.ReadOnlySpan {
		Eventually(rec.Ended).Should(HaveLen(1))
		s := rec.Ended()[0]
		Expect(s.Name()).NotTo(ContainSubstring("wikitarget"))
		for _, kv := range s.Attributes() {
			Expect(kv.Value.String()).NotTo(Or(ContainSubstring(agent.Org), ContainSubstring("wikitarget")), string(kv.Key))
		}
		return s
	}

	It("names the method and the tool, and carries the agent and the run of the actor", func(ctx SpecContext) {
		s := connect(ctx, front.URL, actorJWT)
		Expect(toolNames(ctx, s)).To(ConsistOf("wikitarget_read_item"))
		res, err := s.CallTool(ctx, &mcp.CallToolParams{Name: "wikitarget_read_item", Arguments: map[string]any{"text": "x"}})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.IsError).To(BeFalse())
		sp := span()
		Expect(sp.Name()).To(Equal("tools/call read_item"))
		Expect(sp.SpanKind()).To(Equal(trace.SpanKindServer))
		Expect(sp.Attributes()).To(ContainElements(
			attribute.String("mcp.method.name", "tools/call"),
			attribute.String("gen_ai.operation.name", "execute_tool"),
			attribute.String("gen_ai.tool.name", "read_item"),
			attribute.String("gen_ai.agent.id", agent.Name),
			attribute.String("koinon.run", "run-1838"),
		))
	})

	It("names no tool for a call that is not granted, and gives it error.type", func(ctx SpecContext) {
		s := connect(ctx, front.URL, actorJWT)
		res, err := s.CallTool(ctx, &mcp.CallToolParams{Name: "wikitarget_delete_all"})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.IsError).To(BeTrue())
		sp := span()
		Expect(sp.Name()).To(Equal("tools/call"))
		Expect(sp.Attributes()).To(ContainElement(attribute.String("error.type", string(mcpgateway.OutcomeRefusedGrant))))
		Expect(sp.Attributes()).NotTo(ContainElement(HaveField("Key", attribute.Key("gen_ai.tool.name"))))
		Expect(sp.Status().Code.String()).To(Equal("Error"))
	})

	// The text of a span with no tool: the name, the attributes, the events and the status.
	spanText := func(sp sdktrace.ReadOnlySpan) string {
		var b strings.Builder
		b.WriteString(sp.Name() + " " + sp.Status().Description)
		for _, kv := range sp.Attributes() {
			b.WriteString(" " + string(kv.Key) + "=" + kv.Value.String())
		}
		for _, e := range sp.Events() {
			b.WriteString(" " + e.Name)
			for _, kv := range e.Attributes {
				b.WriteString(" " + string(kv.Key) + "=" + kv.Value.String())
			}
		}
		return b.String()
	}

	It("names no tool that is not in the target's list, also under an all grant", func(ctx SpecContext) {
		const unlisted = "zq1838unlistedtext"
		s := connect(ctx, front.URL, openKey.Material)
		Expect(toolNames(ctx, s)).To(ContainElement("wikitarget_read_item"))
		Eventually(rec.Ended).Should(BeEmpty())
		res, err := s.CallTool(ctx, &mcp.CallToolParams{Name: "wikitarget_" + unlisted})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.IsError).To(BeTrue())
		sp := span()
		Expect(sp.Name()).To(Equal("tools/call"))
		Expect(sp.Attributes()).NotTo(ContainElement(HaveField("Key", attribute.Key("gen_ai.tool.name"))))
		Expect(spanText(sp)).NotTo(ContainSubstring(unlisted))
	})

	It("names no tool before the gateway has seen the target's list", func(ctx SpecContext) {
		s := connect(ctx, front.URL, actorJWT)
		res, err := s.CallTool(ctx, &mcp.CallToolParams{Name: "wikitarget_read_item", Arguments: map[string]any{"text": "x"}})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.IsError).To(BeFalse())
		sp := span()
		Expect(sp.Name()).To(Equal("tools/call"))
		Expect(sp.Attributes()).NotTo(ContainElement(HaveField("Key", attribute.Key("gen_ai.tool.name"))))
	})

	It("sets no agent ID for one of Koinon's own MCP agents, whose name holds the server's name", func(ctx SpecContext) {
		s := connect(ctx, front.URL, probeKey.Material)
		Expect(toolNames(ctx, s)).To(ContainElement("wikitarget_read_item"))
		res, err := s.CallTool(ctx, &mcp.CallToolParams{Name: "wikitarget_read_item", Arguments: map[string]any{"text": "x"}})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.IsError).To(BeFalse())
		sp := span()
		Expect(sp.Name()).To(Equal("tools/call read_item"))
		Expect(sp.Attributes()).NotTo(ContainElement(HaveField("Key", attribute.Key("gen_ai.agent.id"))))
	})
})
