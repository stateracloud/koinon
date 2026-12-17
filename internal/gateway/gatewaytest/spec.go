// SPDX-License-Identifier: Apache-2.0

// Package gatewaytest is the gateway behaviour suite: Ginkgo specs a gateway must pass (plan item G1,
// ADR 0097 decision 4). A gateway's test package supplies an [Env] that starts its gateway, and calls
// [RegisterModel] or [RegisterMCP].
package gatewaytest

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	. "github.com/onsi/ginkgo/v2" //nolint:staticcheck // the Ginkgo DSL is dot-imported, as in every spec file
	. "github.com/onsi/gomega"    //nolint:staticcheck // see above

	"github.com/stateracloud/koinon/internal/gateway"
)

// Env is one driver under test.
type Env struct {
	// Name prefixes the spec names, for example "koinon-gateway".
	Name string
	// Host is how the gateway reaches servers on the test host, a hostname or an IP address.
	Host string
	// KeyFile returns the path to put in Provider.APIKeyFile or MCPTarget.CredentialFile for a
	// file Start was given under name.
	KeyFile func(name string) string
	// Start brings up an empty gateway that can reach the given test-host ports, and writes files
	// (name to content) where KeyFile(name) points. guard is the MCP leak guard, which the gateway runs
	// in its process (guard.Local). The zero Guard is none, when every call to an org's server is refused. The
	// specs then call Apply on the returned driver. It skips the spec when the environment is
	// missing.
	Start func(ctx context.Context, hostPorts []int, files map[string]string, guard Guard) (*Gateway, error)
	// HeaderAllowlist is true when the gateway drops every client header outside
	// gateway.ForwardedHeaders (the model path); the MCP path passes the other headers on. Both paths
	// refuse a request that carries a gateway key in any header but Authorization.
	HeaderAllowlist bool
	// Bearer returns what an agent that holds key k sends in Authorization on the MCP path. Nil sends the key.
	// koinon-gateway's agents send an actor token that names their run (ADR 0073 amendment 2026-12-14): a gateway
	// key names no run, so Koinon's own tool servers get no passport for it.
	Bearer func(k gateway.IssuedKey) string
}

// bearer is what an agent with key k sends on the MCP path (Env.Bearer).
func (e Env) bearer(k gateway.IssuedKey) string {
	if e.Bearer != nil {
		return e.Bearer(k)
	}
	return k.Material
}

// Gateway is a started gateway under test.
type Gateway struct {
	Driver gateway.ModelGateway
	// URL is the base URL of the LLM and MCP listener as the test reaches it.
	URL string
	// Logs returns the gateway's recent log, for failure reports. Optional.
	Logs func(ctx context.Context) string
	// Usage returns the usage records the gateway kept of the requests of one key (Key.ID), oldest
	// first: the gateway.UsageRecord the spend ledger reads (ADR 0097 decision 3), with disjoint
	// token buckets. It reads the records the gateway pushes to the ledger, so the gateway is judged on
	// the record and never on a log field.
	Usage func(ctx context.Context, keyID string) ([]gateway.UsageRecord, error)
	// Stop tears the gateway down. Optional.
	Stop func(ctx context.Context) error
}

var agentG = gateway.AgentRef{Org: "globex", Name: "analyst"}

func mcpServersSpec(env Env) {
	Describe(env.Name+": org MCP servers (MC1)", Ordered, func() {
		var (
			llmURL     string
			logs       func(context.Context) string
			acmeLog    = &headerLog{}
			bearerLog  = &headerLog{}
			openLog    = &headerLog{}
			globexLog  = &headerLog{}
			keyAcme    gateway.IssuedKey // acme agent allowed acme-wiki and acme-bearer
			keyAcme2   gateway.IssuedKey // acme agent with no MCP grants
			keyGlobex  gateway.IssuedKey // globex agent allowed globex-wiki
			keyCross   gateway.IssuedKey // acme agent wrongly granted a globex target and a dead one
			agentAcme  = gateway.AgentRef{Org: "acme", Name: "wiki-reader"}
			agentAcme2 = gateway.AgentRef{Org: "acme", Name: "no-mcp"}
			agentGlob  = gateway.AgentRef{Org: "globex", Name: "wiki-reader"}
			agentCross = gateway.AgentRef{Org: "acme", Name: "cross"}
		)

		session := func(ctx context.Context, key string) *mcp.ClientSession {
			client := mcp.NewClient(&mcp.Implementation{Name: "koinon-test", Version: "0.0.1"}, nil)
			s, err := client.Connect(ctx, &mcp.StreamableClientTransport{
				Endpoint:             llmURL + "/mcp",
				HTTPClient:           &http.Client{Transport: bearer{key: key, base: http.DefaultTransport}},
				DisableStandaloneSSE: true,
				MaxRetries:           -1,
			}, nil)
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(func() { _ = s.Close() })
			return s
		}
		names := func(ctx context.Context, key string) []string {
			res, err := session(ctx, key).ListTools(ctx, nil)
			Expect(err).NotTo(HaveOccurred())
			var out []string
			for _, t := range res.Tools {
				out = append(out, t.Name)
			}
			return out
		}
		// echoed checks what the agent got of a server that echoes the credential it saw: the echo as the
		// server sent it, or, on a gateway that scrubs credentials, the echo with the whole credential
		// value replaced by the scrub placeholder, and nothing else changed.
		echoed := func(text, prefix, credential string) {
			GinkgoHelper()
			Expect(text).To(Equal(prefix+"[redacted:secret]"),
				"the gateway gave the agent the credential it opened, or changed more than the value")
		}

		BeforeAll(func(ctx SpecContext) {
			acme := fakeRemote("acme-wiki", acmeLog, "X-Api-Key")
			bearerSrv := fakeRemote("acme-bearer", bearerLog, "Authorization")
			globex := fakeRemote("globex-wiki", globexLog, "X-Api-Key")
			open := fakeRemote("acme-open", openLog, "Authorization")
			DeferCleanup(func() { open.CloseClientConnections(); go open.Close() })
			tools := fakeTools()
			DeferCleanup(func() { acme.CloseClientConnections(); acme.Close() })
			DeferCleanup(func() { bearerSrv.CloseClientConnections(); bearerSrv.Close() })
			DeferCleanup(func() { globex.CloseClientConnections(); globex.Close() })
			DeferCleanup(func() { tools.CloseClientConnections(); tools.Close() })
			// A server that is down: a port nothing listens on.
			dead := newServer(http.NotFoundHandler())
			deadPort := port(dead)
			dead.Close()

			host := func(p int) string { return "http://" + env.Host + ":" + itoa(p) + "/mcp" }
			var err error
			for ref, dst := range map[gateway.AgentRef]*gateway.IssuedKey{agentAcme: &keyAcme, agentAcme2: &keyAcme2, agentGlob: &keyGlobex, agentCross: &keyCross} {
				*dst, err = gateway.NewKey(ref)
				Expect(err).NotTo(HaveOccurred())
			}
			state := gateway.State{MCP: []gateway.MCPTarget{
				{Name: "github", URL: host(port(tools))},
				{Name: "acme-wiki", Org: "acme", URL: host(port(acme)), CredentialHeader: "X-Api-Key", CredentialFile: env.KeyFile("acme-wiki-key")}, //nolint:gosec // dummy
				{Name: "acme-bearer", Org: "acme", URL: host(port(bearerSrv)), CredentialHeader: "Authorization", CredentialPrefix: "Bearer ", CredentialFile: env.KeyFile("acme-bearer-key")},
				{Name: "globex-wiki", Org: "globex", URL: host(port(globex)), CredentialHeader: "X-Api-Key", CredentialFile: env.KeyFile("globex-wiki-key")}, //nolint:gosec // dummy
				{Name: "acme-dead", Org: "acme", URL: host(deadPort)},
				{Name: "acme-open", Org: "acme", URL: host(port(open))},
			}}
			for _, k := range []gateway.IssuedKey{keyAcme, keyAcme2, keyGlobex, keyCross} {
				state.AddKey(k.Key)
			}
			state.GrantTools(agentAcme,
				gateway.ToolGrant{Target: "acme-wiki", Tools: []string{"read_item", "write_item"}},
				gateway.ToolGrant{Target: "acme-bearer", Tools: []string{"read_item"}},
				gateway.ToolGrant{Target: "acme-dead", Tools: []string{"read_item"}},
				gateway.ToolGrant{Target: "acme-open", Tools: []string{"read_item"}},
			)
			state.GrantTools(agentGlob, gateway.ToolGrant{Target: "globex-wiki", Tools: []string{"read_item"}})
			// A grant that names another org's target must not work: the condition hides it.
			state.GrantTools(agentCross, gateway.ToolGrant{Target: "globex-wiki", Tools: []string{"read_item", "write_item"}})

			// A trailing newline is part of the file as kubelet writes it only if the Secret has one.
			guard := startGuard()
			gw, err := env.Start(ctx, []int{port(acme), port(bearerSrv), port(globex), port(tools), port(open)}, map[string]string{
				"acme-wiki-key": "not-a-real-token-acme", "acme-bearer-key": "not-a-real-token-bearer", "globex-wiki-key": "not-a-real-token-globex",
			}, guard.Ref())
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(gw.Stop)
			logs, llmURL = gw.Logs, gw.URL
			_, err = gw.Driver.Apply(ctx, state)
			Expect(err).NotTo(HaveOccurred())
		}, NodeTimeout(5*time.Minute))

		AfterEach(func(ctx SpecContext) {
			if CurrentSpecReport().Failed() && logs != nil {
				AddReportEntry("gateway logs", logs(ctx))
			}
		})

		It("lists an agent only the granted tools of its own org's servers", func(ctx SpecContext) {
			got := names(ctx, keyAcme.Material)
			AddReportEntry("acme tool names", got)
			Expect(got).To(ConsistOf("acme-wiki_read_item", "acme-wiki_write_item", "acme-bearer_read_item", "acme-open_read_item"))
			// One visible target is still prefixed? (the platform's github target is hidden by the grants, not the condition)
			Expect(names(ctx, keyGlobex.Material)).To(ConsistOf("globex-wiki_read_item"))
			Expect(names(ctx, keyAcme2.Material)).To(BeEmpty())
		})

		It("never shows or serves another org's server, even to an agent granted it", func(ctx SpecContext) {
			Expect(names(ctx, keyCross.Material)).To(BeEmpty())
			before := len(globexLog.values("X-Api-Key"))
			callsBefore := len(globexLog.values("Mcp-Method"))
			for _, tool := range []string{"globex-wiki_read_item", "read_item", "globex-wiki_write_item"} {
				res, err := session(ctx, keyCross.Material).CallTool(ctx, &mcp.CallToolParams{Name: tool})
				if err == nil {
					Expect(res.IsError).To(BeTrue(), tool)
				}
			}
			// The globex server was not even contacted for the other org's key (a per-target
			// condition, ADR 0058).
			Expect(globexLog.values("X-Api-Key")).To(HaveLen(before))
			Expect(globexLog.values("Mcp-Method")).NotTo(ContainElement("tools/call"), "no call reached the server; saw %d requests", len(globexLog.values("Mcp-Method"))-callsBefore)
		})

		It("injects the credential header at the gateway and does not let the agent set it", func(ctx SpecContext) {
			client := mcp.NewClient(&mcp.Implementation{Name: "koinon-test", Version: "0.0.1"}, nil)
			s, err := client.Connect(ctx, &mcp.StreamableClientTransport{
				Endpoint:             llmURL + "/mcp",
				HTTPClient:           &http.Client{Transport: headerSetter{key: keyAcme.Material, name: "X-Api-Key", value: "agent-chose-this", base: http.DefaultTransport}},
				DisableStandaloneSSE: true, MaxRetries: -1,
			}, nil)
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(func() { _ = s.Close() })
			res, err := s.CallTool(ctx, &mcp.CallToolParams{Name: "acme-wiki_read_item"})
			Expect(err).NotTo(HaveOccurred())
			text := res.Content[0].(*mcp.TextContent).Text
			acmeLog.mu.Lock()
			for _, h := range acmeLog.seen {
				AddReportEntry("upstream", fmt.Sprint(h.Values("X-Api-Key"), h.Values("Authorization")))
			}
			acmeLog.mu.Unlock()
			// The server got the gateway's credential, never the agent's.
			Expect(acmeLog.values("X-Api-Key")).To(ContainElement("not-a-real-token-acme"))
			Expect(acmeLog.values("X-Api-Key")).NotTo(ContainElement("agent-chose-this"))
			echoed(text, "acme-wiki saw ", "not-a-real-token-acme")

			res, err = session(ctx, keyAcme.Material).CallTool(ctx, &mcp.CallToolParams{Name: "acme-bearer_read_item"})
			Expect(err).NotTo(HaveOccurred())
			Expect(bearerLog.values("Authorization")).To(ContainElement("Bearer not-a-real-token-bearer"))
			echoed(res.Content[0].(*mcp.TextContent).Text, "acme-bearer saw ", "Bearer not-a-real-token-bearer")

			// The one tool the grant did not name is refused.
			res, err = session(ctx, keyAcme.Material).CallTool(ctx, &mcp.CallToolParams{Name: "acme-bearer_write_item"})
			if err == nil {
				Expect(res.IsError).To(BeTrue())
			}
		})

		It("does not forward the agent's gateway key to a server without a credential", func(ctx SpecContext) {
			res, err := session(ctx, keyAcme.Material).CallTool(ctx, &mcp.CallToolParams{Name: "acme-open_read_item"})
			Expect(err).NotTo(HaveOccurred())
			Expect(res.Content[0].(*mcp.TextContent).Text).To(Equal("acme-open saw "))
			Expect(strings.Join(openLog.values("Authorization"), ",")).NotTo(ContainSubstring(gateway.KeyPrefix))
		})

		It("refuses an MCP request with the agent's key in any header but Authorization, and passes a server only the headers MCP needs (old issue 262)", func(ctx SpecContext) {
			connect := func(name, value string) (*mcp.ClientSession, error) {
				client := mcp.NewClient(&mcp.Implementation{Name: "koinon-test", Version: "0.0.1"}, nil)
				return client.Connect(ctx, &mcp.StreamableClientTransport{
					Endpoint:             llmURL + "/mcp",
					HTTPClient:           &http.Client{Transport: headerSetter{key: keyAcme.Material, name: name, value: value, base: http.DefaultTransport}},
					DisableStandaloneSSE: true, MaxRetries: -1,
				}, nil)
			}
			// A key in a header of the agent's choosing, or in one the allowlist keeps, is refused.
			for _, h := range [][2]string{
				{"X-Canary", "prefix-" + keyAcme.Material + "-suffix"},
				{"User-Agent", "harness/1.0 (" + keyAcme.Material + ")"},
			} {
				s, err := connect(h[0], h[1])
				if err == nil {
					_ = s.Close()
				}
				Expect(err).To(HaveOccurred(), "the key in "+h[0]+" is refused")
			}

			s, err := connect("X-Canary", "hello")
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(func() { _ = s.Close() })
			for _, tool := range []string{"acme-open_read_item", "acme-wiki_read_item"} {
				_, err = s.CallTool(ctx, &mcp.CallToolParams{Name: tool})
				Expect(err).NotTo(HaveOccurred())
			}
			for name, l := range map[string]*headerLog{"acme-open": openLog, "acme-wiki": acmeLog} {
				if env.HeaderAllowlist {
					Expect(l.values("X-Canary")).To(BeEmpty(), name+": a header the agent invented reached the server")
				}
				for _, h := range []string{"Authorization", "X-Canary", "Cookie", "User-Agent"} {
					Expect(strings.Join(l.values(h), ",")).NotTo(ContainSubstring(gateway.KeyPrefix), name+": "+h)
				}
			}
		})

		It("drops a credential header the agent sent to a server that has none", func(ctx SpecContext) {
			client := mcp.NewClient(&mcp.Implementation{Name: "koinon-test", Version: "0.0.1"}, nil)
			s, err := client.Connect(ctx, &mcp.StreamableClientTransport{
				Endpoint:             llmURL + "/mcp",
				HTTPClient:           &http.Client{Transport: headerSetter{key: keyAcme.Material, name: "X-Api-Key", value: "agent-chose-this", base: http.DefaultTransport}},
				DisableStandaloneSSE: true, MaxRetries: -1,
			}, nil)
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(func() { _ = s.Close() })
			res, err := s.CallTool(ctx, &mcp.CallToolParams{Name: "acme-open_read_item"})
			Expect(err).NotTo(HaveOccurred())
			Expect(res.Content[0].(*mcp.TextContent).Text).To(Equal("acme-open saw "))
			Expect(openLog.values("X-Api-Key")).NotTo(ContainElement("agent-chose-this"))
		})

		It("does not expose the credential to the agent in what it receives", func(ctx SpecContext) {
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, llmURL+"/mcp", strings.NewReader(
				`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"t","version":"0"}}}`))
			Expect(err).NotTo(HaveOccurred())
			req.Header.Set("Authorization", "Bearer "+keyAcme.Material)
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Accept", "application/json, text/event-stream")
			resp, err := http.DefaultClient.Do(req)
			Expect(err).NotTo(HaveOccurred())
			defer func() { _ = resp.Body.Close() }()
			b, _ := io.ReadAll(resp.Body)
			all := resp.Header.Get("Mcp-Session-Id") + string(b)
			for k, v := range resp.Header {
				all += k + strings.Join(v, ",")
			}
			Expect(all).NotTo(ContainSubstring("not-a-real-token"))
		})

		It("keeps serving the other servers while one is down", func(ctx SpecContext) {
			got := names(ctx, keyAcme.Material)
			Expect(got).To(ContainElement("acme-wiki_read_item"))
			Expect(got).NotTo(ContainElement(HavePrefix("acme-dead")))
		})
	})
}

func loneTargetSpec(env Env) {
	Describe(env.Name+": one org MCP server and no credential", Ordered, func() {
		var (
			llmURL         string
			log            = &headerLog{}
			keyAcme, keyGl gateway.IssuedKey
		)
		BeforeAll(func(ctx SpecContext) {
			srv := fakeRemote("acme-only", log, "Authorization")
			DeferCleanup(func() { srv.CloseClientConnections(); go srv.Close() })
			var err error
			keyAcme, err = gateway.NewKey(gateway.AgentRef{Org: "acme", Name: "reader"})
			Expect(err).NotTo(HaveOccurred())
			keyGl, err = gateway.NewKey(gateway.AgentRef{Org: "globex", Name: "reader"})
			Expect(err).NotTo(HaveOccurred())
			state := gateway.State{MCP: []gateway.MCPTarget{{Name: "acme-only", Org: "acme", URL: "http://" + env.Host + ":" + itoa(port(srv)) + "/mcp"}}}
			state.AddKey(keyAcme.Key)
			state.AddKey(keyGl.Key)
			state.GrantTools(keyAcme.Agent, gateway.ToolGrant{Target: "acme-only", Tools: []string{"read_item"}})
			state.GrantTools(keyGl.Agent, gateway.ToolGrant{Target: "acme-only", Tools: []string{"read_item"}})
			guard := startGuard()
			gw, err := env.Start(ctx, []int{port(srv)}, nil, guard.Ref())
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(gw.Stop)
			llmURL = gw.URL
			_, err = gw.Driver.Apply(ctx, state)
			Expect(err).NotTo(HaveOccurred())
		}, NodeTimeout(5*time.Minute))

		connect := func(ctx context.Context, key string) *mcp.ClientSession {
			client := mcp.NewClient(&mcp.Implementation{Name: "t", Version: "0"}, nil)
			s, err := client.Connect(ctx, &mcp.StreamableClientTransport{
				Endpoint: llmURL + "/mcp", HTTPClient: &http.Client{Transport: bearer{key: key, base: http.DefaultTransport}},
				DisableStandaloneSSE: true, MaxRetries: -1,
			}, nil)
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(func() { _ = s.Close() })
			return s
		}

		It("prefixes the tool whatever number of targets a key sees, and does not forward the gateway key", func(ctx SpecContext) {
			s := connect(ctx, keyAcme.Material)
			res, err := s.ListTools(ctx, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(res.Tools).To(HaveLen(1))
			Expect(res.Tools[0].Name).To(Equal("acme-only_read_item"))
			call, err := s.CallTool(ctx, &mcp.CallToolParams{Name: "acme-only_read_item"})
			Expect(err).NotTo(HaveOccurred())
			Expect(call.Content[0].(*mcp.TextContent).Text).To(Equal("acme-only saw "))
			Expect(strings.Join(log.values("Authorization"), ",")).NotTo(ContainSubstring(gateway.KeyPrefix))
		})

		It("shows the lone org target to no other org", func(ctx SpecContext) {
			before := len(log.values("Mcp-Method"))
			s := connect(ctx, keyGl.Material)
			res, err := s.ListTools(ctx, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(res.Tools).To(BeEmpty())
			Expect(log.values("Mcp-Method")).To(HaveLen(before), "the server was not contacted for the other org's key")
			_, err = s.CallTool(ctx, &mcp.CallToolParams{Name: "acme-only_read_item"})
			if err == nil {
				Expect(log.values("Mcp-Method")).NotTo(ContainElement("tools/call"))
			}
		})
	})
}

// usage returns the usage records of keyID, from the driver's Usage.
func (g *Gateway) usage(ctx context.Context, keyID string) ([]gateway.UsageRecord, error) {
	if g.Usage == nil {
		return nil, fmt.Errorf("the driver exposes no Usage")
	}
	return g.Usage(ctx, keyID)
}
