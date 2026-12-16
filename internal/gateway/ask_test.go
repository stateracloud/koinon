// SPDX-License-Identifier: Apache-2.0

package gateway_test

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/gateway"
)

// ADR 0073 decision 8 (issue #1747, point 2): Koinon's own tool servers always get a passport; an org's server
// only when an org admin turned its setting on; a built-in target, which runs in the gateway, never.
var _ = DescribeTable("the passport rule of an MCP target",
	func(t gateway.MCPTarget, want bool) { Expect(t.WantsPassport()).To(Equal(want)) },
	Entry("a platform target with an upstream (the GitHub or Koinon tools)", gateway.MCPTarget{Name: "koinon-tools", URL: "http://tools/mcp"}, true),
	Entry("the ask proxy of an org's server", gateway.MCPTarget{Name: "acme-wiki-ask", URL: "http://koinon-api:8080/mcp-ask/wiki", Org: "acme", Ask: true}, true),
	Entry("an org's server with the setting off", gateway.MCPTarget{Name: "acme-wiki", URL: "https://wiki.example.com/mcp", Org: "acme"}, false),
	Entry("an org's server with the setting on", gateway.MCPTarget{Name: "acme-wiki", URL: "https://wiki.example.com/mcp", Org: "acme", Passport: true}, true),
	Entry("a built-in target", gateway.MCPTarget{Name: gateway.EnvironmentTarget, Builtin: gateway.BuiltinEnvironment}, false),
)

// ADR 0073 amendment 2026-12-14, D1.3: no server credential takes the place of the passport.
var _ = DescribeTable("the passport header and a server credential",
	func(header string) {
		t := gateway.MCPTarget{Name: "acme-wiki", URL: "https://wiki.example.com/mcp", Org: "acme", CredentialHeader: header, CredentialFile: "/etc/koinon/mcp/wiki"}
		s := gateway.State{MCPState: gateway.MCPState{MCP: []gateway.MCPTarget{t}}}
		Expect(s.Validate()).To(MatchError(ContainSubstring("passport")))
	},
	Entry("the exact name", gateway.PassportHeader),
	Entry("another case", "koinon-passport"),
)

// Issue #1315: an ask target is Koinon's mcpask proxy for the ask-tier tools of one org's server. It
// gets the agent header; an org's own server never does (ADR 0097 decision 5).
var _ = Describe("an ask MCP target", func() {
	ok := func() gateway.MCPTarget {
		return gateway.MCPTarget{Name: "acme-wiki-ask", URL: "http://koinon-api:8080/mcp-ask/wiki", Org: "acme", Ask: true}
	}
	state := func(t gateway.MCPTarget) gateway.State {
		return gateway.State{MCPState: gateway.MCPState{MCP: []gateway.MCPTarget{t}}}
	}

	It("is valid with an org and a URL", func() {
		Expect(state(ok()).Validate()).To(Succeed())
	})

	DescribeTable("refuses",
		func(mut func(*gateway.MCPTarget), want string) {
			t := ok()
			mut(&t)
			Expect(state(t).Validate()).To(MatchError(ContainSubstring(want)))
		},
		Entry("no org", func(t *gateway.MCPTarget) { t.Org = "" }, "belongs to an org"),
		Entry("no URL", func(t *gateway.MCPTarget) { t.URL = "" }, "URL"),
		Entry("a credential", func(t *gateway.MCPTarget) {
			t.CredentialHeader, t.CredentialFile = "X-Api-Key", "/etc/koinon/mcp/wiki"
		}, "no credential"),
		Entry("a CA file", func(t *gateway.MCPTarget) { t.URL, t.CAFile = "https://koinon-api/mcp-ask/wiki", "/etc/koinon/mcp/ca" }, "no credential"),
		Entry("a built-in kind", func(t *gateway.MCPTarget) { t.URL, t.Builtin = "", gateway.BuiltinA2A }, "built-in"),
	)

	It("trusts the agent header for platform and ask targets only", func() {
		Expect(gateway.MCPTarget{Name: "koinon-tools", URL: "http://tools/mcp"}.TrustsAgentHeader()).To(BeTrue())
		Expect(ok().TrustsAgentHeader()).To(BeTrue())
		Expect(gateway.MCPTarget{Name: "acme-wiki", URL: "https://wiki.example.com/mcp", Org: "acme"}.TrustsAgentHeader()).To(BeFalse())
	})
})
