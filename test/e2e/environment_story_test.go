// SPDX-License-Identifier: Apache-2.0

package e2e_test

import (
	"context"
	"os"
	"strings"

	connect "connectrpc.com/connect/v2"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	agentv1alpha1 "github.com/stateracloud/koinon/internal/gen/koinon/agent/v1alpha1"
	templatev1alpha1 "github.com/stateracloud/koinon/internal/gen/koinon/template/v1alpha1"
	"github.com/stateracloud/koinon/test/e2e/e2eclient"
)

// The operator's side of the agent environment on the kind install (ADR 0129, issue #616).
//
// This part of the story needs no model: it runs against the real API server and database of the install.
// The agent's side (a research agent that fetches a public page through "*", a host that stays denied, and a
// request for "*" that asks a human through the approval flow) needs a fake public host and a model script
// that calls environment_request. Both are open work: see the hand-back of the lane and ADR 0129.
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
		agent = created.GetAgent().GetId()
		DeferCleanup(func(ctx context.Context) {
			_, _ = c.Agents.ArchiveAgent(ctx, &agentv1alpha1.ArchiveAgentRequest{OrgId: org, AgentId: agent})
		})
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

	It("E2. refuses * while the platform did not enable it, a private host and a secret-looking variable", func(ctx SpecContext) {
		for name, req := range map[string]*agentv1alpha1.SetAgentEnvironmentRequest{
			"*":        {Level: "custom", Hosts: []string{"*"}},
			"private":  {Level: "custom", Hosts: []string{"10.0.0.1"}},
			"secret":   {Level: "default", Env: []*agentv1alpha1.EnvironmentVar{{Name: "API_TOKEN", Value: "koinon_test_not-a-real-token"}}},
			"unrestr.": {Level: "unrestricted"},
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
})
