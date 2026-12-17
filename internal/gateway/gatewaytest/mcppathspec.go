// SPDX-License-Identifier: Apache-2.0

package gatewaytest

import (
	"bytes"
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	. "github.com/onsi/ginkgo/v2" //nolint:staticcheck // the Ginkgo DSL is dot-imported, as in every spec file
	. "github.com/onsi/gomega"    //nolint:staticcheck // see above

	"github.com/stateracloud/koinon/internal/gateway"
)

// RegisterMCP adds the MCP cases of the suite for env: the cases a gateway that serves only the MCP
// path (koinon-gateway, ADR 0097 step 2) must pass, with no model path. Env.Start is given a Driver
// that applies the MCP half of a State, and the leak guard in both forms ([Guard]): a gateway that runs
// the guard in its process uses Guard.Local. The model cases are in [RegisterModel].
func RegisterMCP(env Env) {
	mcpPathSpec(env)
	mcpServersSpec(env)
	loneTargetSpec(env)
	readyPromptSpec(env)
	guardSpec(env)
	leakCanarySpec(env)
	mcpKindSpec(env)
}

func mcpPathSpec(env Env) {
	Describe(env.Name+": the MCP path alone", Ordered, func() {
		var (
			gw                                  *Gateway
			alphaLog, betaLog                   = &headerLog{}, &headerLog{}
			keyReader, keyBoth, keyNone, keyOld gateway.IssuedKey
			keyTools                            gateway.IssuedKey
			state                               gateway.State
		)
		agentReader := gateway.AgentRef{Org: "acme", Name: "reader"}
		agentBoth := gateway.AgentRef{Org: "acme", Name: "both"}
		agentNone := gateway.AgentRef{Org: "acme", Name: "no-grant"}
		agentOld := gateway.AgentRef{Org: "globex", Name: "rotating"}
		agentTools := gateway.AgentRef{Org: "acme", Name: "tool-user"}

		connectAs := func(ctx context.Context, b bearer) *mcp.ClientSession {
			client := mcp.NewClient(&mcp.Implementation{Name: "koinon-test", Version: "0.0.1"}, nil)
			s, err := client.Connect(ctx, &mcp.StreamableClientTransport{
				Endpoint:             gw.URL + "/mcp",
				HTTPClient:           &http.Client{Transport: b},
				DisableStandaloneSSE: true,
				MaxRetries:           -1,
			}, nil)
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(func() { _ = s.Close() })
			return s
		}
		connect := func(ctx context.Context, key string) *mcp.ClientSession {
			return connectAs(ctx, bearer{key: key, base: http.DefaultTransport})
		}
		toolNames := func(ctx context.Context, key string) []string {
			res, err := connect(ctx, key).ListTools(ctx, nil)
			Expect(err).NotTo(HaveOccurred())
			var out []string
			for _, t := range res.Tools {
				out = append(out, t.Name)
			}
			return out
		}
		// post sends tools/list with key and returns the status and the headers of the answer.
		post := func(ctx context.Context, key string) (int, http.Header) {
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, gw.URL+"/mcp",
				bytes.NewBufferString(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
			Expect(err).NotTo(HaveOccurred())
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Accept", "application/json, text/event-stream")
			if key != "" {
				req.Header.Set("Authorization", "Bearer "+key)
			}
			resp, err := http.DefaultClient.Do(req)
			Expect(err).NotTo(HaveOccurred())
			defer func() { _ = resp.Body.Close() }()
			return resp.StatusCode, resp.Header
		}
		status := func(ctx context.Context, key string) int {
			code, _ := post(ctx, key)
			return code
		}

		BeforeAll(func(ctx SpecContext) {
			alpha := fakeRemote("alpha", alphaLog, "X-Api-Key")
			beta := fakeRemote("beta", betaLog, "X-Api-Key")
			DeferCleanup(func() { alpha.CloseClientConnections(); go alpha.Close() })
			DeferCleanup(func() { beta.CloseClientConnections(); go beta.Close() })
			// Koinon's own tool server (a platform target): it answers with the agent header it received.
			tools := fakeTools()
			DeferCleanup(func() { tools.CloseClientConnections(); go tools.Close() })
			var err error
			for _, k := range []struct {
				dst *gateway.IssuedKey
				a   gateway.AgentRef
			}{{&keyReader, agentReader}, {&keyBoth, agentBoth}, {&keyNone, agentNone}, {&keyOld, agentOld}, {&keyTools, agentTools}} {
				*k.dst, err = gateway.NewKey(k.a)
				Expect(err).NotTo(HaveOccurred())
			}
			url := func(s string, p int) string { return "http://" + env.Host + ":" + itoa(p) + "/mcp" + s }
			state = gateway.State{MCPState: gateway.MCPState{MCP: []gateway.MCPTarget{
				{Name: "alpha", URL: url("", port(alpha)), CredentialHeader: "X-Api-Key", CredentialFile: env.KeyFile("mcp_key")}, //nolint:gosec // a header name and a test key file, not a credential
				{Name: "beta", URL: url("", port(beta))},
				{Name: "github", URL: url("", port(tools))},
			}}}
			for _, k := range []gateway.IssuedKey{keyReader, keyBoth, keyNone, keyOld, keyTools} {
				state.AddKey(k.Key)
			}
			state.GrantTools(agentReader, gateway.ToolGrant{Target: "alpha", Tools: []string{"read_item"}})
			state.GrantTools(agentBoth, gateway.ToolGrant{Target: "alpha", All: true}, gateway.ToolGrant{Target: "beta", Tools: []string{"read_item"}})
			state.GrantTools(agentOld, gateway.ToolGrant{Target: "beta", All: true})
			state.GrantTools(agentTools, gateway.ToolGrant{Target: "github", Tools: []string{"create_pull_request"}})
			gw, err = env.Start(ctx, []int{port(alpha), port(beta), port(tools)}, map[string]string{"mcp_key": "koinon_test_not-a-real-token-alpha\n"}, Guard{})
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(gw.Stop)
			_, err = gw.Driver.Apply(ctx, state)
			Expect(err).NotTo(HaveOccurred())
		}, NodeTimeout(5*time.Minute))

		It("refuses a request without a key, and one with a key it does not know, with 401", func(ctx SpecContext) {
			Expect(status(ctx, "")).To(Equal(http.StatusUnauthorized))
			Expect(status(ctx, gateway.KeyPrefix+"koinon_test_not-a-real-key")).To(Equal(http.StatusUnauthorized))
		})

		It("marks the 401 for a key it does not know as a refusal that the client must not retry", func(ctx SpecContext) {
			code, header := post(ctx, gateway.KeyPrefix+"koinon_test_not-a-real-key")
			Expect(code).To(Equal(http.StatusUnauthorized))
			Expect(gateway.DoNotRetry(header)).To(BeTrue(), "the 401 carries %s: %s", gateway.DoNotRetryHeader, gateway.DoNotRetryValue)
		})

		It("lists the granted tools only, each named target_tool", func(ctx SpecContext) {
			Expect(toolNames(ctx, env.bearer(keyReader))).To(ConsistOf("alpha_read_item"))
			Expect(toolNames(ctx, env.bearer(keyBoth))).To(ConsistOf("alpha_read_item", "alpha_write_item", "beta_read_item"))
			Expect(toolNames(ctx, env.bearer(keyNone))).To(BeEmpty())
		})

		It("sends a call to the target that owns the tool, with the target's credential and never the gateway key", func(ctx SpecContext) {
			s := connect(ctx, env.bearer(keyReader))
			res, err := s.CallTool(ctx, &mcp.CallToolParams{Name: "alpha_read_item"})
			Expect(err).NotTo(HaveOccurred())
			Expect(res.IsError).To(BeFalse())
			// The target echoes the credential it got; the gateway never gives an opened credential to an
			// agent (#1174), so the agent sees it redacted. The header log below proves the target got it.
			Expect(res.Content[0].(*mcp.TextContent).Text).To(Equal("alpha saw [redacted:secret]"))
			Expect(strings.Join(alphaLog.values("Authorization"), ",")).NotTo(ContainSubstring(gateway.KeyPrefix))
			Expect(strings.Join(alphaLog.values("X-Api-Key"), ",")).To(ContainSubstring("koinon_test_not-a-real-token-alpha"))
		})

		It("sends no credential to a target that has none", func(ctx SpecContext) {
			s := connect(ctx, env.bearer(keyBoth))
			res, err := s.CallTool(ctx, &mcp.CallToolParams{Name: "beta_read_item"})
			Expect(err).NotTo(HaveOccurred())
			Expect(res.Content[0].(*mcp.TextContent).Text).To(Equal("beta saw "))
			Expect(betaLog.values("X-Api-Key")).To(BeEmpty())
		})

		It("replaces the agent header that the caller sends with the agent of the key", func(ctx SpecContext) {
			s := connectAs(ctx, bearer{key: env.bearer(keyTools), base: http.DefaultTransport, spoof: "globex/someone-else"})
			res, err := s.CallTool(ctx, &mcp.CallToolParams{Name: "github_create_pull_request"})
			Expect(err).NotTo(HaveOccurred())
			Expect(res.IsError).To(BeFalse())
			// The tool server answers with every agent header value it got: only the gateway's.
			Expect(res.Content[0].(*mcp.TextContent).Text).To(Equal("create_pull_request reached by " + agentTools.String()))
		})

		It("refuses a tool the key has no grant for, and never contacts the target for it", func(ctx SpecContext) {
			before := len(betaLog.values("Mcp-Method"))
			s := connect(ctx, env.bearer(keyReader))
			res, err := s.CallTool(ctx, &mcp.CallToolParams{Name: "beta_read_item"})
			Expect(err != nil || res.IsError).To(BeTrue(), "a call without a grant must fail")
			res, err = s.CallTool(ctx, &mcp.CallToolParams{Name: "alpha_write_item"})
			Expect(err != nil || res.IsError).To(BeTrue(), "a tool outside the grant must fail")
			Expect(betaLog.values("Mcp-Method")).To(HaveLen(before))
		})

		It("serves a revoked key's refusal on the request after the Apply that revokes it", func(ctx SpecContext) {
			Expect(status(ctx, env.bearer(keyOld))).To(Equal(http.StatusOK))
			Expect(state.RevokeKey(keyOld.ID)).To(BeTrue())
			_, err := gw.Driver.Apply(ctx, state)
			Expect(err).NotTo(HaveOccurred())
			Expect(status(ctx, env.bearer(keyOld))).To(Equal(http.StatusUnauthorized))
		})
	})
}
