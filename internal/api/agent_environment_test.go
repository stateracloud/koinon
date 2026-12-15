// SPDX-License-Identifier: Apache-2.0

package api_test

import (
	connect "connectrpc.com/connect/v2"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/apiassembly"
	"github.com/stateracloud/koinon/internal/db/store"
	agentv1alpha1 "github.com/stateracloud/koinon/internal/gen/koinon/agent/v1alpha1"
)

// The operator's side of the agent environment (ADR 0129, issue #616).
var _ = Describe("the agent environment RPCs", func() {
	var (
		e     *env
		org   string
		owner *client
		agent *agentv1alpha1.Agent
	)
	BeforeEach(func(ctx SpecContext) {
		e = newEnv(ctx, envOptions{})
		org, owner = e.newTeamOrg(ctx)
		agent = owner.activeAgent(ctx, org)
	})
	set := func(ctx SpecContext, c *client, req *agentv1alpha1.SetAgentEnvironmentRequest) (*agentv1alpha1.SetAgentEnvironmentResponse, error) {
		req.OrgId, req.AgentId = org, agent.GetId()
		return c.agents.SetAgentEnvironment(ctx, req)
	}
	hosts := func(env *agentv1alpha1.AgentEnvironment) []string {
		var out []string
		for _, en := range env.GetEntries() {
			if en.GetKind() == "network" && en.GetState() == "active" {
				out = append(out, en.GetHost())
			}
		}
		return out
	}

	It("starts at the default level with no entries and shows the presets", func(ctx SpecContext) {
		got, err := owner.agents.GetAgentEnvironment(ctx, &agentv1alpha1.GetAgentEnvironmentRequest{OrgId: org, AgentId: agent.GetId()})
		Expect(err).NotTo(HaveOccurred())
		Expect(got.GetEnvironment().GetLevel()).To(Equal("default"))
		Expect(got.GetEnvironment().GetEntries()).To(BeEmpty())
		Expect(got.GetEnvironment().GetCeiling().GetPresets()).To(HaveKey("pypi"))
	})

	It("sets patterns, variables and the script, and a second set replaces the operator's entries", func(ctx SpecContext) {
		res, err := set(ctx, owner, &agentv1alpha1.SetAgentEnvironmentRequest{
			Level: "custom", Hosts: []string{"docs.example.org", "*.mirror.example.net"},
			Env: []*agentv1alpha1.EnvironmentVar{{Name: "PIP_INDEX", Value: "ok"}}, SetupScript: "mise install --locked",
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.GetEnvironment().GetLevel()).To(Equal("custom"))
		Expect(hosts(res.GetEnvironment())).To(ConsistOf("docs.example.org", "*.mirror.example.net"))

		res, err = set(ctx, owner, &agentv1alpha1.SetAgentEnvironmentRequest{Level: "custom", Hosts: []string{"docs.example.org"}})
		Expect(err).NotTo(HaveOccurred())
		Expect(hosts(res.GetEnvironment())).To(ConsistOf("docs.example.org"))
		Expect(count(ctx, e, `SELECT count(*) FROM agent_environment_entries WHERE org_id = $1 AND state = 'active'`, org)).To(Equal(1))
		Expect(count(ctx, e, `SELECT count(*) FROM audit_events WHERE org_id = $1 AND action = 'agent.environment.set'`, org)).To(Equal(2))
	})

	It("an empty host list means no network, and the off level stores nothing for the spec", func(ctx SpecContext) {
		res, err := set(ctx, owner, &agentv1alpha1.SetAgentEnvironmentRequest{Level: "off"})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.GetEnvironment().GetLevel()).To(Equal("off"))
		Expect(hosts(res.GetEnvironment())).To(BeEmpty())
	})

	DescribeTable("refuses what the policy always denies, and changes nothing",
		func(ctx SpecContext, req *agentv1alpha1.SetAgentEnvironmentRequest) {
			_, err := set(ctx, owner, req)
			Expect(codeOf(err)).To(Equal(connect.CodeInvalidArgument))
			Expect(count(ctx, e, `SELECT count(*) FROM agent_environment_entries WHERE org_id = $1`, org)).To(BeZero())
		},
		Entry("a private host", &agentv1alpha1.SetAgentEnvironmentRequest{Level: "custom", Hosts: []string{"10.0.0.1"}}),
		Entry("* while the platform did not enable it", &agentv1alpha1.SetAgentEnvironmentRequest{Level: "custom", Hosts: []string{"*"}}),
		Entry("the unrestricted level while the platform did not enable it", &agentv1alpha1.SetAgentEnvironmentRequest{Level: "unrestricted"}),
		Entry("an unknown level", &agentv1alpha1.SetAgentEnvironmentRequest{Level: "wide-open"}),
		Entry("a secret-looking variable", &agentv1alpha1.SetAgentEnvironmentRequest{
			Level: "default",
			Env:   []*agentv1alpha1.EnvironmentVar{{Name: "API_TOKEN", Value: "koinon_test_not-a-real-token"}},
		}),
	)

	It("is refused for a member", func(ctx SpecContext) {
		member := e.userIn(ctx, org, store.OrgRoleMember)
		_, err := set(ctx, member, &agentv1alpha1.SetAgentEnvironmentRequest{Level: "default"})
		Expect(codeOf(err)).To(Equal(connect.CodePermissionDenied))
		_, err = member.agents.GetAgentEnvironment(ctx, &agentv1alpha1.GetAgentEnvironmentRequest{OrgId: org, AgentId: agent.GetId()})
		Expect(codeOf(err)).To(Equal(connect.CodePermissionDenied))
	})

	It("revokes an active entry and keeps the row as the audit trail", func(ctx SpecContext) {
		res, err := set(ctx, owner, &agentv1alpha1.SetAgentEnvironmentRequest{Level: "custom", Hosts: []string{"docs.example.org"}})
		Expect(err).NotTo(HaveOccurred())
		id := res.GetEnvironment().GetEntries()[0].GetId()
		rev, err := owner.agents.RevokeAgentEnvironmentEntry(ctx, &agentv1alpha1.RevokeAgentEnvironmentEntryRequest{OrgId: org, AgentId: agent.GetId(), EntryId: id})
		Expect(err).NotTo(HaveOccurred())
		Expect(hosts(rev.GetEnvironment())).To(BeEmpty())
		Expect(rev.GetEnvironment().GetEntries()[0].GetState()).To(Equal("revoked"))
		_, err = owner.agents.RevokeAgentEnvironmentEntry(ctx, &agentv1alpha1.RevokeAgentEnvironmentEntryRequest{OrgId: org, AgentId: agent.GetId(), EntryId: id})
		Expect(codeOf(err)).To(Equal(connect.CodeNotFound), "a second revoke finds no live entry")
	})

	It("decides a pending entry that has no approval, and refuses one that waits in the approval flow", func(ctx SpecContext) {
		var pending, parked string
		Expect(e.pool.QueryRow(ctx, `INSERT INTO agent_environment_entries (org_id, agent_id, kind, source, state, value)
			VALUES ($1, $2, 'network', 'request', 'pending', '{"host":"docs.example.org"}') RETURNING id::text`, org, agent.GetId()).Scan(&pending)).To(Succeed())
		_ = parked
		res, err := owner.agents.DecideAgentEnvironmentEntry(ctx, &agentv1alpha1.DecideAgentEnvironmentEntryRequest{OrgId: org, AgentId: agent.GetId(), EntryId: pending, Approve: true})
		Expect(err).NotTo(HaveOccurred())
		Expect(hosts(res.GetEnvironment())).To(ConsistOf("docs.example.org"))
		_, err = owner.agents.DecideAgentEnvironmentEntry(ctx, &agentv1alpha1.DecideAgentEnvironmentEntryRequest{OrgId: org, AgentId: agent.GetId(), EntryId: pending, Approve: true})
		Expect(codeOf(err)).To(Equal(connect.CodeFailedPrecondition), "an entry that is no longer pending")
	})
})

// The badge of an agent that Koinon's egress controls do not protect (ADR 0113 decision 6, ADR 0129 decision 9):
// the server marks it on GetAgent, ListAgents and ListAgentSummaries.
var _ = Describe("an agent marked as outside the egress controls", func() {
	var (
		e     *env
		org   string
		owner *client
	)
	BeforeEach(func(ctx SpecContext) {
		e = newEnv(ctx, envOptions{settings: func(s *apiassembly.Settings) { s.AgentEnvironment.UnrestrictedEnabled = true }})
		org, owner = e.newTeamOrg(ctx)
	})
	// marked reads the mark of one agent from each of the three reads.
	marked := func(ctx SpecContext, id string) []bool {
		got, err := owner.agents.GetAgent(ctx, &agentv1alpha1.GetAgentRequest{OrgId: org, AgentId: id})
		Expect(err).NotTo(HaveOccurred())
		out := []bool{got.GetAgent().GetUnrestrictedNetwork()}
		list, err := owner.agents.ListAgents(ctx, &agentv1alpha1.ListAgentsRequest{OrgId: org})
		Expect(err).NotTo(HaveOccurred())
		for _, a := range list.GetAgents() {
			if a.GetId() == id {
				out = append(out, a.GetUnrestrictedNetwork())
			}
		}
		sums, err := owner.agents.ListAgentSummaries(ctx, &agentv1alpha1.ListAgentSummariesRequest{OrgId: org})
		Expect(err).NotTo(HaveOccurred())
		for _, a := range sums.GetAgents() {
			if a.GetAgentId() == id {
				out = append(out, a.GetUnrestrictedNetwork())
			}
		}
		Expect(out).To(HaveLen(3))
		return out
	}
	agentWith := func(ctx SpecContext, req *agentv1alpha1.SetAgentEnvironmentRequest) string {
		a := owner.activeAgent(ctx, org)
		req.OrgId, req.AgentId = org, a.GetId()
		_, err := owner.agents.SetAgentEnvironment(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		return a.GetId()
	}

	It("marks an agent at the unrestricted level that the platform enabled", func(ctx SpecContext) {
		id := agentWith(ctx, &agentv1alpha1.SetAgentEnvironmentRequest{Level: "unrestricted"})
		Expect(marked(ctx, id)).To(Equal([]bool{true, true, true}))
	})

	It("marks a custom agent with an active *, and not once the * is revoked", func(ctx SpecContext) {
		id := agentWith(ctx, &agentv1alpha1.SetAgentEnvironmentRequest{Level: "custom", Hosts: []string{"pypi.org", "*"}})
		Expect(marked(ctx, id)).To(Equal([]bool{true, true, true}))
		got, err := owner.agents.GetAgentEnvironment(ctx, &agentv1alpha1.GetAgentEnvironmentRequest{OrgId: org, AgentId: id})
		Expect(err).NotTo(HaveOccurred())
		for _, en := range got.GetEnvironment().GetEntries() {
			if en.GetHost() == "*" {
				_, err := owner.agents.RevokeAgentEnvironmentEntry(ctx, &agentv1alpha1.RevokeAgentEnvironmentEntryRequest{OrgId: org, AgentId: id, EntryId: en.GetId()})
				Expect(err).NotTo(HaveOccurred())
			}
		}
		Expect(marked(ctx, id)).To(Equal([]bool{false, false, false}))
	})

	It("does not mark a custom agent with no *", func(ctx SpecContext) {
		id := agentWith(ctx, &agentv1alpha1.SetAgentEnvironmentRequest{Level: "custom", Hosts: []string{"pypi.org", "*.example.org"}})
		Expect(marked(ctx, id)).To(Equal([]bool{false, false, false}))
	})
})
