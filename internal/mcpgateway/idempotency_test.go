// SPDX-License-Identifier: Apache-2.0

package mcpgateway_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/gateway"
	"github.com/stateracloud/koinon/internal/mcpgateway"
)

// countingTarget is an MCP server that counts the calls of each tool. post_comment is a write; get_status says
// that it only reads (readOnlyHint).
type countingTarget struct {
	mu    sync.Mutex
	calls map[string]int
}

func (c *countingTarget) count(tool string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.calls[tool]
}

func (c *countingTarget) serve() *httptest.Server {
	c.calls = map[string]int{}
	mux := http.NewServeMux()
	mux.Handle("/mcp", c.handler(true))
	return httptest.NewServer(mux)
}

// handler is the MCP handler of the target, stateless or with sessions. It keeps the counts of c.
func (c *countingTarget) handler(stateless bool) http.Handler {
	add := func(s *mcp.Server, t *mcp.Tool) {
		mcp.AddTool(s, t, func(_ context.Context, _ *mcp.CallToolRequest, a echoArgs) (*mcp.CallToolResult, any, error) {
			c.mu.Lock()
			c.calls[t.Name]++
			n := c.calls[t.Name]
			c.mu.Unlock()
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: t.Name + " " + a.Text + " #" + string(rune('0'+n))}}}, nil, nil
		})
	}
	return mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server {
		s := mcp.NewServer(&mcp.Implementation{Name: "tracker", Version: "0"}, nil)
		add(s, &mcp.Tool{Name: "post_comment", Description: "posts a comment"})
		add(s, &mcp.Tool{Name: "get_status", Description: "reads the status", Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true}})
		return s
	}, &mcp.StreamableHTTPOptions{Stateless: stateless, JSONResponse: true})
}

// fixedRecords answers every Begin with one state, or with an error.
type fixedRecords struct {
	state mcpgateway.RecordState
	err   error
}

func (f fixedRecords) Begin(context.Context, mcpgateway.RecordKey) (mcpgateway.RecordState, mcpgateway.Record, time.Time, error) {
	return f.state, mcpgateway.Record{}, time.Now(), f.err
}

func (fixedRecords) Finish(context.Context, mcpgateway.RecordKey, mcpgateway.Record) error {
	return nil
}

func (fixedRecords) Abandon(context.Context, mcpgateway.RecordKey) error { return nil }

// outboundRefuser is a guard that refuses each tools/call to the target while refusing is set: the call never
// leaves the gateway.
type outboundRefuser struct {
	recordingGuard
	refusing atomic.Bool
}

func (g *outboundRefuser) Inspect(ctx context.Context, m mcpgateway.Message) mcpgateway.Verdict {
	if m.Dir == mcpgateway.ToUpstream && m.Method == "tools/call" && g.refusing.Load() {
		return mcpgateway.Verdict{Refuse: true, Reason: "refused: not now"}
	}
	return g.recordingGuard.Inspect(ctx, m)
}

// ADR 0029 "Repeating turns must be safe", issue #1899: a resumed run may repeat the turns after its last saved
// turn, so the gateway runs each write of a run once.
var _ = Describe("per-run idempotency records of MCP writes (issue #1899)", func() {
	agent := gateway.AgentRef{Org: "acme", Name: "triager"}
	const (
		run1JWT = "koinon_test_not-a-real-run1-jwt"
		run2JWT = "koinon_test_not-a-real-run2-jwt"
	)

	setupWith := func(ctx context.Context, records mcpgateway.Records, guard mcpgateway.Guard) (*httptest.Server, *countingTarget) {
		GinkgoHelper()
		target := &countingTarget{}
		up := target.serve()
		DeferCleanup(up.Close)
		actors := fakeActors{
			run1JWT: {Org: agent.Org, Agent: agent.Name, Run: "run-1"},
			run2JWT: {Org: agent.Org, Agent: agent.Name, Run: "run-2"},
		}
		gw := mcpgateway.New(mcpgateway.Options{Audit: &auditLog{}, Guard: guard, Actors: actors, Records: records})
		DeferCleanup(gw.Drain)
		mux := http.NewServeMux()
		mux.Handle("/mcp", gw.Handler())
		front := httptest.NewServer(mux)
		DeferCleanup(func() { front.CloseClientConnections(); front.Close() })
		_, err := gw.ApplyMCP(ctx, gateway.MCPConfig{MCPState: gateway.MCPState{
			MCP:   []gateway.MCPTarget{{Name: "tracker", Org: agent.Org, URL: up.URL + "/mcp"}},
			Tools: map[gateway.AgentRef][]gateway.ToolGrant{agent: {{Target: "tracker", Tools: []string{"post_comment", "get_status"}}}},
		}})
		Expect(err).NotTo(HaveOccurred())
		return front, target
	}
	setup := func(ctx context.Context, records mcpgateway.Records) (*httptest.Server, *countingTarget) {
		GinkgoHelper()
		return setupWith(ctx, records, &recordingGuard{})
	}

	call := func(ctx context.Context, s *mcp.ClientSession, tool, arg string) *mcp.CallToolResult {
		GinkgoHelper()
		res, err := s.CallTool(ctx, &mcp.CallToolParams{Name: "tracker_" + tool, Arguments: map[string]any{"text": arg}})
		Expect(err).NotTo(HaveOccurred())
		return res
	}

	It("runs the same write once in a run, and again in another run", func(ctx SpecContext) {
		front, target := setup(ctx, mcpgateway.NewMemoryRecords())
		s1 := connect(ctx, front.URL, run1JWT)
		toolNames(ctx, s1)
		first := call(ctx, s1, "post_comment", "hello")
		Expect(first.IsError).To(BeFalse())
		// The resumed harness opens a new session in the same run.
		again := call(ctx, connect(ctx, front.URL, run1JWT), "post_comment", "hello")
		Expect(target.count("post_comment")).To(Equal(1), "the repeated write did not reach the target")
		Expect(again.IsError).To(BeFalse())
		Expect(text(again)).To(Equal("this call already ran in this run (outcome ok); the gateway did not send it again"),
			"the repeat gets a fixed answer that names the outcome, not the result")

		By("other arguments are another write")
		call(ctx, s1, "post_comment", "bye")
		Expect(target.count("post_comment")).To(Equal(2))

		By("the same write in another run reaches the target")
		call(ctx, connect(ctx, front.URL, run2JWT), "post_comment", "hello")
		Expect(target.count("post_comment")).To(Equal(3))
	})

	It("refuses a repeat whose first call has no result yet, and a call whose records cannot be read", func(ctx SpecContext) {
		for _, r := range []fixedRecords{{state: mcpgateway.RecordPending}, {err: errors.New("database down")}} {
			front, target := setup(ctx, r)
			res := call(ctx, connect(ctx, front.URL, run1JWT), "post_comment", "hello")
			Expect(res.IsError).To(BeTrue())
			Expect(text(res)).To(HavePrefix("refused: "))
			Expect(target.count("post_comment")).To(BeZero(), "nothing reached the target")
		}
	})

	It("sends every call of a tool that only reads", func(ctx SpecContext) {
		front, target := setup(ctx, mcpgateway.NewMemoryRecords())
		s := connect(ctx, front.URL, run1JWT)
		toolNames(ctx, s)
		call(ctx, s, "get_status", "x")
		second := call(ctx, s, "get_status", "x")
		Expect(target.count("get_status")).To(Equal(2))
		Expect(text(second)).To(HaveSuffix("#2"), "a read gets a fresh result")
	})

	It("keeps no record of a write that the target did not handle and that found no new session", func(ctx SpecContext) {
		target := &countingTarget{calls: map[string]int{}}
		var mode atomic.Int32 // 0: serve; 1: the sessions are gone and a new session fails; 2: serve again
		h1, h2 := target.handler(false), target.handler(false)
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch mode.Load() {
			case 0:
				h1.ServeHTTP(w, r)
			case 1:
				if r.Header.Get("Mcp-Session-Id") != "" {
					http.Error(w, "unknown session", http.StatusNotFound)
					return
				}
				http.Error(w, "starting", http.StatusServiceUnavailable)
			default:
				h2.ServeHTTP(w, r)
			}
		}))
		DeferCleanup(func() { up.CloseClientConnections(); up.Close() })
		gw := mcpgateway.New(mcpgateway.Options{
			Audit: &auditLog{}, Guard: &recordingGuard{}, Records: mcpgateway.NewMemoryRecords(),
			Actors: fakeActors{run1JWT: {Org: agent.Org, Agent: agent.Name, Run: "run-1"}},
		})
		DeferCleanup(gw.Drain)
		mux := http.NewServeMux()
		mux.Handle("/mcp", gw.Handler())
		front := httptest.NewServer(mux)
		DeferCleanup(func() { front.CloseClientConnections(); front.Close() })
		_, err := gw.ApplyMCP(ctx, gateway.MCPConfig{MCPState: gateway.MCPState{
			MCP:   []gateway.MCPTarget{{Name: "tracker", Org: agent.Org, URL: up.URL}},
			Tools: map[gateway.AgentRef][]gateway.ToolGrant{agent: {{Target: "tracker", Tools: []string{"post_comment"}}}},
		}})
		Expect(err).NotTo(HaveOccurred())
		s := connect(ctx, front.URL, run1JWT)
		call(ctx, s, "post_comment", "first") // opens the upstream session
		Expect(target.count("post_comment")).To(Equal(1))

		mode.Store(1)
		failed := call(ctx, s, "post_comment", "hello")
		Expect(failed.IsError).To(BeTrue())
		Expect(target.count("post_comment")).To(Equal(1), "the target handled nothing")

		mode.Store(2)
		res := call(ctx, s, "post_comment", "hello")
		Expect(res.IsError).To(BeFalse(), text(res))
		Expect(target.count("post_comment")).To(Equal(2), "the write that never reached the target is sent now")
	})

	// The guard refused the call before it left the gateway: the target did not run it, so the write keeps no record.
	It("keeps no record of a write that the guard refused before it was sent", func(ctx SpecContext) {
		guard := &outboundRefuser{}
		guard.refusing.Store(true)
		front, target := setupWith(ctx, mcpgateway.NewMemoryRecords(), guard)
		s := connect(ctx, front.URL, run1JWT)
		toolNames(ctx, s)
		res := call(ctx, s, "post_comment", "hello")
		Expect(res.IsError).To(BeTrue())
		Expect(text(res)).To(Equal("refused: not now"))
		Expect(target.count("post_comment")).To(BeZero())
		guard.refusing.Store(false)
		res = call(ctx, s, "post_comment", "hello")
		Expect(res.IsError).To(BeFalse(), text(res))
		Expect(target.count("post_comment")).To(Equal(1), "the write reached the target once the guard let it pass")
	})

	// The guard refused the target's answer: the target ran the write, so a repeat does not reach it again.
	It("keeps the record of a write whose answer the guard refused", func(ctx SpecContext) {
		guard := &recordingGuard{refuse: map[string]string{"post_comment hello": "refused: the answer"}}
		front, target := setupWith(ctx, mcpgateway.NewMemoryRecords(), guard)
		s := connect(ctx, front.URL, run1JWT)
		toolNames(ctx, s)
		res := call(ctx, s, "post_comment", "hello")
		Expect(text(res)).To(Equal("refused: the answer"))
		Expect(target.count("post_comment")).To(Equal(1))
		res = call(ctx, s, "post_comment", "hello")
		Expect(text(res)).To(ContainSubstring("already ran in this run"))
		Expect(target.count("post_comment")).To(Equal(1), "the repeat did not reach the target")
	})

	// Two calls are the same write only when their arguments are the same JSON: a number keeps all its digits.
	It("gives calls whose arguments differ different keys, and the same arguments one key", func() {
		key := func(args string) string {
			GinkgoHelper()
			k, err := mcpgateway.CallKey(agent, "tracker", "post_comment", json.RawMessage(args))
			Expect(err).NotTo(HaveOccurred())
			return k
		}
		Expect(key(`{"id":9007199254740993}`)).NotTo(Equal(key(`{"id":9007199254740992}`)))
		Expect(key(`{"id":12345678901234567890123}`)).NotTo(Equal(key(`{"id":12345678901234567890124}`)))
		Expect(key(`{"a":1,"b":"x"}`)).To(Equal(key(`{ "b": "x", "a": 1 }`)), "the order of the keys and the spaces do not count")
		_, err := mcpgateway.CallKey(agent, "tracker", "post_comment", json.RawMessage(`{"a":1} {"b":2}`))
		Expect(err).To(HaveOccurred(), "the arguments are one JSON value")
	})

	It("keeps no record for a caller outside a run", func(ctx SpecContext) {
		target := &countingTarget{}
		up := target.serve()
		DeferCleanup(up.Close)
		gw := mcpgateway.New(mcpgateway.Options{
			Audit: &auditLog{}, Guard: &recordingGuard{}, Records: mcpgateway.NewMemoryRecords(),
			Actors: fakeActors{actorJWT: {Org: agent.Org, Agent: agent.Name}},
		})
		DeferCleanup(gw.Drain)
		mux := http.NewServeMux()
		mux.Handle("/mcp", gw.Handler())
		front := httptest.NewServer(mux)
		DeferCleanup(func() { front.CloseClientConnections(); front.Close() })
		_, err := gw.ApplyMCP(ctx, gateway.MCPConfig{MCPState: gateway.MCPState{
			MCP:   []gateway.MCPTarget{{Name: "tracker", Org: agent.Org, URL: up.URL + "/mcp"}},
			Tools: map[gateway.AgentRef][]gateway.ToolGrant{agent: {{Target: "tracker", Tools: []string{"post_comment"}}}},
		}})
		Expect(err).NotTo(HaveOccurred())
		s := connect(ctx, front.URL, actorJWT)
		call(ctx, s, "post_comment", "hello")
		call(ctx, s, "post_comment", "hello")
		Expect(target.count("post_comment")).To(Equal(2))
	})
})
