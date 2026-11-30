// SPDX-License-Identifier: Apache-2.0

package envtools_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/agentenv"
	"github.com/stateracloud/koinon/internal/envtools"
	"github.com/stateracloud/koinon/internal/gateway"
	"github.com/stateracloud/koinon/internal/mcpgateway"
)

type passGuard struct{}

func (passGuard) Inspect(context.Context, mcpgateway.Message) mcpgateway.Verdict {
	return mcpgateway.Verdict{}
}

func (passGuard) CheckCall(context.Context, mcpgateway.Call) mcpgateway.Verdict {
	return mcpgateway.Verdict{}
}

type nopAudit struct{}

func (nopAudit) Record(context.Context, mcpgateway.AuditRow) error { return nil }

type bearer struct{ key string }

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.key)
	return http.DefaultTransport.RoundTrip(r)
}

// The tool behind the MCP gateway: a platform target, granted per agent (ADR 0129 decision 4).
var _ = Describe("the environment target behind the MCP gateway", func() {
	It("lists environment_request for a granted agent only, and runs it as that agent", func() {
		f := &fakeRequester{items: []agentenv.Item{{Subject: "pypi.org", Status: agentenv.StatusApplied}}}
		granted, err := gateway.NewKey(gateway.AgentRef{Org: "acme", Name: "6f1c1d3e-6a53-4c39-9a52-6b0c6d1f9a01"})
		Expect(err).NotTo(HaveOccurred())
		other, err := gateway.NewKey(gateway.AgentRef{Org: "acme", Name: "0b7e2b1e-2f0c-4f39-8d3e-0e2c4c8a7b02"})
		Expect(err).NotTo(HaveOccurred())
		gw := mcpgateway.New(mcpgateway.Options{
			Guard: passGuard{}, Audit: nopAudit{}, CallTimeout: 5 * time.Second, ListTimeout: 5 * time.Second,
			Builtins: map[string]mcpgateway.Builtin{gateway.BuiltinEnvironment: envtools.New(f)},
		})
		_, err = gw.ApplyMCP(context.Background(), gateway.MCPConfig{
			Keys: []gateway.Key{granted.Key, other.Key},
			MCPState: gateway.MCPState{
				MCP:   []gateway.MCPTarget{{Name: gateway.EnvironmentTarget, Builtin: gateway.BuiltinEnvironment}},
				Tools: map[gateway.AgentRef][]gateway.ToolGrant{granted.Agent: {{Target: gateway.EnvironmentTarget, Tools: []string{"request"}}}},
			},
		})
		Expect(err).NotTo(HaveOccurred())
		mux := http.NewServeMux()
		mux.Handle("/mcp", gw.Handler())
		srv := httptest.NewServer(mux)
		DeferCleanup(srv.Close)

		connect := func(key string) *mcp.ClientSession {
			c := mcp.NewClient(&mcp.Implementation{Name: "koinon-test", Version: "0"}, nil)
			s, err := c.Connect(context.Background(), &mcp.StreamableClientTransport{
				Endpoint: srv.URL + "/mcp", HTTPClient: &http.Client{Transport: bearer{key: key}}, DisableStandaloneSSE: true, MaxRetries: -1,
			}, nil)
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(func() { _ = s.Close() })
			return s
		}
		s := connect(granted.Material)
		res, err := s.ListTools(context.Background(), nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(res.Tools).To(HaveLen(1))
		Expect(res.Tools[0].Name).To(Equal("environment_request"))
		none, err := connect(other.Material).ListTools(context.Background(), nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(none.Tools).To(BeEmpty())

		r, err := s.CallTool(context.Background(), &mcp.CallToolParams{Name: "environment_request", Arguments: map[string]any{"kind": "registry", "preset": "pypi"}})
		Expect(err).NotTo(HaveOccurred())
		Expect(r.IsError).To(BeFalse())
		Expect(f.got.org).To(Equal("acme"))
		Expect(f.got.agent).To(Equal(granted.Agent.Name))
	})
})
