// SPDX-License-Identifier: Apache-2.0

package reconciler_test

import (
	"context"
	"errors"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/stateracloud/koinon/internal/db/store"
	"github.com/stateracloud/koinon/internal/execution"
	"github.com/stateracloud/koinon/internal/execution/substrate"
	"github.com/stateracloud/koinon/internal/execution/substrate/actornames"
	"github.com/stateracloud/koinon/internal/execution/substrate/fakeate"
	"github.com/stateracloud/koinon/internal/gateway"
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
		m     *reconciler.Metrics
		gw    *fakeModelGateway
		prov  *flakyProvisioner
	}
	var (
		cl     *fakeate.Cluster
		ctlAdm ateapiv1.ControlClient
		org    pgtype.UUID
		user   pgtype.UUID
	)
	principal := func(ns, sa string) string { return "system:serviceaccount:" + ns + ":" + sa }
	member := func(ns, sa string) string { return "user:" + principal(ns, sa) }
	// newInstall starts an install in namespace ns. An empty mark is an install from before issue #1548: no owner, the
	// legacy atespace name, no provisioner (the atespace exists, see makeLegacy).
	var newInstall func(ctx context.Context, ns, mark string) *install
	// checkpoints turns on the home checkpoints of the installs that newInstall starts after it is set.
	var checkpoints bool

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
	// baseline is look, taken once no actor of the atespace is RESUMING any more: the fake moves an actor to
	// RUNNING after a delay, so a snapshot taken during the move would differ from a later one with no other change.
	baseline := func(ctx context.Context, atespace string) snapshot {
		GinkgoHelper()
		var s snapshot
		Eventually(func(g Gomega) {
			s = look(ctx, atespace)
			for n, st := range s.states {
				g.Expect(st).NotTo(Equal(ateapiv1.ActorState_ACTOR_STATE_RESUMING), n)
			}
		}).WithContext(ctx).Should(Succeed())
		return s
	}

	BeforeEach(func(ctx SpecContext) {
		checkpoints = false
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

		// One Secret store per namespace: an upgrade keeps the install's key Secrets, a restore has its own.
		secrets := map[string]*fake.Clientset{}
		newInstall = func(ctx context.Context, ns, mark string) *install {
			GinkgoHelper()
			if secrets[ns] == nil {
				secrets[ns] = fake.NewClientset()
			}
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
			owner := ""
			var p substrate.Provisioner
			fp := &flakyProvisioner{Provisioner: prov}
			if mark != "" {
				owner = execution.OwnerID(mark)
				p = fp
			}
			m := reconciler.NewMetrics(nil)
			gw := &fakeModelGateway{}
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
				Provisioner:       p,
				Owner:             owner,
			})
			r, err := reconciler.New(pool, execution.WithoutEgress(d), gw,
				reconciler.KubeSecrets{Client: secrets[ns], Namespace: namespace}, reconciler.Config{
					InstallOwner:   owner,
					Metrics:        m,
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
					Checkpoints:    checkpoints,
					Logger:         slog.New(slog.NewTextHandler(GinkgoWriter, &slog.HandlerOptions{Level: slog.LevelDebug})),
				})
			Expect(err).NotTo(HaveOccurred())
			return &install{r: r, owner: owner, m: m, gw: gw, prov: fp}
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
		before := baseline(ctx, nameA)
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
		before := baseline(ctx, nameA)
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

	// makeLegacy makes the org's atespace of the form from before issue #1548, with the policy the old provisioner
	// wrote for the install in namespace ns.
	makeLegacy := func(ctx context.Context, ns string) string {
		GinkgoHelper()
		name := execution.WorkspaceName(org.Bytes)
		_, err := ctlAdm.CreateAtespace(ctx, &ateapiv1.CreateAtespaceRequest{Atespace: &ateapiv1.Atespace{Metadata: &ateapiv1.ResourceMetadata{Name: name}}})
		Expect(err).NotTo(HaveOccurred())
		_, err = ctlAdm.CreateAtespaceAccessPolicy(ctx, &ateapiv1.CreateAtespaceAccessPolicyRequest{
			Atespace: &ateapiv1.ObjectRef{Name: name},
			AccessPolicy: &ateapiv1.AccessPolicy{
				Metadata: &ateapiv1.ResourceMetadata{Name: substrateauthz.PolicyName},
				Bindings: []*ateapiv1.Binding{
					{Role: "editor", Members: []string{member(ns, "koinon-reconciler")}},
					{Role: "viewer", Members: []string{member(ns, "koinon-agentd")}},
				},
			},
		})
		Expect(err).NotTo(HaveOccurred())
		return name
	}

	Describe("an upgrade from the atespace name without the owner", func() {
		var (
			legacy string
			agent  store.Agent
			old    *install
		)
		BeforeEach(func(ctx SpecContext) {
			legacy = makeLegacy(ctx, "koinon")
			old = newInstall(ctx, "koinon", "")
			agent = newAgent(ctx, org, user)
			Expect(old.r.ReconcileAll(ctx)).To(Succeed())
			Expect(sandboxRow(ctx, agent.ID).Workspace).To(Equal(legacy))
			Expect(look(ctx, legacy).actors).To(HaveLen(1))
		})

		It("moves the row to the atespace with the owner and leaves the legacy atespace as it is (issue #1563)", func(ctx SpecContext) {
			before := baseline(ctx, legacy)
			a := newInstall(ctx, "koinon", markA)
			Expect(a.r.ReconcileAll(ctx)).To(Succeed())
			name := execution.InstallWorkspaceName(a.owner, org.Bytes)
			Expect(sandboxRow(ctx, agent.ID).Workspace).To(Equal(name))
			Expect(look(ctx, name).actors).To(HaveLen(1), "the sandbox is made in the new atespace")
			Expect(look(ctx, legacy)).To(Equal(before), "no call touches the legacy atespace")
			Expect(cl.Calls("DeleteAtespace")).To(BeZero())
		})

		// completeCheckpoint plays koinon-agentd's writer: a complete checkpoint of the row's home generation.
		completeCheckpoint := func(ctx context.Context) store.HomeCheckpoint {
			GinkgoHelper()
			Eventually(func(g Gomega) {
				_ = old.r.ReconcileAll(ctx)
				g.Expect(sandboxRow(ctx, agent.ID).State).To(Equal(store.SandboxStateReady))
			}).WithContext(ctx).Should(Succeed())
			sb := sandboxRow(ctx, agent.ID)
			Expect(sb.HomeGeneration.String).NotTo(BeEmpty())
			_, err := q.RequestHomeCheckpoint(ctx, store.RequestHomeCheckpointParams{
				OrgID: org, AgentID: agent.ID, Reason: store.CheckpointReasonHourly, SandboxID: sb.SandboxID.String, Generation: sb.HomeGeneration.String,
			})
			Expect(err).NotTo(HaveOccurred())
			cp, err := q.ClaimHomeCheckpoint(ctx, store.ClaimHomeCheckpointParams{OrgID: org, LeaseSeconds: 60})
			Expect(err).NotTo(HaveOccurred())
			cp, err = q.CompleteHomeCheckpoint(ctx, store.CompleteHomeCheckpointParams{
				OrgID: org, ID: cp.ID, SnapshotID: pgtype.Text{String: "k" + cp.ID.String(), Valid: true},
				SizeBytes: pgtype.Int8{Int64: 10, Valid: true}, Generation: sb.HomeGeneration.String,
			})
			Expect(err).NotTo(HaveOccurred())
			return cp
		}

		It("points the moved row's restore at the newest complete checkpoint of its home, before the sandbox is made", func(ctx SpecContext) {
			cp := completeCheckpoint(ctx)
			Expect(sandboxRow(ctx, agent.ID).RestoreCheckpointID.Valid).To(BeFalse())
			checkpoints = true
			a := newInstall(ctx, "koinon", markA)
			Expect(a.r.ReconcileAll(ctx)).To(Succeed())
			row := sandboxRow(ctx, agent.ID)
			Expect(row.Workspace).To(Equal(execution.InstallWorkspaceName(a.owner, org.Bytes)))
			Expect(row.RestoreCheckpointID).To(Equal(cp.ID), "the first run in the new sandbox restores the home")
			Expect(row.HomeGeneration.String).To(Equal(cp.Generation), "the home keeps its generation")
		})

		It("starts a moved row with no restore when its home has no complete checkpoint", func(ctx SpecContext) {
			checkpoints = true
			a := newInstall(ctx, "koinon", markA)
			Expect(a.r.ReconcileAll(ctx)).To(Succeed())
			row := sandboxRow(ctx, agent.ID)
			Expect(row.Workspace).To(Equal(execution.InstallWorkspaceName(a.owner, org.Bytes)))
			Expect(row.RestoreCheckpointID.Valid).To(BeFalse())
		})

		It("keeps the agent's key in the gateway state while the provisioner is down, and moves the row when it is back", func(ctx SpecContext) {
			key := sandboxRow(ctx, agent.ID).GatewayKeyID
			Expect(key.Valid).To(BeTrue())
			a := newInstall(ctx, "koinon", markA)
			a.prov.fail.Store(true)
			_ = a.r.ReconcileAll(ctx)
			Expect(a.gw.appliedCount()).To(BeNumerically(">", 0), "the pass applied the gateway state")
			Expect(keyIDs(a.gw.last())).To(ContainElement(key.String), "the recorded key is not revoked by omission")
			row := sandboxRow(ctx, agent.ID)
			Expect(row.Workspace).To(Equal(legacy), "the row waits for the provisioner")
			Expect(row.Message).To(ContainSubstring("provisioner"))

			a.prov.fail.Store(false)
			Expect(a.r.ReconcileAll(ctx)).To(Succeed())
			Expect(sandboxRow(ctx, agent.ID).Workspace).To(Equal(execution.InstallWorkspaceName(a.owner, org.Bytes)))
			Expect(keyIDs(a.gw.last())).To(ContainElement(key.String))
		})
	})

	It("goes on when the atespace was made again under its name, and records it", func(ctx SpecContext) {
		a := newInstall(ctx, "koinon", markA)
		agent := newAgent(ctx, org, user)
		Expect(a.r.ReconcileAll(ctx)).To(Succeed())
		name := execution.InstallWorkspaceName(a.owner, org.Bytes)
		recorded, err := q.GetOrgWorkspace(ctx, org)
		Expect(err).NotTo(HaveOccurred())

		By("an operator deletes the atespace with its actors and templates")
		actors, err := ctlAdm.ListActors(ctx, &ateapiv1.ListActorsRequest{Atespace: name})
		Expect(err).NotTo(HaveOccurred())
		for _, x := range actors.GetActors() {
			_, err := ctlAdm.DeleteActor(ctx, &ateapiv1.DeleteActorRequest{Actor: &ateapiv1.ObjectRef{Atespace: name, Name: x.GetMetadata().GetName()}})
			Expect(err).NotTo(HaveOccurred())
		}
		for _, t := range cl.Templates(name) {
			_, err := ctlAdm.DeleteActorTemplate(ctx, &ateapiv1.DeleteActorTemplateRequest{ActorTemplate: &ateapiv1.ObjectRef{Atespace: name, Name: t}})
			Expect(err).NotTo(HaveOccurred())
		}
		_, err = ctlAdm.DeleteAtespace(ctx, &ateapiv1.DeleteAtespaceRequest{Atespace: &ateapiv1.ObjectRef{Name: name}})
		Expect(err).NotTo(HaveOccurred())

		By("the next pass makes it again and goes on")
		Expect(a.r.ReconcileAll(ctx)).To(Succeed())
		again, err := q.GetOrgWorkspace(ctx, org)
		Expect(err).NotTo(HaveOccurred())
		Expect(again.Workspace).To(Equal(name))
		Expect(again.WorkspaceID).NotTo(Equal(recorded.WorkspaceID))
		Expect(testutil.ToFloat64(a.m.AtespacesRecreated)).To(Equal(1.0))
		row := sandboxRow(ctx, agent.ID)
		Expect(row.State).NotTo(Equal(store.SandboxStateReady), "the new sandbox is not ready in the same pass")
		Expect(row.Reason).To(Equal(reconciler.AtespaceRecreatedReason))
		Expect(look(ctx, name).actors).To(HaveLen(1), "the sandbox is made again")

		By("a pass with the same UID counts nothing more")
		Expect(a.r.ReconcileAll(ctx)).To(Succeed())
		Expect(testutil.ToFloat64(a.m.AtespacesRecreated)).To(Equal(1.0))
	})
})

// flakyProvisioner is a provisioner that is unreachable while fail is set.
type flakyProvisioner struct {
	*substrateauthz.Provisioner
	fail atomic.Bool
}

func (f *flakyProvisioner) EnsureAtespace(ctx context.Context, name string) error {
	if f.fail.Load() {
		return errors.New("ask the provisioner: connection refused")
	}
	return f.Provisioner.EnsureAtespace(ctx, name)
}

func keyIDs(s gateway.State) []string {
	out := make([]string, 0, len(s.Keys))
	for _, k := range s.Keys {
		out = append(out, k.ID)
	}
	return out
}
