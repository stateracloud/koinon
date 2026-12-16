// SPDX-License-Identifier: Apache-2.0

package mcpgateway_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/stateracloud/koinon/internal/gateway"
	"github.com/stateracloud/koinon/internal/mcpgateway"
)

// The cap on tool calls in flight (issue 1359): one org at its cap is refused at once, with a reason, and
// nothing goes upstream; another org's calls still run. The seam is the agent's MCP session against a
// real gateway and a real upstream whose tool blocks until the spec lets it go.
var _ = Describe("the cap on tool calls in flight", func() {
	acme := gateway.AgentRef{Org: "acme", Name: "reader"}
	acmeWriter := gateway.AgentRef{Org: "acme", Name: "writer"} // a second agent of acme: the cap is per org, not per agent
	globex := gateway.AgentRef{Org: "globex", Name: "reader"}
	initech := gateway.AgentRef{Org: "initech", Name: "reader"}

	type env struct {
		front   *httptest.Server
		tokens  map[gateway.AgentRef]string
		audit   *auditLog
		metrics *mcpgateway.Metrics
		reg     *prometheus.Registry
		entered *atomic.Int32 // hold calls that reached the upstream
		let     func()        // ends every hold call
	}

	// setup serves one platform target "t" to the four agents. Its tool hold blocks until let; quick answers.
	setup := func(ctx context.Context, perOrg, total int) env {
		GinkgoHelper()
		entered := &atomic.Int32{}
		gate := make(chan struct{})
		var once sync.Once
		let := func() { once.Do(func() { close(gate) }) }
		srv := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server {
			s := mcp.NewServer(&mcp.Implementation{Name: "slow", Version: "0"}, nil)
			mcp.AddTool(s, &mcp.Tool{Name: "hold"}, func(ctx context.Context, _ *mcp.CallToolRequest, _ echoArgs) (*mcp.CallToolResult, any, error) {
				entered.Add(1)
				select {
				case <-gate:
				case <-ctx.Done():
				}
				return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "held"}}}, nil, nil
			})
			mcp.AddTool(s, &mcp.Tool{Name: "quick"}, func(context.Context, *mcp.CallToolRequest, echoArgs) (*mcp.CallToolResult, any, error) {
				return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "quick"}}}, nil, nil
			})
			return s
		}, &mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true}))
		DeferCleanup(srv.Close)

		reg := prometheus.NewRegistry()
		e := env{
			audit: &auditLog{}, metrics: mcpgateway.NewMetrics(reg), reg: reg, entered: entered, let: let,
			tokens: map[gateway.AgentRef]string{},
		}
		// The agents call with actor tokens that name a run, so the platform target gets its passport.
		actors := fakeActors{}
		for _, a := range []gateway.AgentRef{acme, acmeWriter, globex, initech} {
			tok, actor := runActor(a)
			actors[tok], e.tokens[a] = actor, tok
		}
		gw := mcpgateway.New(mcpgateway.Options{Audit: e.audit, Metrics: e.metrics, Actors: actors, Passports: &fakePassports{}, MaxCallsPerOrg: perOrg, MaxCalls: total})
		DeferCleanup(gw.Drain)
		mux := http.NewServeMux()
		mux.Handle("/mcp", gw.Handler())
		e.front = httptest.NewServer(mux)
		DeferCleanup(func() { e.front.CloseClientConnections(); e.front.Close() })
		// Registered last, so it runs first: the drain and the closes wait for the hold calls to end.
		DeferCleanup(let)
		cfg := gateway.MCPConfig{MCPState: gateway.MCPState{
			MCP:   []gateway.MCPTarget{{Name: "t", URL: srv.URL}},
			Tools: map[gateway.AgentRef][]gateway.ToolGrant{},
		}}
		for _, a := range []gateway.AgentRef{acme, acmeWriter, globex, initech} {
			cfg.Tools[a] = []gateway.ToolGrant{{Target: "t", All: true}}
		}
		_, err := gw.ApplyMCP(ctx, cfg)
		Expect(err).NotTo(HaveOccurred())
		return e
	}

	// hold starts a hold call of agent that ends when the spec lets it go.
	hold := func(ctx context.Context, e env, a gateway.AgentRef) <-chan *mcp.CallToolResult {
		GinkgoHelper()
		s := connect(ctx, e.front.URL, e.tokens[a])
		done := make(chan *mcp.CallToolResult, 1)
		go func() {
			defer GinkgoRecover()
			res, err := s.CallTool(ctx, &mcp.CallToolParams{Name: "t_hold"})
			Expect(err).NotTo(HaveOccurred())
			done <- res
		}()
		return done
	}

	// call makes one call with a short deadline: a call over the cap must not wait for a slot.
	call := func(ctx context.Context, e env, a gateway.AgentRef, tool string) *mcp.CallToolResult {
		GinkgoHelper()
		s := connect(ctx, e.front.URL, e.tokens[a])
		cctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		res, err := s.CallTool(cctx, &mcp.CallToolParams{Name: tool})
		Expect(err).NotTo(HaveOccurred(), "the call must be answered, not wait")
		return res
	}

	It("refuses an org over its cap at once, and another org's calls still run", func(ctx SpecContext) {
		e := setup(ctx, 2, -1)
		// Two agents of acme fill acme's cap together: the count is per org, so a third agent's call or
		// either agent's next call is refused.
		first, second := hold(ctx, e, acme), hold(ctx, e, acmeWriter)
		Eventually(e.entered.Load).Should(BeEquivalentTo(2))

		res := call(ctx, e, acmeWriter, "t_hold")
		Expect(res.IsError).To(BeTrue())
		Expect(text(res)).To(ContainSubstring("most tool calls it allows at the same time for this org"))
		Expect(text(res)).To(ContainSubstring("the call did not run"))
		Consistently(e.entered.Load, 200*time.Millisecond).Should(BeEquivalentTo(2), "nothing went upstream")

		// The other org is not blocked by acme's full cap: its calls reach the target while acme's run.
		Expect(text(call(ctx, e, globex, "t_quick"))).To(Equal("quick"))
		other := hold(ctx, e, globex)
		Eventually(e.entered.Load).Should(BeEquivalentTo(3))

		e.let()
		for _, d := range []<-chan *mcp.CallToolResult{first, second, other} {
			Expect(text(<-d)).To(Equal("held"))
		}
		// A slot is free again once a call ends.
		Expect(text(call(ctx, e, acme, "t_quick"))).To(Equal("quick"))

		Expect(testutil.ToFloat64(e.metrics.CallsRefusedBusy.WithLabelValues("org"))).To(BeEquivalentTo(1))
		Expect(testutil.ToFloat64(e.metrics.CallsInFlight)).To(BeZero())
		// ADR 0023: after a refusal, the counter's series carry only the fixed label scope, never an org.
		mfs, err := e.reg.Gather()
		Expect(err).NotTo(HaveOccurred())
		series := 0
		for _, mf := range mfs {
			if mf.GetName() != "koinon_gateway_mcp_calls_refused_busy_total" {
				continue
			}
			for _, metric := range mf.GetMetric() {
				series++
				Expect(metric.GetLabel()).To(HaveLen(1))
				Expect(metric.GetLabel()[0].GetName()).To(Equal("scope"))
				Expect(metric.GetLabel()[0].GetValue()).To(BeElementOf("org", "pod"))
			}
		}
		Expect(series).To(Equal(2), "one series per scope")
		var busy []mcpgateway.AuditRow
		e.audit.mu.Lock()
		for _, r := range e.audit.rows {
			if r.Outcome == mcpgateway.OutcomeRefusedBusy {
				busy = append(busy, r)
			}
		}
		e.audit.mu.Unlock()
		Expect(busy).To(HaveLen(1))
		Expect(busy[0].Agent).To(Equal(acmeWriter))
		Expect(busy[0].Tool).To(Equal("hold"))
	})

	It("refuses any org once the pod's cap is full, and says it is the gateway's limit", func(ctx SpecContext) {
		e := setup(ctx, 5, 2)
		a, g := hold(ctx, e, acme), hold(ctx, e, globex)
		Eventually(e.entered.Load).Should(BeEquivalentTo(2))

		res := call(ctx, e, initech, "t_hold")
		Expect(res.IsError).To(BeTrue())
		Expect(text(res)).To(ContainSubstring("most tool calls it allows at the same time;"))
		Expect(text(res)).NotTo(ContainSubstring("for this org"))
		Consistently(e.entered.Load, 200*time.Millisecond).Should(BeEquivalentTo(2), "nothing went upstream")
		Expect(testutil.ToFloat64(e.metrics.CallsRefusedBusy.WithLabelValues("pod"))).To(BeEquivalentTo(1))

		e.let()
		Expect(text(<-a)).To(Equal("held"))
		Expect(text(<-g)).To(Equal("held"))
	})
})
