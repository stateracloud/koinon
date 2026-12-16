// SPDX-License-Identifier: Apache-2.0

package mcpgateway_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/gateway"
	"github.com/stateracloud/koinon/internal/gateway/failkind"
	"github.com/stateracloud/koinon/internal/mcpgateway"
	"github.com/stateracloud/koinon/internal/mcptoolpin"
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

// answerCounts counts what a target got: initialize and tools/call requests.
type answerCounts struct{ inits, calls atomic.Int32 }

// answerServer serves the tool "work" like kindServer("ok"), but answers some requests at the HTTP level, as mode
// says. It counts the requests it got in n.
func answerServer(mode string, n *answerCounts) http.Handler {
	inner := kindServer("ok")
	var lists atomic.Int32
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(body))
		var msg struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		_ = json.Unmarshal(body, &msg)
		rpcError := func(code int, message string) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0", "id": msg.ID, "error": map[string]any{"code": code, "message": message},
			})
		}
		switch msg.Method {
		case "initialize":
			n.inits.Add(1)
		case "tools/call":
			n.calls.Add(1)
		}
		switch {
		case mode == "list_500" && msg.Method == "tools/list",
			mode == "list_500_once" && msg.Method == "tools/list" && lists.Add(1) == 1:
			http.Error(w, "the list failed", http.StatusInternalServerError)
			return
		case mode == "call_rpc_400" && msg.Method == "tools/call":
			rpcError(-32000, "the server failed")
			return
		case mode == "call_refused_400" && msg.Method == "tools/call":
			rpcError(-32001, "refused: the call would send a secret")
			return
		case mode == "call_500_big" && msg.Method == "tools/call":
			w.Header().Set("Content-Type", "text/plain")
			w.WriteHeader(http.StatusInternalServerError)
			// Flushed first, so the answer has no length: only the read finds its size.
			w.(http.Flusher).Flush()
			_, _ = w.Write([]byte(strings.Repeat("e", 4<<10)))
			return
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
	setupWith := func(ctx context.Context, url string, opts mcpgateway.Options) env {
		GinkgoHelper()
		e := env{audit: &auditLog{}, log: &syncBuffer{}}
		opts.Audit, opts.CallTimeout, opts.ListTimeout = e.audit, 2*time.Second, 2*time.Second
		opts.Logger = slog.New(slog.NewTextHandler(e.log, nil))
		if opts.Guard == nil {
			opts.Guard = &recordingGuard{}
		}
		if opts.MaxResponseBytes == 0 {
			opts.MaxResponseBytes = 1 << 20
		}
		gw := mcpgateway.New(opts)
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
	setup := func(ctx context.Context, url string) env {
		GinkgoHelper()
		return setupWith(ctx, url, mcpgateway.Options{})
	}
	// pinned is a guard that checks tool lists, with the tool "work" approved: a call checks the target's list
	// first (the pin recheck).
	pinned := func() *pinGuard {
		g := &pinGuard{}
		g.approve(mcptoolpin.Published{Name: "work", InputSchema: json.RawMessage(`{"type":"object"}`)})
		return g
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
			Expect(e.log.String()).To(ContainSubstring("error_kind=" + string(want)))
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
	// upstream failure with the kind, not as a refusal of the guard, and the call does not reach the target.
	DescribeTable("a target that does not answer the tool-list check",
		func(ctx SpecContext, url func(*answerCounts) string, want failkind.Kind) {
			n := &answerCounts{}
			e := setupWith(ctx, url(n), mcpgateway.Options{Guard: pinned()})
			res, err := e.session.CallTool(ctx, &mcp.CallToolParams{Name: "t_work"})
			Expect(err).NotTo(HaveOccurred())
			Expect(res.IsError).To(BeTrue())
			Expect(text(res)).To(Equal("the MCP server did not answer"))
			row := lastRow(e)
			Expect(row.Outcome).To(Equal(mcpgateway.OutcomeUpstreamError))
			Expect(row.ErrorKind).To(Equal(want))
			Expect(row.Verdict).To(BeEmpty())
			Expect(n.calls.Load()).To(BeZero(), "no tools/call reached the target")
			Expect(e.log.String()).To(ContainSubstring("error_kind=" + string(want)))
		},
		Entry("a 500 answer to tools/list only", func(n *answerCounts) string {
			s := httptest.NewServer(answerServer("list_500", n))
			DeferCleanup(s.Close)
			return s.URL
		}, failkind.HTTP5xx),
		Entry("a closed port", func(*answerCounts) string {
			l, err := net.Listen("tcp", "127.0.0.1:0")
			Expect(err).NotTo(HaveOccurred())
			addr := l.Addr().String()
			Expect(l.Close()).To(Succeed())
			return "http://" + addr + "/mcp"
		}, failkind.Connect),
		Entry("a certificate the gateway cannot verify", func(*answerCounts) string {
			s := httptest.NewTLSServer(kindServer("ok"))
			DeferCleanup(s.Close)
			return s.URL
		}, failkind.TLS),
	)

	It("records a JSON-RPC error in an HTTP 400 answer as jsonrpc", func(ctx SpecContext) {
		s := httptest.NewServer(answerServer("call_rpc_400", &answerCounts{}))
		DeferCleanup(s.Close)
		e := setup(ctx, s.URL)
		res, err := e.session.CallTool(ctx, &mcp.CallToolParams{Name: "t_work"})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.IsError).To(BeTrue())
		row := lastRow(e)
		Expect(row.Outcome).To(Equal(mcpgateway.OutcomeUpstreamError))
		Expect(row.ErrorKind).To(Equal(failkind.JSONRPC))
	})

	// Only the gateway's own guard makes a guard refusal. The code of a refusal in a target's answer, on any path, is
	// an upstream error.
	It("records the refusal code in a target's HTTP 400 answer as an upstream error", func(ctx SpecContext) {
		s := httptest.NewServer(answerServer("call_refused_400", &answerCounts{}))
		DeferCleanup(s.Close)
		e := setup(ctx, s.URL)
		res, err := e.session.CallTool(ctx, &mcp.CallToolParams{Name: "t_work"})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.IsError).To(BeTrue())
		row := lastRow(e)
		Expect(text(res)).NotTo(ContainSubstring("refused"))
		Expect(row.Outcome).To(Equal(mcpgateway.OutcomeUpstreamError))
		Expect(row.Verdict).To(BeEmpty())
		Expect(row.ErrorKind).To(Equal(failkind.JSONRPC))
	})

	// The size mark is for one try: a reply over the limit on the first try does not name a later, other failure
	// on the new session.
	It("gives the second try on a new session its own kind", func(ctx SpecContext) {
		h := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server {
			s := mcp.NewServer(&mcp.Implementation{Name: "kinds", Version: "0"}, nil)
			s.AddTool(&mcp.Tool{Name: "work", InputSchema: map[string]any{"type": "object"}}, func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "done"}}}, nil
			})
			return s
		}, nil)
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			r.Body = io.NopCloser(bytes.NewReader(body))
			if bytes.Contains(body, []byte(`"tools/call"`)) {
				switch calls.Add(1) {
				case 1:
					// The target does not know the session. The answer has no length, and its body is over the limit.
					w.Header().Set("Content-Type", "text/plain")
					w.WriteHeader(http.StatusNotFound)
					w.(http.Flusher).Flush()
					_, _ = w.Write([]byte(strings.Repeat("n", 4<<10)))
					return
				case 2:
					var msg struct {
						ID json.RawMessage `json:"id"`
					}
					_ = json.Unmarshal(body, &msg)
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusBadRequest)
					_ = json.NewEncoder(w).Encode(map[string]any{
						"jsonrpc": "2.0", "id": msg.ID, "error": map[string]any{"code": -32000, "message": "the server failed"},
					})
					return
				}
			}
			h.ServeHTTP(w, r)
		}))
		DeferCleanup(func() { srv.CloseClientConnections(); srv.Close() })
		e := setupWith(ctx, srv.URL, mcpgateway.Options{MaxResponseBytes: 2 << 10})
		res, err := e.session.CallTool(ctx, &mcp.CallToolParams{Name: "t_work"})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.IsError).To(BeTrue())
		Expect(calls.Load()).To(BeEquivalentTo(2), "the call was sent once more on a new session")
		row := lastRow(e)
		Expect(row.Outcome).To(Equal(mcpgateway.OutcomeUpstreamError))
		Expect(row.ErrorKind).To(Equal(failkind.JSONRPC))
	})

	It("does not trip the size limit when it reads an error answer", func(ctx SpecContext) {
		s := httptest.NewServer(answerServer("call_500_big", &answerCounts{}))
		DeferCleanup(s.Close)
		e := setupWith(ctx, s.URL, mcpgateway.Options{MaxResponseBytes: 2 << 10})
		res, err := e.session.CallTool(ctx, &mcp.CallToolParams{Name: "t_work"})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.IsError).To(BeTrue())
		Expect(lastRow(e).ErrorKind).To(Equal(failkind.HTTP5xx))
		Expect(e.log.String()).NotTo(ContainSubstring("went over the size limit"))
	})

	It("drops a session after a status error of a tool list, and connects again", func(ctx SpecContext) {
		n := &answerCounts{}
		s := httptest.NewServer(answerServer("list_500_once", n))
		DeferCleanup(s.Close)
		e := setup(ctx, s.URL)
		Expect(toolNames(ctx, e.session)).To(Equal([]string{"t_work"}), "the second try on a new session got the list")
		Expect(n.inits.Load()).To(BeEquivalentTo(2), "the session of the failed list was dropped")
	})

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
