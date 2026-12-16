// SPDX-License-Identifier: Apache-2.0

package api_test

import (
	connect "connectrpc.com/connect/v2"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/db/store"
	mcpserverv1alpha1 "github.com/stateracloud/koinon/internal/gen/koinon/mcpserver/v1alpha1"
)

// The passport setting of an org's server in the UI API (ADR 0073 decision 8; issue #1747, point 2): off at create,
// changed by an admin, refused to a member, each change audited.
var _ = Describe("McpServerService.SetServerPassport", func() {
	var (
		e     *env
		org   string
		owner *client
	)
	BeforeEach(func(ctx SpecContext) {
		e = newEnv(ctx, envOptions{})
		org, owner = e.newTeamOrg(ctx)
	})
	audited := func(ctx SpecContext) int {
		GinkgoHelper()
		var n int
		Expect(e.pool.QueryRow(ctx, `SELECT count(*) FROM audit_events WHERE org_id = $1 AND action = 'mcp_server.passport.set'`, org).
			Scan(&n)).To(Succeed())
		return n
	}

	It("is off at create, and an admin turns it on and off, audited", func(ctx SpecContext) {
		created, err := owner.mcps.CreateServer(ctx, &mcpserverv1alpha1.CreateServerRequest{OrgId: org, Name: "wiki", Url: "https://mcp.example.com/mcp"})
		Expect(err).NotTo(HaveOccurred())
		Expect(created.GetServer().GetPassport()).To(BeFalse())
		id := created.GetServer().GetId()

		on, err := owner.mcps.SetServerPassport(ctx, &mcpserverv1alpha1.SetServerPassportRequest{OrgId: org, ServerId: id, Passport: true})
		Expect(err).NotTo(HaveOccurred())
		Expect(on.GetServer().GetPassport()).To(BeTrue())
		list, err := owner.mcps.ListServers(ctx, &mcpserverv1alpha1.ListServersRequest{OrgId: org})
		Expect(err).NotTo(HaveOccurred())
		Expect(list.GetServers()).To(ContainElement(HaveField("Passport", BeTrue())), "the Servers page reads it from the list")

		off, err := owner.mcps.SetServerPassport(ctx, &mcpserverv1alpha1.SetServerPassportRequest{OrgId: org, ServerId: id, Passport: false})
		Expect(err).NotTo(HaveOccurred())
		Expect(off.GetServer().GetPassport()).To(BeFalse())
		Expect(audited(ctx)).To(Equal(2))
	})

	It("refuses a member, and changes nothing", func(ctx SpecContext) {
		created, err := owner.mcps.CreateServer(ctx, &mcpserverv1alpha1.CreateServerRequest{OrgId: org, Name: "wiki", Url: "https://mcp.example.com/mcp"})
		Expect(err).NotTo(HaveOccurred())
		member := e.userIn(ctx, org, store.OrgRoleMember)
		_, err = member.mcps.SetServerPassport(ctx, &mcpserverv1alpha1.SetServerPassportRequest{OrgId: org, ServerId: created.GetServer().GetId(), Passport: true})
		Expect(connect.CodeOf(err)).To(Equal(connect.CodePermissionDenied))
		Expect(audited(ctx)).To(BeZero())
		list, err := owner.mcps.ListServers(ctx, &mcpserverv1alpha1.ListServersRequest{OrgId: org})
		Expect(err).NotTo(HaveOccurred())
		Expect(list.GetServers()).To(ConsistOf(HaveField("Passport", BeFalse())))
	})
})
