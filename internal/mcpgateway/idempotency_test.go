// SPDX-License-Identifier: Apache-2.0

package mcpgateway_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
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
	// noHint serves get_status with no readOnlyHint, so it counts as a write.
	noHint bool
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
			if a.Text == "flaky" && n == 1 {
				return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: "try again"}}}, nil, nil
			}
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: t.Name + " " + a.Text + " #" + string(rune('0'+n))}}}, nil, nil
		})
	}
	return mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server {
		s := mcp.NewServer(&mcp.Implementation{Name: "tracker", Version: "0"}, nil)
		add(s, &mcp.Tool{Name: "post_comment", Description: "posts a comment"})
		add(s, &mcp.Tool{Name: "get_status", Description: "reads the status", Annotations: &mcp.ToolAnnotations{ReadOnlyHint: !c.noHint}})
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

	// gw is the gateway of the last setupWith.
	var gw *mcpgateway.Gateway
	// config serves the target at url to the agent.
	config := func(url string) gateway.MCPConfig {
		return gateway.MCPConfig{MCPState: gateway.MCPState{
			MCP:   []gateway.MCPTarget{{Name: "tracker", Org: agent.Org, URL: url + "/mcp"}},
			Tools: map[gateway.AgentRef][]gateway.ToolGrant{agent: {{Target: "tracker", Tools: []string{"post_comment", "get_status"}}}},
		}}
	}
	setupWith := func(ctx context.Context, records mcpgateway.Records, guard mcpgateway.Guard) (*httptest.Server, *countingTarget) {
		GinkgoHelper()
		target := &countingTarget{}
		up := target.serve()
		DeferCleanup(up.Close)
		actors := fakeActors{
			run1JWT: {Org: agent.Org, Agent: agent.Name, Run: "run-1"},
			run2JWT: {Org: agent.Org, Agent: agent.Name, Run: "run-2"},
		}
		gw = mcpgateway.New(mcpgateway.Options{Audit: &auditLog{}, Guard: guard, Actors: actors, Records: records})
		DeferCleanup(gw.Drain)
		mux := http.NewServeMux()
		mux.Handle("/mcp", gw.Handler())
		front := httptest.NewServer(mux)
		DeferCleanup(func() { front.CloseClientConnections(); front.Close() })
		_, err := gw.ApplyMCP(ctx, config(up.URL))
		Expect(err).NotTo(HaveOccurred())
		return front, target
	}
	// memRecords are records in memory whose runs run-1 and run-2 are in their first attempt.
	memRecords := func() *mcpgateway.MemoryRecords {
		r := mcpgateway.NewMemoryRecords()
		r.SetAttempt(agent.Org, "run-1", 1)
		r.SetAttempt(agent.Org, "run-2", 1)
		return r
	}
	setup := func(ctx context.Context, records mcpgateway.Records) (*httptest.Server, *countingTarget) {
		GinkgoHelper()
		return setupWith(ctx, records, &recordingGuard{})
	}

	// connectAt connects a harness whose MCP URL has the attempt mark attempt; "" is no mark.
	connectAt := func(ctx context.Context, url, jwt, attempt string) *mcp.ClientSession {
		GinkgoHelper()
		q := ""
		if attempt != "" {
			q = "?attempt=" + attempt
		}
		c := mcp.NewClient(&mcp.Implementation{Name: "koinon-test", Version: "0"}, nil)
		s, err := c.Connect(ctx, &mcp.StreamableClientTransport{
			Endpoint: url + "/mcp" + q, HTTPClient: &http.Client{Transport: bearer{key: jwt}}, DisableStandaloneSSE: true, MaxRetries: -1,
		}, nil)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { _ = s.Close() })
		return s
	}
	call := func(ctx context.Context, s *mcp.ClientSession, tool, arg string) *mcp.CallToolResult {
		GinkgoHelper()
		res, err := s.CallTool(ctx, &mcp.CallToolParams{Name: "tracker_" + tool, Arguments: map[string]any{"text": arg}})
		Expect(err).NotTo(HaveOccurred())
		return res
	}

	It("runs a write once across the attempts of a run, and again in another run", func(ctx SpecContext) {
		records := memRecords()
		front, target := setup(ctx, records)
		s1 := connectAt(ctx, front.URL, run1JWT, "1")
		toolNames(ctx, s1)
		first := call(ctx, s1, "post_comment", "hello")
		Expect(first.IsError).To(BeFalse())
		// The run resumes: the next harness runs in attempt 2.
		records.SetAttempt(agent.Org, "run-1", 2)
		again := call(ctx, connectAt(ctx, front.URL, run1JWT, "2"), "post_comment", "hello")
		Expect(target.count("post_comment")).To(Equal(1), "the repeated write did not reach the target")
		Expect(again.IsError).To(BeFalse())
		Expect(text(again)).To(Equal("this call already ran in this run (outcome ok); the gateway did not send it again"),
			"the repeat gets a fixed answer that names the outcome, not the result")

		By("other arguments are another write")
		call(ctx, connectAt(ctx, front.URL, run1JWT, "2"), "post_comment", "bye")
		Expect(target.count("post_comment")).To(Equal(2))

		By("the same write in another run reaches the target")
		call(ctx, connectAt(ctx, front.URL, run2JWT, "1"), "post_comment", "hello")
		Expect(target.count("post_comment")).To(Equal(3))
	})

	It("sends two identical writes of one attempt to the target", func(ctx SpecContext) {
		front, target := setup(ctx, memRecords())
		s := connectAt(ctx, front.URL, run1JWT, "1")
		toolNames(ctx, s)
		call(ctx, s, "post_comment", "hello")
		second := call(ctx, s, "post_comment", "hello")
		Expect(target.count("post_comment")).To(Equal(2), "the agent made the call twice on purpose")
		Expect(text(second)).To(HaveSuffix("#2"))
	})

	It("sends a write again in the same attempt after an error, and blocks the first repeat after a resume", func(ctx SpecContext) {
		records := memRecords()
		front, target := setup(ctx, records)
		s := connectAt(ctx, front.URL, run1JWT, "1")
		toolNames(ctx, s)
		Expect(call(ctx, s, "post_comment", "flaky").IsError).To(BeTrue())
		Expect(call(ctx, s, "post_comment", "flaky").IsError).To(BeFalse(), "the retry reached the target")
		Expect(target.count("post_comment")).To(Equal(2))

		records.SetAttempt(agent.Org, "run-1", 2)
		s2 := connectAt(ctx, front.URL, run1JWT, "2")
		blocked := call(ctx, s2, "post_comment", "flaky")
		Expect(text(blocked)).To(ContainSubstring("(outcome ok)"), "the record holds the newest outcome")
		Expect(target.count("post_comment")).To(Equal(2), "the first repeat after the resume did not reach the target")

		By("the blocked repeat moved the record to attempt 2: the next identical call is sent")
		call(ctx, s2, "post_comment", "flaky")
		Expect(target.count("post_comment")).To(Equal(3))
	})

	It("tells the agent to check the target when an earlier attempt left the call without a result", func(ctx SpecContext) {
		records := memRecords()
		front, target := setup(ctx, records)
		key, err := mcpgateway.CallKey(agent, "tracker", "post_comment", json.RawMessage(`{"text":"hello"}`))
		Expect(err).NotTo(HaveOccurred())
		// The harness of attempt 1 started the call and was taken over before it had a result.
		state, _, _, err := records.Begin(ctx, mcpgateway.RecordKey{Org: agent.Org, Run: "run-1", Call: key, Attempt: 1})
		Expect(err).NotTo(HaveOccurred())
		Expect(state).To(Equal(mcpgateway.RecordNew))
		records.SetAttempt(agent.Org, "run-1", 2)

		s := connectAt(ctx, front.URL, run1JWT, "2")
		toolNames(ctx, s)
		res := call(ctx, s, "post_comment", "hello")
		Expect(res.IsError).To(BeTrue())
		Expect(text(res)).To(Equal("this call started in an earlier attempt of this run and has no result; the gateway did not send " +
			"it again; its outcome is unknown, so check the target before you make the call again"))
		Expect(target.count("post_comment")).To(BeZero())

		By("the record is in attempt 2 now: the next identical call is sent")
		call(ctx, s, "post_comment", "hello")
		Expect(target.count("post_comment")).To(Equal(1))
	})

	It("refuses each write of a harness whose attempt mark is not the attempt of its run, and sends nothing", func(ctx SpecContext) {
		records := memRecords()
		front, target := setup(ctx, records)
		records.SetAttempt(agent.Org, "run-1", 2)
		for mark, want := range map[string]string{
			"":    "refused: this harness started without the attempt mark of its run, so the gateway sends no write of it; the next start of the run's harness has the mark",
			"1":   "refused: this harness is not the current attempt of its run, so the gateway sends no write of it",
			"3":   "refused: this harness is not the current attempt of its run, so the gateway sends no write of it",
			"x":   "refused: this harness started without the attempt mark of its run, so the gateway sends no write of it; the next start of the run's harness has the mark",
			"2,2": "refused: this harness started without the attempt mark of its run, so the gateway sends no write of it; the next start of the run's harness has the mark",
		} {
			s := connectAt(ctx, front.URL, run1JWT, mark)
			res := call(ctx, s, "post_comment", "hello")
			Expect(res.IsError).To(BeTrue(), mark)
			Expect(text(res)).To(Equal(want), mark)
			By("a tool that only reads is sent with any mark")
			toolNames(ctx, s)
			call(ctx, s, "get_status", "x")
		}
		Expect(target.count("post_comment")).To(BeZero(), "no write reached the target")
		Expect(target.count("get_status")).To(Equal(5))
	})

	// A takeover gives the run a new attempt while the old harness may still run until the sweep ends it.
	It("refuses a write of the old harness after a takeover, and its late end changes nothing", func(ctx SpecContext) {
		records := memRecords()
		front, target := setup(ctx, records)
		old := connectAt(ctx, front.URL, run1JWT, "1")
		toolNames(ctx, old)
		key, err := mcpgateway.CallKey(agent, "tracker", "post_comment", json.RawMessage(`{"text":"late"}`))
		Expect(err).NotTo(HaveOccurred())
		late := mcpgateway.RecordKey{Org: agent.Org, Run: "run-1", Call: key, Attempt: 1}
		state, _, _, err := records.Begin(ctx, late)
		Expect(err).NotTo(HaveOccurred())
		Expect(state).To(Equal(mcpgateway.RecordNew))

		records.SetAttempt(agent.Org, "run-1", 2)
		res := call(ctx, old, "post_comment", "hello")
		Expect(text(res)).To(HavePrefix("refused: this harness is not the current attempt of its run"))
		Expect(target.count("post_comment")).To(BeZero())

		s := connectAt(ctx, front.URL, run1JWT, "2")
		Expect(call(ctx, s, "post_comment", "late").IsError).To(BeTrue(), "the first repeat is blocked: no result is known")
		Expect(records.Finish(ctx, late, mcpgateway.Record{Outcome: mcpgateway.OutcomeOK})).To(MatchError(mcpgateway.ErrRecordMoved),
			"the end of the old attempt does not overwrite the record of attempt 2")
		call(ctx, s, "post_comment", "late")
		Expect(target.count("post_comment")).To(Equal(1), "the record stayed in attempt 2, so the next call was sent")
	})

	It("refuses a repeat whose first call has no result yet, and a call whose records cannot be read", func(ctx SpecContext) {
		for _, r := range []fixedRecords{{state: mcpgateway.RecordPending}, {err: errors.New("database down")}} {
			front, target := setup(ctx, r)
			res := call(ctx, connectAt(ctx, front.URL, run1JWT, "1"), "post_comment", "hello")
			Expect(res.IsError).To(BeTrue())
			Expect(text(res)).To(HavePrefix("refused: "))
			Expect(target.count("post_comment")).To(BeZero(), "nothing reached the target")
		}
	})

	It("sends every call of a tool that only reads", func(ctx SpecContext) {
		front, target := setup(ctx, memRecords())
		s := connectAt(ctx, front.URL, run1JWT, "1")
		toolNames(ctx, s)
		call(ctx, s, "get_status", "x")
		second := call(ctx, s, "get_status", "x")
		Expect(target.count("get_status")).To(Equal(2))
		Expect(text(second)).To(HaveSuffix("#2"), "a read gets a fresh result")
	})

	It("forgets which tools only read when the config of their target changes", func(ctx SpecContext) {
		records := memRecords()
		front, _ := setup(ctx, records)
		s := connectAt(ctx, front.URL, run1JWT, "1")
		toolNames(ctx, s)
		call(ctx, s, "get_status", "x")

		By("the target moves to a server whose get_status does not say that it only reads")
		moved := &countingTarget{noHint: true}
		up := moved.serve()
		DeferCleanup(up.Close)
		_, err := gw.ApplyMCP(ctx, config(up.URL))
		Expect(err).NotTo(HaveOccurred())
		call(ctx, s, "get_status", "x")
		records.SetAttempt(agent.Org, "run-1", 2)
		again := call(ctx, connectAt(ctx, front.URL, run1JWT, "2"), "get_status", "x")
		Expect(moved.count("get_status")).To(Equal(1), "with no list of the new target yet, the call has a record")
		Expect(text(again)).To(ContainSubstring("already ran in this run"))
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
		records := memRecords()
		gw := mcpgateway.New(mcpgateway.Options{
			Audit: &auditLog{}, Guard: &recordingGuard{}, Records: records,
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
		s := connectAt(ctx, front.URL, run1JWT, "1")
		call(ctx, s, "post_comment", "first") // opens the upstream session
		Expect(target.count("post_comment")).To(Equal(1))

		mode.Store(1)
		failed := call(ctx, s, "post_comment", "hello")
		Expect(failed.IsError).To(BeTrue())
		Expect(target.count("post_comment")).To(Equal(1), "the target handled nothing")

		mode.Store(2)
		records.SetAttempt(agent.Org, "run-1", 2)
		res := call(ctx, connectAt(ctx, front.URL, run1JWT, "2"), "post_comment", "hello")
		Expect(res.IsError).To(BeFalse(), text(res))
		Expect(target.count("post_comment")).To(Equal(2), "the write that never reached the target is sent after the resume")
	})

	// The target ran the write and the connection dropped before its answer: the write may have run, so a later
	// attempt does not send it again.
	It("blocks the first repeat after a resume of a write that reached the target and got no answer", func(ctx SpecContext) {
		target := &countingTarget{calls: map[string]int{}}
		h := target.handler(true)
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			if bytes.Contains(body, []byte(`"drop"`)) {
				target.mu.Lock()
				target.calls["post_comment"]++
				target.mu.Unlock()
				panic(http.ErrAbortHandler)
			}
			r.Body = io.NopCloser(bytes.NewReader(body))
			h.ServeHTTP(w, r)
		}))
		DeferCleanup(func() { up.CloseClientConnections(); up.Close() })
		records := memRecords()
		gw := mcpgateway.New(mcpgateway.Options{
			Audit: &auditLog{}, Guard: &recordingGuard{}, Records: records,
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
		failed := call(ctx, connectAt(ctx, front.URL, run1JWT, "1"), "post_comment", "drop")
		Expect(failed.IsError).To(BeTrue())
		Expect(target.count("post_comment")).To(Equal(1))

		records.SetAttempt(agent.Org, "run-1", 2)
		res := call(ctx, connectAt(ctx, front.URL, run1JWT, "2"), "post_comment", "drop")
		Expect(text(res)).To(Equal("this call already ran in this run (outcome upstream_error); the gateway did not send it again"))
		Expect(target.count("post_comment")).To(Equal(1), "the write that may have run was not sent again")
	})

	// The guard refused the call before it left the gateway: the target did not run it, so the write keeps no record.
	It("keeps no record of a write that the guard refused before it was sent", func(ctx SpecContext) {
		guard := &outboundRefuser{}
		guard.refusing.Store(true)
		records := memRecords()
		front, target := setupWith(ctx, records, guard)
		s := connectAt(ctx, front.URL, run1JWT, "1")
		toolNames(ctx, s)
		res := call(ctx, s, "post_comment", "hello")
		Expect(res.IsError).To(BeTrue())
		Expect(text(res)).To(Equal("refused: not now"))
		Expect(target.count("post_comment")).To(BeZero())
		guard.refusing.Store(false)
		records.SetAttempt(agent.Org, "run-1", 2)
		res = call(ctx, connectAt(ctx, front.URL, run1JWT, "2"), "post_comment", "hello")
		Expect(res.IsError).To(BeFalse(), text(res))
		Expect(target.count("post_comment")).To(Equal(1), "the write reached the target once the guard let it pass")
	})

	// A repeat in the same attempt starts the record again; when the guard then refuses it before it is sent, the
	// record keeps the outcome of the call that ran.
	It("keeps the earlier outcome when a repeat in the same attempt sent nothing", func(ctx SpecContext) {
		guard := &outboundRefuser{}
		records := memRecords()
		front, target := setupWith(ctx, records, guard)
		s := connectAt(ctx, front.URL, run1JWT, "1")
		toolNames(ctx, s)
		call(ctx, s, "post_comment", "hello")
		guard.refusing.Store(true)
		Expect(text(call(ctx, s, "post_comment", "hello"))).To(Equal("refused: not now"))
		guard.refusing.Store(false)
		records.SetAttempt(agent.Org, "run-1", 2)
		res := call(ctx, connectAt(ctx, front.URL, run1JWT, "2"), "post_comment", "hello")
		Expect(text(res)).To(ContainSubstring("already ran in this run (outcome ok)"))
		Expect(target.count("post_comment")).To(Equal(1), "the write that ran in attempt 1 did not run again")
	})

	// The guard refused the target's answer: the target ran the write, so a repeat does not reach it again.
	It("keeps the record of a write whose answer the guard refused", func(ctx SpecContext) {
		guard := &recordingGuard{refuse: map[string]string{"post_comment hello": "refused: the answer"}}
		records := memRecords()
		front, target := setupWith(ctx, records, guard)
		s := connectAt(ctx, front.URL, run1JWT, "1")
		toolNames(ctx, s)
		res := call(ctx, s, "post_comment", "hello")
		Expect(text(res)).To(Equal("refused: the answer"))
		Expect(target.count("post_comment")).To(Equal(1))
		records.SetAttempt(agent.Org, "run-1", 2)
		res = call(ctx, connectAt(ctx, front.URL, run1JWT, "2"), "post_comment", "hello")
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
