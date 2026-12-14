// SPDX-License-Identifier: Apache-2.0

package staterev_test

import (
	"context"
	"strconv"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/db/store"
	"github.com/stateracloud/koinon/internal/gateway"
	"github.com/stateracloud/koinon/internal/gateway/staterev"
	gwv1 "github.com/stateracloud/koinon/internal/gen/koinon/gateway/v1alpha1"
	"github.com/stateracloud/koinon/internal/money"
	"github.com/stateracloud/koinon/internal/testing/pgtest"
	"github.com/stateracloud/koinon/internal/testing/racescale"
)

var _ = Describe("Publisher and acks", Ordered, func() {
	var (
		pool *pgxpool.Pool
		pub  staterev.Publisher
	)

	BeforeAll(func(ctx SpecContext) {
		// Skips (or fails, under KOINON_REQUIRE) without Docker. Its own database: nothing here
		// reads another suite's rows.
		pool = pgtest.Start(ctx)
	}, NodeTimeout(3*time.Minute))

	BeforeEach(func(ctx SpecContext) {
		_, err := pool.Exec(ctx, "DELETE FROM gateway_state_revisions; DELETE FROM gateway_state_copies")
		Expect(err).NotTo(HaveOccurred())
		seedEnvelopeParents(ctx, pool)
		pub = staterev.Publisher{DB: pool}
	})

	// publish stores the state with the envelopes that richState names (the org and the key exist).
	publish := func(ctx context.Context, s gateway.State) (staterev.Published, error) {
		return pub.PublishWith(ctx, s, testEnvelopesOf(s))
	}

	rows := func(ctx context.Context) int {
		var n int
		Expect(pool.QueryRow(ctx, "SELECT count(*) FROM gateway_state_revisions").Scan(&n)).To(Succeed())
		return n
	}

	It("stores the first state, and nothing for the same state again", func(ctx SpecContext) {
		r1, err := publish(ctx, richState())
		Expect(err).NotTo(HaveOccurred())
		Expect(r1.Changed).To(BeTrue())

		r2, err := publish(ctx, richState())
		Expect(err).NotTo(HaveOccurred())
		Expect(r2.Changed).To(BeFalse())
		Expect(r2.Revision).To(Equal(r1.Revision))
		Expect(rows(ctx)).To(Equal(1))
	})

	It("stores a new revision when the state changes, and reads the latest back", func(ctx SpecContext) {
		r1, err := publish(ctx, richState())
		Expect(err).NotTo(HaveOccurred())
		s := richState()
		s.SetLimit(agentA, &gateway.Limit{Unit: gateway.USD, Amount: money.MustParse("9"), Window: time.Hour})
		r2, err := publish(ctx, s)
		Expect(err).NotTo(HaveOccurred())
		Expect(r2.Changed).To(BeTrue())
		Expect(r2.Revision).To(BeNumerically(">", r1.Revision))

		u, err := staterev.Latest(ctx, pool)
		Expect(err).NotTo(HaveOccurred())
		Expect(u.Revision).To(Equal(r2.Revision))
		Expect(staterev.FromProto(u).Limits[agentA].Amount).To(Equal(money.MustParse("9")))

		// A State that goes back to the first is a change again.
		r3, err := publish(ctx, richState())
		Expect(err).NotTo(HaveOccurred())
		Expect(r3.Changed).To(BeTrue())
	})

	It("stores one row when two goroutines publish the same state at once", func(ctx SpecContext) {
		var wg sync.WaitGroup
		changed := make(chan bool, 2)
		for i := 0; i < 2; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer GinkgoRecover()
				r, err := publish(ctx, richState())
				Expect(err).NotTo(HaveOccurred())
				changed <- r.Changed
			}()
		}
		wg.Wait()
		close(changed)
		n := 0
		for c := range changed {
			if c {
				n++
			}
		}
		Expect(n).To(Equal(1))
		Expect(rows(ctx)).To(Equal(1))
	})

	It("drops revisions older than the maximum age but never the newest", func(ctx SpecContext) {
		r1, _ := publish(ctx, richState())
		s := richState()
		s.SetLimit(agentA, &gateway.Limit{Unit: gateway.USD, Amount: money.MustParse("3")})
		r2, _ := publish(ctx, s)
		_, err := pool.Exec(ctx, "UPDATE gateway_state_revisions SET created_at = now() - interval '40 days'")
		Expect(err).NotTo(HaveOccurred())
		s.SetLimit(agentA, &gateway.Limit{Unit: gateway.USD, Amount: money.MustParse("4")})
		r3, err := publish(ctx, s)
		Expect(err).NotTo(HaveOccurred())
		Expect(rows(ctx)).To(Equal(1), "r1 and r2 are old; r3 is the newest")
		Expect(r3.Revision).To(BeNumerically(">", r2.Revision))
		Expect(r2.Revision).To(BeNumerically(">", r1.Revision))
		// Even when the newest is itself old, it stays.
		_, err = pool.Exec(ctx, "UPDATE gateway_state_revisions SET created_at = now() - interval '40 days'")
		Expect(err).NotTo(HaveOccurred())
		s.SetLimit(agentA, &gateway.Limit{Unit: gateway.USD, Amount: money.MustParse("5")})
		_, err = publish(ctx, s)
		Expect(err).NotTo(HaveOccurred())
		Expect(rows(ctx)).To(Equal(1))
	})

	It("prunes an expired revision on an unchanged publish and never the newest", func(ctx SpecContext) {
		_, err := publish(ctx, richState())
		Expect(err).NotTo(HaveOccurred())
		s := richState()
		s.SetLimit(agentA, &gateway.Limit{Unit: gateway.USD, Amount: money.MustParse("3")})
		r2, err := publish(ctx, s)
		Expect(err).NotTo(HaveOccurred())
		Expect(rows(ctx)).To(Equal(2))
		_, err = pool.Exec(ctx, "UPDATE gateway_state_revisions SET created_at = now() - interval '40 days'")
		Expect(err).NotTo(HaveOccurred())
		again, err := publish(ctx, s)
		Expect(err).NotTo(HaveOccurred())
		Expect(again.Changed).To(BeFalse())
		Expect(again.Revision).To(Equal(r2.Revision))
		Expect(rows(ctx)).To(Equal(1), "the older expired revision goes; the newest stays although it is old too")
		latest, err := staterev.Latest(ctx, pool)
		Expect(err).NotTo(HaveOccurred())
		Expect(latest.GetRevision()).To(Equal(r2.Revision))
	})

	It("stores a sub-second window as the one second a gateway applies, and not as no window", func(ctx SpecContext) {
		none := richState()
		none.SetLimit(agentA, &gateway.Limit{Unit: gateway.USD, Amount: money.MustParse("1")})
		frac := richState()
		frac.SetLimit(agentA, &gateway.Limit{Unit: gateway.USD, Amount: money.MustParse("1"), Window: 500 * time.Millisecond})
		r1, err := publish(ctx, none)
		Expect(err).NotTo(HaveOccurred())
		r2, err := publish(ctx, frac)
		Expect(err).NotTo(HaveOccurred())
		Expect(r2.Changed).To(BeTrue(), "no window and a 500ms window must not share a digest")
		Expect(r2.Revision).To(BeNumerically(">", r1.Revision))
		u, err := staterev.Latest(ctx, pool)
		Expect(err).NotTo(HaveOccurred())
		Expect(staterev.FromProto(u).Limits[agentA].Window).To(Equal(time.Second))
	})

	It("has no latest revision before the first publish", func(ctx SpecContext) {
		u, err := staterev.Latest(ctx, pool)
		Expect(err).NotTo(HaveOccurred())
		Expect(u).To(BeNil())
	})

	It("notifies on commit with the revision", func(ctx SpecContext) {
		conn, err := pool.Acquire(ctx)
		Expect(err).NotTo(HaveOccurred())
		defer conn.Release()
		_, err = conn.Exec(ctx, "LISTEN "+staterev.NotifyChannel)
		Expect(err).NotTo(HaveOccurred())

		r, err := publish(ctx, richState())
		Expect(err).NotTo(HaveOccurred())
		wctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		n, err := conn.Conn().WaitForNotification(wctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(n.Payload).To(Equal(itoa(r.Revision)))
	})

	It("keeps only the newest revisions, and drops their acks with the rest", func(ctx SpecContext) {
		pub.Keep = 3
		var revs []int64
		for i := 0; i < 7; i++ {
			s := richState()
			s.SetLimit(agentA, &gateway.Limit{Unit: gateway.USD, Amount: money.USD(int64(i+1) * money.PerUSD)})
			r, err := publish(ctx, s)
			Expect(err).NotTo(HaveOccurred())
			Expect(r.Changed).To(BeTrue())
			revs = append(revs, r.Revision)
			if i == 0 {
				Expect(staterev.Ack(ctx, pool, "copy-1", r.Revision, gwv1.Half_HALF_MODEL)).To(Succeed())
			}
		}
		Expect(rows(ctx)).To(Equal(3))
		var oldest int64
		Expect(pool.QueryRow(ctx, "SELECT min(revision) FROM gateway_state_revisions").Scan(&oldest)).To(Succeed())
		Expect(oldest).To(Equal(revs[4]))
		var acks int
		Expect(pool.QueryRow(ctx, "SELECT count(*) FROM gateway_state_acks").Scan(&acks)).To(Succeed())
		Expect(acks).To(BeZero(), "the ack of a pruned revision goes with it")
	})

	It("stamps created_at after the publish lock, so the reconciler's bound never starts before the commit (#1610)", func(ctx SpecContext) {
		var before, after time.Time
		holder, err := pool.Begin(ctx)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func(ctx SpecContext) { _ = holder.Rollback(ctx) })
		Expect(holder.QueryRow(ctx, "SELECT clock_timestamp()").Scan(&before)).To(Succeed())
		Expect(store.New(holder).LockGatewayStatePublish(ctx)).To(Succeed())
		done := make(chan error, 1)
		go func() { _, err := publish(ctx, richState()); done <- err }()
		// The publisher's transaction began before after is sampled: it waits on the publish lock.
		Eventually(func(ctx context.Context) (int, error) {
			var n int
			err := pool.QueryRow(ctx, "SELECT count(*) FROM pg_locks WHERE locktype = 'advisory' AND NOT granted").Scan(&n)
			return n, err
		}).WithContext(ctx).WithTimeout(racescale.D(10 * time.Second)).WithPolling(10 * time.Millisecond).Should(Equal(1))
		Expect(holder.QueryRow(ctx, "SELECT clock_timestamp()").Scan(&after)).To(Succeed())
		Expect(holder.Commit(ctx)).To(Succeed())
		Eventually(done).WithTimeout(racescale.D(10 * time.Second)).Should(Receive(BeNil()))
		var created time.Time
		Expect(pool.QueryRow(ctx, "SELECT created_at FROM gateway_state_revisions").Scan(&created)).To(Succeed())
		Expect(created).To(BeTemporally(">=", after), "stamped after the lock wait, not at the start of the transaction (before %s)", before)
	})

	It("commits a revision without waiting on the retention delete, which a Report's ack can block (#1610)", func(ctx SpecContext) {
		pub.Keep = 1
		first, err := publish(ctx, richState())
		Expect(err).NotTo(HaveOccurred())
		// A Report that acks the first revision holds a key-share lock on its row until it commits.
		holder, err := pool.Begin(ctx)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func(ctx SpecContext) { _ = holder.Rollback(ctx) })
		_, err = holder.Exec(ctx, "SELECT 1 FROM gateway_state_revisions WHERE revision = $1 FOR KEY SHARE", first.Revision)
		Expect(err).NotTo(HaveOccurred())

		s := richState()
		s.SetLimit(agentA, &gateway.Limit{Unit: gateway.USD, Amount: money.MustParse("2")})
		start := time.Now()
		second, err := publish(ctx, s)
		Expect(err).NotTo(HaveOccurred(), "a blocked retention does not fail the publish")
		Expect(time.Since(start)).To(BeNumerically("<", racescale.D(5*time.Second)), "the retention waits at most its lock timeout")
		Expect(second.Changed).To(BeTrue())
		Expect(second.RetentionErr).To(HaveOccurred(), "the retention gave up on the lock")
		u, err := staterev.Latest(ctx, holder)
		Expect(err).NotTo(HaveOccurred())
		Expect(u.GetRevision()).To(Equal(second.Revision), "committed while the lock is still held")
		Expect(rows(ctx)).To(Equal(2), "the old revision stays until the next retention")

		Expect(holder.Commit(ctx)).To(Succeed())
		again, err := publish(ctx, s)
		Expect(err).NotTo(HaveOccurred())
		Expect(again.Changed).To(BeFalse())
		Expect(again.RetentionErr).NotTo(HaveOccurred())
		Expect(rows(ctx)).To(Equal(1), "the next publish prunes it")
	})

	Describe("live copies", func() {
		It("lists a copy that touched its row, drops one that is stale or ended, and one touch is one row", func(ctx SpecContext) {
			Expect(staterev.TouchCopy(ctx, pool, "copy-1", "s1", true)).To(Succeed())
			Expect(staterev.TouchCopy(ctx, pool, "copy-1", "s1", true)).To(Succeed())
			Expect(staterev.TouchCopy(ctx, pool, "copy-2", "s2", true)).To(Succeed())
			Expect(staterev.TouchCopy(ctx, pool, "copy-model", "s3", false)).To(Succeed())
			Expect(staterev.TouchCopy(ctx, pool, "", "s", true)).NotTo(Succeed())
			_, err := pool.Exec(ctx, "INSERT INTO gateway_state_copies (copy_id, last_seen) VALUES ('copy-old', now() - interval '5 minutes')")
			Expect(err).NotTo(HaveOccurred())
			live, err := staterev.LiveCopies(ctx, pool, 0, gwv1.Half_HALF_MODEL)
			Expect(err).NotTo(HaveOccurred())
			Expect(live).To(Equal([]string{"copy-1", "copy-2", "copy-model"}))
			live, _ = staterev.LiveCopies(ctx, pool, 0, gwv1.Half_HALF_MCP)
			Expect(live).To(Equal([]string{"copy-1", "copy-2"}), "a copy that does not serve MCP is not asked for its MCP ack")

			Expect(staterev.ForgetCopy(ctx, pool, "copy-1", "s1")).To(Succeed())
			live, _ = staterev.LiveCopies(ctx, pool, 0, gwv1.Half_HALF_MCP)
			Expect(live).To(Equal([]string{"copy-2"}))
		})

		It("keeps a copy that reconnected when its old stream ends", func(ctx SpecContext) {
			Expect(staterev.TouchCopy(ctx, pool, "copy-1", "old", true)).To(Succeed())
			Expect(staterev.TouchCopy(ctx, pool, "copy-1", "new", true)).To(Succeed())
			Expect(staterev.ForgetCopy(ctx, pool, "copy-1", "old")).To(Succeed())
			live, _ := staterev.LiveCopies(ctx, pool, 0, gwv1.Half_HALF_MCP)
			Expect(live).To(Equal([]string{"copy-1"}))
		})

		It("drops a copy that leaves cleanly at once, not after LiveCopyMaxAge (#1610)", func(ctx SpecContext) {
			_, _, err := staterev.Report(ctx, pool, staterev.ReportInput{CopyID: "copy-leaving", ServesMCP: true, ServesModel: true})
			Expect(err).NotTo(HaveOccurred())
			_, _, err = staterev.Report(ctx, pool, staterev.ReportInput{CopyID: "copy-staying", ServesMCP: true, ServesModel: true})
			Expect(err).NotTo(HaveOccurred())
			Expect(staterev.LeaveCopy(ctx, pool, "copy-leaving")).To(Succeed())
			live, err := staterev.LiveCopies(ctx, pool, 0, gwv1.Half_HALF_MODEL)
			Expect(err).NotTo(HaveOccurred())
			Expect(live).To(Equal([]string{"copy-staying"}))
			Expect(staterev.LeaveCopy(ctx, pool, "copy-leaving")).To(Succeed(), "a second leave is a no-op")
			Expect(staterev.LeaveCopy(ctx, pool, "")).NotTo(Succeed())
		})

		// The clock is the database's now(), which is frozen inside a transaction: every age below is exact, so the
		// 16 s and 20 s edges are tested at the edge, not near it. The transaction is rolled back.
		Describe("with the clock frozen (ADR 0132, #1610)", func() {
			var tx pgx.Tx
			BeforeEach(func(ctx SpecContext) {
				var err error
				tx, err = pool.Begin(ctx)
				Expect(err).NotTo(HaveOccurred())
				DeferCleanup(func(ctx SpecContext) { _ = tx.Rollback(ctx) })
			})
			seen := func(ctx context.Context, id, age string) {
				GinkgoHelper()
				_, err := tx.Exec(ctx, "INSERT INTO gateway_state_copies (copy_id, last_seen, serves_mcp, stream_id) VALUES ($1, now() - $2::interval, true, 's')", id, age)
				Expect(err).NotTo(HaveOccurred())
			}

			It("keeps the copy's lease, the probe and the margins inside the lag bound (ADR 0132 decision 6, #1610)", func() {
				Expect(staterev.ReportInterval).To(Equal(2 * time.Second))
				Expect(staterev.LiveCopyMaxAge).To(Equal(16 * time.Second))
				// A copy leaves the live set only when Kubernetes can no longer route to it: its lease, then the
				// probe, the endpoint propagation and the clock margin. Earlier, the ack gate could pass while the
				// copy that did not ack still got traffic.
				Expect(staterev.LiveCopyMaxAge).To(BeNumerically(">=",
					staterev.CopyFreshFor+staterev.ReadinessProbeWindow+staterev.EndpointMargin+staterev.ClockMargin))
				// A copy that crashed holds the ack gate no longer than a live copy that lags would.
				Expect(staterev.LiveCopyMaxAge).To(BeNumerically("<=", staterev.LagBound))
				Expect(staterev.LiveCopyMaxAge%time.Second).To(BeZero(), "the queries take whole seconds")
				Expect(staterev.CopyFreshFor).To(Equal(10 * time.Second))
				// The probe of the chart: two failures in a row, one second apart, each with a one-second timeout
				// (#1885). The window is the same 3 s as with one failure every 2 s.
				Expect(staterev.ReadinessProbeFailures).To(BeNumerically(">=", 2), "one slow probe must not take a busy pod out")
				Expect(staterev.ReadinessProbeWindow).To(Equal(time.Duration(staterev.ReadinessProbeFailures)*staterev.ReadinessProbePeriod + staterev.ReadinessProbeTimeout))
				Expect(staterev.ReadinessProbeWindow).To(Equal(3 * time.Second))
				Expect(staterev.LagBound).To(Equal(20 * time.Second))
				// The one inequality: no delivery, poll, outage or backoff term is in it. A copy that has not
				// applied a revision is unready CopyFreshFor after the Report that read the table before the
				// commit, out of the kubelet's view ReadinessProbeWindow later, out of the clients' view
				// EndpointMargin later; the reconciler drops it LagBound after created_at, which is at most
				// ClockMargin before the commit.
				Expect(staterev.CopyFreshFor + staterev.ReadinessProbeWindow + staterev.EndpointMargin + staterev.ClockMargin).
					To(BeNumerically("<=", staterev.LagBound))
				Expect(staterev.ReportInterval+2*time.Second).To(BeNumerically("<", staterev.CopyFreshFor), "a healthy copy rides out a failed Report")
			})

			It("counts a copy as live up to 16 s after its last touch, and not at 16 s", func(ctx SpecContext) {
				seen(ctx, "just-live", "15.999 seconds")
				seen(ctx, "at-edge", "16 seconds")
				seen(ctx, "expired", "16.001 seconds")
				live, err := staterev.LiveCopies(ctx, tx, 0, gwv1.Half_HALF_MCP)
				Expect(err).NotTo(HaveOccurred())
				Expect(live).To(Equal([]string{"just-live"}))
			})

			It("keeps a copy live 12 s after its last Report, when its lease ended but Kubernetes may still route to it", func(ctx SpecContext) {
				seen(ctx, "lease-ended", "12 seconds")
				live, err := staterev.LiveCopies(ctx, tx, 0, gwv1.Half_HALF_MCP)
				Expect(err).NotTo(HaveOccurred())
				Expect(live).To(Equal([]string{"lease-ended"}))
				served, lagging, _, err := staterev.ServedCopies(ctx, tx, gwv1.Half_HALF_MCP)
				Expect(err).NotTo(HaveOccurred())
				Expect(served).To(Equal([]string{"lease-ended"}), "no revision is stored, so nothing lags")
				Expect(lagging).To(BeEmpty())
			})

			// stored publishes a revision and ages it by age.
			stored := func(ctx context.Context, age string) int64 {
				GinkgoHelper()
				var rev int64
				Expect(tx.QueryRow(ctx, "INSERT INTO gateway_state_revisions (snapshot, digest) VALUES ('{}', md5(random()::text) || md5(clock_timestamp()::text)) RETURNING revision").Scan(&rev)).To(Succeed())
				_, err := tx.Exec(ctx, "UPDATE gateway_state_revisions SET created_at = now() - $1::interval WHERE revision = $2", age, rev)
				Expect(err).NotTo(HaveOccurred())
				return rev
			}

			It("drops a copy that has not acked the newest revision 20 s after it was stored, and serves it again after its ack", func(ctx SpecContext) {
				seen(ctx, "acks", "1 second")
				seen(ctx, "stuck", "1 second")
				base := stored(ctx, "60 seconds")
				Expect(staterev.Ack(ctx, tx, "stuck", base, gwv1.Half_HALF_MCP)).To(Succeed())
				rev := stored(ctx, "19.999 seconds")
				Expect(staterev.Ack(ctx, tx, "acks", base, gwv1.Half_HALF_MCP)).To(Succeed())
				Expect(staterev.Ack(ctx, tx, "acks", rev, gwv1.Half_HALF_MCP)).To(Succeed())

				served, lagging, _, err := staterev.ServedCopies(ctx, tx, gwv1.Half_HALF_MCP)
				Expect(err).NotTo(HaveOccurred())
				Expect(served).To(ConsistOf("acks", "stuck"), "inside the bound a copy that acked an older revision is still served")
				Expect(lagging).To(BeEmpty())

				_, err = tx.Exec(ctx, "UPDATE gateway_state_revisions SET created_at = now() - interval '20 seconds' WHERE revision = $1", rev)
				Expect(err).NotTo(HaveOccurred())
				served, lagging, _, err = staterev.ServedCopies(ctx, tx, gwv1.Half_HALF_MCP)
				Expect(err).NotTo(HaveOccurred())
				Expect(served).To(Equal([]string{"acks"}))
				Expect(lagging).To(Equal([]string{"stuck"}))

				Expect(staterev.Ack(ctx, tx, "stuck", rev, gwv1.Half_HALF_MCP)).To(Succeed())
				served, lagging, _, err = staterev.ServedCopies(ctx, tx, gwv1.Half_HALF_MCP)
				Expect(err).NotTo(HaveOccurred())
				Expect(served).To(ConsistOf("acks", "stuck"), "readmitted after it acked")
				Expect(lagging).To(BeEmpty())
			})

			It("leaves a new copy out of the served set until its first ack, without waiting for the bound (ADR 0132, #1610 slice 1c)", func(ctx SpecContext) {
				seen(ctx, "veteran", "1 second")
				seen(ctx, "new", "1 second")
				base := stored(ctx, "1 second")
				Expect(staterev.Ack(ctx, tx, "veteran", base, gwv1.Half_HALF_MCP)).To(Succeed())
				served, lagging, fresh, err := staterev.ServedCopies(ctx, tx, gwv1.Half_HALF_MCP)
				Expect(err).NotTo(HaveOccurred())
				Expect(served).To(Equal([]string{"veteran"}), "a copy with no ack is not ready, gets no traffic and nothing waits for it")
				Expect(fresh).To(Equal([]string{"new"}), "a new copy is returned apart, so the reconciler does not warn about it")
				Expect(lagging).To(BeEmpty(), "a new copy is not a lagging copy")

				Expect(staterev.Ack(ctx, tx, "new", base, gwv1.Half_HALF_MCP)).To(Succeed())
				served, lagging, fresh, err = staterev.ServedCopies(ctx, tx, gwv1.Half_HALF_MCP)
				Expect(err).NotTo(HaveOccurred())
				Expect(served).To(ConsistOf("veteran", "new"))
				Expect(lagging).To(BeEmpty())
				Expect(fresh).To(BeEmpty())
			})

			It("returns a copy that acked the MCP half but not the model half as new for the model half", func(ctx SpecContext) {
				seen(ctx, "half-new", "1 second")
				base := stored(ctx, "60 seconds")
				Expect(staterev.Ack(ctx, tx, "half-new", base, gwv1.Half_HALF_MCP)).To(Succeed())
				served, lagging, fresh, err := staterev.ServedCopies(ctx, tx, gwv1.Half_HALF_MODEL)
				Expect(err).NotTo(HaveOccurred())
				Expect(served).To(BeEmpty())
				Expect(lagging).To(BeEmpty())
				Expect(fresh).To(Equal([]string{"half-new"}))
			})

			It("counts only an ack of the half itself, so a copy that serves both halves acks the model half apart", func(ctx SpecContext) {
				seen(ctx, "both", "1 second")
				base := stored(ctx, "60 seconds")
				Expect(staterev.Ack(ctx, tx, "both", base, gwv1.Half_HALF_MODEL)).To(Succeed())
				Expect(staterev.Ack(ctx, tx, "both", base, gwv1.Half_HALF_MCP)).To(Succeed())
				rev := stored(ctx, "20 seconds")
				Expect(staterev.Ack(ctx, tx, "both", rev, gwv1.Half_HALF_MCP)).To(Succeed())

				served, lagging, _, err := staterev.ServedCopies(ctx, tx, gwv1.Half_HALF_MCP)
				Expect(err).NotTo(HaveOccurred())
				Expect(served).To(Equal([]string{"both"}))
				Expect(lagging).To(BeEmpty())
				served, lagging, _, err = staterev.ServedCopies(ctx, tx, gwv1.Half_HALF_MODEL)
				Expect(err).NotTo(HaveOccurred())
				Expect(served).To(BeEmpty())
				Expect(lagging).To(Equal([]string{"both"}), "its model apply fails: lagging for the model half although the MCP half acks")
				served, _, _, err = staterev.ServedCopies(ctx, tx, gwv1.Half_HALF_UNSPECIFIED)
				Expect(err).NotTo(HaveOccurred())
				Expect(served).To(Equal([]string{"both"}), "an ack of either half counts when no half is named")

				Expect(staterev.Ack(ctx, tx, "both", rev, gwv1.Half_HALF_MODEL)).To(Succeed())
				served, _, _, err = staterev.ServedCopies(ctx, tx, gwv1.Half_HALF_MODEL)
				Expect(err).NotTo(HaveOccurred())
				Expect(served).To(Equal([]string{"both"}), "readmitted after the model ack")
			})

			It("does not wait for the model ack of a copy that reports it serves no model half", func(ctx SpecContext) {
				seen(ctx, "mcp-only", "1 second")
				_, err := tx.Exec(ctx, "UPDATE gateway_state_copies SET serves_model = false WHERE copy_id = 'mcp-only'")
				Expect(err).NotTo(HaveOccurred())
				stored(ctx, "60 seconds")
				live, err := staterev.LiveCopies(ctx, tx, 0, gwv1.Half_HALF_MODEL)
				Expect(err).NotTo(HaveOccurred())
				Expect(live).To(BeEmpty())
				served, lagging, _, err := staterev.ServedCopies(ctx, tx, gwv1.Half_HALF_MODEL)
				Expect(err).NotTo(HaveOccurred())
				Expect(served).To(BeEmpty())
				Expect(lagging).To(BeEmpty())
			})

			It("keeps the bound of the oldest unacked revision when a young newer one is stored, and ignores an expired copy", func(ctx SpecContext) {
				seen(ctx, "behind", "1 second")
				seen(ctx, "current", "1 second")
				seen(ctx, "gone", "17 seconds")
				base := stored(ctx, "60 seconds")
				for _, c := range []string{"behind", "current", "gone"} {
					Expect(staterev.Ack(ctx, tx, c, base, gwv1.Half_HALF_MCP)).To(Succeed()) // not new: each acked once
				}
				old := stored(ctx, "20 seconds")
				Expect(staterev.Ack(ctx, tx, "current", old, gwv1.Half_HALF_MCP)).To(Succeed())
				_, lagging, _, err := staterev.ServedCopies(ctx, tx, gwv1.Half_HALF_MCP)
				Expect(err).NotTo(HaveOccurred())
				Expect(lagging).To(Equal([]string{"behind"}), "an expired copy is not live, so not lagging")

				// A burst of creates: a newer revision, still young, that no copy acked yet.
				young := stored(ctx, "1 second")
				served, lagging, _, err := staterev.ServedCopies(ctx, tx, gwv1.Half_HALF_MCP)
				Expect(err).NotTo(HaveOccurred())
				Expect(lagging).To(Equal([]string{"behind"}), "the young revision does not restart the bound of the old one")
				Expect(served).To(Equal([]string{"current"}), "inside the young revision's bound a copy that acked the old one is served")

				Expect(staterev.Ack(ctx, tx, "behind", young, gwv1.Half_HALF_MCP)).To(Succeed())
				served, lagging, _, err = staterev.ServedCopies(ctx, tx, gwv1.Half_HALF_MCP)
				Expect(err).NotTo(HaveOccurred())
				Expect(served).To(ConsistOf("behind", "current"), "an ack of the newest revision readmits the copy")
				Expect(lagging).To(BeEmpty())
			})

			It("serves every live copy when no revision is stored", func(ctx SpecContext) {
				seen(ctx, "a", "1 second")
				served, lagging, _, err := staterev.ServedCopies(ctx, tx, gwv1.Half_HALF_MCP)
				Expect(err).NotTo(HaveOccurred())
				Expect(served).To(Equal([]string{"a"}))
				Expect(lagging).To(BeEmpty())
			})
		})
	})

	Describe("AllAcked", func() {
		It("is true only when every live copy confirmed the half", func(ctx SpecContext) {
			r, err := publish(ctx, richState())
			Expect(err).NotTo(HaveOccurred())
			live := []string{"copy-1", "copy-2"}

			ok, err := staterev.AllAcked(ctx, pool, r.Revision, gwv1.Half_HALF_MODEL, live)
			Expect(err).NotTo(HaveOccurred())
			Expect(ok).To(BeFalse())

			Expect(staterev.Ack(ctx, pool, "copy-1", r.Revision, gwv1.Half_HALF_MODEL)).To(Succeed())
			Expect(staterev.Ack(ctx, pool, "copy-1", r.Revision, gwv1.Half_HALF_MODEL)).To(Succeed(), "idempotent")
			ok, _ = staterev.AllAcked(ctx, pool, r.Revision, gwv1.Half_HALF_MODEL, live)
			Expect(ok).To(BeFalse(), "copy-2 has not confirmed")

			Expect(staterev.Ack(ctx, pool, "copy-2", r.Revision, gwv1.Half_HALF_MODEL)).To(Succeed())
			ok, _ = staterev.AllAcked(ctx, pool, r.Revision, gwv1.Half_HALF_MODEL, live)
			Expect(ok).To(BeTrue())
			ok, _ = staterev.AllAcked(ctx, pool, r.Revision, gwv1.Half_HALF_MODEL, []string{"copy-1", "copy-2", "copy-1"})
			Expect(ok).To(BeTrue(), "a repeated name counts once")

			ok, _ = staterev.AllAcked(ctx, pool, r.Revision, gwv1.Half_HALF_MCP, live)
			Expect(ok).To(BeFalse(), "the MCP half is confirmed apart from the model half")
		})

		It("counts a later ack for an earlier revision, and ignores copies that are gone", func(ctx SpecContext) {
			r1, _ := publish(ctx, richState())
			s := richState()
			s.SetLimit(agentA, &gateway.Limit{Unit: gateway.USD, Amount: money.MustParse("2")})
			r2, err := publish(ctx, s)
			Expect(err).NotTo(HaveOccurred())

			Expect(staterev.Ack(ctx, pool, "copy-1", r2.Revision, gwv1.Half_HALF_MCP)).To(Succeed())
			ok, _ := staterev.AllAcked(ctx, pool, r1.Revision, gwv1.Half_HALF_MCP, []string{"copy-1"})
			Expect(ok).To(BeTrue(), "serving r2 covers r1")
			ok, _ = staterev.AllAcked(ctx, pool, r2.Revision, gwv1.Half_HALF_MCP, []string{"copy-1"})
			Expect(ok).To(BeTrue(), "the copy that is not live (copy-0) is not asked")
		})

		It("is false for no live copy, never 'everyone has it'", func(ctx SpecContext) {
			r, _ := publish(ctx, richState())
			ok, err := staterev.AllAcked(ctx, pool, r.Revision, gwv1.Half_HALF_MODEL, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(ok).To(BeFalse())
		})

		It("refuses an ack for an unknown revision, an unset half and a nameless copy", func(ctx SpecContext) {
			Expect(staterev.Ack(ctx, pool, "copy-1", 999999, gwv1.Half_HALF_MODEL)).NotTo(Succeed())
			r, _ := publish(ctx, richState())
			Expect(staterev.Ack(ctx, pool, "copy-1", r.Revision, gwv1.Half_HALF_UNSPECIFIED)).NotTo(Succeed())
			Expect(staterev.Ack(ctx, pool, "", r.Revision, gwv1.Half_HALF_MODEL)).NotTo(Succeed())
		})
	})

	It("stores no secret material in the row", func(ctx SpecContext) {
		issued, err := gateway.NewKey(agentA)
		Expect(err).NotTo(HaveOccurred())
		var s gateway.State
		s.AddKey(issued.Key)
		_, err = publish(ctx, s)
		Expect(err).NotTo(HaveOccurred())
		var text string
		Expect(pool.QueryRow(ctx, "SELECT snapshot::text FROM gateway_state_revisions").Scan(&text)).To(Succeed())
		Expect(text).NotTo(ContainSubstring(issued.Material))
		Expect(text).To(ContainSubstring(issued.Hash))
	})
})

func itoa(n int64) string { return strconv.FormatInt(n, 10) }
