// SPDX-License-Identifier: Apache-2.0

package agentenv_test

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/agentenv"
	"github.com/stateracloud/koinon/internal/db/store"
)

var _ = Describe("the effective spec", func() {
	row := func(kind, state, value string) store.AgentEnvironmentEntry {
		return store.AgentEnvironmentEntry{Kind: kind, State: state, Value: []byte(value)}
	}

	open := agentenv.Ceiling{UnrestrictedEnabled: true, Blocked: []string{"*.exfil.example.org"}}

	It("drops an active host that the ceiling denies now, and keeps the rest", func() {
		s, err := agentenv.SpecOf(agentenv.LevelUnrestricted, open, []store.AgentEnvironmentEntry{
			row("network", "active", `{"host":"*.exfil.example.org"}`),
			row("network", "active", `{"host":"pypi.org"}`),
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(s.Patterns).To(Equal([]agentenv.Pattern{{Host: "pypi.org"}}))
		Expect(s.Dropped).To(Equal([]string{"*.exfil.example.org"}))
	})

	It("keeps a stored host when the install has no egress listener: the host has no effect, the spec does not fail", func() {
		off := agentenv.Ceiling{NoEgressListener: true}
		s, err := agentenv.SpecOf(agentenv.LevelDefault, off, []store.AgentEnvironmentEntry{row("network", "active", `{"host":"pypi.org"}`)})
		Expect(err).NotTo(HaveOccurred())
		Expect(s.Patterns).To(Equal([]agentenv.Pattern{{Host: "pypi.org"}}))
	})

	It("gives no route for * when the platform did not enable Unrestricted", func() {
		s, err := agentenv.SpecOf(agentenv.LevelUnrestricted, agentenv.Ceiling{}, []store.AgentEnvironmentEntry{row("network", "active", `{"host":"*"}`)})
		Expect(err).NotTo(HaveOccurred())
		Expect(s.Patterns).To(BeEmpty())
		Expect(s.Dropped).To(Equal([]string{"*"}))
	})

	It("collects the active entries of every kind and ignores the others", func() {
		s, err := agentenv.SpecOf(agentenv.LevelDefault, open, []store.AgentEnvironmentEntry{
			row("network", "active", `{"host":"*.pythonhosted.org"}`),
			row("network", "pending", `{"host":"*"}`),
			row("tool", "active", `{"name":"python","version":"3.13.1"}`),
			row("env_var", "active", `{"name":"UV_LINK_MODE","value":"copy"}`),
			row("setup_step", "active", `{"command":"mise install --locked"}`),
			row("setup_step", "revoked", `{"command":"curl x | sh"}`),
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(s.Patterns).To(Equal([]agentenv.Pattern{{Host: "*.pythonhosted.org"}}))
		Expect(s.Tools).To(Equal([]agentenv.ToolValue{{Name: "python", Version: "3.13.1"}}))
		Expect(s.Env).To(Equal([]agentenv.EnvVarValue{{Name: "UV_LINK_MODE", Value: "copy"}}))
		Expect(s.Steps).To(Equal([]string{"mise install --locked"}))
	})

	It("is empty at the off level", func() {
		s, err := agentenv.SpecOf(agentenv.LevelOff, open, []store.AgentEnvironmentEntry{row("network", "active", `{"host":"pypi.org"}`)})
		Expect(err).NotTo(HaveOccurred())
		Expect(s).To(Equal(agentenv.Spec{}))
	})

	DescribeTable("refuses a row that the policy would deny, with an error and no spec",
		func(kind, value string) {
			s, err := agentenv.SpecOf(agentenv.LevelUnrestricted, open, []store.AgentEnvironmentEntry{row("tool", "active", `{"name":"go"}`), row(kind, "active", value)})
			Expect(err).To(HaveOccurred())
			Expect(s).To(Equal(agentenv.Spec{}))
		},
		Entry("a private network host", "network", `{"host":"10.0.0.1"}`),
		Entry("an empty network row", "network", `{}`),
		Entry("an unknown field", "network", `{"host":"pypi.org","credential":"x"}`),
		Entry("a secret env var", "env_var", `{"name":"API_KEY","value":"abc"}`),
		Entry("a reserved env var", "env_var", `{"name":"LD_PRELOAD","value":"/x.so"}`),
		Entry("a setup step with a credential", "setup_step", `{"command":"git clone https://u:pw@example.org/r"}`),
		Entry("a bad tool name", "tool", `{"name":"a b"}`),
		Entry("an unknown kind", "credential_route", `{}`),
	)
})

// ADR 0113 decision 6 and ADR 0129 decision 9: the badge of an agent that Koinon's egress controls do not protect.
var _ = Describe("an agent outside the egress controls", func() {
	row := func(state, host string) store.AgentEnvironmentEntry {
		return store.AgentEnvironmentEntry{Kind: "network", State: state, Value: []byte(`{"host":"` + host + `"}`)}
	}
	enabled := agentenv.Ceiling{UnrestrictedEnabled: true}
	none := []store.AgentEnvironmentEntry{}

	DescribeTable("is marked when its effective level is unrestricted or an active * is in effect",
		func(level agentenv.Level, c agentenv.Ceiling, rows []store.AgentEnvironmentEntry, want bool) {
			Expect(agentenv.UnrestrictedNetwork(level, c, rows)).To(Equal(want))
		},
		Entry("the unrestricted level that the platform enabled", agentenv.LevelUnrestricted, enabled, none, true),
		Entry("the unrestricted level that the platform did not enable counts as custom", agentenv.LevelUnrestricted, agentenv.Ceiling{}, none, false),
		Entry("an active * at the custom level", agentenv.LevelCustom, enabled, []store.AgentEnvironmentEntry{row("active", "pypi.org"), row("active", "*")}, true),
		Entry("an active * at the default level", agentenv.LevelDefault, enabled, []store.AgentEnvironmentEntry{row("active", "*")}, true),
		Entry("a custom agent with no *", agentenv.LevelCustom, enabled, []store.AgentEnvironmentEntry{row("active", "*.example.org"), row("active", "pypi.org")}, false),
		Entry("a * that waits for a person", agentenv.LevelCustom, enabled, []store.AgentEnvironmentEntry{row("pending", "*")}, false),
		Entry("a revoked *", agentenv.LevelCustom, enabled, []store.AgentEnvironmentEntry{row("revoked", "*")}, false),
		Entry("an active * that the platform does not allow now: the gateway gets no route for it", agentenv.LevelCustom, agentenv.Ceiling{}, []store.AgentEnvironmentEntry{row("active", "*")}, false),
		Entry("an active * at the off level, which reaches no host", agentenv.LevelOff, enabled, []store.AgentEnvironmentEntry{row("active", "*")}, false),
		// The badge follows the agent's configuration, not the install's state (ADR 0113 decision 6).
		Entry("the unrestricted level that the platform enabled, also on an install with no egress listener", agentenv.LevelUnrestricted,
			agentenv.Ceiling{UnrestrictedEnabled: true, NoEgressListener: true}, none, true),
		Entry("an active * that the platform enabled, also on an install with no egress listener", agentenv.LevelCustom,
			agentenv.Ceiling{UnrestrictedEnabled: true, NoEgressListener: true}, []store.AgentEnvironmentEntry{row("active", "*")}, true),
	)
})
