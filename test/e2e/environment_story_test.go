// SPDX-License-Identifier: Apache-2.0

package e2e_test

import (
	"context"
	"net/http"
	"os"
	"strings"
	"time"

	connect "connectrpc.com/connect/v2"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"google.golang.org/protobuf/types/known/timestamppb"

	agentv1alpha1 "github.com/stateracloud/koinon/internal/gen/koinon/agent/v1alpha1"
	approvalv1alpha1 "github.com/stateracloud/koinon/internal/gen/koinon/approval/v1alpha1"
	authv1alpha1 "github.com/stateracloud/koinon/internal/gen/koinon/auth/v1alpha1"
	runv1alpha1 "github.com/stateracloud/koinon/internal/gen/koinon/run/v1alpha1"
	taskv1alpha1 "github.com/stateracloud/koinon/internal/gen/koinon/task/v1alpha1"
	templatev1alpha1 "github.com/stateracloud/koinon/internal/gen/koinon/template/v1alpha1"
	tokenv1alpha1 "github.com/stateracloud/koinon/internal/gen/koinon/token/v1alpha1"
	"github.com/stateracloud/koinon/internal/testing/racescale"
	"github.com/stateracloud/koinon/test/e2e/e2eclient"
)

// storiesEnvModel is declared by kind/model-provider.yaml and scripted by test/fakemodel/scripts/stories-env.yaml.
const storiesEnvModel = "stories-env"

// The agent environment on the kind install (ADR 0129, issue #616).
//
// E1 to E3 are the operator's side, against the real API server and database. E4 to E8 are the agent's side,
// on Agent Substrate with the fake model (test/fakemodel/scripts/stories-env.yaml): a preset that a
// Default-level agent gets with no human, a host without a route that the egress gateway refuses, a request
// for "*" that waits for a person and becomes active once approved, a page of a public host through "*", and a
// package from an index through the gateway's index link rewrite. The agent's own HTTP client reaches the
// gateway at KOINON_EGRESS_URL with the header KOINON_EGRESS_HEADER (the public placeholder that the egress
// layer outside the guest replaces with the actor's token). The public host is cmd/koinon-fakepublic, at an
// external IP outside every range that the URL policy of a "*" route refuses (kind/fakes.yaml).
//
// Not here: a real pip install (the harness image has no pip, and pip sends no actor token header: ADR 0129
// decision 14), and the replay of a restored sandbox (home_restore_test.go restores one).
var _ = Describe("the agent environment (ADR 0129)", Ordered, Label("stories"), func() {
	var (
		c     *e2eclient.Client
		org   string
		agent string
	)

	BeforeAll(func(ctx SpecContext) {
		c, org = storiesSignIn(ctx, strings.TrimRight(os.Getenv("KOINON_E2E_API_URL"), "/"))
		ts, err := c.Templates.ListTemplates(ctx, &templatev1alpha1.ListTemplatesRequest{})
		Expect(err).NotTo(HaveOccurred())
		var tmpl string
		for _, tp := range ts.GetTemplates() {
			if tp.GetSlug() == storiesTemplate {
				tmpl = tp.GetId()
			}
		}
		Expect(tmpl).NotTo(BeEmpty(), "the %s template", storiesTemplate)
		created, err := c.Agents.CreateAgentFromTemplate(ctx, &agentv1alpha1.CreateAgentFromTemplateRequest{OrgId: org, TemplateId: tmpl, DisplayName: "env story agent"})
		Expect(err).NotTo(HaveOccurred())
		a := created.GetAgent()
		agent = a.GetId()
		DeferCleanup(func(ctx context.Context) {
			_, _ = c.Agents.ArchiveAgent(ctx, &agentv1alpha1.ArchiveAgentRequest{OrgId: org, AgentId: agent})
		})
		_, err = c.Agents.ActivateAgent(ctx, &agentv1alpha1.ActivateAgentRequest{OrgId: org, AgentId: agent, Version: a.GetLatestVersion()})
		Expect(err).NotTo(HaveOccurred())

		// The scripted model has no price of its own; a model is served only with one (stories_test.go).
		tok, err := c.Tokens.CreateToken(ctx, &tokenv1alpha1.CreateTokenRequest{
			OrgId: org, Name: "e2e-env-story", Role: authv1alpha1.OrgRole_ORG_ROLE_ADMIN,
		})
		Expect(err).NotTo(HaveOccurred())
		code, body, err := c.Admin(ctx, tok.GetSecret(), http.MethodPost, "/prices", `{"name":"fake-stories","provider":"openai","match":{"glob":"stories-*"},`+
			`"prices":{"input":"0.30","output":"1.20"},"maxOutput":4096}`)
		Expect(err).NotTo(HaveOccurred())
		Expect(code).To(Or(Equal(http.StatusCreated), Equal(http.StatusConflict)), string(body))
	})

	set := func(ctx context.Context, req *agentv1alpha1.SetAgentEnvironmentRequest) (*agentv1alpha1.SetAgentEnvironmentResponse, error) {
		req.OrgId, req.AgentId = org, agent
		return c.Agents.SetAgentEnvironment(ctx, req)
	}

	It("E1. starts with no entries, and an empty host list means no network", func(ctx SpecContext) {
		got, err := c.Agents.GetAgentEnvironment(ctx, &agentv1alpha1.GetAgentEnvironmentRequest{OrgId: org, AgentId: agent})
		Expect(err).NotTo(HaveOccurred())
		Expect(got.GetEnvironment().GetEntries()).To(BeEmpty())
		Expect(got.GetEnvironment().GetCeiling().GetPresets()).To(HaveKey("pypi"))
	})

	It("E2. refuses a private host and a secret-looking variable", func(ctx SpecContext) {
		for name, req := range map[string]*agentv1alpha1.SetAgentEnvironmentRequest{
			"private": {Level: "custom", Hosts: []string{"10.0.0.1"}},
			"secret":  {Level: "default", Env: []*agentv1alpha1.EnvironmentVar{{Name: "API_TOKEN", Value: "koinon_test_not-a-real-token"}}},
		} {
			_, err := set(ctx, req)
			Expect(connect.CodeOf(err)).To(Equal(connect.CodeInvalidArgument), name)
		}
	})

	It("E3. sets hosts, variables and a script, and revokes one entry", func(ctx SpecContext) {
		res, err := set(ctx, &agentv1alpha1.SetAgentEnvironmentRequest{
			Level: "custom", Hosts: []string{"pypi.org", "*.pythonhosted.org"},
			Env: []*agentv1alpha1.EnvironmentVar{{Name: "PIP_NO_CACHE_DIR", Value: "1"}}, SetupScript: "true",
		})
		Expect(err).NotTo(HaveOccurred())
		var id string
		for _, e := range res.GetEnvironment().GetEntries() {
			if e.GetHost() == "pypi.org" {
				id = e.GetId()
			}
		}
		Expect(id).NotTo(BeEmpty())
		rev, err := c.Agents.RevokeAgentEnvironmentEntry(ctx, &agentv1alpha1.RevokeAgentEnvironmentEntryRequest{OrgId: org, AgentId: agent, EntryId: id})
		Expect(err).NotTo(HaveOccurred())
		for _, e := range rev.GetEnvironment().GetEntries() {
			if e.GetId() == id {
				Expect(e.GetState()).To(Equal("revoked"))
			}
		}
	})

	// task starts a task for the story agent and returns its run.
	task := func(ctx context.Context, title, message string) (string, string) {
		GinkgoHelper()
		made, err := c.Tasks.CreateTask(ctx, &taskv1alpha1.CreateTaskRequest{OrgId: org, AgentId: agent, Title: title, Message: message})
		Expect(err).NotTo(HaveOccurred())
		Expect(made.GetRun().GetId()).NotTo(BeEmpty(), "the task queued a run")
		return made.GetTask().GetId(), made.GetRun().GetId()
	}
	entries := func(ctx context.Context) []*agentv1alpha1.EnvironmentEntry {
		GinkgoHelper()
		got, err := c.Agents.GetAgentEnvironment(ctx, &agentv1alpha1.GetAgentEnvironmentRequest{OrgId: org, AgentId: agent})
		Expect(err).NotTo(HaveOccurred())
		return got.GetEnvironment().GetEntries()
	}
	succeeded := func(r *runv1alpha1.Run) bool { return r.GetState() == runv1alpha1.RunState_RUN_STATE_SUCCEEDED }

	It("E4. gives a Default-level agent a registry preset with no human step", func(ctx SpecContext) {
		_, err := set(ctx, &agentv1alpha1.SetAgentEnvironmentRequest{Level: "default"})
		Expect(err).NotTo(HaveOccurred())
		model, err := c.Agents.SetAgentModel(ctx, &agentv1alpha1.SetAgentModelRequest{OrgId: org, AgentId: agent, Model: storiesEnvModel})
		Expect(err).NotTo(HaveOccurred())
		Expect(model.GetModel().GetEffective()).To(Equal(storiesEnvModel))

		_, run := task(ctx, "Env registry", "env registry: install a Python package")
		awaitRun(ctx, c, org, run, 6*time.Minute, succeeded)
		var pypi *agentv1alpha1.EnvironmentEntry
		for _, e := range entries(ctx) {
			if e.GetHost() == "pypi.org" && e.GetSource() == "request" {
				pypi = e
			}
		}
		Expect(pypi).NotTo(BeNil(), "the agent's request made an entry for pypi.org")
		Expect(pypi.GetState()).To(Equal("active"), "a preset inside the level is applied at once")
		Expect(pypi.GetApprovalId()).To(BeEmpty(), "no human step")
	})

	// The agent has no code host: its sandbox reaches the egress listener because it has environment routes
	// (the pypi preset of E4; reconciler.go, GatewayAccess).
	It("E5. refuses a host without a route at the egress gateway with no_route", func(ctx SpecContext) {
		// Before E6: with "*" active the host would have a route.
		t, run := task(ctx, "Env no route", "env no route: reach a host that was never granted")
		awaitRun(ctx, c, org, run, 6*time.Minute, succeeded)
		Expect(agentReplies(ctx, c, org, t)).To(ContainElement(ContainSubstring("The gateway refused that host")))
	})
	It("E6. parks a request for * on a person's approval, and the approval activates the entry", func(ctx SpecContext) {
		_, run := task(ctx, "Env all hosts", "env all hosts: research many sites")
		parked := awaitRun(ctx, c, org, run, 6*time.Minute, func(r *runv1alpha1.Run) bool {
			return r.GetState() == runv1alpha1.RunState_RUN_STATE_PARKED
		})
		Expect(parked.GetId()).To(Equal(run))
		var all *agentv1alpha1.EnvironmentEntry
		for _, e := range entries(ctx) {
			if e.GetHost() == "*" {
				all = e
			}
		}
		Expect(all).NotTo(BeNil(), "the request for * made an entry")
		Expect(all.GetState()).To(Equal("pending"), "* always waits for a human")
		Expect(all.GetDecisionReason()).To(Equal("all_hosts"))
		Expect(all.GetApprovalId()).NotTo(BeEmpty())

		got, err := c.Approvals.GetApproval(ctx, &approvalv1alpha1.GetApprovalRequest{OrgId: org, ApprovalId: all.GetApprovalId()})
		Expect(err).NotTo(HaveOccurred())
		ap := got.GetApproval()
		Expect(ap.GetStatus()).To(Equal(approvalv1alpha1.Status_STATUS_PENDING))
		Expect(ap.GetRunId()).To(Equal(run))
		// An agent scope: approved once, "*" would belong to this task and end with it (internal/agentenv,
		// Activate), and E7 and E8 run in tasks of their own.
		_, err = c.Approvals.Approve(ctx, &approvalv1alpha1.ApproveRequest{
			OrgId: org, ApprovalId: ap.GetId(), ArgsSha256: ap.GetArgsSha256(),
			Scope: approvalv1alpha1.ScopeKind_SCOPE_KIND_AGENT, ScopeUntil: timestamppb.New(time.Now().Add(time.Hour)),
		})
		Expect(err).NotTo(HaveOccurred())

		Eventually(func(g Gomega) {
			for _, e := range entries(ctx) {
				if e.GetId() == all.GetId() {
					g.Expect(e.GetState()).To(Equal("active"))
				}
			}
		}).WithContext(ctx).WithTimeout(racescale.D(time.Minute)).WithPolling(time.Second).Should(Succeed())
		done := awaitRun(ctx, c, org, run, 6*time.Minute, succeeded)
		Expect(done.GetId()).To(Equal(run), "the same run resumed")
	})

	// After E6: "*" is active, so the fake public host has a route; the route dials with the URL policy that
	// has no allowed internal hosts (ADR 0129 decision 2), which the host's external IP passes.
	It("E7. fetches a page of a public host through *", func(ctx SpecContext) {
		t, run := task(ctx, "Env public page", "env public page: read the page of the public host")
		awaitRun(ctx, c, org, run, 6*time.Minute, succeeded)
		Expect(agentReplies(ctx, c, org, t)).To(ContainElement(ContainSubstring("The public page was fetched through the gateway")))
	})

	It("E8. installs a package from an index whose links the gateway rewrites to its own form", func(ctx SpecContext) {
		t, run := task(ctx, "Env index install", "env index install: install the koinon-e2e-hello package")
		awaitRun(ctx, c, org, run, 6*time.Minute, succeeded)
		Expect(agentReplies(ctx, c, org, t)).To(ContainElement(ContainSubstring("The package was installed through the rewritten index")))
	})
})
