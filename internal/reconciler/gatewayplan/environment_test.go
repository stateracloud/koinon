// SPDX-License-Identifier: Apache-2.0

package gatewayplan_test

import (
	"io"
	"log/slog"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/gateway"
	"github.com/stateracloud/koinon/internal/reconciler/gatewayplan"
)

// The environment_request tool is a built-in platform target, offered to every active agent (ADR 0129).
var _ = Describe("the environment_request tool", func() {
	plan := func(on bool, agents ...gatewayplan.Agent) gateway.State {
		p := gatewayplan.New(gatewayplan.Config{KeyDir: keyDir, EnvironmentTool: on, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
		return settle(p.Begin(gatewayplan.Input{Now: t0, Orgs: []gatewayplan.Org{acme}, Agents: agents}), nil, nil, &fakeLookups{}).State
	}
	inactive := func() gatewayplan.Agent {
		a := agent(acme, 2, "a2")
		a.Active = false
		return a
	}

	It("adds the target and grants its one tool to each active agent", func() {
		s := plan(true, agent(acme, 1, "a1"), inactive())
		Expect(s.MCP).To(ContainElement(gateway.MCPTarget{Name: gateway.EnvironmentTarget, Builtin: gateway.BuiltinEnvironment}))
		Expect(s.Tools[gateway.AgentRef{Org: "acme", Name: "a1"}]).To(ContainElement(
			gateway.ToolGrant{Target: gateway.EnvironmentTarget, Tools: []string{"request"}}))
		Expect(s.Tools).NotTo(HaveKey(gateway.AgentRef{Org: "acme", Name: "a2"}))
	})

	It("adds nothing when the gateway cannot serve it", func() {
		s := plan(false, agent(acme, 1, "a1"))
		for _, t := range s.MCP {
			Expect(t.Builtin).To(BeEmpty())
		}
	})
})
