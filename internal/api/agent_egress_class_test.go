// SPDX-License-Identifier: Apache-2.0

package api_test

import (
	connect "connectrpc.com/connect/v2"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/db/store"
	agentv1alpha1 "github.com/stateracloud/koinon/internal/gen/koinon/agent/v1alpha1"
)

// The class of an agent (ADR 0139 decision 6, issue #2004): the API gives the class, the reasons and the known-host
// list, and an org admin can make an agent stricter, audited.
var _ = Describe("the agent class RPCs", func() {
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
	get := func(ctx SpecContext, c *client) (*agentv1alpha1.AgentEgressClass, error) {
		res, err := c.agents.GetAgentEgressClass(ctx, &agentv1alpha1.GetAgentEgressClassRequest{OrgId: org, AgentId: agent.GetId()})
		return res.GetEgressClass(), err
	}
	strict := func(ctx SpecContext, c *client, on bool) (*agentv1alpha1.AgentEgressClass, error) {
		res, err := c.agents.SetAgentEgressClassStrict(ctx, &agentv1alpha1.SetAgentEgressClassStrictRequest{OrgId: org, AgentId: agent.GetId(), Strict: on})
		return res.GetEgressClass(), err
	}
	codes := func(c *agentv1alpha1.AgentEgressClass) []string {
		var out []string
		for _, r := range c.GetReasons() {
			out = append(out, r.GetCode())
		}
		return out
	}

	It("gives the class, its reasons and the known-host list with a source for each host", func(ctx SpecContext) {
		c, err := get(ctx, owner)
		Expect(err).NotTo(HaveOccurred())
		Expect(c.GetClass()).To(BeElementOf("listed", "open"))
		Expect(c.GetReasons()).NotTo(BeEmpty())
		if c.GetClass() == "open" {
			Expect(codes(c)).To(Equal([]string{"no_private_data"}))
		} else {
			Expect(codes(c)).NotTo(ContainElement("no_private_data"))
		}
		Expect(c.GetStrict()).To(BeFalse())
		var hosts []string
		for _, h := range c.GetKnownHosts() {
			Expect(h.GetSource()).NotTo(BeEmpty(), h.GetHost())
			hosts = append(hosts, h.GetHost())
		}
		Expect(hosts).To(ContainElements("pypi.org", "registry.npmjs.org", "github.com"))
	})

	It("makes the agent stricter and back, and audits each change once", func(ctx SpecContext) {
		c, err := strict(ctx, owner, true)
		Expect(err).NotTo(HaveOccurred())
		Expect(c.GetClass()).To(Equal("listed"))
		Expect(c.GetStrict()).To(BeTrue())
		Expect(codes(c)[0]).To(Equal("admin_stricter"))
		_, err = strict(ctx, owner, true)
		Expect(err).NotTo(HaveOccurred())
		Expect(count(ctx, e, `SELECT count(*) FROM audit_events WHERE org_id = $1 AND action = 'agent.egress_class.strict'`, org)).To(Equal(1), "no change, no audit row")

		c, err = strict(ctx, owner, false)
		Expect(err).NotTo(HaveOccurred())
		Expect(c.GetStrict()).To(BeFalse())
		Expect(codes(c)).NotTo(ContainElement("admin_stricter"))
		Expect(count(ctx, e, `SELECT count(*) FROM audit_events WHERE org_id = $1 AND action = 'agent.egress_class.strict'`, org)).To(Equal(2))
	})

	It("is refused for a member", func(ctx SpecContext) {
		member := e.userIn(ctx, org, store.OrgRoleMember)
		_, err := get(ctx, member)
		Expect(codeOf(err)).To(Equal(connect.CodePermissionDenied))
		_, err = strict(ctx, member, true)
		Expect(codeOf(err)).To(Equal(connect.CodePermissionDenied))
	})
})
