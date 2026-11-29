// SPDX-License-Identifier: Apache-2.0

package reconciler_test

import (
	"context"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/stateracloud/koinon/internal/db/store"
	"github.com/stateracloud/koinon/internal/execution"
	"github.com/stateracloud/koinon/internal/execution/substrate"
	"github.com/stateracloud/koinon/internal/execution/substrate/actornames"
	"github.com/stateracloud/koinon/internal/execution/substrate/fakeate"
	ateapiv1 "github.com/stateracloud/koinon/internal/gen/substrate/ateapi/v1"
	"github.com/stateracloud/koinon/internal/harness"
	"github.com/stateracloud/koinon/internal/prices"
	"github.com/stateracloud/koinon/internal/reconciler"
	"github.com/stateracloud/koinon/internal/substrateauthz"
	"github.com/stateracloud/koinon/pricing"
)

// Issue #1548: a restored install next to the live install on one Substrate. Two installs (two namespaces, so two
// sets of principals) read the same database rows here, which is what a restore from a backup gives the second one.
// The fake enforces Substrate's access model, so the provisioner's refusal and the driver's owner guard are real.
var _ = Describe("Two installs on one Substrate (issue #1548)", func() {
	const (
		markA     = "koinon_test_not-a-real-mark-a"
		markB     = "koinon_test_not-a-real-mark-b"
		bootstrap = "system:serviceaccount:ate-system:ate-client"
	)
	type install struct {
		r     *reconciler.Reconciler
		owner string
	}
	var (
		cl     *fakeate.Cluster
		ctlAdm ateapiv1.ControlClient
		org    pgtype.UUID
		user   pgtype.UUID
	)
	principal := func(ns, sa string) string { return "system:serviceaccount:" + ns + ":" + sa }
	member := func(ns, sa string) string { return "user:" + principal(ns, sa) }
	var newInstall func(ctx context.Context, ns, mark string) *install

	// atespaceOf is the policy and the actors of an atespace as the admin sees them, for a before and after.
	type snapshot struct {
		policyVersion int64
		actors        map[string]int64 // actor name to its version
		states        map[string]ateapiv1.ActorState
		templates     map[string]string // actor name to its template
	}
	look := func(ctx context.Context, atespace string) snapshot {
		GinkgoHelper()
		s := snapshot{actors: map[string]int64{}, states: map[string]ateapiv1.ActorState{}, templates: map[string]string{}}
		p, err := ctlAdm.GetAtespaceAccessPolicy(ctx, &ateapiv1.GetAtespaceAccessPolicyRequest{Atespace: &ateapiv1.ObjectRef{Name: atespace}, Name: "default"})
		Expect(err).NotTo(HaveOccurred())
		s.policyVersion = p.GetMetadata().GetVersion()
		list, err := ctlAdm.ListActors(ctx, &ateapiv1.ListActorsRequest{Atespace: atespace})
		Expect(err).NotTo(HaveOccurred())
		for _, a := range list.GetActors() {
			n := a.GetMetadata().GetName()
			s.actors[n] = a.GetMetadata().GetVersion()
			s.states[n] = a.GetStatus().GetState()
			s.templates[n] = a.GetActorTemplate().GetName()
		}
		return s
	}

	BeforeEach(func(ctx SpecContext) {
		cl = fakeate.New()
		cl.EnforceAuthz(bootstrap)
		control, router, err := cl.Start()
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(cl.Stop)
		DeferCleanup(control.Close)
		DeferCleanup(router.Close)
		adm, err := cl.ControlAs(bootstrap)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(adm.Close)
		ctlAdm = ateapiv1.NewControlClient(adm)
		org, user = newOrg(ctx)
		addProvider(ctx, org, user, "upstream", "", "fake")

		newInstall = func(ctx context.Context, ns, mark string) *install {
			GinkgoHelper()
			pc, err := cl.ControlAs(principal(ns, "koinon-provisioner"))
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(pc.Close)
			_, err = substrateauthz.EnsureGlobalMember(ctx, ctlAdm, substrateauthz.RoleOwner, member(ns, "koinon-provisioner"))
			Expect(err).NotTo(HaveOccurred())
			prov := &substrateauthz.Provisioner{
				Control: ateapiv1.NewControlClient(pc),
				Editors: []string{member(ns, "koinon-reconciler")}, Viewers: []string{member(ns, "koinon-agentd")},
			}
			rc, err := cl.ControlAs(principal(ns, "koinon-reconciler"))
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(rc.Close)
			owner := execution.OwnerID(mark)
			d := substrate.New(rc, router, substrate.Config{
				PollInterval: 5 * time.Millisecond, GuestReadyTimeout: 2 * time.Second, DrainTimeout: 200 * time.Millisecond,
				GatewayRoutes: []substrate.GatewayRoute{substrate.ModelRoute(fakeate.GatewayHost, fakeate.GatewayPort)},
				CodeHostEgressRoute: func() *substrate.GatewayRoute {
					r := substrate.EgressRoute(fakeate.GatewayHost, fakeate.EgressPort)
					return &r
				}(),
				GuestSigner:       fakeate.Signer(),
				RuntimeClassTiers: map[string]harness.Tier{"kata": harness.TierVM},
				ActorNames:        actornames.New(pool),
				Provisioner:       prov,
				Owner:             owner,
			})
			r, err := reconciler.New(pool, execution.WithoutEgress(d), &fakeModelGateway{},
				reconciler.KubeSecrets{Client: fake.NewClientset(), Namespace: namespace}, reconciler.Config{
					InstallOwner:   owner,
					Prices:         prices.NewResolver(pricing.Embedded()),
					Gateway:        reconciler.Endpoint{Host: "koinon-gateway.koinon.svc", Port: 8080},
					Egress:         &reconciler.Endpoint{Host: fakeate.GatewayHost, Port: fakeate.EgressPort},
					GitHub:         fixedTokens{},
					Keys:           ring,
					ProviderKeys:   reconciler.KubeProviderKeys{Client: fake.NewClientset(), Namespace: namespace, Name: "koinon-gateway-providers"},
					ProviderKeyDir: "/secrets/providers",
					URLPolicy:      testPolicy,
					Harnesses: map[string]reconciler.Harness{
						harness.OpenCode: {Image: substrateImage, Binaries: reconciler.DefaultBinaries[harness.OpenCode]},
					},
					RuntimeClassName: "kata",
					MCPAckWait:       300 * time.Millisecond, MCPAckPoll: 20 * time.Millisecond,
					KeepWarmPerOrg: 2,
					Logger:         slog.New(slog.NewTextHandler(GinkgoWriter, &slog.HandlerOptions{Level: slog.LevelDebug})),
				})
			Expect(err).NotTo(HaveOccurred())
			return &install{r: r, owner: owner}
		}
	})

	sandboxRow := func(ctx context.Context, agent pgtype.UUID) store.AgentSandbox {
		GinkgoHelper()
		sb, err := q.GetAgentSandbox(ctx, store.GetAgentSandboxParams{OrgID: org, AgentID: agent})
		Expect(err).NotTo(HaveOccurred())
		return sb
	}

	It("names the atespace of an org with the owner, and records the UID", func(ctx SpecContext) {
		a := newInstall(ctx, "koinon", markA)
		agent := newAgent(ctx, org, user)
		Expect(a.r.ReconcileAll(ctx)).To(Succeed())
		want := execution.InstallWorkspaceName(a.owner, org.Bytes)
		row, err := q.GetOrgWorkspace(ctx, org)
		Expect(err).NotTo(HaveOccurred())
		Expect(row.Workspace).To(Equal(want))
		Expect(row.WorkspaceID).NotTo(BeEmpty())
		Expect(sandboxRow(ctx, agent.ID).Workspace).To(Equal(want))
	})

	It("a restored install with its own mark makes its own atespace and sandboxes, and leaves the live install's alone", func(ctx SpecContext) {
		a := newInstall(ctx, "koinon", markA)
		agent := newAgent(ctx, org, user)
		Expect(a.r.ReconcileAll(ctx)).To(Succeed())
		nameA := execution.InstallWorkspaceName(a.owner, org.Bytes)
		before := look(ctx, nameA)
		Expect(before.actors).To(HaveLen(1))
		Expect(sandboxRow(ctx, agent.ID).Workspace).To(Equal(nameA))

		By("the restored install reads the live install's rows and is released")
		b := newInstall(ctx, "koinon-restore", markB)
		Expect(b.owner).NotTo(Equal(a.owner))
		Expect(b.r.ReconcileAll(ctx)).To(Succeed())

		nameB := execution.InstallWorkspaceName(b.owner, org.Bytes)
		Expect(nameB).NotTo(Equal(nameA))
		Expect(sandboxRow(ctx, agent.ID).Workspace).To(Equal(nameB), "the row moved to the restored install's atespace")
		afterB := look(ctx, nameB)
		Expect(afterB.actors).To(HaveLen(1), "the restored install made its own actor")

		By("the live install's actor, its template and its policy are as they were")
		after := look(ctx, nameA)
		Expect(after).To(Equal(before))
	})

	It("a copy that holds the live install's mark is refused by Substrate's policy, and changes nothing there", func(ctx SpecContext) {
		a := newInstall(ctx, "koinon", markA)
		agent := newAgent(ctx, org, user)
		Expect(a.r.ReconcileAll(ctx)).To(Succeed())
		nameA := execution.InstallWorkspaceName(a.owner, org.Bytes)
		before := look(ctx, nameA)
		calls := map[string]int{}
		for _, m := range []string{"CreateActor", "DeleteActor", "SuspendActor", "ResumeActor", "UpdateAtespaceAccessPolicy", "CreateActorTemplate"} {
			calls[m] = cl.Calls(m)
		}

		By("the copy has the same mark, so the same names, and is released")
		b := newInstall(ctx, "koinon-restore", markA)
		for range 3 {
			Expect(b.r.ReconcileAll(ctx)).NotTo(Succeed(), "the pass fails: the atespace is another install's")
		}

		Expect(look(ctx, nameA)).To(Equal(before), "the live install's actors and policy are untouched")
		for m, n := range calls {
			Expect(cl.Calls(m)).To(Equal(n), m)
		}
		row := sandboxRow(ctx, agent.ID)
		Expect(row.State).To(Equal(store.SandboxStateError))
		Expect(row.Reason).To(Equal(reconciler.ForeignReason))
	})
})
