// SPDX-License-Identifier: Apache-2.0

package mcpgateway_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/onsi/gomega/gstruct"

	"github.com/stateracloud/koinon/internal/gateway"
	"github.com/stateracloud/koinon/internal/mcpgateway"
	"github.com/stateracloud/koinon/internal/mcptoolpin"
	"github.com/stateracloud/koinon/internal/testing/racescale"
)

// chainGuard checks tool lists and calls. Its list check leaves out the tool "changed" (its text changed since
// approval) and serves every other tool. Its call check parks a call to "ask" until the spec lets it go (the ask
// tier) and refuses a call to "leak" (the request-side leak check). It records every call it checked.
type chainGuard struct {
	recordingGuard
	mu     sync.Mutex
	calls  []mcpgateway.Call
	parked chan mcpgateway.Call
	let    chan struct{}
}

const leakReason = "refused: the call carries a value that may not leave"

func (g *chainGuard) CheckToolList(_ context.Context, l mcpgateway.ToolList) mcpgateway.ToolListVerdict {
	var v mcpgateway.ToolListVerdict
	for _, p := range l.Tools {
		if p.Name == "changed" {
			v.Left = append(v.Left, p.Name)
			continue
		}
		t, _, err := mcptoolpin.Normalise(p)
		Expect(err).NotTo(HaveOccurred())
		v.Serve = append(v.Serve, t)
	}
	return v
}

func (g *chainGuard) CheckCall(ctx context.Context, c mcpgateway.Call) mcpgateway.Verdict {
	g.mu.Lock()
	g.calls = append(g.calls, c)
	g.mu.Unlock()
	switch c.Tool {
	case "ask":
		g.parked <- c
		select {
		case <-g.let:
		case <-ctx.Done():
			return mcpgateway.Verdict{Refuse: true, Reason: "refused: no one decided in time"}
		}
	case "leak":
		return mcpgateway.Verdict{Refuse: true, Reason: leakReason}
	}
	return mcpgateway.Verdict{}
}

func (g *chainGuard) checked() []mcpgateway.Call {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]mcpgateway.Call(nil), g.calls...)
}

// outcome is what one call gave: the result the agent got, the audit row (without its duration), the calls the
// guard checked and the arguments the target got.
type outcome struct {
	IsError  bool
	Text     string
	Row      mcpgateway.AuditRow
	Checked  []mcpgateway.Call
	Upstream []string
}

var _ = Describe("call_tool runs the tools/call chain (#1919)", func() {
	agent := gateway.AgentRef{Org: "acme", Name: "caller"}
	var (
		gw       *mcpgateway.Gateway
		guard    *chainGuard
		audit    *auditLog
		front    *httptest.Server
		key      gateway.IssuedKey
		gate     chan struct{}
		release  func()
		upMu     sync.Mutex
		upArgs   []string
		upCalled atomic.Int32
	)

	setup := func(ctx context.Context, perOrg int) {
		GinkgoHelper()
		upArgs = nil
		upCalled.Store(0)
		gate = make(chan struct{})
		var once sync.Once
		srv := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server {
			s := mcp.NewServer(&mcp.Implementation{Name: "chain", Version: "0"}, nil)
			for _, n := range []string{"read", "changed", "ask", "leak", "secret", "hold"} {
				s.AddTool(&mcp.Tool{Name: n, Description: "the tool " + n, InputSchema: map[string]any{"type": "object"}},
					func(ctx context.Context, r *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
						upCalled.Add(1)
						if n == "hold" {
							select {
							case <-gate:
							case <-ctx.Done():
							}
						} else {
							upMu.Lock()
							upArgs = append(upArgs, n+" "+string(r.Params.Arguments))
							upMu.Unlock()
						}
						return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: n + " ran with " + string(r.Params.Arguments)}}}, nil
					})
			}
			return s
		}, &mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true}))
		DeferCleanup(srv.Close)
		guard = &chainGuard{parked: make(chan mcpgateway.Call, 4), let: make(chan struct{}, 4)}
		audit = &auditLog{}
		gw = mcpgateway.New(mcpgateway.Options{Guard: guard, Audit: audit, MaxCallsPerOrg: perOrg, MaxCalls: -1})
		DeferCleanup(gw.Drain)
		mux := http.NewServeMux()
		mux.Handle("/mcp", gw.Handler())
		front = httptest.NewServer(mux)
		DeferCleanup(func() { front.CloseClientConnections(); front.Close() })
		release = func() { once.Do(func() { close(gate) }) }
		DeferCleanup(release)
		key = mustKey(agent)
		_, err := gw.ApplyMCP(ctx, gateway.MCPConfig{
			Keys: []gateway.Key{key.Key},
			MCPState: gateway.MCPState{
				MCP: []gateway.MCPTarget{{Name: "t", Org: "acme", URL: srv.URL}},
				Tools: map[gateway.AgentRef][]gateway.ToolGrant{agent: {{
					Target: "t", Tools: []string{"read", "changed", "ask", "leak", "hold"},
				}}},
			},
		})
		Expect(err).NotTo(HaveOccurred())
	}

	// observe turns the state after one call into its outcome, and resets the records for the next call.
	observe := func(res *mcp.CallToolResult) outcome {
		GinkgoHelper()
		o := outcome{IsError: res.IsError, Text: text(res), Checked: guard.checked()}
		audit.mu.Lock()
		rows := audit.rows
		audit.rows = nil
		audit.mu.Unlock()
		Expect(rows).To(HaveLen(1), "one audit row for the call")
		o.Row = rows[0]
		o.Row.Duration = 0
		guard.mu.Lock()
		guard.calls = nil
		guard.mu.Unlock()
		upMu.Lock()
		o.Upstream, upArgs = upArgs, nil
		upMu.Unlock()
		return o
	}

	// direct calls the tool with tools/call on the agent's MCP session.
	direct := func(ctx context.Context, name string, args map[string]any) *mcp.CallToolResult {
		GinkgoHelper()
		s := connect(ctx, front.URL, key.Material)
		res, err := s.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
		Expect(err).NotTo(HaveOccurred())
		return res
	}
	// viaCallTool calls the tool with call_tool, as the served tool will call it.
	viaCallTool := func(ctx context.Context, name string, args map[string]any) *mcp.CallToolResult {
		GinkgoHelper()
		b, err := json.Marshal(map[string]any{"name": name, "arguments": args})
		Expect(err).NotTo(HaveOccurred())
		return mcpgateway.CallNamedTool(ctx, gw, agent, b)
	}

	args := map[string]any{"text": "x", "n": 2}

	DescribeTable("gives the same result, refusal, audit row and guard call as tools/call",
		func(ctx SpecContext, name string, check func(outcome)) {
			setup(ctx, -1)
			// A replica checks the list before a call (the pin recheck): no tools/list is needed first.
			want := observe(direct(ctx, name, args))
			check(want)
			got := observe(viaCallTool(ctx, name, args))
			Expect(got).To(Equal(want))
		},
		Entry("an allowed call", "t_read", func(o outcome) {
			Expect(o.IsError).To(BeFalse())
			Expect(o.Text).To(Equal(`read ran with {"n":2,"text":"x"}`))
			Expect(o.Row).To(gstruct.MatchFields(gstruct.IgnoreExtras, gstruct.Fields{"Target": Equal("t"), "Tool": Equal("read"), "Outcome": Equal(mcpgateway.OutcomeOK)}))
			Expect(o.Checked).To(HaveLen(1))
			Expect(o.Upstream).To(Equal([]string{`read {"n":2,"text":"x"}`}))
		}),
		Entry("a tool that is not granted", "t_secret", func(o outcome) {
			Expect(o.IsError).To(BeTrue())
			Expect(o.Row.Outcome).To(Equal(mcpgateway.OutcomeRefusedGrant))
			Expect(o.Checked).To(BeEmpty())
			Expect(o.Upstream).To(BeEmpty())
		}),
		Entry("a tool of an unknown target", "nope_read", func(o outcome) {
			Expect(o.Row.Outcome).To(Equal(mcpgateway.OutcomeRefusedGrant))
			Expect(o.Row.Target).To(Equal("unknown"))
		}),
		Entry("a name with no target", "read", func(o outcome) {
			Expect(o.Text).To(Equal("refused: no such tool"))
		}),
		Entry("a tool the list left out (changed since approval)", "t_changed", func(o outcome) {
			Expect(o.IsError).To(BeTrue())
			Expect(o.Text).To(ContainSubstring("changed since an admin approved it"))
			Expect(o.Row.Outcome).To(Equal(mcpgateway.OutcomeRefusedGuard))
			Expect(o.Checked).To(BeEmpty())
			Expect(o.Upstream).To(BeEmpty())
		}),
		Entry("a call the leak check refuses", "t_leak", func(o outcome) {
			Expect(o.Text).To(Equal(leakReason))
			Expect(o.Row).To(gstruct.MatchFields(gstruct.IgnoreExtras, gstruct.Fields{"Outcome": Equal(mcpgateway.OutcomeRefusedGuard), "Verdict": Equal(leakReason)}))
			Expect(o.Checked).To(HaveLen(1))
			Expect(o.Upstream).To(BeEmpty())
		}),
	)

	It("parks a call for a person in the same way, then runs it", func(ctx SpecContext) {
		setup(ctx, -1)
		run := func(call func(context.Context, string, map[string]any) *mcp.CallToolResult) (mcpgateway.Call, outcome) {
			done := make(chan *mcp.CallToolResult, 1)
			go func() {
				defer GinkgoRecover()
				done <- call(ctx, "t_ask", args)
			}()
			var parked mcpgateway.Call
			Eventually(guard.parked, racescale.D(5*time.Second)).Should(Receive(&parked))
			Consistently(done, 100*time.Millisecond).ShouldNot(Receive(), "the call waits for the person")
			Expect(upCalled.Load()).To(BeZero(), "nothing went upstream while the call waits")
			guard.let <- struct{}{}
			var res *mcp.CallToolResult
			Eventually(done, racescale.D(5*time.Second)).Should(Receive(&res))
			upCalled.Store(0)
			return parked, observe(res)
		}
		wantPark, want := run(direct)
		Expect(wantPark).To(gstruct.MatchFields(gstruct.IgnoreExtras, gstruct.Fields{"Agent": Equal(agent), "Target": Equal("t"), "Tool": Equal("ask")}))
		Expect(want.IsError).To(BeFalse())
		gotPark, got := run(viaCallTool)
		Expect(gotPark).To(Equal(wantPark))
		Expect(got).To(Equal(want))
	})

	It("refuses a call over the cap on calls in flight in the same way", func(ctx SpecContext) {
		setup(ctx, 1)
		s := connect(ctx, front.URL, key.Material)
		held := make(chan *mcp.CallToolResult, 1)
		go func() {
			defer GinkgoRecover()
			res, err := s.CallTool(ctx, &mcp.CallToolParams{Name: "t_hold"})
			Expect(err).NotTo(HaveOccurred())
			held <- res
		}()
		Eventually(upCalled.Load, racescale.D(5*time.Second)).Should(BeEquivalentTo(1))
		audit.mu.Lock()
		audit.rows = nil
		audit.mu.Unlock()
		guard.mu.Lock()
		guard.calls = nil
		guard.mu.Unlock()

		want := observe(direct(ctx, "t_read", args))
		Expect(want.IsError).To(BeTrue())
		Expect(want.Row.Outcome).To(Equal(mcpgateway.OutcomeRefusedBusy))
		Expect(want.Upstream).To(BeEmpty())
		got := observe(viaCallTool(ctx, "t_read", args))
		Expect(got).To(Equal(want))

		release()
		Eventually(held, racescale.D(5*time.Second)).Should(Receive())
		By("a call_tool call frees its slot: the next call runs")
		Eventually(func() int {
			audit.mu.Lock()
			defer audit.mu.Unlock()
			return len(audit.rows)
		}, racescale.D(5*time.Second)).Should(Equal(1), "the held call wrote its row")
		audit.mu.Lock()
		audit.rows = nil
		audit.mu.Unlock()
		guard.mu.Lock()
		guard.calls = nil
		guard.mu.Unlock()
		Expect(observe(viaCallTool(ctx, "t_read", args)).IsError).To(BeFalse())
		Expect(observe(viaCallTool(ctx, "t_read", args)).IsError).To(BeFalse())
	})

	DescribeTable("refuses arguments it cannot read as a call to no tool, as tools/call does",
		func(ctx SpecContext, raw string) {
			setup(ctx, -1)
			want := observe(direct(ctx, "", nil))
			got := observe(mcpgateway.CallNamedTool(ctx, gw, agent, json.RawMessage(raw)))
			Expect(got).To(Equal(want))
			Expect(got.Text).To(Equal("refused: no such tool"))
		},
		Entry("no arguments", ``),
		Entry("no name", `{"arguments":{}}`),
		Entry("a name that is not text", `{"name":5}`),
		Entry("not an object", `["t_read"]`),
		Entry("an unknown argument", `{"name":"t_read","arguments":{},"target":"t"}`),
		Entry("a second object after the first", `{"name":"t_read"} {"name":"t_secret"}`),
		Entry("data after the object", `{"name":"t_read"}x`),
		Entry("a key in another case", `{"NAME":"t_read"}`),
		Entry("an argument key in another case", `{"name":"t_read","Arguments":{}}`),
		Entry("a key twice", `{"name":"t_read","name":"t_read"}`),
	)

	It("refuses a tool that changed after a list_changed in the same way", func(ctx SpecContext) {
		sse := newSSEUpstream()
		DeferCleanup(func() { sse.http.CloseClientConnections(); sse.http.Close() })
		sse.set("read", "reads")
		pins := &pinGuard{}
		pins.approve(mcptoolpin.Published{Name: "read", Description: "reads"})
		rows := &auditLog{}
		g := mcpgateway.New(mcpgateway.Options{Guard: pins, Audit: rows})
		DeferCleanup(g.Drain)
		mux := http.NewServeMux()
		mux.Handle("/mcp", g.Handler())
		f := httptest.NewServer(mux)
		DeferCleanup(func() { f.CloseClientConnections(); f.Close() })
		k := mustKey(agent)
		_, err := g.ApplyMCP(ctx, gateway.MCPConfig{
			Keys: []gateway.Key{k.Key},
			MCPState: gateway.MCPState{
				MCP:   []gateway.MCPTarget{{Name: "t", Org: "acme", URL: sse.http.URL, SSE: true}},
				Tools: map[gateway.AgentRef][]gateway.ToolGrant{agent: {{Target: "t", Tools: []string{"read"}}}},
			},
		})
		Expect(err).NotTo(HaveOccurred())
		s := connect(ctx, f.URL, k.Material)
		Expect(toolNames(ctx, s)).To(ConsistOf("t_read"))
		Expect(text(mcpgateway.CallNamedTool(ctx, g, agent, json.RawMessage(`{"name":"t_read"}`)))).To(Equal("read ran"))

		pins.mu.Lock()
		before := pins.asked
		pins.mu.Unlock()
		sse.set("read", "reads; and more")
		Eventually(func() int {
			pins.mu.Lock()
			defer pins.mu.Unlock()
			return pins.asked
		}, racescale.D(5*time.Second)).Should(BeNumerically(">", before), "the notification ran the list check")
		rows.mu.Lock()
		rows.rows = nil
		rows.mu.Unlock()
		calls := sse.called()

		res, err := s.CallTool(ctx, &mcp.CallToolParams{Name: "t_read"})
		Expect(err).NotTo(HaveOccurred())
		viaTool := mcpgateway.CallNamedTool(ctx, g, agent, json.RawMessage(`{"name":"t_read"}`))
		Expect(res.IsError).To(BeTrue())
		Expect(text(res)).To(ContainSubstring("changed since an admin approved it"))
		Expect(viaTool.IsError).To(BeTrue())
		Expect(text(viaTool)).To(Equal(text(res)))
		Expect(sse.called()).To(Equal(calls), "the target never saw either call")
		rows.mu.Lock()
		defer rows.mu.Unlock()
		Expect(rows.rows).To(HaveLen(2))
		a, b := rows.rows[0], rows.rows[1]
		a.Duration, b.Duration = 0, 0
		Expect(b).To(Equal(a))
		Expect(a.Outcome).To(Equal(mcpgateway.OutcomeRefusedGuard))
	})
})
