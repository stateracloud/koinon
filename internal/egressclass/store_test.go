// SPDX-License-Identifier: Apache-2.0

package egressclass_test

import (
	"fmt"
	"math/rand"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/db/store"
	"github.com/stateracloud/koinon/internal/egressclass"
	"github.com/stateracloud/koinon/internal/testing/pgtest"
	"github.com/stateracloud/koinon/internal/testing/propseed"
)

// The SQL of the home mark (migration 00162: MarkHomePrivateData, StartEmptyHomeMark, and the parts of
// RecordAgentSandbox and SetSandboxRestore) does what egressclass.HomeMark does. These specs run the same steps
// on a real row and on the model and compare what the home has held after each step.
var _ = Describe("the home mark in the store", Ordered, func() {
	var (
		pool *pgxpool.Pool
		q    *store.Queries
	)

	BeforeAll(func(ctx SpecContext) {
		pool = pgtest.Start(ctx)
		q = store.New(pool)
	}, NodeTimeout(3*time.Minute))

	// row is one agent's sandbox row, with the model beside it.
	type row struct {
		org, agent pgtype.UUID
		model      egressclass.HomeMark
		// generation and sandbox are what RecordAgentSandbox keeps; restore says a restore is pending, and from is
		// the generation of its checkpoint.
		generation, sandbox string
		restore             bool
		from                string
		ids                 int
	}

	newRow := func(ctx SpecContext) *row {
		GinkgoHelper()
		org, user, _ := pgtest.NewOrg(ctx, pool)
		a, err := q.CreateAgent(ctx, store.CreateAgentParams{OrgID: org, DisplayName: pgtest.Uniq("a"), Harness: "opencode", CreatedBy: user})
		Expect(err).NotTo(HaveOccurred())
		ws := pgtest.Uniq("ws")
		_, err = q.UpsertOrgWorkspace(ctx, store.UpsertOrgWorkspaceParams{OrgID: org, Workspace: ws})
		Expect(err).NotTo(HaveOccurred())
		_, err = q.CreateAgentSandbox(ctx, store.CreateAgentSandboxParams{
			OrgID: org, AgentID: a.ID, Workspace: ws, SandboxName: pgtest.Uniq("sb"), ProviderName: "p", KeySecretName: "k",
		})
		Expect(err).NotTo(HaveOccurred())
		return &row{org: org, agent: a.ID}
	}

	stored := func(ctx SpecContext, r *row) egressclass.HomeState {
		GinkgoHelper()
		sb, err := q.GetAgentSandbox(ctx, store.GetAgentSandboxParams{OrgID: r.org, AgentID: r.agent})
		Expect(err).NotTo(HaveOccurred())
		Expect(sb.HomeGeneration.String).To(Equal(r.generation), "the generation of the test model")
		return egressclass.HomeOfRow(sb)
	}

	// The steps, on the row and on the model.
	mark := func(ctx SpecContext, r *row) {
		GinkgoHelper()
		_, err := q.MarkHomePrivateData(ctx, store.MarkHomePrivateDataParams{OrgID: r.org, AgentID: r.agent})
		Expect(err).NotTo(HaveOccurred())
		r.model = r.model.Rendered(true, r.generation)
	}
	// startEmpty is the reconciler making a sandbox with no home to restore. With a restore pending in the row
	// the new sandbox keeps the home, so the write changes nothing, also when the reconciler read the row
	// before the restore was set.
	startEmpty := func(ctx SpecContext, r *row, listed bool) {
		GinkgoHelper()
		_, err := q.StartEmptyHomeMark(ctx, store.StartEmptyHomeMarkParams{OrgID: r.org, AgentID: r.agent, Listed: listed})
		if r.restore {
			Expect(err).To(MatchError(pgx.ErrNoRows), "a restore is pending: the home stays")
		} else {
			Expect(err).NotTo(HaveOccurred())
		}
		r.model = r.model.MakesSandbox(listed, r.restore)
	}
	// observe records a sandbox: the same one again, or a new one (a new ID).
	observe := func(ctx SpecContext, r *row, newSandbox bool) {
		GinkgoHelper()
		if newSandbox || r.sandbox == "" {
			r.ids++
			r.sandbox = fmt.Sprintf("sandbox-%d", r.ids)
		}
		_, err := q.RecordAgentSandbox(ctx, store.RecordAgentSandboxParams{
			OrgID: r.org, AgentID: r.agent, State: store.SandboxStateReady, HomeGeneration: r.sandbox,
		})
		Expect(err).NotTo(HaveOccurred())
		old := r.generation
		if r.generation == "" || (r.sandbox != old && !r.restore && newSandbox) {
			r.generation = r.sandbox
		}
		r.model = r.model.Recorded(old, r.generation)
	}
	restoreFrom := func(ctx SpecContext, r *row, generation string) {
		GinkgoHelper()
		var id pgtype.UUID
		// One open checkpoint per agent: the test closes the one before.
		_, err := pool.Exec(ctx, `UPDATE home_checkpoints SET status = 'failed', error = 'test', finished_at = now()
			WHERE org_id = $1 AND agent_id = $2 AND status IN ('requested', 'running')`, r.org, r.agent)
		Expect(err).NotTo(HaveOccurred())
		Expect(pool.QueryRow(ctx, `INSERT INTO home_checkpoints (org_id, agent_id, reason, status, generation)
			VALUES ($1, $2, 'recreate', 'requested', $3) RETURNING id`, r.org, r.agent, generation).Scan(&id)).To(Succeed())
		_, err = q.SetSandboxRestore(ctx, store.SetSandboxRestoreParams{OrgID: r.org, AgentID: r.agent, CheckpointID: id})
		Expect(err).NotTo(HaveOccurred())
		r.model = r.model.RestoreFrom(generation, r.generation)
		r.restore, r.from = true, generation
	}
	restoreDone := func(ctx SpecContext, r *row) {
		GinkgoHelper()
		Expect(q.ClearSandboxRestore(ctx, store.ClearSandboxRestoreParams{OrgID: r.org, AgentID: r.agent})).To(Succeed())
		r.restore = false
	}
	// restoreAgain is RestoreFromMark: a crash reverted the sandbox, and the next run restores the checkpoint
	// that the last restore took, of generation, again.
	restoreAgain := func(ctx SpecContext, r *row, generation string) {
		GinkgoHelper()
		var id pgtype.UUID
		_, err := pool.Exec(ctx, `UPDATE home_checkpoints SET status = 'failed', error = 'test', finished_at = now()
			WHERE org_id = $1 AND agent_id = $2 AND status IN ('requested', 'running')`, r.org, r.agent)
		Expect(err).NotTo(HaveOccurred())
		Expect(pool.QueryRow(ctx, `INSERT INTO home_checkpoints (org_id, agent_id, reason, status, generation)
			VALUES ($1, $2, 'recreate', 'requested', $3) RETURNING id`, r.org, r.agent, generation).Scan(&id)).To(Succeed())
		_, err = pool.Exec(ctx, `UPDATE agent_sandboxes SET restored_checkpoint_id = $3, restored_sandbox_id = sandbox_id, restored_at = now()
			WHERE org_id = $1 AND agent_id = $2`, r.org, r.agent, id)
		Expect(err).NotTo(HaveOccurred())
		_, err = q.RestoreFromMark(ctx, store.RestoreFromMarkParams{OrgID: r.org, AgentID: r.agent})
		Expect(err).NotTo(HaveOccurred())
		r.model = r.model.RestoreFrom(generation, r.generation)
		r.restore, r.from = true, generation
	}
	// restoring is koinon-agentd starting the restore of a checkpoint of generation (MarkHomeRestoringFrom).
	restoring := func(ctx SpecContext, r *row, generation string) {
		GinkgoHelper()
		Expect(q.MarkHomeRestoringFrom(ctx, store.MarkHomeRestoringFromParams{OrgID: r.org, AgentID: r.agent, Generation: generation})).To(Succeed())
		r.model = r.model.RestoreFrom(generation, r.generation)
	}
	nextTask := func(ctx SpecContext, r *row) {
		GinkgoHelper()
		_, err := q.SetAgentSandboxName(ctx, store.SetAgentSandboxNameParams{OrgID: r.org, AgentID: r.agent, SandboxName: pgtest.Uniq("task")})
		Expect(err).NotTo(HaveOccurred())
		r.generation, r.sandbox, r.restore = "", "", false
	}

	databaseRestored := func(ctx SpecContext, r *row) {
		GinkgoHelper()
		_, err := q.ForgetCleanHomeMarks(ctx)
		Expect(err).NotTo(HaveOccurred())
		r.model = r.model.DatabaseRestored()
		sb, err := q.GetAgentSandbox(ctx, store.GetAgentSandboxParams{OrgID: r.org, AgentID: r.agent})
		Expect(err).NotTo(HaveOccurred())
		m := egressclass.MarkOfRow(sb)
		Expect([]egressclass.Mark{m.Held, m.Next}).To(Equal([]egressclass.Mark{r.model.Held, r.model.Next}), "the marks after a database restore")
	}

	It("takes a clean home as unknown after a restore of the database, and keeps a held one", func(ctx SpecContext) {
		clean := newRow(ctx)
		startEmpty(ctx, clean, false)
		observe(ctx, clean, true)
		Expect(stored(ctx, clean)).To(Equal(egressclass.HomeClean))
		held := newRow(ctx)
		startEmpty(ctx, held, false)
		observe(ctx, held, true)
		mark(ctx, held)
		databaseRestored(ctx, clean)
		held.model = held.model.DatabaseRestored()
		Expect(stored(ctx, clean)).To(Equal(egressclass.HomeUnknown), "the home can have read private data after the backup")
		Expect(stored(ctx, held)).To(Equal(egressclass.HomeHeld))
		startEmpty(ctx, clean, false)
		observe(ctx, clean, true)
		Expect(stored(ctx, clean)).To(Equal(egressclass.HomeClean), "a new, empty home after the restore")
	})

	It("takes a clean home as unknown when a crash makes the next run restore a checkpoint of another home again", func(ctx SpecContext) {
		r := newRow(ctx)
		startEmpty(ctx, r, false)
		observe(ctx, r, true)
		Expect(stored(ctx, r)).To(Equal(egressclass.HomeClean))
		restoreAgain(ctx, r, "an-older-home")
		Expect(stored(ctx, r)).To(Equal(egressclass.HomeUnknown))
	})

	It("keeps a clean home clean when the checkpoint that is restored again is of this home", func(ctx SpecContext) {
		r := newRow(ctx)
		startEmpty(ctx, r, false)
		observe(ctx, r, true)
		restoreAgain(ctx, r, r.generation)
		Expect(stored(ctx, r)).To(Equal(egressclass.HomeClean))
	})

	It("does not lower the mark of the next home while a restore is pending", func(ctx SpecContext) {
		r := newRow(ctx)
		startEmpty(ctx, r, false)
		observe(ctx, r, true)
		mark(ctx, r)
		restoreFrom(ctx, r, r.generation)
		startEmpty(ctx, r, false) // the reconciler read the row before the restore was set
		observe(ctx, r, true)
		restoreDone(ctx, r)
		Expect(stored(ctx, r)).To(Equal(egressclass.HomeHeld))
		sb, err := q.GetAgentSandbox(ctx, store.GetAgentSandboxParams{OrgID: r.org, AgentID: r.agent})
		Expect(err).NotTo(HaveOccurred())
		Expect(egressclass.MarkOfRow(sb).Next).To(Equal(egressclass.MarkYes), "the mark only goes down when a new, empty home starts")
	})

	It("marks a home before its first sandbox and after the next task of an ephemeral agent", func(ctx SpecContext) {
		r := newRow(ctx)
		mark(ctx, r) // no sandbox observed yet: the home generation is NULL
		Expect(stored(ctx, r)).To(Equal(egressclass.HomeHeld))
		observe(ctx, r, true)
		nextTask(ctx, r)
		mark(ctx, r)
		sb, err := q.GetAgentSandbox(ctx, store.GetAgentSandboxParams{OrgID: r.org, AgentID: r.agent})
		Expect(err).NotTo(HaveOccurred())
		Expect(sb.HomeGeneration.Valid).To(BeFalse(), "an ephemeral task starts with no home generation")
		Expect(sb.PrivateDataGeneration.Valid).To(BeFalse())
		Expect(stored(ctx, r)).To(Equal(egressclass.HomeHeld))
	})

	It("keeps the home and its mark when a sandbox is made while a restore is pending", func(ctx SpecContext) {
		r := newRow(ctx)
		startEmpty(ctx, r, false)
		observe(ctx, r, true)
		mark(ctx, r)
		generation := r.generation
		restoreFrom(ctx, r, generation)
		observe(ctx, r, true) // a new sandbox ID: it restores the checkpoint, so it is the same home
		Expect(r.generation).To(Equal(generation))
		Expect(stored(ctx, r)).To(Equal(egressclass.HomeHeld))
		restoreDone(ctx, r)
		observe(ctx, r, false)
		Expect(stored(ctx, r)).To(Equal(egressclass.HomeHeld))
	})

	It("takes a row from before the mark as unknown", func(ctx SpecContext) {
		r := newRow(ctx)
		observe(ctx, r, true)
		Expect(stored(ctx, r)).To(Equal(egressclass.HomeUnknown))
	})

	It("keeps a home that held private data across a restart and a restore, until a new, empty home", func(ctx SpecContext) {
		r := newRow(ctx)
		startEmpty(ctx, r, false)
		observe(ctx, r, true)
		Expect(stored(ctx, r)).To(Equal(egressclass.HomeClean))
		mark(ctx, r)
		Expect(stored(ctx, r)).To(Equal(egressclass.HomeHeld))
		observe(ctx, r, false)
		Expect(stored(ctx, r)).To(Equal(egressclass.HomeHeld), "a restart")
		restoreFrom(ctx, r, r.generation)
		observe(ctx, r, true)
		restoreDone(ctx, r)
		Expect(stored(ctx, r)).To(Equal(egressclass.HomeHeld), "a recreation that restores the home")
		startEmpty(ctx, r, false)
		observe(ctx, r, true)
		Expect(stored(ctx, r)).To(Equal(egressclass.HomeClean), "a new, empty home with no source")
	})

	It("takes a clean home as unknown after a restore of a checkpoint of another home", func(ctx SpecContext) {
		r := newRow(ctx)
		startEmpty(ctx, r, false)
		observe(ctx, r, true)
		restoreFrom(ctx, r, "an-older-home")
		Expect(stored(ctx, r)).To(Equal(egressclass.HomeUnknown))
	})

	It("agrees with the model on random steps (property)", func(ctx SpecContext) {
		propseed.ForEach(func(rng *rand.Rand) {
			r := newRow(ctx)
			for step := range 25 {
				switch rng.Intn(10) {
				case 0, 1:
					mark(ctx, r)
				case 2:
					startEmpty(ctx, r, rng.Intn(2) == 0)
				case 3:
					observe(ctx, r, rng.Intn(2) == 0)
				case 4:
					if !r.restore && r.generation != "" {
						from := r.generation
						if rng.Intn(3) == 0 {
							from = "another-home"
						}
						restoreFrom(ctx, r, from)
					}
				case 5:
					if r.restore {
						restoreDone(ctx, r)
					}
				case 6:
					if rng.Intn(3) == 0 {
						nextTask(ctx, r)
					}
				case 7:
					databaseRestored(ctx, r)
				case 8:
					if !r.restore && r.generation != "" && r.sandbox != "" {
						from := r.generation
						if rng.Intn(3) == 0 {
							from = "another-home"
						}
						restoreAgain(ctx, r, from)
					}
				case 9:
					if r.restore {
						from := r.from
						if rng.Intn(2) == 0 {
							from = "a-fallback-home"
						}
						restoring(ctx, r, from)
					}
				}
				Expect(stored(ctx, r)).To(Equal(r.model.State(r.generation)), "step %d", step)
			}
		})
	}, SpecTimeout(5*time.Minute))
})
