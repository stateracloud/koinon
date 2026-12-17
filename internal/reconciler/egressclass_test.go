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
