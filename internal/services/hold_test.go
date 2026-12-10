// SPDX-License-Identifier: Apache-2.0

package services

import (
	"context"
	"fmt"
	"strings"

	connect "connectrpc.com/connect/v2"
	"github.com/jackc/pgx/v5/pgtype"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/approvals"
	"github.com/stateracloud/koinon/internal/auth"
	"github.com/stateracloud/koinon/internal/catalog"
	"github.com/stateracloud/koinon/internal/db/store"
	agentv1alpha1 "github.com/stateracloud/koinon/internal/gen/koinon/agent/v1alpha1"
	approvalv1alpha1 "github.com/stateracloud/koinon/internal/gen/koinon/approval/v1alpha1"
	connectionv1alpha1 "github.com/stateracloud/koinon/internal/gen/koinon/connection/v1alpha1"
	mcpserverv1alpha1 "github.com/stateracloud/koinon/internal/gen/koinon/mcpserver/v1alpha1"
	providerv1alpha1 "github.com/stateracloud/koinon/internal/gen/koinon/provider/v1alpha1"
	taskv1alpha1 "github.com/stateracloud/koinon/internal/gen/koinon/task/v1alpha1"
	tracev1alpha1 "github.com/stateracloud/koinon/internal/gen/koinon/trace/v1alpha1"
	"github.com/stateracloud/koinon/internal/mcpservers"
	"github.com/stateracloud/koinon/internal/mcpsignin"
	"github.com/stateracloud/koinon/internal/modelcheck"
	"github.com/stateracloud/koinon/internal/prices"
	"github.com/stateracloud/koinon/internal/restorehold"
	"github.com/stateracloud/koinon/internal/tracedest"
	"github.com/stateracloud/koinon/internal/triggers"
)

// A held install (restore-hold mode, issue #462, ADR 0107) refuses every call an admin can start that
// reaches outward. The specs need no database: the refusal comes before any read or write.
var _ = Describe("restore hold", func() {
	var (
		held, free *Server
		ctx        context.Context
		org        string
	)

	BeforeEach(func() {
		id := pgtype.UUID{Bytes: [16]byte{1}, Valid: true}
		org = "01010101-0101-0101-0101-010101010101"
		ctx = auth.WithPrincipal(context.Background(), &auth.Principal{
			PlatformAdmin: true, UserID: id,
			Memberships: []auth.Membership{{OrgID: id, Role: store.OrgRoleOwner}},
		})
		// The services share one guard, as koinon-api wires them; a handler refuses through the service.
		wire := func(restoreHold bool) *Server {
			g := restorehold.NewGuard(restoreHold)
			return &Server{
				hold:    g,
				catalog: &catalog.Service{}, approvals: approvals.New(nil, approvals.Options{RestoreHold: g}),
				mcp:        mcpservers.New(nil, nil).WithRestoreHold(g),
				modelCheck: modelcheck.New(nil, nil, prices.Resolver{}).WithRestoreHold(g),
				traces:     tracedest.NewWithClient(nil, nil, catalog.URLPolicy{}, nil, nil).WithRestoreHold(g),
			}
		}
		held, free = wire(true), wire(false)
	})

	refused := func(err error) {
		GinkgoHelper()
		Expect(err).To(HaveOccurred())
		Expect(connect.CodeOf(err)).To(Equal(connect.CodeFailedPrecondition))
		Expect(err.Error()).To(ContainSubstring("install is held for restore; release the hold first"))
		Expect(strings.ToLower(err.Error())).To(ContainSubstring("back up and restore"))
	}

	It("is nil when the install is not held", func() {
		Expect(free.refuseWhileHeld()).To(Succeed())
		Expect(held.refuseWhileHeld()).To(HaveOccurred())
	})

	It("refuses the provider echo check, which calls a model", func() {
		_, err := held.CheckProviderEcho(ctx, &providerv1alpha1.CheckProviderEchoRequest{OrgId: org, ProviderId: org, Model: "m"})
		refused(err)
	})

	It("refuses creating, re-keying and testing a code-host connection, and listing an installation", func() {
		_, err := held.CreateGitHubConnection(ctx, &connectionv1alpha1.CreateGitHubConnectionRequest{OrgId: org})
		refused(err)
		_, err = held.CreateGiteaConnection(ctx, &connectionv1alpha1.CreateGiteaConnectionRequest{OrgId: org})
		refused(err)
		_, err = held.SetConnectionSecret(ctx, &connectionv1alpha1.SetConnectionSecretRequest{OrgId: org})
		refused(err)
		_, err = held.TestConnection(ctx, &connectionv1alpha1.TestConnectionRequest{OrgId: org})
		refused(err)
		_, err = held.ListInstallationRepos(ctx, &connectionv1alpha1.ListInstallationReposRequest{OrgId: org})
		refused(err)
	})

	It("refuses the code-host check of an agent's repository bindings", func() {
		_, err := held.checkInstallation(ctx, nil, store.Connection{}, "bindings[0]", []string{"acme/app"})
		refused(err)
	})

	It("refuses Approve, which would run the call, and Run now, which would start a task", func() {
		_, err := held.Approve(ctx, &approvalv1alpha1.ApproveRequest{OrgId: org, ApprovalId: org, ArgsSha256: "abc"})
		refused(err)
		_, err = held.RunScheduleTrigger(ctx, triggers.RunNow{})
		Expect(err).To(MatchError(restorehold.ErrHeld)) // the admin REST API maps this one itself
		_, err = held.RunAgentTrigger(ctx, &agentv1alpha1.RunAgentTriggerRequest{OrgId: org, AgentId: org, TriggerId: "t"})
		refused(err)
	})

	It("queues no new work: CreateTask and direct messages are refused, in the handler and the service", func() {
		_, err := taskAPI{held}.CreateTask(ctx, &taskv1alpha1.CreateTaskRequest{OrgId: org, AgentId: org, Title: "t", Message: "m"})
		refused(err)
		_, err = taskAPI{held}.SendDirectMessage(ctx, &taskv1alpha1.SendDirectMessageRequest{OrgId: org, AgentId: org, MessageId: "m1", Text: "hi"})
		refused(err)
		_, err = held.DeliverDirectMessage(ctx, DirectMessage{Org: pgtype.UUID{Valid: true}, Text: "hi"})
		Expect(err).To(MatchError(restorehold.ErrHeld))
	})

	It("queues no run from a follow-up message or a trigger fire", func() {
		_, err := taskAPI{held}.AppendMessage(ctx, &taskv1alpha1.AppendMessageRequest{OrgId: org, TaskId: org, Text: "hi"})
		refused(err)
		_, _, err = held.CreateTriggeredTask(ctx, TriggeredTask{})
		Expect(err).To(MatchError(restorehold.ErrHeld))
	})

	It("maps the service's ErrHeld to FailedPrecondition with the one message", func() {
		err := held.dbError(fmt.Errorf("wrapped: %w", restorehold.ErrHeld), "x")
		refused(err)
		Expect(err.Error()).To(ContainSubstring(restorehold.Message))
	})

	It("refuses adding an MCP server and changing its address, whose preflight dials it", func() {
		// UpdateServer reads the server before its preflight, so its refusal needs a database; the
		// service spec in internal/mcpservers shares the guarded preflight. 192.31.196.1 (AS112-v4) is
		// globally reachable, so the URL policy accepts it and the hold decides.
		_, err := held.CreateServer(ctx, &mcpserverv1alpha1.CreateServerRequest{
			OrgId: org, Name: "docs", Url: "https://192.31.196.1/mcp", Transport: "streamable-http",
		})
		refused(err)
	})

	It("refuses the discovery of an OAuth client, which dials the MCP server and its authorization server (#1827)", func() {
		var seen []string
		held.oauthClients = mcpsignin.NewClients(nil, nil)
		held.signInDiscovery = fakeDiscovery{err: mcpsignin.ErrNoResourceMetadata, seen: &seen}
		_, err := held.DiscoverOAuthClient(ctx, &mcpserverv1alpha1.DiscoverOAuthClientRequest{OrgId: org, ServerUrl: "https://mcp.example.com/mcp"})
		refused(err)
		Expect(seen).To(BeEmpty(), "nothing is dialed")
	})

	It("refuses saving and testing a trace destination, which send a synthetic trace", func() {
		api := traceAPI{held}
		dest := &tracev1alpha1.DestinationInput{Name: "t", Backend: tracev1alpha1.Backend_BACKEND_LANGFUSE}
		_, err := api.CreateDestination(ctx, &tracev1alpha1.CreateDestinationRequest{OrgId: org, Destination: dest})
		refused(err)
		_, err = api.UpdateDestination(ctx, &tracev1alpha1.UpdateDestinationRequest{OrgId: org, Destination: dest})
		refused(err)
		_, err = api.TestDestination(ctx, &tracev1alpha1.TestDestinationRequest{OrgId: org})
		refused(err)
		_, err = api.SetPlatformDestination(ctx, &tracev1alpha1.SetPlatformDestinationRequest{Destination: dest})
		refused(err)
		_, err = api.TestPlatformDestination(ctx, &tracev1alpha1.TestPlatformDestinationRequest{})
		refused(err)
	})

	It("tells a caller who may not use the call nothing about the hold", func() {
		_, err := held.CheckProviderEcho(auth.WithPrincipal(context.Background(), &auth.Principal{}), &providerv1alpha1.CheckProviderEchoRequest{OrgId: org})
		Expect(connect.CodeOf(err)).To(Equal(connect.CodeNotFound))
	})
})
