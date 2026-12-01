// SPDX-License-Identifier: Apache-2.0

package agentd_test

import (
	"context"
	"time"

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
	record := func(ctx context.Context, e *env, rev int64, served bool) {
		GinkgoHelper()
		_, err := db.Exec(ctx, `INSERT INTO gateway_agent_forge (org_id, agent_id, state_revision, served_at, failure)
			VALUES ($1, $2, NULLIF($3::bigint, 0), CASE WHEN $4::bool THEN now() END, '')
			ON CONFLICT (org_id, agent_id) DO UPDATE SET state_revision = EXCLUDED.state_revision,
			served_at = EXCLUDED.served_at, failure = EXCLUDED.failure`, e.org, e.agent.ID, rev, served)
		Expect(err).NotTo(HaveOccurred())
	}

	It("waits for the row without a forge grant, and starts when it is served", func(ctx SpecContext) {
		e := newEnv(ctx, harness.OpenCode)
		r := e.enqueue(ctx, e.task(ctx, "hello"))
		e.pool("agentd-a", func(c *agentd.Config) { c.ActorIdentityOutside, c.ReconcileNudge = true, 100*time.Millisecond })
		Eventually(func() []store.RunEvent { return eventOf(events(ctx, r), "run.waiting_for_forge") }).
			WithTimeout(racescale.D(10 * time.Second)).Should(HaveLen(1))
		Expect(runState(ctx, r)()).NotTo(Equal(store.RunStateSucceeded), "the harness does not start before the row is served")
		record(ctx, e, 2, true)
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
