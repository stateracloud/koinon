// SPDX-License-Identifier: Apache-2.0

package agentd_test

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/agentd"
	"github.com/stateracloud/koinon/internal/db/store"
	"github.com/stateracloud/koinon/internal/harness"
	"github.com/stateracloud/koinon/internal/testing/racescale"
)

// Issue #1489: koinon-gateway checks the actor JWT on every listener and knows an actor only from the
// State revision that carries it. So a run waits for the row of its actor before the harness starts, also
// for an agent without a forge grant.
var _ = Describe("The wait for the actor's gateway row (#1489)", func() {
	// record writes the agent's row; run is the run the revision binds the actor to (ADR 0073 decision 7),
	// the zero UUID for none.
	record := func(ctx context.Context, e *env, rev int64, served bool, run pgtype.UUID) {
		GinkgoHelper()
		_, err := db.Exec(ctx, `INSERT INTO gateway_agent_forge (org_id, agent_id, state_revision, served_at, failure, run_id)
			VALUES ($1, $2, NULLIF($3::bigint, 0), CASE WHEN $4::bool THEN now() END, '', $5)
			ON CONFLICT (org_id, agent_id) DO UPDATE SET state_revision = EXCLUDED.state_revision,
			served_at = EXCLUDED.served_at, failure = EXCLUDED.failure, run_id = EXCLUDED.run_id`, e.org, e.agent.ID, rev, served, run)
		Expect(err).NotTo(HaveOccurred())
	}

	It("waits for the row without a forge grant, and starts when it is served bound to the run", func(ctx SpecContext) {
		e := newEnv(ctx, harness.OpenCode)
		// other is another run of the agent, ended before any pool runs, which the row can name.
		other := e.enqueue(ctx, e.task(ctx, "other"))
		_, err := q.CancelRun(ctx, store.CancelRunParams{OrgID: e.org, ID: other.ID, OutcomeReason: "user canceled"})
		Expect(err).NotTo(HaveOccurred())
		r := e.enqueue(ctx, e.task(ctx, "hello"))
		e.pool("agentd-a", func(c *agentd.Config) { c.ActorIdentityOutside, c.ReconcileNudge = true, 100*time.Millisecond })
		Eventually(func() []store.RunEvent { return eventOf(events(ctx, r), "run.waiting_for_forge") }).
			WithTimeout(racescale.D(10 * time.Second)).Should(HaveLen(1))
		Expect(runState(ctx, r)()).NotTo(Equal(store.RunStateSucceeded), "the harness does not start before the row is served")

		By("a served row that binds the actor to no run, or to another run, does not start it")
		record(ctx, e, 2, true, pgtype.UUID{})
		Consistently(runState(ctx, r)).WithTimeout(racescale.D(time.Second)).ShouldNot(Equal(store.RunStateSucceeded))
		record(ctx, e, 3, true, other.ID)
		Consistently(runState(ctx, r)).WithTimeout(racescale.D(time.Second)).ShouldNot(Equal(store.RunStateSucceeded))

		By("the row of the revision that binds the actor to this run starts it")
		record(ctx, e, 4, true, r.ID)
		Eventually(runState(ctx, r)).WithTimeout(racescale.D(15 * time.Second)).Should(Equal(store.RunStateSucceeded))
	})

	It("does not wait when the pool has no gateway identity to wait for", func(ctx SpecContext) {
		e := newEnv(ctx, harness.OpenCode)
		r := e.enqueue(ctx, e.task(ctx, "hello"))
		e.pool("agentd-a")
		Eventually(runState(ctx, r)).WithTimeout(racescale.D(10 * time.Second)).Should(Equal(store.RunStateSucceeded))
		Expect(eventOf(events(ctx, r), "run.waiting_for_forge")).To(BeEmpty())
	})
})
