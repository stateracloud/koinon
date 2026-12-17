// SPDX-License-Identifier: Apache-2.0

package reconciler_test

import (
	"context"
	"errors"
	"log/slog"
	"path"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/stateracloud/koinon/internal/checkpoint"
	"github.com/stateracloud/koinon/internal/db/store"
	"github.com/stateracloud/koinon/internal/execution"
	"github.com/stateracloud/koinon/internal/execution/substrate"
	"github.com/stateracloud/koinon/internal/execution/substrate/actornames"
	"github.com/stateracloud/koinon/internal/execution/substrate/fakeate"
	ateapiv1 "github.com/stateracloud/koinon/internal/gen/substrate/ateapi/v1"
	"github.com/stateracloud/koinon/internal/harness"
	"github.com/stateracloud/koinon/internal/prices"
	"github.com/stateracloud/koinon/internal/reconciler"
	"github.com/stateracloud/koinon/pricing"
)

// The audit actions of a sandbox that is gone (gone.go).
const (
	goneRestoreOlder = "agent.sandbox_gone_restore_older"
	goneHomeEmpty    = "agent.sandbox_gone_home_empty"
)

// goneCreator is the Substrate driver with creates that fail before the actor is made, while fail is above zero.
// A func stored in onNotFound runs once, after a GetSandbox found no sandbox, at the next SetGatewayAccess: the
// gateway access of the new actor, after the pass read the row and before it decides the home.
type goneCreator struct {
	*substrate.Driver
	fail       atomic.Int32
	onNotFound atomic.Pointer[func()]
	armed      atomic.Pointer[func()]
}

func (b *goneCreator) GetSandbox(ctx context.Context, ws, name string) (execution.Sandbox, error) {
	sb, err := b.Driver.GetSandbox(ctx, ws, name)
	if errors.Is(err, execution.ErrNotFound) {
		if f := b.onNotFound.Swap(nil); f != nil {
			b.armed.Store(f)
		}
	}
	return sb, err
}

func (b *goneCreator) SetGatewayAccess(ctx context.Context, ws, name string, a execution.GatewayAccess) error {
	if f := b.armed.Swap(nil); f != nil {
		(*f)()
	}
	return b.Driver.SetGatewayAccess(ctx, ws, name, a)
}

func (b *goneCreator) CreateSandbox(ctx context.Context, ws string, spec execution.SandboxSpec) (execution.Sandbox, error) {
	if b.fail.Add(-1) >= 0 {
		return execution.Sandbox{}, errors.New("the create failed before the actor was made")
	}
	return b.Driver.CreateSandbox(ctx, ws, spec)
}

// Issue #1991: the Substrate actor of an agent that is not archived goes away outside Koinon (GetSandbox
// gives ErrNotFound), for example when the Substrate database is lost. The next sandbox restores a checkpoint
// of the current home generation and keeps the home generation; a loss of the home is audited once.
var _ = Describe("A vanished actor of an agent with a complete home checkpoint (issue #1991)", func() {
	var (
		cl    *fakeate.Cluster
		d     *substrate.Driver
		b     *goneCreator
		r     *reconciler.Reconciler
		org   pgtype.UUID
		user  pgtype.UUID
		agent store.Agent
		ws    string
		now   atomic.Pointer[time.Time]

		checkpointsOn bool
		readOnly      bool
		ephemeral     bool
	)
	pass := func(ctx context.Context) {
		GinkgoHelper()
		Expect(r.ReconcileAll(ctx)).To(Succeed())
	}
	row := func(ctx context.Context) store.AgentSandbox {
		GinkgoHelper()
		sb, err := q.GetAgentSandbox(ctx, store.GetAgentSandboxParams{OrgID: org, AgentID: agent.ID})
		Expect(err).NotTo(HaveOccurred())
		return sb
	}
	actor := func() string { return row(context.Background()).ActorRef() }
	state := func() ateapiv1.ActorState { return cl.State(ws, actor()) }
	events := func(ctx context.Context, action string) int {
		GinkgoHelper()
		var n int
		Expect(pool.QueryRow(ctx, `SELECT count(*) FROM audit_events WHERE org_id = $1 AND action = $2 AND target_id = $3`,
			org, action, agent.ID.String()).Scan(&n)).To(Succeed())
		return n
	}
	after := func(ctx context.Context, action, key string) string {
		GinkgoHelper()
		var s string
		Expect(pool.QueryRow(ctx, `SELECT summary->'after'->>$3 FROM audit_events WHERE org_id = $1 AND action = $2`,
			org, action, key).Scan(&s)).To(Succeed())
		return s
	}
	// backUp writes a complete home checkpoint of the agent's sandbox, as koinon-agentd does. during runs
	// after the claim (started_at) and before the completion (finished_at).
	backUp := func(ctx context.Context, during func()) store.HomeCheckpoint {
		GinkgoHelper()
		sb := row(ctx)
		_, err := q.RequestHomeCheckpoint(ctx, store.RequestHomeCheckpointParams{
			OrgID: org, AgentID: agent.ID, Reason: store.CheckpointReasonHourly, SandboxID: sb.SandboxID.String, Generation: sb.HomeGeneration.String,
		})
		if !errors.Is(err, pgx.ErrNoRows) { // an open request is the one claimed
			Expect(err).NotTo(HaveOccurred())
		}
		claimed, err := q.ClaimHomeCheckpoint(ctx, store.ClaimHomeCheckpointParams{OrgID: org, LeaseSeconds: 60})
		Expect(err).NotTo(HaveOccurred())
		if during != nil {
			during()
		}
		cp, err := q.CompleteHomeCheckpoint(ctx, store.CompleteHomeCheckpointParams{
			OrgID: org, ID: claimed.ID, SnapshotID: pgtype.Text{String: "k" + claimed.ID.String(), Valid: true},
			SizeBytes: pgtype.Int8{Int64: 5, Valid: true}, Generation: sb.HomeGeneration.String,
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(cp.Status).To(Equal(store.CheckpointStatusComplete))
		return cp
	}
	// vanish deletes the agent's actor outside Koinon and returns its name.
	vanish := func(ctx context.Context) string {
		GinkgoHelper()
		old := actor()
		Expect(deleteErr(d.DeleteSandbox(ctx, ws, old))).To(Succeed())
		_, err := d.GetSandbox(ctx, ws, old)
		Expect(err).To(MatchError(execution.ErrNotFound))
		Expect(row(ctx).ArchivedAt.Valid).To(BeFalse())
		return old
	}
	// recreated runs passes until a new actor than old is ready, and returns the row.
	recreated := func(ctx context.Context, old string) store.AgentSandbox {
		GinkgoHelper()
		Eventually(func(g Gomega) {
			_ = r.ReconcileAll(ctx) // a failed create is reported, and the next pass tries again
			sb := row(ctx)
			g.Expect(sb.ActorRef()).NotTo(Equal(old))
			g.Expect(sb.State).To(Equal(store.SandboxStateReady))
		}).Should(Succeed())
		return row(ctx)
	}
	// newLineage checks that the new sandbox starts a new home generation with no restore.
	newLineage := func(sb store.AgentSandbox, lineage string) {
		GinkgoHelper()
		Expect(sb.RestoreCheckpointID.Valid).To(BeFalse(), "no restore")
		Expect(sb.HomeGeneration.String).NotTo(Equal(lineage), "a new home generation")
		Expect(sb.HomeGeneration.String).To(Equal(sb.SandboxID.String))
	}

	BeforeEach(func() {
		checkpointsOn, readOnly, ephemeral = true, false, false
	})

	JustBeforeEach(func(ctx SpecContext) {
		cl = fakeate.New()
		control, router, err := cl.Start()
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(cl.Stop)
		DeferCleanup(control.Close)
		DeferCleanup(router.Close)
		d = substrate.New(control, router, substrate.Config{
			PollInterval: 5 * time.Millisecond, GuestReadyTimeout: 2 * time.Second, DrainTimeout: 200 * time.Millisecond,
			GatewayRoutes:     []substrate.GatewayRoute{substrate.ModelRoute(fakeate.GatewayHost, fakeate.GatewayPort)},
			GuestSigner:       fakeate.Signer(),
			RuntimeClassTiers: map[string]harness.Tier{"kata": harness.TierVM},
			ActorNames:        actornames.New(pool),
		})
		b = &goneCreator{Driver: d}
		now.Store(nil)
		org, user = newOrg(ctx)
		ws = execution.WorkspaceName(org.Bytes)
		addProvider(ctx, org, user, "upstream", "", "fake")
		cfg := reconciler.Config{
			Prices:              prices.NewResolver(pricing.Embedded()),
			Gateway:             reconciler.Endpoint{Host: "koinon-gateway.koinon.svc", Port: 8080},
			Keys:                ring,
			ProviderKeys:        reconciler.KubeProviderKeys{Client: fake.NewClientset(), Namespace: namespace, Name: "koinon-gateway-providers"},
			ProviderKeyDir:      "/secrets/providers",
			URLPolicy:           testPolicy,
			Harnesses:           map[string]reconciler.Harness{harness.OpenCode: {Image: substrateImage}},
			RuntimeClassName:    "kata",
			KeepWarmPerOrg:      2,
			Checkpoints:         checkpointsOn,
			CheckpointsReadOnly: readOnly,
			CheckpointStopWait:  30 * time.Minute,
			Logger:              slog.New(slog.NewTextHandler(GinkgoWriter, &slog.HandlerOptions{Level: slog.LevelDebug})),
			Now: func() time.Time {
				if t := now.Load(); t != nil {
					return *t
				}
				return time.Now()
			},
		}
		r, err = reconciler.New(pool, b, &fakeModelGateway{}, reconciler.KubeSecrets{Client: fake.NewClientset(), Namespace: namespace}, cfg)
		Expect(err).NotTo(HaveOccurred())
		config := `{"instructions":"help"}`
		if ephemeral {
			config = `{"instructions":"help","ephemeral":true}`
		}
		agent = newAgentWithConfig(ctx, org, user, config)
		if ephemeral {
			queueRun(ctx, org, user, agent.ID) // an ephemeral agent's sandbox belongs to a task
		}
		recreated(ctx, "")
		Expect(state()).To(Equal(ateapiv1.ActorState_ACTOR_STATE_RUNNING))
		cl.PutFile(ws, actor(), path.Join(checkpoint.HomeDir, "notes/marker.txt"), []byte("home\n"))
	})

	It("restores the checkpoint in the new sandbox and keeps the home generation", func(ctx SpecContext) {
		By("an idle stop with a complete stop checkpoint")
		dirtyHome(ctx, org, user, agent.ID)
		coolDown(ctx, org, agent.ID)
		t := time.Now().Add(11 * time.Minute)
		now.Store(&t)
		pass(ctx)
		claimed, err := q.ClaimHomeCheckpoint(ctx, store.ClaimHomeCheckpointParams{OrgID: org, LeaseSeconds: 60})
		Expect(err).NotTo(HaveOccurred())
		cp, err := q.CompleteHomeCheckpoint(ctx, store.CompleteHomeCheckpointParams{
			OrgID: org, ID: claimed.ID, SnapshotID: pgtype.Text{String: "k" + claimed.ID.String(), Valid: true},
			SizeBytes: pgtype.Int8{Int64: 5, Valid: true}, Generation: row(ctx).HomeGeneration.String,
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(cp.Status).To(Equal(store.CheckpointStatusComplete))
		pass(ctx)
		Expect(state()).To(Equal(ateapiv1.ActorState_ACTOR_STATE_SUSPENDED))
		before := row(ctx)
		Expect(before.State).To(Equal(store.SandboxStateStopped))
		Expect(before.RestoreCheckpointID.Valid).To(BeFalse())
		lineage := before.HomeGeneration.String
		Expect(lineage).NotTo(BeEmpty())

		By("the actor goes away outside Koinon; the agent is not archived")
		old := vanish(ctx)
		Expect(row(ctx).Phase).NotTo(Equal("Archived"))

		By("a run starts")
		now.Store(nil)
		queueRun(ctx, org, user, agent.ID)
		pass(ctx)
		Eventually(state).Should(Equal(ateapiv1.ActorState_ACTOR_STATE_RUNNING))
		Expect(cl.Calls("CreateActor")).To(Equal(2))
		Expect(actor()).NotTo(Equal(old))

		after := recreated(ctx, old)
		Expect(after.RestoreCheckpointID.Valid).To(BeTrue(), "the new sandbox restores the checkpoint")
		Expect(after.RestoreCheckpointID.Bytes).To(Equal(cp.ID.Bytes))
		Expect(after.HomeGeneration.String).To(Equal(lineage), "the home generation stays")
		Expect(events(ctx, goneRestoreOlder)).To(BeZero(), "the checkpoint holds the last write: nothing is lost")
		Expect(events(ctx, goneHomeEmpty)).To(BeZero())
	})

	It("restores a checkpoint that misses a write made while it ran, and audits the loss", func(ctx SpecContext) {
		lineage := row(ctx).HomeGeneration.String
		cp := backUp(ctx, func() { dirtyHome(ctx, org, user, agent.ID) })
		written := row(ctx).HomeDirtiedAt
		Expect(written.Valid).To(BeTrue())
		Expect(written.Time.After(cp.StartedAt.Time)).To(BeTrue(), "the write is after the checkpoint started")
		Expect(cp.FinishedAt.Time.After(written.Time)).To(BeTrue(), "and before it finished")
		gone := row(ctx).SandboxID.String

		sb := recreated(ctx, vanish(ctx))
		Expect(sb.RestoreCheckpointID.Bytes).To(Equal(cp.ID.Bytes))
		Expect(sb.HomeGeneration.String).To(Equal(lineage))
		Expect(events(ctx, goneRestoreOlder)).To(Equal(1))
		Expect(events(ctx, goneHomeEmpty)).To(BeZero())
		Expect(after(ctx, goneRestoreOlder, "checkpoint")).To(Equal(cp.ID.String()))
		Expect(after(ctx, goneRestoreOlder, "checkpoint_at")).To(Equal(cp.StartedAt.Time.UTC().Format(time.RFC3339)))
		Expect(after(ctx, goneRestoreOlder, "home_written_at")).To(Equal(written.Time.UTC().Format(time.RFC3339)))
		Expect(after(ctx, goneRestoreOlder, "sandbox")).To(Equal(gone))
	})

	It("restores the later checkpoint after an earlier restore", func(ctx SpecContext) {
		lineage := row(ctx).HomeGeneration.String
		dirtyHome(ctx, org, user, agent.ID)
		first := backUp(ctx, nil)
		sb := recreated(ctx, vanish(ctx))
		Expect(sb.RestoreCheckpointID.Bytes).To(Equal(first.ID.Bytes))

		By("koinon-agentd restores the home; the agent works and the home is backed up again")
		Expect(q.ClearSandboxRestore(ctx, store.ClearSandboxRestoreParams{OrgID: org, AgentID: agent.ID})).To(Succeed())
		dirtyHome(ctx, org, user, agent.ID)
		second := backUp(ctx, nil)
		Expect(second.Generation).To(Equal(lineage))

		By("the actor goes away again")
		sb = recreated(ctx, vanish(ctx))
		Expect(sb.RestoreCheckpointID.Bytes).To(Equal(second.ID.Bytes), "the later checkpoint is restored")
		Expect(sb.HomeGeneration.String).To(Equal(lineage))
		Expect(events(ctx, goneRestoreOlder)).To(BeZero())
		Expect(events(ctx, goneHomeEmpty)).To(BeZero())
	})

	It("clears the restored-home mark of the gone sandbox", func(ctx SpecContext) {
		dirtyHome(ctx, org, user, agent.ID)
		backUp(ctx, nil)
		recreated(ctx, vanish(ctx))
		By("koinon-agentd restores the home, which marks the sandbox as restored")
		Expect(q.ClearSandboxRestore(ctx, store.ClearSandboxRestoreParams{OrgID: org, AgentID: agent.ID})).To(Succeed())
		marked := row(ctx)
		Expect(marked.RestoredSandboxID.Valid).To(BeTrue(), "the mark is set before the actor goes away")
		Expect(marked.RestoredSandboxID.String).To(Equal(marked.SandboxID.String))
		Expect(marked.RestoredCheckpointID.Valid).To(BeTrue())
		Expect(marked.RestoredAt.Valid).To(BeTrue())

		By("the actor goes away again")
		sb := recreated(ctx, vanish(ctx))
		Expect(sb.RestoredSandboxID.Valid).To(BeFalse(), "no mark of the gone sandbox stays")
		Expect(sb.RestoredCheckpointID.Valid).To(BeFalse())
		Expect(sb.RestoredAt.Valid).To(BeFalse())
	})

	When("checkpoints are restore-only", func() {
		BeforeEach(func() { readOnly = true })
		It("restores the checkpoint: a restore only reads", func(ctx SpecContext) {
			lineage := row(ctx).HomeGeneration.String
			dirtyHome(ctx, org, user, agent.ID)
			cp := backUp(ctx, nil)
			sb := recreated(ctx, vanish(ctx))
			Expect(sb.RestoreCheckpointID.Bytes).To(Equal(cp.ID.Bytes))
			Expect(sb.HomeGeneration.String).To(Equal(lineage))
		})
	})

	// A create that waits for a worker with room needs no spec of its own: on Substrate the actor exists after
	// such a create, so the next pass finds it and does not come back here.
	DescribeTable("a create that fails once audits one loss",
		func(ctx SpecContext, withCheckpoint bool, action string) {
			if withCheckpoint {
				backUp(ctx, func() { dirtyHome(ctx, org, user, agent.ID) })
			} else {
				dirtyHome(ctx, org, user, agent.ID)
			}
			old := vanish(ctx)
			b.fail.Store(1)
			Expect(r.ReconcileAll(ctx)).NotTo(Succeed(), "the failed create is reported")
			Expect(b.fail.Load()).To(BeNumerically("<=", 0), "the create was tried")
			Expect(events(ctx, action)).To(Equal(1))

			recreated(ctx, old)
			pass(ctx)
			Expect(events(ctx, action)).To(Equal(1), "the next pass writes no second event")
			Expect(events(ctx, goneRestoreOlder) + events(ctx, goneHomeEmpty)).To(Equal(1))
		},
		Entry("restore of an older checkpoint", true, goneRestoreOlder),
		Entry("an empty home", false, goneHomeEmpty),
	)

	DescribeTable("no checkpoint of the current home generation: the new sandbox starts empty, and one event says so",
		func(ctx SpecContext, spoil func(context.Context, store.HomeCheckpoint)) {
			lineage := row(ctx).HomeGeneration.String
			dirtyHome(ctx, org, user, agent.ID)
			if spoil != nil {
				spoil(ctx, backUp(ctx, nil))
			}
			gone := row(ctx).SandboxID.String
			sb := recreated(ctx, vanish(ctx))
			newLineage(sb, lineage)
			Expect(events(ctx, goneHomeEmpty)).To(Equal(1))
			Expect(events(ctx, goneRestoreOlder)).To(BeZero())
			Expect(after(ctx, goneHomeEmpty, "sandbox")).To(Equal(gone))
			pass(ctx)
			Expect(events(ctx, goneHomeEmpty)).To(Equal(1))
		},
		Entry("no checkpoint", nil),
		Entry("a checkpoint whose snapshot is missing", func(ctx context.Context, cp store.HomeCheckpoint) {
			n, err := q.MarkHomeCheckpointSnapshotMissing(ctx, store.MarkHomeCheckpointSnapshotMissingParams{
				OrgID: org, ID: cp.ID, SnapshotID: cp.SnapshotID.String, Error: pgtype.Text{String: "the snapshot is gone", Valid: true},
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(n).To(BeEquivalentTo(1))
		}),
		// The pointer is set only for a checkpoint of the current home generation.
		Entry("the checkpoint is not of the current home generation", func(ctx context.Context, _ store.HomeCheckpoint) {
			newer := backUp(ctx, nil)
			_, err := pool.Exec(ctx, `UPDATE home_checkpoints SET generation = 'another-lineage' WHERE org_id = $1 AND id = $2`, org, newer.ID)
			Expect(err).NotTo(HaveOccurred())
		}),
	)

	It("keeps the restore when a run leaves running while the pass decides", func(ctx SpecContext) {
		lineage := row(ctx).HomeGeneration.String
		dirtyHome(ctx, org, user, agent.ID)
		cp := backUp(ctx, nil)
		old := vanish(ctx)
		move := func() { // the run of the gone sandbox fails now and moves the home-written clock
			_, err := pool.Exec(context.Background(), `UPDATE agent_sandboxes SET home_dirtied_at = clock_timestamp() WHERE org_id = $1 AND agent_id = $2`, org, agent.ID)
			Expect(err).NotTo(HaveOccurred())
		}
		b.onNotFound.Store(&move)
		sb := recreated(ctx, old)
		Expect(b.armed.Load()).To(BeNil(), "the clock moved during the pass")
		Expect(sb.RestoreCheckpointID.Bytes).To(Equal(cp.ID.Bytes), "the restore is set")
		Expect(sb.HomeGeneration.String).To(Equal(lineage), "the home generation stays")
		Expect(events(ctx, goneRestoreOlder)).To(Equal(1), "the clock moved after the checkpoint")
	})

	It("audits the loss when the actor goes away while a run is running", func(ctx SpecContext) {
		lineage := row(ctx).HomeGeneration.String
		queueRun(ctx, org, user, agent.ID)
		claimRun(ctx, org)     // running: the harness writes the home from now on
		cp := backUp(ctx, nil) // a checkpoint while the run runs
		Expect(contentTimeAfterClock(row(ctx), cp)).To(BeTrue(), "the clock holds only the start of the run")
		sb := recreated(ctx, vanish(ctx))
		Expect(sb.RestoreCheckpointID.Bytes).To(Equal(cp.ID.Bytes))
		Expect(sb.HomeGeneration.String).To(Equal(lineage))
		Expect(events(ctx, goneRestoreOlder)).To(Equal(1), "the work after the checkpoint is lost")
		pass(ctx)
		Expect(events(ctx, goneRestoreOlder)).To(Equal(1))
	})

	It("writes no event when no harness wrote the home and no checkpoint exists", func(ctx SpecContext) {
		lineage := row(ctx).HomeGeneration.String
		Expect(row(ctx).HomeDirtiedAt.Valid).To(BeFalse())
		sb := recreated(ctx, vanish(ctx))
		newLineage(sb, lineage)
		Expect(events(ctx, goneHomeEmpty)).To(BeZero())
		Expect(events(ctx, goneRestoreOlder)).To(BeZero())
	})

	It("starts empty, with the empty-home event, when the row has no home generation", func(ctx SpecContext) {
		dirtyHome(ctx, org, user, agent.ID)
		backUp(ctx, nil)
		_, err := pool.Exec(ctx, `UPDATE agent_sandboxes SET home_generation = NULL WHERE org_id = $1 AND agent_id = $2`, org, agent.ID)
		Expect(err).NotTo(HaveOccurred())
		sb := recreated(ctx, vanish(ctx))
		Expect(sb.RestoreCheckpointID.Valid).To(BeFalse(), "no restore")
		Expect(sb.HomeGeneration.String).To(Equal(sb.SandboxID.String), "a new home generation")
		Expect(events(ctx, goneHomeEmpty)).To(Equal(1), "the written home is lost")
	})

	It("keeps a restore that is owed, and writes no event", func(ctx SpecContext) {
		lineage := row(ctx).HomeGeneration.String
		dirtyHome(ctx, org, user, agent.ID)
		owed := backUp(ctx, nil)
		_, err := q.SetSandboxRestore(ctx, store.SetSandboxRestoreParams{OrgID: org, AgentID: agent.ID, CheckpointID: owed.ID})
		Expect(err).NotTo(HaveOccurred())
		newer := backUp(ctx, func() { dirtyHome(ctx, org, user, agent.ID) })
		Expect(newer.FinishedAt.Time.After(owed.FinishedAt.Time)).To(BeTrue())

		sb := recreated(ctx, vanish(ctx))
		Expect(sb.RestoreCheckpointID.Bytes).To(Equal(owed.ID.Bytes), "the owed restore is kept")
		Expect(sb.HomeGeneration.String).To(Equal(lineage))
		Expect(events(ctx, goneRestoreOlder)).To(BeZero())
		Expect(events(ctx, goneHomeEmpty)).To(BeZero())
	})

	Context("without home checkpoints", func() {
		// startsEmpty checks the sandbox that replaces the gone one: no restore, a new home generation and no
		// event, although a harness wrote the home and a complete checkpoint of it exists.
		startsEmpty := func(ctx context.Context, lineage, old string) {
			GinkgoHelper()
			newLineage(recreated(ctx, old), lineage)
			Expect(events(ctx, goneHomeEmpty)).To(BeZero())
			Expect(events(ctx, goneRestoreOlder)).To(BeZero())
		}
		When("checkpoints are off", func() {
			BeforeEach(func() { checkpointsOn = false })
			It("starts empty with a new home generation and no event", func(ctx SpecContext) {
				lineage := row(ctx).HomeGeneration.String
				dirtyHome(ctx, org, user, agent.ID)
				backUp(ctx, nil)
				startsEmpty(ctx, lineage, vanish(ctx))
			})
		})
		When("the agent is ephemeral", func() {
			BeforeEach(func() { ephemeral = true })
			It("starts empty with a new home generation and no event", func(ctx SpecContext) {
				lineage := row(ctx).HomeGeneration.String
				By("the queued run of the task runs and ends; the task stays open, and so does its sandbox")
				run := claimRun(ctx, org)
				_, err := q.FinishRun(ctx, store.FinishRunParams{Outcome: store.RunStateSucceeded, OrgID: org, ID: run.ID, Epoch: run.Epoch})
				Expect(err).NotTo(HaveOccurred())
				Expect(row(ctx).HomeDirtiedAt.Valid).To(BeTrue())
				backUp(ctx, nil)
				old := vanish(ctx)

				By("the next run of the task wants the sandbox again")
				_, err = q.CreateRun(ctx, store.CreateRunParams{OrgID: org, AgentID: agent.ID, TaskID: run.TaskID, MaxWallClockSeconds: 1800})
				Expect(err).NotTo(HaveOccurred())
				startsEmpty(ctx, lineage, old)
			})
		})
	})
})

// contentTimeAfterClock reports whether the checkpoint started after the home-written clock of the row.
func contentTimeAfterClock(sb store.AgentSandbox, cp store.HomeCheckpoint) bool {
	return sb.HomeDirtiedAt.Valid && cp.StartedAt.Time.After(sb.HomeDirtiedAt.Time)
}
