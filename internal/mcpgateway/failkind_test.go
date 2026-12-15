// SPDX-License-Identifier: Apache-2.0

package mcpgateway_test

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/gateway"
	"github.com/stateracloud/koinon/internal/gateway/failkind"
	"github.com/stateracloud/koinon/internal/mcpgateway"
)

// kindServer serves one tool, "work", on the MCP path. Its call does what mode says.
func kindServer(mode string) http.Handler {
	inner := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server {
		s := mcp.NewServer(&mcp.Implementation{Name: "kinds", Version: "0"}, nil)
		s.AddTool(&mcp.Tool{Name: "work", InputSchema: map[string]any{"type": "object"}}, func(ctx context.Context, _ *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			switch mode {
			case "jsonrpc":
				return nil, &jsonrpc.Error{Code: -32000, Message: "the server failed"}
			case "too_large":
				return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: strings.Repeat("x", 2<<20)}}}, nil
			case "slow":
				select {
				case <-ctx.Done():
				case <-time.After(3 * time.Second):
				}
			}
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "done"}}}, nil
		})
		return s
	}, &mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(body))
		if bytes.Contains(body, []byte(`"tools/call"`)) {
			switch mode {
			case "http_500":
				http.Error(w, "internal failure at https://upstream.example/?token=canary-upstream-text", http.StatusInternalServerError)
				return
			case "http_403":
				http.Error(w, "forbidden canary-upstream-text", http.StatusForbidden)
				return
			}
		}
		inner.ServeHTTP(w, r)
	})
}

// issue #1840: a failed upstream call records why it failed, as one kind from a fixed set, in the audit row and in
// one log line; never the text of the error.
var _ = Describe("the kind of a failed MCP call", func() {
	agent := gateway.AgentRef{Org: "acme", Name: "wiki-reader"}

	type env struct {
		session *mcp.ClientSession
		audit   *auditLog
		log     *syncBuffer
	}
	setup := func(ctx context.Context, url string) env {
		GinkgoHelper()
		e := env{audit: &auditLog{}, log: &syncBuffer{}}
		gw := mcpgateway.New(mcpgateway.Options{
			Audit: e.audit, Guard: &recordingGuard{}, MaxResponseBytes: 1 << 20, CallTimeout: 2 * time.Second,
			ListTimeout: 2 * time.Second, Logger: slog.New(slog.NewTextHandler(e.log, nil)),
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
				MCP:   []gateway.MCPTarget{{Name: "t", Org: "acme", URL: url}},
				Tools: map[gateway.AgentRef][]gateway.ToolGrant{agent: {{Target: "t", All: true}}},
			},
		})
		Expect(err).NotTo(HaveOccurred())
		e.session = connect(ctx, front.URL, key.Material)
		return e
	}
	lastRow := func(e env) mcpgateway.AuditRow {
		GinkgoHelper()
		e.audit.mu.Lock()
		defer e.audit.mu.Unlock()
		Expect(e.audit.rows).NotTo(BeEmpty())
		return e.audit.rows[len(e.audit.rows)-1]
	}

	DescribeTable("a call the target does not answer with a result",
		func(ctx SpecContext, url func() string, want failkind.Kind, answer string) {
			e := setup(ctx, url())
			res, err := e.session.CallTool(ctx, &mcp.CallToolParams{Name: "t_work"})
			Expect(err).NotTo(HaveOccurred())
			Expect(res.IsError).To(BeTrue())
			Expect(text(res)).To(Equal(answer))
			row := lastRow(e)
			Expect(row.Outcome).To(Equal(mcpgateway.OutcomeUpstreamError))
			Expect(row.ErrorKind).To(Equal(want))
			Eventually(e.log.String).Should(ContainSubstring("error_kind=" + string(want)))
			Expect(e.log.String()).To(ContainSubstring(`msg="mcp tool call failed"`))
			Expect(e.log.String()).NotTo(ContainSubstring("canary-upstream-text"))
		},
		Entry("a 500 answer", func() string {
			s := httptest.NewServer(kindServer("http_500"))
			DeferCleanup(s.Close)
			return s.URL
		}, failkind.HTTP5xx, "the MCP server did not answer"),
		Entry("a 403 answer", func() string {
			s := httptest.NewServer(kindServer("http_403"))
			DeferCleanup(s.Close)
			return s.URL
		}, failkind.HTTP4xx, "the MCP server did not answer"),
		Entry("a JSON-RPC error", func() string {
			s := httptest.NewServer(kindServer("jsonrpc"))
			DeferCleanup(s.Close)
			return s.URL
		}, failkind.JSONRPC, "the MCP server did not answer"),
		Entry("a reply over the size limit", func() string {
			s := httptest.NewServer(kindServer("too_large"))
			DeferCleanup(s.Close)
			return s.URL
		}, failkind.TooLarge, "the MCP server did not answer"),
		Entry("a call longer than the call timeout", func() string {
			s := httptest.NewServer(kindServer("slow"))
			DeferCleanup(s.Close)
			return s.URL
		}, failkind.Timeout, "the MCP server did not answer"),
	)

	// The tool-list check before a call needs the target. When the target does not answer it, the call fails as an
	// upstream failure with the kind, not as a refusal of the guard.
	DescribeTable("a target that does not answer the tool-list check",
		func(ctx SpecContext, url func() string, want failkind.Kind) {
			e := setup(ctx, url())
			res, err := e.session.CallTool(ctx, &mcp.CallToolParams{Name: "t_work"})
			Expect(err).NotTo(HaveOccurred())
			Expect(res.IsError).To(BeTrue())
			Expect(text(res)).To(Equal("the MCP server did not answer"))
			row := lastRow(e)
			Expect(row.Outcome).To(Equal(mcpgateway.OutcomeUpstreamError))
			Expect(row.ErrorKind).To(Equal(want))
			Expect(row.Verdict).To(BeEmpty())
			Eventually(e.log.String).Should(ContainSubstring("error_kind=" + string(want)))
		},
		Entry("a closed port", func() string {
			l, err := net.Listen("tcp", "127.0.0.1:0")
			Expect(err).NotTo(HaveOccurred())
			addr := l.Addr().String()
			Expect(l.Close()).To(Succeed())
			return "http://" + addr + "/mcp"
		}, failkind.Connect),
		Entry("a certificate the gateway cannot verify", func() string {
			s := httptest.NewTLSServer(kindServer("ok"))
			DeferCleanup(s.Close)
			return s.URL
		}, failkind.TLS),
	)

	It("records no kind for a call that ends with a result", func(ctx SpecContext) {
		s := httptest.NewServer(kindServer("ok"))
		DeferCleanup(s.Close)
		e := setup(ctx, s.URL)
		res, err := e.session.CallTool(ctx, &mcp.CallToolParams{Name: "t_work"})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.IsError).To(BeFalse())
		Expect(lastRow(e).ErrorKind).To(BeEmpty())
	})
})
