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
// E1 to E3 are the operator's side, against the real API server and database. E4 to E6 are the agent's side,
// with the fake model (test/fakemodel/scripts/stories-env.yaml): a preset that a Default-level agent gets with
// no human, a request for "*" that waits for a person and becomes active once approved, and a host without a
// route that the egress gateway refuses (E5, pending on OpenShell: see the spec).
//
// Not on kind (ADR 0129 decision 14, open): a page fetched through "*", a pip install through the gateway and
// the replay of a restored sandbox. Those clients send no actor token on OpenShell, the driver of this suite,
// so the gateway refuses them with no_token; and a "*" route dials with a URL policy that refuses every
// in-cluster address, so a fake public host in the cluster cannot stand in for the internet. The gateway's
// part of those paths is covered by internal/gateway/egress (index link rewrite, pattern routes, block routes)
// and the replay by internal/agentd.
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

	// Pending on OpenShell (ADR 0129 decision 14, open): the sandbox reaches the egress gateway only with a
	// GitHub read grant and only from git and the harness (reconciler.go, EgressRule), and only git carries
	// the actor token. A non-git client of an agent without a code host gets a connection error before the
	// gateway decides. The kind run of 2026-12-01 observed exactly that ("the gateway could not be reached").
	PIt("E5. refuses a host without a route at the egress gateway (no_route, or no_token while the agent has no identity)", func(ctx SpecContext) {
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
		_, err = c.Approvals.Approve(ctx, &approvalv1alpha1.ApproveRequest{OrgId: org, ApprovalId: ap.GetId(), ArgsSha256: ap.GetArgsSha256()})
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
})
