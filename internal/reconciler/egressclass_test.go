// SPDX-License-Identifier: Apache-2.0

package reconciler_test

import (
	"context"
	"log/slog"

	"github.com/jackc/pgx/v5/pgtype"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/stateracloud/koinon/internal/db/store"
	"github.com/stateracloud/koinon/internal/egressclass"
	"github.com/stateracloud/koinon/internal/execution"
	"github.com/stateracloud/koinon/internal/gateway"
	"github.com/stateracloud/koinon/internal/gateway/route"
	"github.com/stateracloud/koinon/internal/harness"
	"github.com/stateracloud/koinon/internal/prices"
	"github.com/stateracloud/koinon/internal/reconciler"
	"github.com/stateracloud/koinon/internal/testing/fakebackend"
	"github.com/stateracloud/koinon/pricing"
)

// The class of an agent (ADR 0139 decision 6, issue #2004). The reconciler writes the home mark, and nothing
// reads the class for a route or a policy yet: the class and the mark change nothing for a running agent.
var _ = Describe("the home mark of the egress class", func() {
	var (
		backend *fakebackend.Backend
		r       *reconciler.Reconciler
		org     pgtype.UUID
		user    pgtype.UUID
	)

	BeforeEach(func(ctx SpecContext) {
		backend = fakebackend.New()
		kube := fake.NewClientset()
		var err error
		r, err = reconciler.New(pool, backend, &fakeModelGateway{}, reconciler.KubeSecrets{Client: kube, Namespace: namespace}, reconciler.Config{
			KeepWarmPerOrg: 2,
			Prices:         prices.NewResolver(pricing.Embedded()),
			Gateway:        reconciler.Endpoint{Host: "koinon-gateway.koinon.svc", Port: 8080},
			Keys:           ring,
			ProviderKeys:   reconciler.KubeProviderKeys{Client: kube, Namespace: namespace, Name: "koinon-gateway-providers"},
			ProviderKeyDir: "/secrets/providers",
			URLPolicy:      testPolicy,
			Harnesses:      map[string]reconciler.Harness{harness.OpenCode: {Image: image}},
			Logger:         slog.New(slog.DiscardHandler),
		})
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(r.Close)
		org, user = newOrg(ctx)
		addProvider(ctx, org, user, "upstream", "", "fake")
	})

	pass := func(ctx context.Context) {
		GinkgoHelper()
		Expect(r.ReconcileAll(ctx)).To(Succeed())
	}
	row := func(ctx context.Context, agent pgtype.UUID) store.AgentSandbox {
		GinkgoHelper()
		sb, err := q.GetAgentSandbox(ctx, store.GetAgentSandboxParams{OrgID: org, AgentID: agent})
		Expect(err).NotTo(HaveOccurred())
		return sb
	}

	// running is what a running agent gets from a pass: its sandbox spec and its part of the gateway state.
	type running struct {
		spec   execution.SandboxSpec
		keys   []gateway.Key
		routes []route.Route
		tools  []gateway.ToolGrant
		limits []gateway.Limit
	}
	runningOf := func(ctx context.Context, a store.Agent) running {
		GinkgoHelper()
		names := execution.AgentObjectNames(org.Bytes, a.ID.Bytes)
		spec, ok := backend.Spec(execution.WorkspaceName(org.Bytes), names.Sandbox)
		Expect(ok).To(BeTrue(), "the agent has a sandbox")
		u := (&fakeModelGateway{}).last()
		name := execution.UUIDString(a.ID.Bytes)
		out := running{spec: spec}
		for _, k := range u.Keys {
			if k.Agent.Name == name {
				out.keys = append(out.keys, k)
			}
		}
		for _, rt := range u.EgressRoutes {
			if rt.Agent == name {
				out.routes = append(out.routes, rt)
			}
		}
		for ref, tools := range u.Tools {
			if ref.Name == name {
				out.tools = append(out.tools, tools...)
			}
		}
		for ref, l := range u.Limits {
			if ref.Name == name {
				out.limits = append(out.limits, l)
			}
		}
		Expect(out.keys).NotTo(BeEmpty(), "the agent has a key in the gateway state")
		return out
	}

	It("marks the home of an agent when a source reaches its sandbox, and keeps the mark after the source ends", func(ctx SpecContext) {
		dm := newAgentWithConfig(ctx, org, user, `{"instructions":"help","triggers":[{"id":"dm","type":"direct_message","instruction":"answer"}]}`)
		plain := newAgent(ctx, org, user)
		pass(ctx)
		Expect(egressclass.HomeOfRow(row(ctx, dm.ID))).To(Equal(egressclass.HomeHeld), "a first home with a source")
		Expect(egressclass.HomeOfRow(row(ctx, plain.ID))).To(Equal(egressclass.HomeClean), "a first, empty home with no source")

		setConfig := func(config string) {
			GinkgoHelper()
			_, err := pool.Exec(ctx, `UPDATE agent_versions v SET config = $3 FROM agents a
				WHERE a.org_id = $1 AND a.id = $2 AND v.org_id = a.org_id AND v.id = a.active_version_id`, org, plain.ID, config)
			Expect(err).NotTo(HaveOccurred())
		}
		By("the agent gets a source while its sandbox runs")
		generation := row(ctx, plain.ID).HomeGeneration
		setConfig(`{"instructions":"help","triggers":[{"id":"dm","type":"direct_message","instruction":"answer"}]}`)
		pass(ctx)
		Expect(row(ctx, plain.ID).HomeGeneration).To(Equal(generation), "the same home")
		Expect(egressclass.HomeOfRow(row(ctx, plain.ID))).To(Equal(egressclass.HomeHeld))

		By("the source ends")
		setConfig(`{"instructions":"help"}`)
		pass(ctx)
		Expect(row(ctx, plain.ID).HomeGeneration).To(Equal(generation), "the same home")
		Expect(egressclass.HomeOfRow(row(ctx, plain.ID))).To(Equal(egressclass.HomeHeld), "the home keeps what the agent read")
	})

	// The reconciler marks the home from the same sources as the API (egressclass.SourcesOf of the active version
	// and the links), so a source that only the API counted could end with the home left clean. Each source kind
	// that Koinon stores today: a registry connection (issue #2005) and a shared memory (ADR 0033) do not exist yet.
	DescribeTable("marks the home for each source of private data that Koinon stores",
		func(ctx SpecContext, config string, link func(ctx context.Context, agent store.Agent) func(ctx context.Context)) {
			a := newAgent(ctx, org, user)
			pass(ctx)
			Expect(egressclass.HomeOfRow(row(ctx, a.ID))).To(Equal(egressclass.HomeClean), "a first, empty home with no source")
			generation := row(ctx, a.ID).HomeGeneration

			unlink := func(context.Context) {}
			if config != "" {
				_, err := pool.Exec(ctx, `UPDATE agent_versions v SET config = $3 FROM agents a
					WHERE a.org_id = $1 AND a.id = $2 AND v.org_id = a.org_id AND v.id = a.active_version_id`, org, a.ID, config)
				Expect(err).NotTo(HaveOccurred())
			}
			if link != nil {
				unlink = link(ctx, a)
			}
			pass(ctx)
			Expect(row(ctx, a.ID).HomeGeneration).To(Equal(generation), "the same home")
			Expect(egressclass.HomeOfRow(row(ctx, a.ID))).To(Equal(egressclass.HomeHeld))

			By("the source ends")
			if config != "" {
				_, err := pool.Exec(ctx, `UPDATE agent_versions v SET config = '{"instructions":"help"}' FROM agents a
					WHERE a.org_id = $1 AND a.id = $2 AND v.org_id = a.org_id AND v.id = a.active_version_id`, org, a.ID)
				Expect(err).NotTo(HaveOccurred())
			}
			unlink(ctx)
			pass(ctx)
			Expect(egressclass.HomeOfRow(row(ctx, a.ID))).To(Equal(egressclass.HomeHeld), "the home keeps what the agent read")
		},
		Entry("a code-host grant", `{"instructions":"help","grants":[{"connector":"github","scopes":["contents:read"],"preset":"read"}]}`, nil),
		Entry("the direct_message trigger", `{"instructions":"help","triggers":[{"id":"dm","type":"direct_message","instruction":"answer"}]}`, nil),
		Entry("an org MCP server, also one that says it exposes no private data and allows no tool", "", func(ctx context.Context, a store.Agent) func(context.Context) {
			var server pgtype.UUID
			Expect(pool.QueryRow(ctx, `INSERT INTO mcp_servers (org_id, id, name, url, exposes_private_data, created_by)
				VALUES ($1, uuidv7(), 'crm', 'https://crm.example.test/mcp', false, $2) RETURNING id`, org, user).Scan(&server)).To(Succeed())
			Expect(q.InsertAgentMCPServer(ctx, store.InsertAgentMCPServerParams{OrgID: org, AgentID: a.ID, ServerID: server, Tools: []string{}})).To(Succeed())
			return func(ctx context.Context) {
				_, err := pool.Exec(ctx, `DELETE FROM agent_mcp_servers WHERE org_id = $1 AND agent_id = $2`, org, a.ID)
				Expect(err).NotTo(HaveOccurred())
			}
		}),
		Entry("a remote agent", "", func(ctx context.Context, a store.Agent) func(context.Context) {
			var remote pgtype.UUID
			Expect(pool.QueryRow(ctx, `INSERT INTO remote_agents (org_id, id, name, card_url, card_hash, card, created_by)
				VALUES ($1, uuidv7(), 'helper', 'https://helper.example.test/card', repeat('0', 64), '{}', $2) RETURNING id`, org, user).Scan(&remote)).To(Succeed())
			Expect(q.InsertAgentRemoteAgent(ctx, store.InsertAgentRemoteAgentParams{OrgID: org, AgentID: a.ID, RemoteAgentID: remote})).To(Succeed())
			return func(ctx context.Context) {
				_, err := pool.Exec(ctx, `DELETE FROM agent_remote_agents WHERE org_id = $1 AND agent_id = $2`, org, a.ID)
				Expect(err).NotTo(HaveOccurred())
			}
		}),
	)

	It("changes nothing for a running agent: its sandbox spec and its gateway state stay the same whatever the class", func(ctx SpecContext) {
		for _, config := range []string{
			`{"instructions":"help","triggers":[{"id":"dm","type":"direct_message","instruction":"answer"}]}`,
			`{"instructions":"help"}`,
		} {
			a := newAgentWithConfig(ctx, org, user, config)
			pass(ctx)
			before := runningOf(ctx, a)

			By("an admin makes the agent stricter")
			_, err := q.SetAgentEgressClassStrict(ctx, store.SetAgentEgressClassStrictParams{OrgID: org, ID: a.ID, Strict: true})
			Expect(err).NotTo(HaveOccurred())
			pass(ctx)
			Expect(runningOf(ctx, a)).To(Equal(before), config)

			By("the home mark says that the home held private data, then that Koinon cannot tell")
			for _, held := range []any{true, nil} {
				_, err = pool.Exec(ctx, `UPDATE agent_sandboxes SET private_data_held = $3 WHERE org_id = $1 AND agent_id = $2`, org, a.ID, held)
				Expect(err).NotTo(HaveOccurred())
				pass(ctx)
				Expect(runningOf(ctx, a)).To(Equal(before), config)
			}
		}
	})
})
