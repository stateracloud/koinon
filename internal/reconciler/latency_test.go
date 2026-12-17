// SPDX-License-Identifier: Apache-2.0

package reconciler_test

import (
	"context"
	"errors"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/stateracloud/koinon/internal/gateway/staterev"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/stateracloud/koinon/internal/audit"
	"github.com/stateracloud/koinon/internal/db/store"
	"github.com/stateracloud/koinon/internal/execution"
	"github.com/stateracloud/koinon/internal/harness"
	"github.com/stateracloud/koinon/internal/orgsettings"
	"github.com/stateracloud/koinon/internal/prices"
	"github.com/stateracloud/koinon/internal/questions"
	"github.com/stateracloud/koinon/internal/reconciler"
	"github.com/stateracloud/koinon/internal/testing/fakebackend"
	"github.com/stateracloud/koinon/internal/wake"
	"github.com/stateracloud/koinon/pricing"
)

// Latency defaults (plan item LT1, ADRs 0049, 0065, 0066): the warm window per park reason, the
// per-org tunables, the pre-wake signal, and sandbox jobs that do not wait for a gateway reload.
var _ = Describe("Reconciler latency defaults", func() {
	var (
		osg     *fakebackend.Backend
		backend *fakebackend.Backend
		mg      *fakeModelGateway
		now     atomic.Pointer[time.Time]
		cfg     reconciler.Config
		org     pgtype.UUID
		user    pgtype.UUID
		r       *reconciler.Reconciler
	)
	advance := func(d time.Duration) {
		t := time.Now().Add(d)
		now.Store(&t)
	}
	phase := func(agent pgtype.UUID) execution.Phase {
		names := execution.AgentObjectNames(org.Bytes, agent.Bytes)
		return osg.Sandbox(execution.WorkspaceName(org.Bytes), names.Sandbox).Phase
	}
	pass := func(ctx context.Context) {
		GinkgoHelper()
		Expect(r.ReconcileAll(ctx)).To(Succeed())
	}

	BeforeEach(func(ctx SpecContext) {
		osg = fakebackend.New()
		backend = osg
		mg = &fakeModelGateway{}
		now.Store(nil)
		cfg = reconciler.Config{
			KeepWarmPerOrg: 2,
			Prices:         prices.NewResolver(pricing.Embedded()),
			Gateway:        reconciler.Endpoint{Host: "koinon-gateway.koinon.svc", Port: 8080},
			Keys:           ring,
			ProviderKeys:   reconciler.KubeProviderKeys{Client: fake.NewClientset(), Namespace: namespace, Name: "koinon-gateway-providers"},
			ProviderKeyDir: "/secrets/providers",
			URLPolicy:      testPolicy,
			Harnesses: map[string]reconciler.Harness{
				harness.OpenCode: {Image: image},
			},
			RuntimeClassName: "kata",
			Logger:           slog.New(slog.NewTextHandler(GinkgoWriter, &slog.HandlerOptions{Level: slog.LevelDebug})),
			Now: func() time.Time {
				if t := now.Load(); t != nil {
					return *t
				}
				return time.Now()
			},
		}
		org, user = newOrg(ctx)
		addProvider(ctx, org, user, "upstream", "", "fake")
		kube := fake.NewClientset()
		var err2 error
		r, err2 = reconciler.New(pool, backend, mg, reconciler.KubeSecrets{Client: kube, Namespace: namespace}, cfg)
		Expect(err2).NotTo(HaveOccurred())
	})

	// parked brings the agent to a Ready sandbox with a run parked for reason.
	parked := func(ctx context.Context, reason store.RunParkReason) store.Agent {
		GinkgoHelper()
		agent := newAgent(ctx, org, user)
		pass(ctx)
		coolDown(ctx, org, agent.ID)
		queueRun(ctx, org, user, agent.ID)
		run := claimRun(ctx, org)
		_, err := q.ParkRun(ctx, store.ParkRunParams{OrgID: org, ID: run.ID, Epoch: run.Epoch, ParkReason: reason})
		Expect(err).NotTo(HaveOccurred())
		return agent
	}

	DescribeTable("keeps a sandbox warm for the park reason's window",
		func(ctx SpecContext, reason store.RunParkReason, stoppedAt11, stoppedAt16 bool) {
			agent := parked(ctx, reason)
			advance(9 * time.Minute)
			pass(ctx)
			Expect(phase(agent.ID)).To(Equal(execution.PhaseReady), "within the idle timeout")

			advance(11 * time.Minute)
			pass(ctx)
			Expect(phase(agent.ID) == execution.PhaseStopped).To(Equal(stoppedAt11), "11 minutes after the park")

			advance(16 * time.Minute)
			pass(ctx)
			Expect(phase(agent.ID) == execution.PhaseStopped).To(Equal(stoppedAt16), "16 minutes after the park")
		},
		Entry("a2a: 15 minutes", store.RunParkReasonA2a, false, true),
		Entry("input_required: 15 minutes", store.RunParkReasonInputRequired, false, true),
		Entry("approval: the 10 minute idle timeout", store.RunParkReasonApproval, true, true),
		Entry("budget: the 10 minute idle timeout", store.RunParkReasonBudget, true, true),
	)

	It("takes the idle timeout and the park window from the org's settings", func(ctx SpecContext) {
		idle, warm := 2*time.Minute, 30*time.Minute
		Expect(orgsettings.Set(ctx, q, org, orgsettings.Override{IdleTimeout: &idle, ParkWarm: &warm})).To(Succeed())

		a2a := parked(ctx, store.RunParkReasonA2a)
		advance(20 * time.Minute)
		pass(ctx)
		Expect(phase(a2a.ID)).To(Equal(execution.PhaseReady), "warm for the org's 30 minutes")
		advance(31 * time.Minute)
		pass(ctx)
		Expect(phase(a2a.ID)).To(Equal(execution.PhaseStopped))

		now.Store(nil)
		approval := parked(ctx, store.RunParkReasonApproval)
		advance(3 * time.Minute)
		pass(ctx)
		Expect(phase(approval.ID)).To(Equal(execution.PhaseStopped), "idle after the org's 2 minutes")
	})

	// askParked brings the agent to a Ready sandbox with a run parked on an ask_user question
	// (TK3): the question is created, opened and the run parked as agentd does at the turn's end.
	askParked := func(ctx context.Context) (store.Agent, store.Run, store.Question) {
		GinkgoHelper()
		agent := newAgent(ctx, org, user)
		pass(ctx)
		coolDown(ctx, org, agent.ID)
		queued := queueRun(ctx, org, user, agent.ID)
		run := claimRun(ctx, org)
		var row store.Question
		Expect(pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
			qq := store.New(tx)
			var err error
			row, _, err = questions.Create(ctx, qq, questions.Ask{
				Org: org, Task: queued.TaskID, Run: run.ID, Agent: agent.ID,
				Target: questions.Target{Kind: store.NotifyTargetKindUser, User: user}, Recipients: []pgtype.UUID{user},
				Question: "Which region?", Choices: []string{"eu", "us"}, Default: "eu",
			})
			if err != nil {
				return err
			}
			if _, err := questions.OpenForRun(ctx, qq, org, run.ID, queued.TaskID); err != nil {
				return err
			}
			_, err = qq.ParkRun(ctx, store.ParkRunParams{OrgID: org, ID: run.ID, Epoch: run.Epoch, ParkReason: store.RunParkReasonInputRequired})
			return err
		})).To(Succeed())
		return agent, run, row
	}
	answer := func(ctx context.Context, row store.Question) {
		GinkgoHelper()
		_, err := audit.InTx(ctx, pool, func(q *store.Queries, b audit.Batch) error {
			_, err := questions.Respond(ctx, q, b, org, row.ID, user, questions.Answer{Kind: store.QuestionAnswerKindChoice, Text: "us"})
			return err
		})
		Expect(err).NotTo(HaveOccurred())
	}

	It("resumes an ask_user question answered within the warm window without a sandbox start", func(ctx SpecContext) {
		agent, run, row := askParked(ctx)
		creates, stops := osg.Calls("CreateSandbox"), osg.Calls("StopSandbox")
		advance(14 * time.Minute)
		pass(ctx)
		Expect(phase(agent.ID)).To(Equal(execution.PhaseReady), "still running 14 minutes after the park")

		answer(ctx, row)
		now.Store(nil)
		pass(ctx)
		got, err := q.GetRun(ctx, store.GetRunParams{OrgID: org, ID: run.ID})
		Expect(err).NotTo(HaveOccurred())
		Expect(got.ReadyAt.Valid).To(BeTrue(), "the run is claimable")
		Expect(phase(agent.ID)).To(Equal(execution.PhaseReady))
		Expect(osg.Calls("CreateSandbox")).To(Equal(creates), "no sandbox was created for the answer")
		Expect(osg.Calls("StopSandbox")).To(Equal(stops), "and none was stopped")
	})

	It("starts the stopped sandbox for an ask_user answer that comes after the warm window, without recreating it", func(ctx SpecContext) {
		agent, _, row := askParked(ctx)
		creates := osg.Calls("CreateSandbox")
		advance(16 * time.Minute)
		pass(ctx)
		Expect(phase(agent.ID)).To(Equal(execution.PhaseStopped), "stopped after the 15 minute window")

		answer(ctx, row)
		now.Store(nil)
		pass(ctx)
		Expect(phase(agent.ID)).To(Equal(execution.PhaseReady), "the answer starts it for the resumed run")
		Expect(osg.Calls("CreateSandbox")).To(Equal(creates), "the home volume stays: agentd resumes with session/load")
	})

	It("counts a pre-wake signal as activity, and starts a stopped sandbox for it", func(ctx SpecContext) {
		agent := newAgent(ctx, org, user)
		pass(ctx)
		coolDown(ctx, org, agent.ID)
		advance(9 * time.Minute)
		pass(ctx)
		Expect(phase(agent.ID)).To(Equal(execution.PhaseReady))

		By("a signal near the idle deadline restarts the idle clock")
		woke, err := wake.Agent(ctx, q, org, agent.ID)
		Expect(err).NotTo(HaveOccurred())
		Expect(woke).To(BeTrue())
		// The signal is stamped with the database clock; place it 9 minutes in, on the test's clock.
		_, err = pool.Exec(ctx, `UPDATE agent_sandboxes SET woken_at = $2 WHERE agent_id = $1`, agent.ID, time.Now().Add(9*time.Minute))
		Expect(err).NotTo(HaveOccurred())
		advance(12 * time.Minute) // 3 minutes after the signal, 12 after the start
		pass(ctx)
		Expect(phase(agent.ID)).To(Equal(execution.PhaseReady), "kept up by the signal")

		By("a stopped sandbox starts for a signal, before any run exists")
		advance(30 * time.Minute)
		pass(ctx)
		Expect(phase(agent.ID)).To(Equal(execution.PhaseStopped))
		now.Store(nil)
		_, err = wake.CronDue(ctx, q, org, agent.ID)
		Expect(err).NotTo(HaveOccurred())
		pass(ctx)
		Expect(phase(agent.ID)).To(Equal(execution.PhaseReady))

		By("and stops again when no run follows")
		advance(11 * time.Minute)
		pass(ctx)
		Expect(phase(agent.ID)).To(Equal(execution.PhaseStopped))
		advance(12 * time.Minute)
		pass(ctx)
		Expect(phase(agent.ID)).To(Equal(execution.PhaseStopped), "an old signal does not start it again")
	})

	// Issue #1544: while no Substrate worker has room, the start is refused with ResourceExhausted. The
	// sandbox row (the reconciler's alone) says so, the run stays queued, and the reason clears when the
	// sandbox starts. The agent's lifecycle status is not touched (ADR 0020 amendment 2026-11-30).
	It("records that it waits for a free worker while no worker has room, and clears it when the sandbox starts", func(ctx SpecContext) {
		full := &atomic.Bool{}
		refusing := &noRoomBackend{Compute: backend, full: full}
		var err error
		r, err = reconciler.New(pool, refusing, mg, reconciler.KubeSecrets{Client: fake.NewClientset(), Namespace: namespace}, cfg)
		Expect(err).NotTo(HaveOccurred())
		agent := newAgent(ctx, org, user)
		pass(ctx)
		coolDown(ctx, org, agent.ID)
		advance(11 * time.Minute)
		pass(ctx)
		Expect(phase(agent.ID)).To(Equal(execution.PhaseStopped))
		now.Store(nil)
		reasonOf := func() (reason, message string) {
			GinkgoHelper()
			Expect(pool.QueryRow(ctx, `SELECT reason, message FROM agent_sandboxes WHERE agent_id = $1`, agent.ID).Scan(&reason, &message)).To(Succeed())
			return reason, message
		}
		Expect(reasonOf()).To(Equal(""), "nothing waits before a run asks")

		full.Store(true)
		queueRun(ctx, org, user, agent.ID)
		pass(ctx)
		reason, message := reasonOf()
		Expect(reason).To(Equal(execution.NoWorkerRoomReason))
		Expect(message).To(Equal("waiting for a free worker"))
		Expect(execution.RowWaitCause(reason)).To(Equal(execution.WaitCauseNoNodes))
		Expect(phase(agent.ID)).To(Equal(execution.PhaseStopped))
		var status string
		Expect(pool.QueryRow(ctx, `SELECT status::text FROM agents WHERE id = $1`, agent.ID).Scan(&status)).To(Succeed())
		Expect(status).To(Equal("active"), "the lifecycle status is not the place for the wait")
		var failed int
		Expect(pool.QueryRow(ctx, `SELECT count(*) FROM runs WHERE org_id = $1 AND state = 'failed'`, org).Scan(&failed)).To(Succeed())
		Expect(failed).To(BeZero(), "the run waits in the queue")

		By("a later pass with room places the agent and clears the reason")
		full.Store(false)
		pass(ctx)
		Expect(phase(agent.ID)).To(Equal(execution.PhaseReady))
		Expect(reasonOf()).To(Equal(""))
	})

	// Substrate v1.1.0 refuses the resume of an actor that is larger than every eligible worker with FailedPrecondition
	// (upstream #3600; before, ResourceExhausted). It is the same wait: the run stays queued and a larger worker can come.
	It("records that it waits for a free worker while the sandbox is larger than every worker", func(ctx SpecContext) {
		full := &atomic.Bool{}
		refusing := &noRoomBackend{Compute: backend, full: full, refusal: status.Error(codes.FailedPrecondition, "the actor is larger than every eligible worker")}
		var err error
		r, err = reconciler.New(pool, refusing, mg, reconciler.KubeSecrets{Client: fake.NewClientset(), Namespace: namespace}, cfg)
		Expect(err).NotTo(HaveOccurred())
		agent := newAgent(ctx, org, user)
		pass(ctx)
		coolDown(ctx, org, agent.ID)
		advance(11 * time.Minute)
		pass(ctx)
		Expect(phase(agent.ID)).To(Equal(execution.PhaseStopped))
		now.Store(nil)

		full.Store(true)
		queueRun(ctx, org, user, agent.ID)
		pass(ctx)
		var reason, message string
		Expect(pool.QueryRow(ctx, `SELECT reason, message FROM agent_sandboxes WHERE agent_id = $1`, agent.ID).Scan(&reason, &message)).To(Succeed())
		Expect(reason).To(Equal(execution.NoWorkerRoomReason))
		Expect(message).To(Equal("waiting for a free worker"))
		var failed int
		Expect(pool.QueryRow(ctx, `SELECT count(*) FROM runs WHERE org_id = $1 AND state = 'failed'`, org).Scan(&failed)).To(Succeed())
		Expect(failed).To(BeZero(), "the run waits in the queue")

		By("a later pass with a worker that is large enough places the agent")
		full.Store(false)
		pass(ctx)
		Expect(phase(agent.ID)).To(Equal(execution.PhaseReady))
	})

	// Issue #1544: Substrate resumes a new actor inside the create. When no worker has room, the actor exists but
	// stays stopped: the create is a wait, not a failure, and the next pass starts it (no second create).
	It("records that it waits for a free worker when the first-boot resume of a create finds no room", func(ctx SpecContext) {
		full := &atomic.Bool{}
		full.Store(true)
		refusing := &noRoomCreator{noRoomBackend: noRoomBackend{Compute: backend, full: full}}
		var err error
		r, err = reconciler.New(pool, refusing, mg, reconciler.KubeSecrets{Client: fake.NewClientset(), Namespace: namespace}, cfg)
		Expect(err).NotTo(HaveOccurred())
		agent := newAgent(ctx, org, user)
		pass(ctx)
		var reason, message string
		Expect(pool.QueryRow(ctx, `SELECT reason, message FROM agent_sandboxes WHERE agent_id = $1`, agent.ID).Scan(&reason, &message)).To(Succeed())
		Expect(reason).To(Equal(execution.NoWorkerRoomReason))
		Expect(message).To(Equal("waiting for a free worker"))
		Expect(phase(agent.ID)).To(Equal(execution.PhaseStopped))
		var st string
		Expect(pool.QueryRow(ctx, `SELECT status::text FROM agents WHERE id = $1`, agent.ID).Scan(&st)).To(Succeed())
		Expect(st).To(Equal("active"))
		var failed int
		Expect(pool.QueryRow(ctx, `SELECT count(*) FROM runs WHERE org_id = $1 AND state = 'failed'`, org).Scan(&failed)).To(Succeed())
		Expect(failed).To(BeZero())
		var uid pgtype.Text
		Expect(pool.QueryRow(ctx, `SELECT actor_uid FROM agent_sandboxes WHERE agent_id = $1`, agent.ID).Scan(&uid)).To(Succeed())
		Expect(uid.Valid).To(BeFalse(), "no actor UID is written for a sandbox that did not start")

		By("a pass with room starts the sandbox, without a second create")
		full.Store(false)
		pass(ctx)
		Expect(refusing.creates.Load()).To(BeEquivalentTo(1))
		Expect(phase(agent.ID)).To(Equal(execution.PhaseReady))
		Expect(pool.QueryRow(ctx, `SELECT reason FROM agent_sandboxes WHERE agent_id = $1`, agent.ID).Scan(&reason)).To(Succeed())
		Expect(reason).To(Equal(""))
	})

	// Issue #1544: a repoint that cannot resume the actor for lack of a worker is the same wait, and the sandbox
	// that the repoint kept is not deleted.
	It("records that it waits for a free worker when the resume after a repoint finds no room", func(ctx SpecContext) {
		repointing := &noRoomRepointer{Compute: backend}
		var err error
		r, err = reconciler.New(pool, repointing, mg, reconciler.KubeSecrets{Client: fake.NewClientset(), Namespace: namespace}, cfg)
		Expect(err).NotTo(HaveOccurred())
		agent := newAgent(ctx, org, user)
		pass(ctx)
		Expect(phase(agent.ID)).To(Equal(execution.PhaseReady))
		Expect(repointing.repoints.Load()).To(BeZero())

		repointing.changed.Store(true) // the spec of the sandbox changed
		pass(ctx)
		Expect(repointing.repoints.Load()).To(BeEquivalentTo(1))
		var reason, message string
		Expect(pool.QueryRow(ctx, `SELECT reason, message FROM agent_sandboxes WHERE agent_id = $1`, agent.ID).Scan(&reason, &message)).To(Succeed())
		Expect(reason).To(Equal(execution.NoWorkerRoomReason))
		Expect(message).To(Equal("waiting for a free worker"))
		Expect(phase(agent.ID)).To(Equal(execution.PhaseReady), "the repointed sandbox is kept")
	})

	// A sandbox starts on demand (old issue 315): activating agents creates nothing; the first run, a
	// pre-wake signal or a keep-warm request does. The operator caps keep-warm sandboxes per org.
	Describe("starting on demand", func() {
		created := func() int { return osg.Calls("CreateSandbox") }
		onDemand := func(ctx context.Context) store.Agent {
			GinkgoHelper()
			return newOnDemandAgent(ctx, org, user, `{"instructions":"help"}`)
		}

		It("creates no sandbox for agents that are only activated", func(ctx SpecContext) {
			var agents []store.Agent
			for range 5 {
				agents = append(agents, onDemand(ctx))
			}
			pass(ctx)
			pass(ctx)
			Expect(created()).To(Equal(0))
			for _, a := range agents {
				var phase string
				Expect(pool.QueryRow(ctx, `SELECT phase FROM agent_sandboxes WHERE agent_id = $1`, a.ID).Scan(&phase)).To(Succeed())
				Expect(phase).To(Equal("Idle"))
			}
		})

		It("serves a new agent when koinon-gateway acks its key, and a pass never waits for it (#1334)", func(ctx SpecContext) {
			keepCopyLive("copy-1334", "copy-1334", true)
			DeferCleanup(func() { _ = staterev.ForgetCopy(context.Background(), pool, "copy-1334", "copy-1334") })
			agent := onDemand(ctx)
			queueRun(ctx, org, user, agent.ID)

			By("a live copy has not acked the revision that holds the key: the pass ends at once and starts nothing")
			start := time.Now()
			pass(ctx)
			Expect(time.Since(start)).To(BeNumerically("<", 5*time.Second), "applying a key never blocks a pass")
			Expect(created()).To(Equal(0), "the sandbox waits for the ack")

			By("the copy acks: the next pass starts the sandbox")
			ackCopy(ctx, "copy-1334")
			pass(ctx)
			Expect(created()).To(Equal(1))
			Expect(phase(agent.ID)).To(Equal(execution.PhaseReady))
		})

		It("wakes a reconcile pass when a copy acks a revision", func(ctx SpecContext) {
			conn, err := pool.Acquire(ctx)
			Expect(err).NotTo(HaveOccurred())
			defer conn.Release()
			_, err = conn.Exec(ctx, "LISTEN "+staterev.ReconcileChannel)
			Expect(err).NotTo(HaveOccurred())
			onDemand(ctx)
			pass(ctx)
			keepCopyLive("copy-wake", "copy-wake", true)
			DeferCleanup(func() { _ = staterev.ForgetCopy(context.Background(), pool, "copy-wake", "copy-wake") })
			ackCopy(ctx, "copy-wake")
			wctx, cancel := context.WithTimeout(ctx, 10*time.Second)
			defer cancel()
			n, err := conn.Conn().WaitForNotification(wctx)
			Expect(err).NotTo(HaveOccurred(), "an ack sends a notification on the reconcile channel")
			Expect(n.Channel).To(Equal(staterev.ReconcileChannel))
		})

		It("creates the sandbox of the agent whose first run is queued, and no other", func(ctx SpecContext) {
			busy, idle := onDemand(ctx), onDemand(ctx)
			pass(ctx)
			Expect(created()).To(Equal(0))
			queueRun(ctx, org, user, busy.ID)
			pass(ctx)
			Expect(created()).To(Equal(1))
			Expect(phase(busy.ID)).To(Equal(execution.PhaseReady))
			var n int
			Expect(pool.QueryRow(ctx, `SELECT count(*) FROM agent_sandboxes WHERE agent_id = $1 AND phase = 'Idle'`, idle.ID).Scan(&n)).To(Succeed())
			Expect(n).To(Equal(1))
		})

		It("queues a burst of runs behind the org's sandbox creation rate and fails none (issue #27)", func(ctx SpecContext) {
			rate := 2
			Expect(orgsettings.Set(ctx, q, org, orgsettings.Override{SandboxCreationsPerMinute: &rate})).To(Succeed())
			var agents []store.Agent
			for range 5 {
				a := onDemand(ctx)
				queueRun(ctx, org, user, a.ID)
				agents = append(agents, a)
			}
			pass(ctx)
			pass(ctx)
			Expect(created()).To(Equal(2), "only the org's rate is created in the minute")
			held := 0
			for _, a := range agents {
				var ph string
				Expect(pool.QueryRow(ctx, `SELECT phase FROM agent_sandboxes WHERE agent_id = $1`, a.ID).Scan(&ph)).To(Succeed())
				if ph == "WaitingForCreationRate" {
					held++
				}
			}
			Expect(held).To(Equal(3), "the rest wait with a reason and their runs stay queued")
			var failed int
			Expect(pool.QueryRow(ctx, `SELECT count(*) FROM runs WHERE org_id = $1 AND state = 'failed'`, org).Scan(&failed)).To(Succeed())
			Expect(failed).To(BeZero())

			By("slots free as the minute passes")
			_, err := pool.Exec(ctx, `UPDATE sandbox_creations SET created_at = now() - interval '61 seconds' WHERE org_id = $1`, org)
			Expect(err).NotTo(HaveOccurred())
			pass(ctx)
			Expect(created()).To(Equal(4))
		})

		It("creates the sandbox for a pre-wake signal", func(ctx SpecContext) {
			a := onDemand(ctx)
			pass(ctx)
			woke, err := wake.Agent(ctx, q, org, a.ID)
			Expect(err).NotTo(HaveOccurred())
			Expect(woke).To(BeTrue())
			pass(ctx)
			Expect(created()).To(Equal(1))
		})

		It("creates a keep-warm agent's sandbox at once and keeps it up past the idle timeout", func(ctx SpecContext) {
			a := onDemand(ctx)
			keepWarm(ctx, org, a.ID)
			pass(ctx)
			Expect(phase(a.ID)).To(Equal(execution.PhaseReady))
			advance(time.Hour)
			pass(ctx)
			Expect(phase(a.ID)).To(Equal(execution.PhaseReady), "keep-warm is never idle-stopped")

			By("turning it off lets the idle stop apply")
			coolDown(ctx, org, a.ID)
			pass(ctx)
			Expect(phase(a.ID)).To(Equal(execution.PhaseStopped))
		})

		// #101: a keep-warm agent is prepared at activation (its sandbox, so its image pull and home
		// volume, exist before the first run); an agent that is not keep-warm prepares on its first run.
		It("prepares only the keep-warm agent at activation, so its first run creates nothing", func(ctx SpecContext) {
			warm, cold := onDemand(ctx), onDemand(ctx)
			keepWarm(ctx, org, warm.ID)
			pass(ctx)
			Expect(created()).To(Equal(1), "activation prepares the keep-warm agent and no other")
			Expect(phase(warm.ID)).To(Equal(execution.PhaseReady))

			queueRun(ctx, org, user, warm.ID)
			pass(ctx)
			Expect(created()).To(Equal(1), "the first run of the prepared agent creates no sandbox and no volume")
			Expect(osg.Calls("StartSandbox")).To(BeZero(), "nor does it start one")
			Expect(phase(warm.ID)).To(Equal(execution.PhaseReady))

			queueRun(ctx, org, user, cold.ID)
			pass(ctx)
			Expect(created()).To(Equal(2), "the agent that is not keep-warm prepares on its first run")
		})

		It("grants keep-warm to the oldest agents up to the operator's cap per org", func(ctx SpecContext) {
			var agents []store.Agent
			for range 4 {
				a := onDemand(ctx)
				keepWarm(ctx, org, a.ID)
				agents = append(agents, a)
			}
			capped, err := reconciler.New(pool, backend, mg, reconciler.KubeSecrets{Client: fake.NewClientset(), Namespace: namespace},
				func() reconciler.Config { c := cfg; c.KeepWarmPerOrg = 3; return c }())
			Expect(err).NotTo(HaveOccurred())
			Expect(capped.ReconcileAll(ctx)).To(Succeed())
			Expect(created()).To(Equal(3))
			Expect(phase(agents[0].ID)).To(Equal(execution.PhaseReady))
			var phaseOfLast string
			Expect(pool.QueryRow(ctx, `SELECT phase FROM agent_sandboxes WHERE agent_id = $1`, agents[3].ID).Scan(&phaseOfLast)).To(Succeed())
			Expect(phaseOfLast).To(Equal("Idle"), "over the cap: it starts on demand")
			granted := func(a store.Agent) bool {
				var g bool
				Expect(pool.QueryRow(ctx, `SELECT keep_warm_granted FROM agents WHERE id = $1`, a.ID).Scan(&g)).To(Succeed())
				return g
			}
			Expect([]bool{granted(agents[0]), granted(agents[1]), granted(agents[2]), granted(agents[3])}).To(Equal([]bool{true, true, true, false}),
				"the pass records which requests the cap granted, for the API (#100)")

			By("the cap is per org")
			org2, user2 := newOrg(ctx)
			addProvider(ctx, org2, user2, "upstream", "", "fake")
			other := newAgent(ctx, org2, user2)
			Expect(capped.ReconcileAll(ctx)).To(Succeed())
			Expect(created()).To(Equal(4))
			Expect(other.ID.Valid).To(BeTrue())

			By("withdrawing a request frees its place for the next agent")
			coolDown(ctx, org, agents[0].ID)
			Expect(capped.ReconcileAll(ctx)).To(Succeed())
			Expect([]bool{granted(agents[0]), granted(agents[3])}).To(Equal([]bool{false, true}))
		})

		DescribeTable("grants no keep-warm when the cap is zero (the default) or negative", func(ctx SpecContext, limit int) {
			a := onDemand(ctx)
			keepWarm(ctx, org, a.ID)
			none, err := reconciler.New(pool, backend, mg, reconciler.KubeSecrets{Client: fake.NewClientset(), Namespace: namespace},
				func() reconciler.Config { c := cfg; c.KeepWarmPerOrg = limit; return c }())
			Expect(err).NotTo(HaveOccurred())
			Expect(none.ReconcileAll(ctx)).To(Succeed())
			Expect(created()).To(Equal(0))
			var g bool
			Expect(pool.QueryRow(ctx, `SELECT keep_warm_granted FROM agents WHERE id = $1`, a.ID).Scan(&g)).To(Succeed())
			Expect(g).To(BeFalse(), "the request stays, not granted")
		},
			Entry("zero, the default (#1090)", reconciler.DefaultKeepWarmPerOrg),
			Entry("negative", -1),
		)

		It("keeps the grant of an agent whose prepare fails once, and the next agent does not take its place", func(ctx SpecContext) {
			first, second := onDemand(ctx), onDemand(ctx)
			keepWarm(ctx, org, first.ID)
			keepWarm(ctx, org, second.ID)
			one, err := reconciler.New(pool, backend, mg, reconciler.KubeSecrets{Client: fake.NewClientset(), Namespace: namespace},
				func() reconciler.Config { c := cfg; c.KeepWarmPerOrg = 1; return c }())
			Expect(err).NotTo(HaveOccurred())
			Expect(one.ReconcileAll(ctx)).To(Succeed())
			granted := func(a store.Agent) bool {
				var g bool
				Expect(pool.QueryRow(ctx, `SELECT keep_warm_granted FROM agents WHERE id = $1`, a.ID).Scan(&g)).To(Succeed())
				return g
			}
			Expect([]bool{granted(first), granted(second)}).To(Equal([]bool{true, false}))

			By("the first agent has no sandbox row, so its prepare needs the workspace, and that fails once")
			_, err = pool.Exec(ctx, `DELETE FROM agent_sandboxes WHERE agent_id = $1`, first.ID)
			Expect(err).NotTo(HaveOccurred())
			osg.FailNext("EnsureWorkspace", errors.New("gateway unavailable"))
			Expect(one.ReconcileAll(ctx)).NotTo(Succeed(), "the failed prepare is reported")
			Expect([]bool{granted(first), granted(second)}).To(Equal([]bool{true, false}),
				"no decision for the first agent: it keeps its grant and the second does not take its place")

			By("the next pass decides again")
			Expect(one.ReconcileAll(ctx)).To(Succeed())
			Expect([]bool{granted(first), granted(second)}).To(Equal([]bool{true, false}))
		})
	})
})

// noRoomBackend refuses a sandbox start as Substrate does when no worker has room: ResourceExhausted, or the
// status in refusal when it is set.
type noRoomBackend struct {
	execution.Compute
	full    *atomic.Bool
	refusal error
}

func (b *noRoomBackend) StartSandbox(ctx context.Context, ws, name string) (execution.Sandbox, error) {
	if b.full.Load() {
		refusal := b.refusal
		if refusal == nil {
			refusal = status.Error(codes.ResourceExhausted, "no worker has room")
		}
		return execution.Sandbox{}, execution.GRPCError("StartSandbox", refusal)
	}
	return b.Compute.StartSandbox(ctx, ws, name)
}

// noRoomCreator makes the sandbox as Substrate does and, while full is set, leaves it stopped and refuses the
// first-boot resume of the create with ResourceExhausted.
type noRoomCreator struct {
	noRoomBackend
	creates atomic.Int32
}

func (b *noRoomCreator) CreateSandbox(ctx context.Context, ws string, spec execution.SandboxSpec) (execution.Sandbox, error) {
	b.creates.Add(1)
	sb, err := b.Compute.CreateSandbox(ctx, ws, spec)
	if err != nil || !b.full.Load() {
		return sb, err
	}
	if _, err := b.StopSandbox(ctx, ws, sb.Name); err != nil {
		return execution.Sandbox{}, err
	}
	return execution.Sandbox{}, execution.GRPCError("ResumeActor", status.Error(codes.ResourceExhausted, "no worker has room"))
}

// noRoomRepointer is a Substrate-like backend for one repoint: once changed is set, its spec identity differs
// from the sandbox's, and the repoint worked but the resume found no worker with room.
type noRoomRepointer struct {
	execution.Compute
	changed  atomic.Bool
	repoints atomic.Int32
}

func (b *noRoomRepointer) SpecID(string, execution.SandboxSpec) (string, error) {
	if b.changed.Load() {
		return "changed", nil
	}
	return "", nil
}

func (b *noRoomRepointer) RepointSandbox(_ context.Context, _, _ string, _ execution.SandboxSpec) (execution.Sandbox, error) {
	b.repoints.Add(1)
	cause := execution.GRPCError("ResumeActor", status.Error(codes.ResourceExhausted, "no worker has room"))
	return execution.Sandbox{}, &execution.Error{Op: "RepointSandbox", Kind: execution.ErrRepointResume, Err: cause}
}
