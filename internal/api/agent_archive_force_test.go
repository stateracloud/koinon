// SPDX-License-Identifier: Apache-2.0

package api_test

import (
	connect "connectrpc.com/connect/v2"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/db/store"
	agentv1alpha1 "github.com/stateracloud/koinon/internal/gen/koinon/agent/v1alpha1"
)

// The archive of an agent without its final home backup (#1568). What the reconciler does with the
// record is specified in internal/reconciler (checkpoint_test.go).
var _ = Describe("archive an agent without its home backup", func() {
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
	force := func(ctx SpecContext, c *client) error {
		_, err := c.agents.ArchiveAgentWithoutBackup(ctx, &agentv1alpha1.ArchiveAgentWithoutBackupRequest{OrgId: org, AgentId: agent.GetId()})
		return err
	}
	forced := func(ctx SpecContext) int {
		return count(ctx, e, `SELECT count(*) FROM agents WHERE org_id = $1 AND id = $2 AND archive_forced_at IS NOT NULL`, org, agent.GetId())
	}

	It("is refused for an org owner, an admin, a member and a viewer, and records nothing", func(ctx SpecContext) {
		_, err := owner.agents.ArchiveAgent(ctx, &agentv1alpha1.ArchiveAgentRequest{OrgId: org, AgentId: agent.GetId()})
		Expect(err).NotTo(HaveOccurred())
		for _, role := range []store.OrgRole{store.OrgRoleOwner, store.OrgRoleAdmin, store.OrgRoleMember, store.OrgRoleViewer} {
			err := force(ctx, e.userIn(ctx, org, role))
			Expect(codeOf(err)).To(Equal(connect.CodePermissionDenied), "as %s", role)
		}
		Expect(forced(ctx)).To(BeZero())
		Expect(count(ctx, e, `SELECT count(*) FROM audit_events WHERE org_id = $1 AND action = 'agent.archive_without_backup'`, org)).To(BeZero())
	})

	It("is recorded and audited for a platform admin, once, and only for an archived agent", func(ctx SpecContext) {
		_, admin := e.newTeamOrg(ctx)
		makePlatformAdmin(ctx, e, admin)

		Expect(codeOf(force(ctx, admin))).To(Equal(connect.CodeFailedPrecondition), "the agent is not archived")
		Expect(forced(ctx)).To(BeZero())

		_, err := owner.agents.ArchiveAgent(ctx, &agentv1alpha1.ArchiveAgentRequest{OrgId: org, AgentId: agent.GetId()})
		Expect(err).NotTo(HaveOccurred())
		Expect(force(ctx, admin)).To(Succeed())
		Expect(forced(ctx)).To(Equal(1))
		Expect(count(ctx, e, `SELECT count(*) FROM audit_events WHERE org_id = $1 AND action = 'agent.archive_without_backup' AND target_id = $2`, org, agent.GetId())).To(Equal(1))

		Expect(codeOf(force(ctx, admin))).To(Equal(connect.CodeFailedPrecondition), "one-shot")
		Expect(count(ctx, e, `SELECT count(*) FROM audit_events WHERE org_id = $1 AND action = 'agent.archive_without_backup'`, org)).To(Equal(1))
	})
})
