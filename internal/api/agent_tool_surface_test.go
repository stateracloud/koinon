// SPDX-License-Identifier: Apache-2.0

package api_test

import (
	connect "connectrpc.com/connect/v2"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/db/store"
	agentv1alpha1 "github.com/stateracloud/koinon/internal/gen/koinon/agent/v1alpha1"
)

// The agent's MCP tool surface (#1920; ADR 0132, amendment of 2026-12-14 for #1918). The gateway side is specified
// in internal/mcpgateway and the reconciler side in internal/reconciler.
var _ = Describe("the agent's tool surface", func() {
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
	set := func(ctx SpecContext, c *client, v string) (*agentv1alpha1.SetAgentToolSurfaceResponse, error) {
		return c.agents.SetAgentToolSurface(ctx, &agentv1alpha1.SetAgentToolSurfaceRequest{OrgId: org, AgentId: agent.GetId(), ToolSurface: v})
	}

	It("is full by default and an admin sets it to progressive and back without a new version", func(ctx SpecContext) {
		Expect(agent.GetToolSurface()).To(Equal("full"))
		res, err := set(ctx, owner, "progressive")
		Expect(err).NotTo(HaveOccurred())
		Expect(res.GetAgent().GetToolSurface()).To(Equal("progressive"))
		Expect(res.GetAgent().GetLatestVersion()).To(Equal(agent.GetLatestVersion()), "a setting is not a new version")
		got, err := owner.agents.GetAgent(ctx, &agentv1alpha1.GetAgentRequest{OrgId: org, AgentId: agent.GetId()})
		Expect(err).NotTo(HaveOccurred())
		Expect(got.GetAgent().GetToolSurface()).To(Equal("progressive"))
		res, err = set(ctx, owner, "full")
		Expect(err).NotTo(HaveOccurred())
		Expect(res.GetAgent().GetToolSurface()).To(Equal("full"))
	})

	DescribeTable("refuses a value that is not full or progressive, and changes nothing",
		func(ctx SpecContext, v string) {
			_, err := set(ctx, owner, v)
			Expect(codeOf(err)).To(Equal(connect.CodeInvalidArgument))
			Expect(count(ctx, e, `SELECT count(*) FROM agents WHERE org_id = $1 AND tool_surface <> 'full'`, org)).To(BeZero())
		},
		Entry("empty", ""),
		Entry("another word", "minimal"),
		Entry("another case", "Progressive"),
	)

	It("is refused for a member, and changes nothing", func(ctx SpecContext) {
		member := e.userIn(ctx, org, store.OrgRoleMember)
		_, err := set(ctx, member, "progressive")
		Expect(codeOf(err)).To(Equal(connect.CodePermissionDenied))
		Expect(count(ctx, e, `SELECT count(*) FROM agents WHERE org_id = $1 AND tool_surface = 'progressive'`, org)).To(BeZero())
		Expect(count(ctx, e, `SELECT count(*) FROM audit_events WHERE org_id = $1 AND action = 'agent.tool_surface.set'`, org)).To(BeZero())
	})

	It("audits every change with the old and the new value, and a repeat is no change", func(ctx SpecContext) {
		for _, v := range []string{"progressive", "progressive", "full"} {
			_, err := set(ctx, owner, v)
			Expect(err).NotTo(HaveOccurred())
		}
		rows, err := e.pool.Query(ctx, `SELECT summary->'before'->>'toolSurface', summary->'after'->>'toolSurface' FROM audit_events
			WHERE org_id = $1 AND action = 'agent.tool_surface.set' AND target_id = $2 ORDER BY id`, org, agent.GetId())
		Expect(err).NotTo(HaveOccurred())
		defer rows.Close()
		var changes [][2]string
		for rows.Next() {
			var before, after string
			Expect(rows.Scan(&before, &after)).To(Succeed())
			changes = append(changes, [2]string{before, after})
		}
		Expect(changes).To(Equal([][2]string{{"full", "progressive"}, {"progressive", "full"}}))
	})

	It("does not find or change another org's agent", func(ctx SpecContext) {
		other, stranger := e.newTeamOrg(ctx)
		theirs := stranger.activeAgent(ctx, other)
		_, err := owner.agents.SetAgentToolSurface(ctx, &agentv1alpha1.SetAgentToolSurfaceRequest{OrgId: org, AgentId: theirs.GetId(), ToolSurface: "progressive"})
		Expect(codeOf(err)).To(Equal(connect.CodeNotFound))
		_, err = owner.agents.SetAgentToolSurface(ctx, &agentv1alpha1.SetAgentToolSurfaceRequest{OrgId: other, AgentId: theirs.GetId(), ToolSurface: "progressive"})
		Expect(codeOf(err)).To(BeElementOf(connect.CodeNotFound, connect.CodePermissionDenied))
		got, err := stranger.agents.GetAgent(ctx, &agentv1alpha1.GetAgentRequest{OrgId: other, AgentId: theirs.GetId()})
		Expect(err).NotTo(HaveOccurred())
		Expect(got.GetAgent().GetToolSurface()).To(Equal("full"))
	})

	It("refuses an archived agent", func(ctx SpecContext) {
		_, err := owner.agents.ArchiveAgent(ctx, &agentv1alpha1.ArchiveAgentRequest{OrgId: org, AgentId: agent.GetId()})
		Expect(err).NotTo(HaveOccurred())
		_, err = set(ctx, owner, "progressive")
		Expect(codeOf(err)).To(Equal(connect.CodeFailedPrecondition))
	})
})
