// SPDX-License-Identifier: Apache-2.0

package services

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/auth"
	"github.com/stateracloud/koinon/internal/catalog"
	"github.com/stateracloud/koinon/internal/db/store"
	mcpserverv1alpha1 "github.com/stateracloud/koinon/internal/gen/koinon/mcpserver/v1alpha1"
	"github.com/stateracloud/koinon/internal/mcpservers"
	"github.com/stateracloud/koinon/internal/mcpservers/mcpserverstest"
	"github.com/stateracloud/koinon/internal/testing/pgtest"
	"github.com/stateracloud/koinon/internal/testing/testenv"
)

// The Connect handlers of McpServerService carry "show new tools before review" (#1333, ADR 0125
// decision 4) in CreateServer, UpdateServer and the Server message.
var _ = Describe("McpServerService show_unreviewed_tools", func() {
	It("sets it at create, keeps it on a patch that leaves it unset, turns it off, and lists it", func(ctx SpecContext) {
		testenv.Require(testenv.Docker)
		pool := pgtest.StartTemplate(ctx).NewDB(ctx)
		org, user, _ := pgtest.NewOrg(ctx, pool)
		s := &Server{pool: pool, q: store.New(pool), mcp: mcpservers.New(pool, nil).WithURLPolicy(catalog.URLPolicy{Namespace: "koinon", Resolver: pgtest.PublicResolver}).WithRecipient(mcpserverstest.NewRecipient(ctx, pool))}
		rctx := auth.WithPrincipal(context.Context(ctx), &auth.Principal{UserID: user, Memberships: []auth.Membership{{OrgID: org, Role: store.OrgRoleOwner}}})
		orgID := org.String()

		plain, err := s.CreateServer(rctx, &mcpserverv1alpha1.CreateServerRequest{OrgId: orgID, Name: "plain", Url: "https://plain.example.com/mcp"})
		Expect(err).NotTo(HaveOccurred())
		Expect(plain.GetServer().GetShowUnreviewedTools()).To(BeFalse(), "off by default")
		created, err := s.CreateServer(rctx, &mcpserverv1alpha1.CreateServerRequest{OrgId: orgID, Name: "trusted", Url: "https://trusted.example.com/mcp", ShowUnreviewedTools: true})
		Expect(err).NotTo(HaveOccurred())
		Expect(created.GetServer().GetShowUnreviewedTools()).To(BeTrue())
		id := created.GetServer().GetId()

		url := "https://trusted2.example.com/mcp"
		kept, err := s.UpdateServer(rctx, &mcpserverv1alpha1.UpdateServerRequest{OrgId: orgID, ServerId: id, Url: &url})
		Expect(err).NotTo(HaveOccurred())
		Expect(kept.GetServer().GetShowUnreviewedTools()).To(BeTrue(), "unset keeps it")
		off := false
		updated, err := s.UpdateServer(rctx, &mcpserverv1alpha1.UpdateServerRequest{OrgId: orgID, ServerId: id, ShowUnreviewedTools: &off})
		Expect(err).NotTo(HaveOccurred())
		Expect(updated.GetServer().GetShowUnreviewedTools()).To(BeFalse())
		on := true
		_, err = s.UpdateServer(rctx, &mcpserverv1alpha1.UpdateServerRequest{OrgId: orgID, ServerId: plain.GetServer().GetId(), ShowUnreviewedTools: &on})
		Expect(err).NotTo(HaveOccurred())

		list, err := s.ListServers(rctx, &mcpserverv1alpha1.ListServersRequest{OrgId: orgID})
		Expect(err).NotTo(HaveOccurred())
		shown := map[string]bool{}
		for _, srv := range list.GetServers() {
			shown[srv.GetName()] = srv.GetShowUnreviewedTools()
		}
		Expect(shown).To(Equal(map[string]bool{"plain": true, "trusted": false}))
	})
})
