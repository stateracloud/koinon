// SPDX-License-Identifier: Apache-2.0

package mcpgateway_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	dto "github.com/prometheus/client_model/go"

	"github.com/stateracloud/koinon/internal/gateway"
	"github.com/stateracloud/koinon/internal/mcpgateway"
)

// issue #1839: the MCP path counts its tool calls and observes their time, by outcome.
var _ = Describe("the metrics of MCP tool calls", func() {
	agent := gateway.AgentRef{Org: "acme", Name: "wiki-reader"}
	outcomes := []mcpgateway.Outcome{
		mcpgateway.OutcomeOK, mcpgateway.OutcomeToolError, mcpgateway.OutcomeRefusedGrant, mcpgateway.OutcomeRefusedGuard,
		mcpgateway.OutcomeUpstreamError, mcpgateway.OutcomeCardChanged, mcpgateway.OutcomeRefusedBusy,
	}
	var (
		met     *mcpgateway.Metrics
		session *mcp.ClientSession
	)

	// setup serves the target "t" with the tools "slow" (it answers after 50 ms), "broken" (a tool error) and
	// "secret" (no grant). url, when set, is the target's URL instead.
	setup := func(ctx context.Context, url string) {
		GinkgoHelper()
		if url == "" {
			srv := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server {
				s := mcp.NewServer(&mcp.Implementation{Name: "up", Version: "0"}, nil)
				for _, n := range []string{"slow", "broken", "secret"} {
					s.AddTool(&mcp.Tool{Name: n, InputSchema: map[string]any{"type": "object"}},
						func(ctx context.Context, _ *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
							if n == "slow" {
								time.Sleep(50 * time.Millisecond)
							}
							return &mcp.CallToolResult{IsError: n == "broken", Content: []mcp.Content{&mcp.TextContent{Text: n}}}, nil
						})
				}
				return s
			}, &mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true}))
			DeferCleanup(srv.Close)
			url = srv.URL
		}
		met = mcpgateway.NewMetrics(prometheus.NewRegistry())
		gw := mcpgateway.New(mcpgateway.Options{
			Guard: &recordingGuard{}, Audit: &auditLog{}, Metrics: met, CallTimeout: 2 * time.Second, ListTimeout: 2 * time.Second,
			MaxResponseBytes: 1 << 20,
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
				Tools: map[gateway.AgentRef][]gateway.ToolGrant{agent: {{Target: "t", Tools: []string{"slow", "broken", "work"}}}},
			},
		})
		Expect(err).NotTo(HaveOccurred())
		session = connect(ctx, front.URL, key.Material)
	}
	duration := func(o mcpgateway.Outcome) (uint64, float64) {
		GinkgoHelper()
		m := &dto.Metric{}
		h, err := met.CallDuration.GetMetricWithLabelValues(string(o))
		Expect(err).NotTo(HaveOccurred())
		Expect(h.(prometheus.Metric).Write(m)).To(Succeed())
		return m.GetHistogram().GetSampleCount(), m.GetHistogram().GetSampleSum()
	}
	// only checks that the call was counted once, under want, and under no other outcome.
	only := func(want mcpgateway.Outcome) {
		GinkgoHelper()
		for _, o := range outcomes {
			n, _ := duration(o)
			if o == want {
				Expect(testutil.ToFloat64(met.Calls.WithLabelValues(string(o)))).To(Equal(1.0), string(o))
				Expect(n).To(Equal(uint64(1)), string(o))
				continue
			}
			Expect(testutil.ToFloat64(met.Calls.WithLabelValues(string(o)))).To(BeZero(), string(o))
			Expect(n).To(BeZero(), string(o))
		}
	}

	It("has every outcome from the start", func() {
		met = mcpgateway.NewMetrics(nil)
		Expect(testutil.CollectAndCount(met.Calls)).To(Equal(len(outcomes)))
		Expect(mcpgateway.CallDurationBuckets[len(mcpgateway.CallDurationBuckets)-1]).To(BeNumerically(">=", (2*mcpgateway.DefaultCallTimeout).Seconds()),
			"a call with an ask waits up to two stages of the default call timeout")
	})

	It("counts a call that ran and observes its time", func(ctx SpecContext) {
		setup(ctx, "")
		res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "t_slow"})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.IsError).To(BeFalse())
		only(mcpgateway.OutcomeOK)
		_, sum := duration(mcpgateway.OutcomeOK)
		Expect(sum).To(BeNumerically(">=", 0.05))
	})

	DescribeTable("counts a call under its outcome",
		func(ctx SpecContext, url func() string, tool string, want mcpgateway.Outcome) {
			setup(ctx, url())
			res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: tool})
			Expect(err).NotTo(HaveOccurred())
			Expect(res.IsError).To(BeTrue())
			only(want)
		},
		Entry("a tool error", func() string { return "" }, "t_broken", mcpgateway.OutcomeToolError),
		Entry("a tool with no grant", func() string { return "" }, "t_secret", mcpgateway.OutcomeRefusedGrant),
		Entry("a target that fails", func() string {
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "broken", http.StatusInternalServerError) }))
			DeferCleanup(s.Close)
			return s.URL
		}, "t_work", mcpgateway.OutcomeUpstreamError),
	)
})
