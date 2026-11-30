// SPDX-License-Identifier: Apache-2.0

package reconciler_test

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/prometheus/client_golang/prometheus/testutil"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	corev1client "k8s.io/client-go/kubernetes/typed/core/v1"
	k8stesting "k8s.io/client-go/testing"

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
	"github.com/stateracloud/koinon/internal/testing/racescale"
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
		// clean is the provisioner's clean-up of legacy atespaces as the install's reconciler calls it (issue #1563).
		clean *cleanerSpy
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
	// limitRange is the sandbox LimitRange writer of the installs that newInstall starts after it is set.
	var limitRange *reconciler.SandboxLimitRange
	// legacyGrace is the grace of the legacy atespace clean-up of the installs that newInstall starts after it is set.
	var legacyGrace time.Duration
	// legacyHold and legacyPace are the hold and the pace of that clean-up, set the same way.
	var legacyHold, legacyPace time.Duration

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
		limitRange = nil
		legacyGrace, legacyHold, legacyPace = -1, -1, time.Millisecond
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
				Owner: execution.OwnerID(mark),
			}
			rc, err := cl.ControlAs(principal(ns, "koinon-reconciler"))
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(rc.Close)
			owner := ""
			var p substrate.Provisioner
			fp := &flakyProvisioner{Provisioner: prov}
			spy := &cleanerSpy{inner: prov}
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
					InstallOwner:    owner,
					LegacyAtespaces: reconciler.LegacyAtespaces{Cleaner: spy, Grace: legacyGrace, Hold: legacyHold, Pace: legacyPace},
					Metrics:         m,
					Prices:          prices.NewResolver(pricing.Embedded()),
					Gateway:         reconciler.Endpoint{Host: "koinon-gateway.koinon.svc", Port: 8080},
					Egress:          &reconciler.Endpoint{Host: fakeate.GatewayHost, Port: fakeate.EgressPort},
					GitHub:          fixedTokens{},
					Keys:            ring,
					ProviderKeys:    reconciler.KubeProviderKeys{Client: fake.NewClientset(), Namespace: namespace, Name: "koinon-gateway-providers"},
					ProviderKeyDir:  "/secrets/providers",
					URLPolicy:       testPolicy,
					Harnesses: map[string]reconciler.Harness{
						harness.OpenCode: {Image: substrateImage, Binaries: reconciler.DefaultBinaries[harness.OpenCode]},
					},
					RuntimeClassName: "kata",
					MCPAckWait:       300 * time.Millisecond, MCPAckPoll: 20 * time.Millisecond,
					KeepWarmPerOrg: 2,
					Checkpoints:    checkpoints,
					LimitRange:     limitRange,
					Logger:         slog.New(slog.NewTextHandler(GinkgoWriter, &slog.HandlerOptions{Level: slog.LevelDebug})),
				})
			Expect(err).NotTo(HaveOccurred())
			return &install{r: r, owner: owner, m: m, gw: gw, prov: fp, clean: spy}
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
		By("as in prepare: the key stays, and after the pass that found it foreign, no actor and no forge binding")
		Expect(keyIDs(b.gw.last())).To(ContainElement(row.GatewayKeyID.String))
		Expect(actorsOf(b.gw.last(), agent.ID)).To(BeEmpty())
		Expect(credentialsOf(b.gw.last(), agent.ID)).To(BeEmpty())
	})

	// makeAtespace makes the atespace name with the policy the provisioner writes for the install in namespace ns.
	makeAtespace := func(ctx context.Context, name, ns string) {
		GinkgoHelper()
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
	}
	// makeLegacyOf makes the atespace of org o of the form from before issue #1548, with the policy the old
	// provisioner wrote for the install in namespace ns.
	makeLegacyOf := func(ctx context.Context, ns string, o pgtype.UUID) string {
		GinkgoHelper()
		name := execution.WorkspaceName(o.Bytes)
		makeAtespace(ctx, name, ns)
		return name
	}
	makeLegacy := func(ctx context.Context, ns string) string {
		GinkgoHelper()
		return makeLegacyOf(ctx, ns, org)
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

		It("gives a row whose move failed its key, but no actor and no forge binding", func(ctx SpecContext) {
			By("the old install's State carries the legacy actor")
			Eventually(func(g Gomega) {
				_ = old.r.ReconcileAll(ctx)
				g.Expect(actorsOf(old.gw.last(), agent.ID)).NotTo(BeEmpty())
			}).WithContext(ctx).Should(Succeed())
			key := sandboxRow(ctx, agent.ID).GatewayKeyID

			a := newInstall(ctx, "koinon", markA)
			a.prov.fail.Store(true)
			Expect(a.r.ReconcileAll(ctx)).NotTo(Succeed())
			state := a.gw.last()
			Expect(keyIDs(state)).To(ContainElement(key.String), "the plan keeps the key")
			Expect(actorsOf(state, agent.ID)).To(BeEmpty(), "no actor of the legacy atespace identifies the agent")
			Expect(credentialsOf(state, agent.ID)).To(BeEmpty(), "no forge binding for the agent")
		})

		It("makes at most one backend call per pass for the moved rows of two orgs while the provisioner is down", func(ctx SpecContext) {
			type moved struct{ org, agent pgtype.UUID }
			rows := []moved{{org, agent.ID}, {org, newAgent(ctx, org, user).ID}}
			org2, user2 := newOrg(ctx)
			addProvider(ctx, org2, user2, "upstream", "", "fake")
			makeLegacyOf(ctx, "koinon", org2)
			rows = append(rows, moved{org2, newAgent(ctx, org2, user2).ID}, moved{org2, newAgent(ctx, org2, user2).ID})
			Expect(old.r.ReconcileAll(ctx)).To(Succeed())
			workspaceOf := func(m moved) string {
				GinkgoHelper()
				sb, err := q.GetAgentSandbox(ctx, store.GetAgentSandboxParams{OrgID: m.org, AgentID: m.agent})
				Expect(err).NotTo(HaveOccurred())
				return sb.Workspace
			}
			for _, m := range rows {
				Expect(workspaceOf(m)).To(Equal(execution.WorkspaceName(m.org.Bytes)))
			}

			a := newInstall(ctx, "koinon", markA)
			a.prov.fail.Store(true)
			for range 2 {
				gets, provs := cl.Calls("GetAtespace"), a.prov.calls.Load()
				Expect(a.r.ReconcileAll(ctx)).NotTo(Succeed())
				Expect(cl.Calls("GetAtespace")-gets).To(BeNumerically("<=", 1), "at most one backend call in the pass")
				Expect(a.prov.calls.Load()-provs).To(BeNumerically("<=", 1), "at most one provisioner call in the pass")
			}
			for _, m := range rows {
				Expect(workspaceOf(m)).To(Equal(execution.WorkspaceName(m.org.Bytes)), "the rows wait for the provisioner")
			}
		})

		It("points the restore only at a checkpoint that koinon-agentd can see", func(ctx SpecContext) {
			older := completeCheckpoint(ctx)
			newer := completeCheckpoint(ctx)
			Expect(newer.ID).NotTo(Equal(older.ID))
			By("the newer checkpoint is from a higher ownership epoch than any run of the agent (ADR 0032)")
			_, err := pool.Exec(ctx, "UPDATE home_checkpoints SET epoch = 7 WHERE org_id = $1 AND id = $2", org, newer.ID)
			Expect(err).NotTo(HaveOccurred())
			visible, err := q.ListCompleteHomeCheckpoints(ctx, store.ListCompleteHomeCheckpointsParams{OrgID: org, AgentID: agent.ID, MaxRows: 5})
			Expect(err).NotTo(HaveOccurred())
			Expect(visible).NotTo(BeEmpty())
			Expect(visible[0].ID).To(Equal(older.ID))

			checkpoints = true
			a := newInstall(ctx, "koinon", markA)
			Expect(a.r.ReconcileAll(ctx)).To(Succeed())
			Expect(sandboxRow(ctx, agent.ID).RestoreCheckpointID).To(Equal(older.ID), "the restore list does not hide it")
		})

		It("releases a restore claim of the old sandbox when it moves the row", func(ctx SpecContext) {
			_, err := pool.Exec(ctx, "UPDATE agent_sandboxes SET restore_claimed_at = now() WHERE org_id = $1 AND agent_id = $2", org, agent.ID)
			Expect(err).NotTo(HaveOccurred())
			Expect(sandboxRow(ctx, agent.ID).RestoreClaimedAt.Valid).To(BeTrue())
			a := newInstall(ctx, "koinon", markA)
			Expect(a.r.ReconcileAll(ctx)).To(Succeed())
			row := sandboxRow(ctx, agent.ID)
			Expect(row.Workspace).To(Equal(execution.InstallWorkspaceName(a.owner, org.Bytes)))
			Expect(row.RestoreClaimedAt.Valid).To(BeFalse())
		})

		It("leaves the row of a draft or archived agent where it is, with no provisioner call, until the agent is active", func(ctx SpecContext) {
			drafted, err := q.ReturnAgentToDraft(ctx, store.ReturnAgentToDraftParams{OrgID: org, ID: agent.ID})
			Expect(err).NotTo(HaveOccurred())
			archived := newAgent(ctx, org, user)
			Expect(old.r.ReconcileAll(ctx)).To(Succeed())
			Expect(sandboxRow(ctx, archived.ID).Workspace).To(Equal(legacy))
			_, err = q.ArchiveAgent(ctx, store.ArchiveAgentParams{OrgID: org, ID: archived.ID})
			Expect(err).NotTo(HaveOccurred())
			before := baseline(ctx, legacy)

			a := newInstall(ctx, "koinon", markA)
			for range 2 {
				_ = a.r.ReconcileAll(ctx)
			}
			Expect(a.prov.calls.Load()).To(BeZero(), "no provisioner call for agents that are not active")
			Expect(sandboxRow(ctx, agent.ID).Workspace).To(Equal(legacy))
			Expect(sandboxRow(ctx, archived.ID).Workspace).To(Equal(legacy))
			Expect(look(ctx, legacy)).To(Equal(before), "no call touches the legacy atespace")
			Expect(actorsOf(a.gw.last(), agent.ID)).To(BeEmpty())

			By("the draft agent is active again: its row moves")
			_, err = q.ActivateAgent(ctx, store.ActivateAgentParams{OrgID: org, ID: agent.ID, VersionID: drafted.ActiveVersionID, ActivatedBy: user})
			Expect(err).NotTo(HaveOccurred())
			Expect(a.r.ReconcileAll(ctx)).To(Succeed())
			Expect(sandboxRow(ctx, agent.ID).Workspace).To(Equal(execution.InstallWorkspaceName(a.owner, org.Bytes)))
			Expect(sandboxRow(ctx, archived.ID).Workspace).To(Equal(legacy))
		})

		It("keeps the key of a row whose new atespace another install owns, and gives it no actor (as a sandbox job does)", func(ctx SpecContext) {
			Eventually(func(g Gomega) {
				_ = old.r.ReconcileAll(ctx)
				g.Expect(actorsOf(old.gw.last(), agent.ID)).NotTo(BeEmpty())
			}).WithContext(ctx).Should(Succeed())
			key := sandboxRow(ctx, agent.ID).GatewayKeyID
			By("another install holds the policy of this install's new atespace")
			makeAtespace(ctx, execution.InstallWorkspaceName(execution.OwnerID(markA), org.Bytes), "koinon-other")

			a := newInstall(ctx, "koinon", markA)
			Expect(a.r.ReconcileAll(ctx)).NotTo(Succeed())
			row := sandboxRow(ctx, agent.ID)
			Expect(row.Workspace).To(Equal(legacy), "the row is not moved")
			Expect(row.State).To(Equal(store.SandboxStateError))
			Expect(row.Reason).To(Equal(reconciler.ForeignReason))
			state := a.gw.last()
			Expect(keyIDs(state)).To(ContainElement(key.String), "the key is not revoked by omission")
			Expect(actorsOf(state, agent.ID)).To(BeEmpty())
			Expect(credentialsOf(state, agent.ID)).To(BeEmpty())
		})

		// The clean-up of the legacy atespaces (issue #1563): the install of this release removes the atespace of the
		// old form when its policy proves that it owns it, no sandbox row names it, and no old reconciler can still make
		// an actor in it.
		Describe("the clean-up of the legacy atespace (issue #1563)", func() {
			count := func(m *reconciler.Metrics, result string) float64 {
				return testutil.ToFloat64(m.LegacyAtespaces.WithLabelValues(result))
			}
			// sweep walks the orgs once, as a lead does every minute.
			sweep := func(ctx context.Context, a *install, run *reconciler.LegacyRunForTest) {
				GinkgoHelper()
				a.r.LegacySweepForTest(ctx, run)
			}
			// holds counts the hold records of the org; holdStart reads the start of its hold.
			holds := func(ctx context.Context) int {
				GinkgoHelper()
				var n int
				Expect(pool.QueryRow(ctx, "SELECT count(*) FROM legacy_atespace_holds WHERE org_id = $1", org).Scan(&n)).To(Succeed())
				return n
			}
			holdStart := func(ctx context.Context) time.Time {
				GinkgoHelper()
				var since time.Time
				Expect(pool.QueryRow(ctx, "SELECT empty_since FROM legacy_atespace_holds WHERE org_id = $1", org).Scan(&since)).To(Succeed())
				return since
			}

			It("removes the atespace and its actors once the row moved, and leaves the new atespace as it is", func(ctx SpecContext) {
				a := newInstall(ctx, "koinon", markA)
				Expect(a.r.ReconcileAll(ctx)).To(Succeed())
				name := execution.InstallWorkspaceName(a.owner, org.Bytes)
				Expect(sandboxRow(ctx, agent.ID).Workspace).To(Equal(name))
				fresh := baseline(ctx, name)

				run := reconciler.NewLegacyRunForTest()
				sweep(ctx, a, run)
				Expect(cl.HasAtespace(legacy)).To(BeFalse(), "the legacy atespace is gone with its actor, tags and templates")
				Expect(cl.Actors(legacy)).To(BeEmpty())
				Expect(cl.Templates(legacy)).To(BeEmpty())
				Expect(look(ctx, name)).To(Equal(fresh), "the atespace of this install is as it was")
				Expect(count(a.m, "deleted")).To(Equal(1.0))

				By("a second sweep makes no call for it")
				calls := a.clean.calls.Load()
				sweep(ctx, a, run)
				Expect(a.clean.calls.Load()).To(Equal(calls))
				Expect(count(a.m, "deleted")).To(Equal(1.0))
			})

			It("keeps an atespace that a sandbox row names, a retained home, with no call to the provisioner", func(ctx SpecContext) {
				By("the row of a draft agent and the row of an archived agent stay in the legacy atespace")
				_, err := q.ReturnAgentToDraft(ctx, store.ReturnAgentToDraftParams{OrgID: org, ID: agent.ID})
				Expect(err).NotTo(HaveOccurred())
				a := newInstall(ctx, "koinon", markA)
				Expect(a.r.ReconcileAll(ctx)).To(Succeed())
				Expect(sandboxRow(ctx, agent.ID).Workspace).To(Equal(legacy))
				before := baseline(ctx, legacy)

				run := reconciler.NewLegacyRunForTest()
				sweep(ctx, a, run)
				sweep(ctx, a, run)
				Expect(a.clean.calls.Load()).To(BeZero(), "the check of the rows comes before any call")
				Expect(cl.HasAtespace(legacy)).To(BeTrue())
				Expect(look(ctx, legacy)).To(Equal(before), "the actor, which holds the home, is not touched")
				Expect(count(a.m, "retained")).To(Equal(1.0), "counted once, not per sweep")
				Expect(count(a.m, "deleted")).To(BeZero())
			})

			It("stops at once when a row names the atespace between two calls", func(ctx SpecContext) {
				a := newInstall(ctx, "koinon", markA)
				Expect(a.r.ReconcileAll(ctx)).To(Succeed())
				By("a restored database brings the row back to the legacy atespace after the first call")
				a.clean.after = func() {
					_, err := pool.Exec(ctx, "UPDATE agent_sandboxes SET workspace = $3 WHERE org_id = $1 AND agent_id = $2", org, agent.ID, legacy)
					Expect(err).NotTo(HaveOccurred())
				}
				run := reconciler.NewLegacyRunForTest()
				sweep(ctx, a, run)
				Expect(a.clean.calls.Load()).To(Equal(int64(1)), "one call, then the row check stopped it")
				Expect(cl.HasAtespace(legacy)).To(BeTrue())
				Expect(count(a.m, "retained")).To(Equal(1.0))
			})

			It("leaves the atespace of another install alone, and reports it (foreign)", func(ctx SpecContext) {
				org2, user2 := newOrg(ctx)
				addProvider(ctx, org2, user2, "upstream", "", "fake")
				other := execution.WorkspaceName(org2.Bytes)
				makeAtespace(ctx, other, "koinon-other")
				_, err := ctlAdm.CreateActorTemplate(ctx, &ateapiv1.CreateActorTemplateRequest{ActorTemplate: &ateapiv1.ActorTemplate{
					Metadata: &ateapiv1.ResourceMetadata{Atespace: other, Name: "tpl"}, Resources: &ateapiv1.ResourceRequirements{},
				}})
				Expect(err).NotTo(HaveOccurred())
				_, err = ctlAdm.CreateActor(ctx, &ateapiv1.CreateActorRequest{Actor: &ateapiv1.Actor{
					Metadata: &ateapiv1.ResourceMetadata{Atespace: other, Name: "ka-foreign"}, ActorTemplate: &ateapiv1.ObjectRef{Atespace: other, Name: "tpl"},
				}})
				Expect(err).NotTo(HaveOccurred())
				policyBefore := look(ctx, other).policyVersion

				a := newInstall(ctx, "koinon", markA)
				Expect(a.r.ReconcileAll(ctx)).To(Succeed())
				run := reconciler.NewLegacyRunForTest()
				sweep(ctx, a, run)
				sweep(ctx, a, run)
				Expect(cl.HasAtespace(other)).To(BeTrue())
				Expect(cl.Actors(other)).To(Equal([]string{"ka-foreign"}))
				Expect(cl.Templates(other)).To(Equal([]string{"tpl"}))
				Expect(look(ctx, other).policyVersion).To(Equal(policyBefore))
				Expect(count(a.m, "foreign")).To(Equal(1.0), "reported once")
				Expect(cl.HasAtespace(legacy)).To(BeFalse(), "this install's own legacy atespace is still cleaned")
			})

			It("leaves an atespace alone whose policy does not prove the owner, and reports it (unproven)", func(ctx SpecContext) {
				org2, user2 := newOrg(ctx)
				addProvider(ctx, org2, user2, "upstream", "", "fake")
				odd := execution.WorkspaceName(org2.Bytes)
				_, err := ctlAdm.CreateAtespace(ctx, &ateapiv1.CreateAtespaceRequest{Atespace: &ateapiv1.Atespace{Metadata: &ateapiv1.ResourceMetadata{Name: odd}}})
				Expect(err).NotTo(HaveOccurred())

				a := newInstall(ctx, "koinon", markA)
				Expect(a.r.ReconcileAll(ctx)).To(Succeed())
				run := reconciler.NewLegacyRunForTest()
				sweep(ctx, a, run)
				Expect(cl.HasAtespace(odd)).To(BeTrue(), "an atespace with no policy proves nothing")
				Expect(count(a.m, "unproven")).To(Equal(1.0))
			})

			It("backs off a failing org alone and goes on with the others", func(ctx SpecContext) {
				org2, user2 := newOrg(ctx)
				addProvider(ctx, org2, user2, "upstream", "", "fake")
				second := makeLegacyOf(ctx, "koinon", org2)
				a := newInstall(ctx, "koinon", markA)
				Expect(a.r.ReconcileAll(ctx)).To(Succeed())
				a.clean.failOn = map[string]bool{legacy: true}
				run := reconciler.NewLegacyRunForTest()
				sweep(ctx, a, run)
				Expect(cl.HasAtespace(second)).To(BeFalse())
				Expect(cl.HasAtespace(legacy)).To(BeTrue())
				Expect(count(a.m, "error")).To(Equal(1.0))
				calls := a.clean.calls.Load()
				sweep(ctx, a, run)
				Expect(a.clean.calls.Load()).To(Equal(calls), "the org waits for its backoff, the sweep makes no call for it")

				By("the cause is gone and the backoff has passed")
				a.clean.failOn = nil
				now := time.Now().Add(time.Hour)
				a.r.SetNowForTest(func() time.Time { return now })
				sweep(ctx, a, run)
				Expect(cl.HasAtespace(legacy)).To(BeFalse())
			})

			It("backs off a borrowed tag as a failure, not as an atespace left alone, and removes it later (#1560)", func(ctx SpecContext) {
				a := newInstall(ctx, "koinon", markA)
				Expect(a.r.ReconcileAll(ctx)).To(Succeed())
				a.clean.failOn = map[string]bool{legacy: true}
				a.clean.failErr = fmt.Errorf("%w: the provisioner answered 409: tag t1 is borrowed by ka-late", execution.ErrBorrowed)
				run := reconciler.NewLegacyRunForTest()
				sweep(ctx, a, run)
				Expect(cl.HasAtespace(legacy)).To(BeTrue())
				Expect(count(a.m, "error")).To(Equal(1.0))
				Expect(count(a.m, "foreign")).To(BeZero(), "a borrowed tag is no verdict on the owner")
				calls := a.clean.calls.Load()
				sweep(ctx, a, run)
				Expect(a.clean.calls.Load()).To(Equal(calls), "the org waits for its backoff")

				By("the actor is gone and the backoff has passed")
				a.clean.failOn, a.clean.failErr = nil, nil
				now := time.Now().Add(time.Hour)
				a.r.SetNowForTest(func() time.Time { return now })
				sweep(ctx, a, run)
				Expect(cl.HasAtespace(legacy)).To(BeFalse())
			})

			It("counts and logs only an atespace that this run deleted, not an org that has none", func(ctx SpecContext) {
				By("a second org never had a legacy atespace")
				org2, user2 := newOrg(ctx)
				addProvider(ctx, org2, user2, "upstream", "", "fake")
				Expect(cl.HasAtespace(execution.WorkspaceName(org2.Bytes))).To(BeFalse())
				a := newInstall(ctx, "koinon", markA)
				Expect(a.r.ReconcileAll(ctx)).To(Succeed())
				sweep(ctx, a, reconciler.NewLegacyRunForTest())
				Expect(cl.HasAtespace(legacy)).To(BeFalse())
				Expect(count(a.m, "deleted")).To(Equal(1.0), "the absent atespace of the second org is not counted")

				By("the next lead finds both absent and counts nothing")
				sweep(ctx, a, reconciler.NewLegacyRunForTest())
				Expect(count(a.m, "deleted")).To(Equal(1.0))
			})

			// The decision of 2026-11-30: an agentd of an older release fixes the atespace at the start of a turn and
			// drains for minutes, and the old actor is the only copy of the home work since its last checkpoint.
			Describe("the hold and the runs from before it (data loss)", func() {
				It("keeps the atespace while a run made before the move is not finished, also with no hold", func(ctx SpecContext) {
					By("a run of the agent is queued before the move, as one that an old agentd holds")
					pre := queueRun(ctx, org, user, agent.ID)
					a := newInstall(ctx, "koinon", markA)
					Expect(a.r.ReconcileAll(ctx)).To(Succeed())
					run := reconciler.NewLegacyRunForTest()
					sweep(ctx, a, run)
					sweep(ctx, a, reconciler.NewLegacyRunForTest()) // a new lead too
					Expect(a.clean.calls.Load()).To(BeZero(), "no call while the run from before is open")
					Expect(cl.HasAtespace(legacy)).To(BeTrue())

					By("the run ends: a run made after the hold started does not keep the atespace")
					_, err := q.CancelRun(ctx, store.CancelRunParams{OrgID: org, ID: pre.ID, OutcomeReason: "test"})
					Expect(err).NotTo(HaveOccurred())
					queueRun(ctx, org, user, agent.ID)
					now := time.Now().Add(10 * time.Minute)
					a.r.SetNowForTest(func() time.Time { return now })
					sweep(ctx, a, run)
					Expect(cl.HasAtespace(legacy)).To(BeFalse())
					Expect(count(a.m, "deleted")).To(Equal(1.0))
				})

				It("keeps the atespace for the hold, counted from a time in the database that a new lead keeps", func(ctx SpecContext) {
					legacyHold = 7 * 24 * time.Hour
					t0 := time.Now()
					a := newInstall(ctx, "koinon", markA)
					a.r.SetNowForTest(func() time.Time { return t0 })
					Expect(a.r.ReconcileAll(ctx)).To(Succeed())
					sweep(ctx, a, reconciler.NewLegacyRunForTest())
					Expect(a.clean.calls.Load()).To(BeZero(), "the hold has started: no call")
					var since time.Time
					Expect(pool.QueryRow(ctx, "SELECT empty_since FROM legacy_atespace_holds WHERE org_id = $1", org).Scan(&since)).To(Succeed())
					Expect(since).To(BeTemporally("~", t0, time.Millisecond))

					By("six days on, a new leader starts its clean-up: the hold does not start again")
					now := t0.Add(6 * 24 * time.Hour)
					next := newInstall(ctx, "koinon", markA)
					next.r.SetNowForTest(func() time.Time { return now })
					sweep(ctx, next, reconciler.NewLegacyRunForTest())
					Expect(next.clean.calls.Load()).To(BeZero(), "the hold is not over")
					Expect(cl.HasAtespace(legacy)).To(BeTrue())

					By("the hold is over")
					now = t0.Add(7*24*time.Hour + time.Minute)
					sweep(ctx, next, reconciler.NewLegacyRunForTest())
					Expect(cl.HasAtespace(legacy)).To(BeFalse())
					var after time.Time
					Expect(pool.QueryRow(ctx, "SELECT empty_since FROM legacy_atespace_holds WHERE org_id = $1", org).Scan(&after)).To(Succeed())
					Expect(after).To(Equal(since), "no lead moved the start")
				})

				It("starts the hold again when a row names the atespace again", func(ctx SpecContext) {
					legacyHold = time.Hour
					t0 := time.Now()
					now := t0
					a := newInstall(ctx, "koinon", markA)
					a.r.SetNowForTest(func() time.Time { return now })
					Expect(a.r.ReconcileAll(ctx)).To(Succeed())
					sweep(ctx, a, reconciler.NewLegacyRunForTest())

					By("the org_workspaces row names the legacy atespace (a reconciler of an older release reads it there)")
					_, err := pool.Exec(ctx, "UPDATE org_workspaces SET workspace = $2 WHERE org_id = $1", org, legacy)
					Expect(err).NotTo(HaveOccurred())
					now = t0.Add(2 * time.Hour)
					sweep(ctx, a, reconciler.NewLegacyRunForTest())
					Expect(a.clean.calls.Load()).To(BeZero(), "a row names it")
					Expect(count(a.m, "retained")).To(Equal(1.0))
					var n int
					Expect(pool.QueryRow(ctx, "SELECT count(*) FROM legacy_atespace_holds WHERE org_id = $1", org).Scan(&n)).To(Succeed())
					Expect(n).To(BeZero(), "the hold ends")

					By("the row leaves: a new hold starts")
					_, err = pool.Exec(ctx, "UPDATE org_workspaces SET workspace = $2 WHERE org_id = $1", org, execution.InstallWorkspaceName(a.owner, org.Bytes))
					Expect(err).NotTo(HaveOccurred())
					sweep(ctx, a, reconciler.NewLegacyRunForTest())
					Expect(a.clean.calls.Load()).To(BeZero(), "the new hold is not over")
					now = t0.Add(3*time.Hour + time.Minute)
					sweep(ctx, a, reconciler.NewLegacyRunForTest())
					Expect(cl.HasAtespace(legacy)).To(BeFalse())
				})

				It("starts a new hold after the end of the hold committed but answered an error, and deletes nothing", func(ctx SpecContext) {
					legacyHold = time.Hour
					t0 := time.Now()
					now := t0
					a := newInstall(ctx, "koinon", markA)
					a.r.SetNowForTest(func() time.Time { return now })
					Expect(a.r.ReconcileAll(ctx)).To(Succeed())
					run := reconciler.NewLegacyRunForTest() // one lead: its memory stays over all sweeps
					sweep(ctx, a, run)
					Expect(a.clean.calls.Load()).To(BeZero(), "the hold has started")

					By("a row names the atespace, and the DELETE of the hold commits but answers an error")
					_, err := pool.Exec(ctx, "UPDATE org_workspaces SET workspace = $2 WHERE org_id = $1", org, legacy)
					Expect(err).NotTo(HaveOccurred())
					a.r.WrapQueriesForTest(func(db store.DBTX) store.DBTX { return lostAck{DBTX: db, match: "DELETE FROM legacy_atespace_holds"} })
					now = t0.Add(2 * time.Hour)
					sweep(ctx, a, run)
					a.r.WrapQueriesForTest(nil)
					Expect(count(a.m, "error")).To(Equal(1.0))
					var n int
					Expect(pool.QueryRow(ctx, "SELECT count(*) FROM legacy_atespace_holds WHERE org_id = $1", org).Scan(&n)).To(Succeed())
					Expect(n).To(BeZero(), "the end of the hold committed")

					By("the row leaves after the backoff: the next visit starts a new hold and does not delete")
					_, err = pool.Exec(ctx, "UPDATE org_workspaces SET workspace = $2 WHERE org_id = $1", org, execution.InstallWorkspaceName(a.owner, org.Bytes))
					Expect(err).NotTo(HaveOccurred())
					now = t0.Add(3 * time.Hour)
					sweep(ctx, a, run)
					Expect(a.clean.calls.Load()).To(BeZero(), "the start from before the row is not used: the new hold is not over")
					Expect(cl.HasAtespace(legacy)).To(BeTrue())
					var since time.Time
					Expect(pool.QueryRow(ctx, "SELECT empty_since FROM legacy_atespace_holds WHERE org_id = $1", org).Scan(&since)).To(Succeed())
					Expect(since).To(BeTemporally("~", now, time.Millisecond), "a new hold")

					By("the new hold is over")
					now = t0.Add(4*time.Hour + time.Minute)
					sweep(ctx, a, run)
					Expect(cl.HasAtespace(legacy)).To(BeFalse())
				})

				It("starts a new hold after the end of the hold failed before it committed, for this lead and a new one", func(ctx SpecContext) {
					legacyHold = time.Hour
					t0 := time.Now()
					now := t0
					a := newInstall(ctx, "koinon", markA)
					a.r.SetNowForTest(func() time.Time { return now })
					Expect(a.r.ReconcileAll(ctx)).To(Succeed())
					run := reconciler.NewLegacyRunForTest()
					sweep(ctx, a, run)
					Expect(holds(ctx)).To(Equal(1), "the hold has started")

					By("a row names the atespace, and the DELETE of the visit fails before it commits")
					_, err := pool.Exec(ctx, "UPDATE org_workspaces SET workspace = $2 WHERE org_id = $1", org, legacy)
					Expect(err).NotTo(HaveOccurred())
					a.r.WrapQueriesForTest(func(db store.DBTX) store.DBTX {
						return failBefore{DBTX: db, match: "DELETE FROM legacy_atespace_holds"}
					})
					now = t0.Add(2 * time.Hour)
					sweep(ctx, a, run)
					a.r.WrapQueriesForTest(nil)
					Expect(count(a.m, "error")).To(Equal(1.0), "the visit's write was lost")
					Expect(holds(ctx)).To(BeZero(), "the database ended the hold when the row came")

					By("the row leaves after the backoff: no call from this lead or from a new one")
					_, err = pool.Exec(ctx, "UPDATE org_workspaces SET workspace = $2 WHERE org_id = $1", org, execution.InstallWorkspaceName(a.owner, org.Bytes))
					Expect(err).NotTo(HaveOccurred())
					now = t0.Add(3 * time.Hour)
					sweep(ctx, a, run)
					next := newInstall(ctx, "koinon", markA)
					next.r.SetNowForTest(func() time.Time { return now })
					sweep(ctx, next, reconciler.NewLegacyRunForTest())
					Expect(a.clean.calls.Load()+next.clean.calls.Load()).To(BeZero(), "the new hold is not over")
					Expect(holdStart(ctx)).To(BeTemporally("~", now, time.Millisecond), "a new full hold")

					By("the new hold is over")
					now = t0.Add(4*time.Hour + time.Minute)
					sweep(ctx, next, reconciler.NewLegacyRunForTest())
					Expect(cl.HasAtespace(legacy)).To(BeFalse())
				})

				It("starts a new hold when a row names the atespace and leaves again between two visits", func(ctx SpecContext) {
					legacyHold = time.Hour
					t0 := time.Now()
					now := t0
					a := newInstall(ctx, "koinon", markA)
					a.r.SetNowForTest(func() time.Time { return now })
					Expect(a.r.ReconcileAll(ctx)).To(Succeed())
					run := reconciler.NewLegacyRunForTest() // one lead: no visit sees the row
					sweep(ctx, a, run)

					By("the sandbox row moves back to the legacy atespace and away again, with no visit between")
					_, err := pool.Exec(ctx, "UPDATE agent_sandboxes SET workspace = $3 WHERE org_id = $1 AND agent_id = $2", org, agent.ID, legacy)
					Expect(err).NotTo(HaveOccurred())
					_, err = pool.Exec(ctx, "UPDATE agent_sandboxes SET workspace = $3 WHERE org_id = $1 AND agent_id = $2",
						org, agent.ID, execution.InstallWorkspaceName(a.owner, org.Bytes))
					Expect(err).NotTo(HaveOccurred())
					now = t0.Add(2 * time.Hour)
					sweep(ctx, a, run)
					Expect(a.clean.calls.Load()).To(BeZero(), "the start from before the row is not kept in memory")
					Expect(holdStart(ctx)).To(BeTemporally("~", now, time.Millisecond))
				})

				It("ends the hold in the database when a write of an older release changes the workspace column", func(ctx SpecContext) {
					a := newInstall(ctx, "koinon", markA)
					Expect(a.r.ReconcileAll(ctx)).To(Succeed())
					sweep(ctx, a, reconciler.NewLegacyRunForTest())
					Expect(holds(ctx)).To(Equal(1))

					By("an update that keeps the name, and an update of another column, keep the hold")
					_, err := pool.Exec(ctx, "UPDATE agent_sandboxes SET workspace = workspace, revert_count = revert_count WHERE org_id = $1", org)
					Expect(err).NotTo(HaveOccurred())
					Expect(holds(ctx)).To(Equal(1))

					By("an UPDATE of the column to the legacy name, as an older release writes it, ends the hold")
					_, err = pool.Exec(ctx, "UPDATE agent_sandboxes SET workspace = $3 WHERE org_id = $1 AND agent_id = $2", org, agent.ID, legacy)
					Expect(err).NotTo(HaveOccurred())
					Expect(holds(ctx)).To(BeZero())

					By("a hold written while the row names it ends when the row is deleted")
					_, err = pool.Exec(ctx, "INSERT INTO legacy_atespace_holds (org_id, workspace, empty_since) VALUES ($1, $2, now())", org, legacy)
					Expect(err).NotTo(HaveOccurred())
					_, err = pool.Exec(ctx, "DELETE FROM agent_sandboxes WHERE org_id = $1 AND agent_id = $2", org, agent.ID)
					Expect(err).NotTo(HaveOccurred())
					Expect(holds(ctx)).To(BeZero())
				})
			})

			It("does not count a foreign atespace again after a failed call", func(ctx SpecContext) {
				org2, user2 := newOrg(ctx)
				addProvider(ctx, org2, user2, "upstream", "", "fake")
				other := execution.WorkspaceName(org2.Bytes)
				makeAtespace(ctx, other, "koinon-other")
				a := newInstall(ctx, "koinon", markA)
				Expect(a.r.ReconcileAll(ctx)).To(Succeed())
				run := reconciler.NewLegacyRunForTest()
				sweep(ctx, a, run)
				Expect(count(a.m, "foreign")).To(Equal(1.0))

				now := time.Now()
				a.clean.failOn = map[string]bool{other: true}
				now = now.Add(7 * time.Hour)
				a.r.SetNowForTest(func() time.Time { return now })
				sweep(ctx, a, run)
				Expect(count(a.m, "error")).To(Equal(1.0))

				a.clean.failOn = nil
				now = now.Add(2 * time.Hour)
				sweep(ctx, a, run)
				Expect(cl.HasAtespace(other)).To(BeTrue())
				Expect(count(a.m, "foreign")).To(Equal(1.0), "still the same state: not counted again")
			})

			It("waits for the pace before every call, also for an org with no legacy atespace", func(ctx SpecContext) {
				legacyPace = 100 * time.Millisecond
				for range 3 {
					newOrg(ctx)
				}
				a := newInstall(ctx, "koinon", markA)
				Expect(a.r.ReconcileAll(ctx)).To(Succeed())
				sweep(ctx, a, reconciler.NewLegacyRunForTest())
				starts := a.clean.starts()
				Expect(len(starts)).To(BeNumerically(">=", 4))
				for i := 1; i < len(starts); i++ {
					Expect(starts[i].Sub(starts[i-1])).To(BeNumerically(">=", legacyPace), "call %d", i)
				}
			})

			Describe("the fence: no old reconciler may still make an actor there", func() {
				It("makes no call while the fence of the lead does not hold (issue 635)", func(ctx SpecContext) {
					a := newInstall(ctx, "koinon", markA)
					Expect(a.r.ReconcileAll(ctx)).To(Succeed())
					run := reconciler.NewLegacyRunForTest()
					var stale atomic.Bool
					stale.Store(true)
					fctx := gateway.WithFence(ctx, func() error {
						if stale.Load() {
							return errors.New("the leader lock connection is stale")
						}
						return nil
					})
					sweep(fctx, a, run)
					Expect(a.clean.calls.Load()).To(BeZero(), "a stale fence stops the calls")
					Expect(cl.HasAtespace(legacy)).To(BeTrue())
					Expect(cl.Calls("DeleteActor")).To(BeZero())

					By("the fence holds, and goes stale after the first call: no second call")
					stale.Store(false)
					a.clean.after = func() { stale.Store(true) }
					sweep(fctx, a, run)
					Expect(a.clean.calls.Load()).To(Equal(int64(1)))
					Expect(cl.HasAtespace(legacy)).To(BeTrue())

					By("the fence holds again: the next sweep removes the atespace")
					a.clean.after = nil
					stale.Store(false)
					sweep(fctx, a, run)
					Expect(cl.HasAtespace(legacy)).To(BeFalse())
				})

				It("makes no call before the grace of the lead has passed, and none after the lead ended", func(ctx SpecContext) {
					legacyGrace = time.Hour
					a := newInstall(ctx, "koinon", markA)
					Expect(a.r.ReconcileAll(ctx)).To(Succeed())
					runCtx, cancel := context.WithCancel(leadCtx(ctx))
					done := make(chan struct{})
					go func() { defer close(done); a.r.RunLegacyCleanup(runCtx) }()
					Consistently(a.clean.calls.Load, "300ms", "20ms").Should(BeZero())
					cancel()
					Eventually(done).Should(BeClosed(), "the clean-up ends with the lead")
					Expect(a.clean.calls.Load()).To(BeZero())
					Expect(cl.HasAtespace(legacy)).To(BeTrue())
					Expect(cl.Calls("DeleteTag")).To(BeZero())
					Expect(cl.Calls("DeleteActor")).To(BeZero())
				})

				It("ends a call in flight when the lead ends, and makes no other call", func(ctx SpecContext) {
					a := newInstall(ctx, "koinon", markA)
					Expect(a.r.ReconcileAll(ctx)).To(Succeed())
					a.clean.block = make(chan struct{})
					a.clean.entered = make(chan struct{}, 1)
					a.clean.ended = make(chan error, 1)
					DeferCleanup(func() { close(a.clean.block) })
					runCtx, cancel := context.WithCancel(leadCtx(ctx))
					done := make(chan struct{})
					go func() { defer close(done); a.r.RunLegacyCleanup(runCtx) }()
					Eventually(a.clean.entered).Should(Receive(), "a call is in the provisioner")

					By("the lead ends")
					cancel()
					Eventually(a.clean.ended).Should(Receive(MatchError(context.Canceled)), "the call ends with the lead")
					Eventually(done).Should(BeClosed(), "the clean-up ends with the lead")
					Expect(a.clean.calls.Load()).To(Equal(int64(1)))
					Expect(cl.HasAtespace(legacy)).To(BeTrue())
					Expect(count(a.m, "error")).To(BeZero(), "the end of the lead is not a failure")
				})

				It("does not run with a context that carries no fence", func(ctx SpecContext) {
					a := newInstall(ctx, "koinon", markA)
					Expect(a.r.ReconcileAll(ctx)).To(Succeed())
					a.r.RunLegacyCleanup(ctx) // returns at once
					Expect(a.clean.calls.Load()).To(BeZero())
					Expect(cl.HasAtespace(legacy)).To(BeTrue())
				})

				It("the pass alone never calls the provisioner or deletes anything in the legacy atespace", func(ctx SpecContext) {
					a := newInstall(ctx, "koinon", markA)
					for range 3 {
						Expect(a.r.ReconcileAll(ctx)).To(Succeed())
					}
					Expect(a.clean.calls.Load()).To(BeZero())
					Expect(cl.Calls("DeleteAtespace")).To(BeZero())
					Expect(cl.HasAtespace(legacy)).To(BeTrue())
				})

				It("runs after the grace, inside the lead, and removes the atespace", func(ctx SpecContext) {
					legacyGrace = 50 * time.Millisecond
					a := newInstall(ctx, "koinon", markA)
					Expect(a.r.ReconcileAll(ctx)).To(Succeed())
					runCtx, cancel := context.WithCancel(leadCtx(ctx))
					defer cancel()
					go a.r.RunLegacyCleanup(runCtx)
					Eventually(func() bool { return cl.HasAtespace(legacy) }).WithTimeout(racescale.D(5 * time.Second)).
						WithPolling(20 * time.Millisecond).Should(BeFalse())
				})
			})

			It("does not delay the pass, the gateway State or the revocation of a key", func(ctx SpecContext) {
				a := newInstall(ctx, "koinon", markA)
				Expect(a.r.ReconcileAll(ctx)).To(Succeed())
				key := sandboxRow(ctx, agent.ID).GatewayKeyID
				Expect(keyIDs(a.gw.last())).To(ContainElement(key.String))

				By("the provisioner does not answer")
				a.clean.block = make(chan struct{})
				a.clean.entered = make(chan struct{}, 1)
				runCtx, cancel := context.WithCancel(leadCtx(ctx))
				defer cancel()
				legacyGrace = -1
				go a.r.RunLegacyCleanup(runCtx)
				Eventually(a.clean.entered).Should(Receive(), "a call is in the provisioner and does not return")

				By("the agent is archived: its key must leave the gateway State in the next pass")
				_, err := q.ArchiveAgent(ctx, store.ArchiveAgentParams{OrgID: org, ID: agent.ID})
				Expect(err).NotTo(HaveOccurred())
				pass := make(chan error, 1)
				go func() { pass <- a.r.ReconcileAll(ctx) }()
				Eventually(pass).WithTimeout(racescale.D(5*time.Second)).Should(Receive(Not(HaveOccurred())), "the pass does not wait for the clean-up")
				Expect(keyIDs(a.gw.last())).NotTo(ContainElement(key.String), "the key is revoked while the clean-up is stuck")
				close(a.clean.block)
			})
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

	It("does not let a hung workspace call of a sandbox job hold up the pass start, the gateway Apply or the prepare bound", func(ctx SpecContext) {
		a := newInstall(ctx, "koinon", markA)
		org3, _ := newOrg(ctx)
		a.prov.hangOn = map[string]bool{
			execution.InstallWorkspaceName(a.owner, org.Bytes):  true,
			execution.InstallWorkspaceName(a.owner, org3.Bytes): true,
		}
		a.prov.release = make(chan struct{})
		DeferCleanup(func() { close(a.prov.release) })
		org2, user2 := newOrg(ctx)
		addProvider(ctx, org2, user2, "upstream", "", "fake")
		newAgent(ctx, org2, user2)

		By("sandbox jobs of org 1 and org 3 wait in their backend calls, with the job bound")
		jobCtx, cancel := context.WithTimeout(ctx, reconciler.DefaultWorkTimeout)
		DeferCleanup(cancel)
		jobDone := make(chan error, 2)
		go func() { jobDone <- a.r.EnsureWorkspaceForTest(jobCtx, org) }()
		go func() { jobDone <- a.r.EnsureWorkspaceForTest(jobCtx, org3) }()
		Eventually(a.prov.calls.Load).WithContext(ctx).Should(BeNumerically(">=", 2))

		By("a pass for org 2 starts, applies the gateway state and ends while that call hangs")
		start := time.Now()
		Expect(a.r.ReconcileAll(ctx)).To(Succeed())
		Expect(time.Since(start)).To(BeNumerically("<", reconciler.PrepWorkspaceTimeout))
		Expect(a.gw.appliedCount()).To(BeNumerically(">", 0))

		By("the prepare phase of org 1 waits for the call in progress no longer than its own bound")
		calls := a.prov.calls.Load()
		start = time.Now()
		err := a.r.PrepareWorkspaceForTest(ctx, org)
		Expect(err).To(MatchError(context.DeadlineExceeded))
		Expect(time.Since(start)).To(BeNumerically("<", reconciler.PrepWorkspaceTimeout+2*time.Second))
		Expect(a.prov.calls.Load()).To(Equal(calls), "the prepare phase made no call of its own for org 1")
		Consistently(jobDone).ShouldNot(Receive(), "the job's call still runs")

		By("that wait was behind the backend: the prepare phase skips org 3, whose call hangs too, with no wait")
		start = time.Now()
		err = a.r.PrepareWorkspaceForTest(ctx, org3)
		Expect(err).To(MatchError(ContainSubstring("the backend did not answer in this pass")))
		Expect(time.Since(start)).To(BeNumerically("<", time.Second))
	})

	// Issue #1564: the two other paths of the per-org call in progress (ensureWorkspace).
	It("lets a waiter with time left make its own call when the leader's context ended", func(ctx SpecContext) {
		a := newInstall(ctx, "koinon", markA)
		a.prov.hangOn = map[string]bool{execution.InstallWorkspaceName(a.owner, org.Bytes): true}
		a.prov.release = make(chan struct{})

		By("a leader waits in the backend call with a context that its test ends")
		leaderCtx, endLeader := context.WithCancel(ctx)
		DeferCleanup(endLeader)
		leaderDone := make(chan error, 1)
		go func() { leaderDone <- a.r.EnsureWorkspaceForTest(leaderCtx, org) }()
		Eventually(a.prov.calls.Load).WithContext(ctx).Should(Equal(int64(1)))

		By("a waiter with its own, longer context waits for that call")
		waiterDone := make(chan error, 1)
		go func() { waiterDone <- a.r.EnsureWorkspaceForTest(ctx, org) }()
		Consistently(waiterDone, 300*time.Millisecond).ShouldNot(Receive())
		Expect(a.prov.calls.Load()).To(Equal(int64(1)), "the waiter makes no call while the leader's call runs")

		By("the leader's context ends: the leader fails with it, and the waiter makes the call itself")
		endLeader()
		Expect(<-leaderDone).To(MatchError(ContainSubstring("context canceled")))
		Eventually(a.prov.calls.Load).WithContext(ctx).Should(Equal(int64(2)))
		close(a.prov.release)
		Eventually(waiterDone).WithContext(ctx).Should(Receive(BeNil()))
	})

	It("lets parallel callers for one org share one successful call", func(ctx SpecContext) {
		a := newInstall(ctx, "koinon", markA)
		a.prov.hangOn = map[string]bool{execution.InstallWorkspaceName(a.owner, org.Bytes): true}
		a.prov.release = make(chan struct{})
		const callers = 3
		done := make(chan error, callers)
		for range callers {
			go func() { done <- a.r.EnsureWorkspaceForTest(ctx, org) }()
		}
		Eventually(a.prov.calls.Load).WithContext(ctx).Should(Equal(int64(1)))
		Consistently(done, 300*time.Millisecond).ShouldNot(Receive())
		close(a.prov.release)
		for range callers {
			Eventually(done).WithContext(ctx).Should(Receive(BeNil()))
		}
		Expect(a.prov.calls.Load()).To(Equal(int64(1)), "one call served every caller")
	})

	It("keeps a wait behind another caller's LimitRange step with that org, and still makes the call of another org", func(ctx SpecContext) {
		ws1 := execution.InstallWorkspaceName(execution.OwnerID(markA), org.Bytes)
		// The fake clientset holds its lock while a reactor runs, so the hang is in a wrapper, outside that lock.
		kube := &hangingLimitRanges{Interface: fake.NewClientset(), release: make(chan struct{})}
		limitRange = &reconciler.SandboxLimitRange{Kube: kube, GatewayID: "substrate", Name: "koinon-sandbox-limitrange"}
		kube.namespace = execution.WorkspaceNamespace(limitRange.GatewayID, ws1)
		release, inStep := kube.release, &kube.inStep
		a := newInstall(ctx, "koinon", markA)
		org2, user2 := newOrg(ctx)
		addProvider(ctx, org2, user2, "upstream", "", "fake")

		By("a sandbox job of org 1 hangs in the LimitRange step, after its backend call")
		jobCtx, cancel := context.WithTimeout(ctx, reconciler.DefaultWorkTimeout)
		DeferCleanup(cancel)
		jobDone := make(chan error, 1)
		go func() { jobDone <- a.r.EnsureWorkspaceForTest(jobCtx, org) }()
		DeferCleanup(func() {
			close(release)
			Eventually(jobDone).Should(Receive())
		})
		Eventually(inStep.Load).WithContext(ctx).Should(BeTrue())

		By("the prepare phase of org 1 waits out its bound behind that step")
		Expect(a.r.PrepareWorkspaceForTest(ctx, org)).To(MatchError(context.DeadlineExceeded))

		By("the wait is not a backend outage: org 2 gets its call")
		calls := a.prov.calls.Load()
		Expect(a.r.PrepareWorkspaceForTest(ctx, org2)).To(Succeed())
		Expect(a.prov.calls.Load()).To(Equal(calls + 1))
	})

	It("keeps a deadline of one org's LimitRange with that org, and still makes the call of another org", func(ctx SpecContext) {
		ws1 := execution.InstallWorkspaceName(execution.OwnerID(markA), org.Bytes)
		kube := fake.NewClientset()
		limitRange = &reconciler.SandboxLimitRange{Kube: kube, GatewayID: "substrate", Name: "koinon-sandbox-limitrange"}
		ns1 := execution.WorkspaceNamespace(limitRange.GatewayID, ws1)
		kube.PrependReactor("get", "limitranges", func(act k8stesting.Action) (bool, runtime.Object, error) {
			if act.GetNamespace() == ns1 {
				return true, nil, context.DeadlineExceeded
			}
			return false, nil, nil
		})
		a := newInstall(ctx, "koinon", markA)
		org2, user2 := newOrg(ctx)
		addProvider(ctx, org2, user2, "upstream", "", "fake")

		By("org 1's namespace does not answer in time")
		Expect(a.r.PrepareWorkspaceForTest(ctx, org)).To(MatchError(context.DeadlineExceeded))
		calls := a.prov.calls.Load()

		By("the prepare phase does not take it as a backend outage, so org 2 gets its call")
		Expect(a.r.PrepareWorkspaceForTest(ctx, org2)).To(Succeed())
		Expect(a.prov.calls.Load()).To(Equal(calls + 1))

		By("the cached LimitRange denial of org 1 does not stop org 2 either")
		Expect(a.r.PrepareWorkspaceForTest(ctx, org)).To(MatchError(context.DeadlineExceeded))
		Expect(a.r.PrepareWorkspaceForTest(ctx, org2)).To(Succeed())
	})
})

// flakyProvisioner is a provisioner that is unreachable while fail is set. It counts its calls. A call for the
// atespace in hangOn does not answer until release is closed or the caller's context ends. Set hangOn before the
// first call.
type flakyProvisioner struct {
	*substrateauthz.Provisioner
	fail    atomic.Bool
	calls   atomic.Int64 // EnsureAtespace calls
	hangOn  map[string]bool
	release chan struct{}
}

func (f *flakyProvisioner) EnsureAtespace(ctx context.Context, name string) error {
	f.calls.Add(1)
	if f.fail.Load() {
		return errors.New("ask the provisioner: connection refused")
	}
	if f.hangOn[name] {
		select {
		case <-f.release:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return f.Provisioner.EnsureAtespace(ctx, name)
}

// hangingLimitRanges is a clientset whose LimitRange Get in namespace does not answer until release is closed (it
// ignores the caller's context, as a stuck API server connection can). inStep is set once one waits.
type hangingLimitRanges struct {
	kubernetes.Interface
	namespace string
	release   chan struct{}
	inStep    atomic.Bool
}

func (h *hangingLimitRanges) CoreV1() corev1client.CoreV1Interface {
	return hangingCoreV1{CoreV1Interface: h.Interface.CoreV1(), h: h}
}

type hangingCoreV1 struct {
	corev1client.CoreV1Interface
	h *hangingLimitRanges
}

func (c hangingCoreV1) LimitRanges(ns string) corev1client.LimitRangeInterface {
	lrs := c.CoreV1Interface.LimitRanges(ns)
	if ns != c.h.namespace {
		return lrs
	}
	return hangingLimitRangeClient{LimitRangeInterface: lrs, h: c.h}
}

type hangingLimitRangeClient struct {
	corev1client.LimitRangeInterface
	h *hangingLimitRanges
}

func (c hangingLimitRangeClient) Get(ctx context.Context, name string, opts metav1.GetOptions) (*corev1.LimitRange, error) {
	c.h.inStep.Store(true)
	<-c.h.release
	return c.LimitRangeInterface.Get(ctx, name, opts)
}

func keyIDs(s gateway.State) []string {
	out := make([]string, 0, len(s.Keys))
	for _, k := range s.Keys {
		out = append(out, k.ID)
	}
	return out
}

// actorsOf are the actors of agent that the State s carries.
func actorsOf(s gateway.State, agent pgtype.UUID) []gateway.EgressActor {
	var out []gateway.EgressActor
	for _, a := range s.EgressActors {
		if a.Agent == execution.UUIDString(agent.Bytes) {
			out = append(out, a)
		}
	}
	return out
}

// credentialsOf are the forge credentials of agent that the State s carries.
func credentialsOf(s gateway.State, agent pgtype.UUID) []string {
	var out []string
	for _, c := range s.EgressCredentials {
		if c.Agent == execution.UUIDString(agent.Bytes) {
			out = append(out, c.Name)
		}
	}
	return out
}

// cleanerSpy counts and steers the calls of the reconciler to the provisioner's clean-up of legacy atespaces.
type cleanerSpy struct {
	inner   reconciler.LegacyCleaner
	calls   atomic.Int64
	failOn  map[string]bool
	failErr error         // the error of a call that failOn fails; nil is a 502
	block   chan struct{} // when set, a call waits for it to close (or for its context)
	entered chan struct{} // gets one value when a call starts waiting
	after   func()        // runs after each call that went through
	ended   chan error    // when set, gets the error of a call that ended while blocked

	mu    sync.Mutex
	times []time.Time // the start of each call
}

func (c *cleanerSpy) starts() []time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]time.Time(nil), c.times...)
}

func (c *cleanerSpy) CleanLegacyAtespace(ctx context.Context, name string) (substrateauthz.CleanupStep, error) {
	c.calls.Add(1)
	c.mu.Lock()
	c.times = append(c.times, time.Now())
	c.mu.Unlock()
	if c.failOn[name] {
		if c.failErr != nil {
			return "", c.failErr
		}
		return "", errors.New("the provisioner answered 502: Substrate was unreachable")
	}
	if c.block != nil {
		select {
		case c.entered <- struct{}{}:
		default:
		}
		select {
		case <-c.block:
		case <-ctx.Done():
			if c.ended != nil {
				c.ended <- ctx.Err()
			}
			return "", ctx.Err()
		}
	}
	step, err := c.inner.CleanLegacyAtespace(ctx, name)
	if c.after != nil {
		c.after()
	}
	return step, err
}

// lostAck runs every statement, but answers an error for the one that contains match after it has committed: the
// connection broke before the answer came back.
type lostAck struct {
	store.DBTX
	match string
}

func (l lostAck) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	tag, err := l.DBTX.Exec(ctx, sql, args...)
	if err == nil && strings.Contains(sql, l.match) {
		return tag, errors.New("the connection broke after the commit")
	}
	return tag, err
}

// failBefore answers an error for the statement that contains match and does not run it: the connection broke
// before the statement reached the database, so nothing of it committed.
type failBefore struct {
	store.DBTX
	match string
}

func (f failBefore) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	if strings.Contains(sql, f.match) {
		return pgconn.CommandTag{}, errors.New("the connection broke before the statement")
	}
	return f.DBTX.Exec(ctx, sql, args...)
}

// fenceProbe is a provisioner clean-up that records whether its context carries the fence of the lead, then waits
// for the context to end (issue #1563).
type fenceProbe struct {
	calls   atomic.Int64
	entered chan bool     // gets gateway.HasFence of the first call
	ended   chan struct{} // closed when the first call ends
}

func (p *fenceProbe) CleanLegacyAtespace(ctx context.Context, _ string) (substrateauthz.CleanupStep, error) {
	if p.calls.Add(1) > 1 {
		return "", errors.New("only one call is expected")
	}
	p.entered <- gateway.HasFence(ctx) && gateway.CheckFence(ctx) == nil
	<-ctx.Done()
	close(p.ended)
	return "", ctx.Err()
}

// leadCtx is ctx with a fence that holds, as the lead gives the clean-up (loop.go).
func leadCtx(ctx context.Context) context.Context {
	return gateway.WithFence(ctx, func() error { return nil })
}
