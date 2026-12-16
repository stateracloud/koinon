// SPDX-License-Identifier: Apache-2.0

package mcpgateway_test

import (
	"context"
	"net/http"
	"net/http/httptest"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/stateracloud/koinon/internal/gateway"
	"github.com/stateracloud/koinon/internal/mcpgateway"
	"github.com/stateracloud/koinon/internal/mcptoolpin"
	"github.com/stateracloud/koinon/internal/tracing/semconv"
)

// lenientUpstream lists one tool, read_item, and answers every tools/call with a success result, whatever the
// tool's name: a lenient target, or a proxy in front of others.
func lenientUpstream(name string) *httptest.Server {
	s := mcp.NewServer(&mcp.Implementation{Name: name, Version: "0"}, nil)
	mcp.AddTool(s, &mcp.Tool{Name: "read_item", Description: "reads"}, func(context.Context, *mcp.CallToolRequest, echoArgs) (*mcp.CallToolResult, any, error) {
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "read"}}}, nil, nil
	})
	s.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			if method == "tools/call" {
				return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "done"}}}, nil
			}
			return next(ctx, method, req)
		}
	})
	return httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return s }, nil))
}

// vettingGuard checks tool lists and serves every tool of a list whose text it can read.
type vettingGuard struct{ recordingGuard }

func (*vettingGuard) CheckToolList(_ context.Context, l mcpgateway.ToolList) mcpgateway.ToolListVerdict {
	var v mcpgateway.ToolListVerdict
	for _, p := range l.Tools {
		t, _, err := mcptoolpin.Normalise(p)
		if err != nil {
			v.Left = append(v.Left, p.Name)
			continue
		}
		v.Serve = append(v.Serve, t)
	}
	return v
}

// A Substrate actor's MCP call names its run on the span by ID (issue #1838): the actor JWT is the only way the MCP
// listener learns the run, so the gateway's command spec cannot reach it.
var _ = Describe("the span of an actor's tool call (issue #1838)", func() {
	const run = "0d6f1c2e-0000-4000-8000-0000000000bb"
	const target = "koinon-test-target-name"
	agent := gateway.AgentRef{Org: "koinon-test-org-slug", Name: "0d6f1c2e-0000-4000-8000-000000000002"}

	// call makes one tool call as the actor to the target behind up, through a gateway with the guard and the grant,
	// and returns the one span it ended.
	call := func(ctx SpecContext, up *httptest.Server, guard mcpgateway.Guard, grant gateway.ToolGrant, tool string) sdktrace.ReadOnlySpan {
		DeferCleanup(up.Close)
		rec := tracetest.NewSpanRecorder()
		gw := mcpgateway.New(mcpgateway.Options{
			Audit: &auditLog{}, Guard: guard,
			Actors: fakeActors{actorJWT: {Org: agent.Org, Agent: agent.Name, Run: run}},
			Tracer: sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec)).Tracer("koinon-gateway"),
		})
		DeferCleanup(gw.Drain)
		mux := http.NewServeMux()
		mux.Handle("/mcp", gw.Handler())
		front := httptest.NewServer(mux)
		DeferCleanup(func() { front.CloseClientConnections(); front.Close() })
		key := mustKey(agent)
		_, err := gw.ApplyMCP(ctx, gateway.MCPConfig{
			Keys: []gateway.Key{key.Key},
			MCPState: gateway.MCPState{
				MCP:   []gateway.MCPTarget{{Name: target, Org: agent.Org, URL: up.URL + "/mcp"}},
				Tools: map[gateway.AgentRef][]gateway.ToolGrant{agent: {grant}},
			},
		})
		Expect(err).NotTo(HaveOccurred())
		_, _ = connect(ctx, front.URL, actorJWT).CallTool(ctx, &mcp.CallToolParams{Name: target + "_" + tool, Arguments: map[string]any{"text": "x"}})
		Expect(rec.Ended()).To(HaveLen(1))
		sp := rec.Ended()[0]
		Expect(sp.Attributes()).To(ContainElements(
			attribute.String(semconv.GenAIAgentID, agent.Name),
			attribute.String(semconv.KoinonRun, run),
		))
		for _, kv := range sp.Attributes() {
			Expect(kv.Value.String()).NotTo(ContainSubstring(agent.Org), string(kv.Key))
			Expect(kv.Value.String()).NotTo(ContainSubstring(target), string(kv.Key))
		}
		return sp
	}
	plain := func(sp sdktrace.ReadOnlySpan) {
		GinkgoHelper()
		Expect(sp.Name()).To(Equal(semconv.MethodToolsCall))
		for _, kv := range sp.Attributes() {
			Expect(kv.Key).NotTo(Equal(attribute.Key(semconv.GenAIToolName)))
			Expect(kv.Value.String()).NotTo(ContainSubstring("caller text"), string(kv.Key))
		}
	}

	It("names the agent and the run of the actor by ID, and the tool by name, never the org or the target", func(ctx SpecContext) {
		sp := call(ctx, fakeUpstream(target, &upstreamLog{}), &recordingGuard{}, gateway.ToolGrant{Target: target, Tools: []string{"read_item"}}, "read_item")
		Expect(sp.Name()).To(Equal("tools/call read_item"))
		Expect(sp.Attributes()).To(ContainElement(attribute.String(semconv.GenAIToolName, "read_item")))
	})

	It("names the tool of an all grant when the tool is in the target's vetted tool list", func(ctx SpecContext) {
		sp := call(ctx, lenientUpstream(target), &vettingGuard{}, gateway.ToolGrant{Target: target, All: true}, "read_item")
		Expect(sp.Name()).To(Equal("tools/call read_item"))
		Expect(sp.Attributes()).To(ContainElement(attribute.String(semconv.GenAIToolName, "read_item")))
	})

	It("keeps the plain name for an all grant's tool outside the vetted list, even when the target serves the call", func(ctx SpecContext) {
		sp := call(ctx, lenientUpstream(target), &vettingGuard{}, gateway.ToolGrant{Target: target, All: true}, "some caller text")
		Expect(sp.Status().Code).NotTo(Equal(codes.Error), "the lenient target served the call")
		plain(sp)
	})

	It("marks a tool result with isError as error.type _OTHER", func(ctx SpecContext) {
		sp := call(ctx, fakeUpstream(target, &upstreamLog{}), &recordingGuard{}, gateway.ToolGrant{Target: target, Tools: []string{"fail"}}, "fail")
		Expect(sp.Status().Code).To(Equal(codes.Error))
		Expect(sp.Attributes()).To(ContainElement(attribute.String(semconv.ErrorType, semconv.ErrorTypeOther)))
	})

	It("keeps the plain name for an all grant's tool when the gateway has no vetted list of the target", func(ctx SpecContext) {
		// The guard does not check tool lists, and the agent never listed the tools: no list was vetted.
		plain(call(ctx, lenientUpstream(target), &recordingGuard{}, gateway.ToolGrant{Target: target, All: true}, "read_item"))
	})
})
