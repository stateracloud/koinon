// SPDX-License-Identifier: Apache-2.0

package mcpgateway_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/stateracloud/koinon/internal/gateway"
	"github.com/stateracloud/koinon/internal/mcpgateway"
)

// BenchmarkSearchTools measures one search_tools call of a progressive agent (#1920): the wait, and the tools/list
// requests that the targets get for it. Each target serves tools tools and answers a tools/list after delay.
//
//	go test ./internal/mcpgateway/ -run '^$' -bench SearchTools -benchtime 50x
func BenchmarkSearchTools(b *testing.B) {
	for _, c := range []struct {
		targets, tools int
		delay          time.Duration
	}{
		{1, 20, 0}, {5, 50, 0}, {10, 100, 0}, {10, 100, 20 * time.Millisecond}, {20, 256, 20 * time.Millisecond},
	} {
		b.Run(fmt.Sprintf("targets=%d/tools=%d/delay=%s", c.targets, c.tools, c.delay), func(b *testing.B) {
			var lists atomic.Int64
			agent := gateway.AgentRef{Org: "acme", Name: "finder"}
			key, err := gateway.NewKey(agent)
			if err != nil {
				b.Fatal(err)
			}
			var targets []gateway.MCPTarget
			var grants []gateway.ToolGrant
			for i := range c.targets {
				srv := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server {
					s := mcp.NewServer(&mcp.Implementation{Name: "up", Version: "0"}, nil)
					s.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
						return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
							if method == "tools/list" {
								lists.Add(1)
								time.Sleep(c.delay)
							}
							return next(ctx, method, req)
						}
					})
					for j := range c.tools {
						s.AddTool(&mcp.Tool{
							Name: fmt.Sprintf("tool%d", j), Description: fmt.Sprintf("reads item %d of the issue tracker", j),
							InputSchema: map[string]any{"type": "object", "properties": map[string]any{"id": map[string]any{"type": "string", "description": "the item"}}},
						}, func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
							return &mcp.CallToolResult{}, nil
						})
					}
					return s
				}, &mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true}))
				b.Cleanup(srv.Close)
				name := fmt.Sprintf("t%d", i)
				targets = append(targets, gateway.MCPTarget{Name: name, URL: srv.URL})
				grants = append(grants, gateway.ToolGrant{Target: name, All: true})
			}
			gw := mcpgateway.New(mcpgateway.Options{Guard: mcpgateway.AllowGuard{}, MaxCalls: -1})
			b.Cleanup(gw.Drain)
			ctx := b.Context()
			if _, err := gw.ApplyMCP(ctx, gateway.MCPConfig{Keys: []gateway.Key{key.Key}, MCPState: gateway.MCPState{
				MCP: targets, Tools: map[gateway.AgentRef][]gateway.ToolGrant{agent: grants}, Progressive: map[gateway.AgentRef]bool{agent: true},
			}}); err != nil {
				b.Fatal(err)
			}
			args := []byte(`{"query":"read the issue item 7","limit":5}`)
			// One search first: it opens the upstream sessions, as a running agent has them.
			if res, _ := mcpgateway.SearchTools(ctx, gw, agent, args); res.IsError {
				b.Fatal("the first search failed")
			}
			lists.Store(0)
			b.ResetTimer()
			for range b.N {
				if res, _ := mcpgateway.SearchTools(ctx, gw, agent, args); res.IsError {
					b.Fatal("a search failed")
				}
			}
			b.ReportMetric(float64(lists.Load())/float64(b.N), "lists/op")
		})
	}
}

// BenchmarkToolIndex measures the build of the index and one search, without the tool lists: the part of a search
// that a cache of the lists would not save.
func BenchmarkToolIndex(b *testing.B) {
	for _, n := range []int{20, 1000, 5120} {
		b.Run(fmt.Sprintf("tools=%d", n), func(b *testing.B) {
			tools := make([]*mcp.Tool, 0, n)
			for j := range n {
				tools = append(tools, &mcp.Tool{
					Name: fmt.Sprintf("t%d_tool%d", j/256, j), Description: fmt.Sprintf("reads item %d of the issue tracker", j),
					InputSchema: map[string]any{"type": "object", "properties": map[string]any{"id": map[string]any{"type": "string", "description": "the item"}}},
				})
			}
			b.ResetTimer()
			for range b.N {
				_ = mcpgateway.SearchIndex(tools, "read the issue item 7", 5)
			}
		})
	}
}
