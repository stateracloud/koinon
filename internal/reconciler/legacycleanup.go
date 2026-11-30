// SPDX-License-Identifier: Apache-2.0

package reconciler

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/stateracloud/koinon/internal/db/store"
	"github.com/stateracloud/koinon/internal/execution"
	"github.com/stateracloud/koinon/internal/gateway"
	"github.com/stateracloud/koinon/internal/substrateauthz"
)

// The clean-up of the legacy atespaces (issue #1563, ADR 0128 amendment). A release before issue #1548 made one
// atespace per org, named kw-<16 hex> (execution.WorkspaceName). This install no longer addresses them (the driver
// refuses their names), and rehome moved every active agent's row to the atespace with the install owner in its
// name, so each legacy atespace still holds the actors that were there. This file removes them, and only when
// this is proven:
//
//   - Ownership. The provisioner removes an atespace only when its access policy names exactly this install's
//     ServiceAccounts and no other member. A policy of another install is "foreign", any other policy is
//     "unproven": both are left alone and reported (a log line and koinon_reconciler_legacy_atespaces_total).
//   - Retained homes. An atespace that any sandbox row of the org names stays, whatever the state of the row and
//     the status of its agent, and so does one that the org_workspaces row names (a reconciler of an older
//     release reads the name there). The check is made again before every call.
//   - The hold (decision of 2026-11-30). The old actor is the only copy of the home work since its last complete
//     checkpoint, so the atespace stays for Hold after the clean-up first saw it with no row that names it. That
//     time is in the database (legacy_atespace_holds), so a new leader or a restart does not start the hold again
//     or skip it. It is later than the move of the last row, because the rows were checked first. An operator
//     copies an old home out during the hold (ADR 0128 decision 6). A Hold of zero is set only explicitly.
//   - Runs from before the move. A koinon-agentd of an older release fixes the atespace of a run when its turn
//     starts and drains for up to its drain deadline, so a run that is not finished and that was made before the
//     start of the hold keeps the atespace (HasUnfinishedRunBeforeHold), after the hold too. Grace is also longer than
//     that drain plus 30 s (the chart sets it from agentd.drainDeadlineSeconds).
//   - The fence. The goroutine gets the fenced context of the lead (gateway.WithFence, issue 635), and every call
//     to the provisioner comes after gateway.CheckFence: a lead whose lock connection is not confirmed within the
//     detection bound makes no call, and the sweep stops until the next one.
//   - The lock. No reconciler of an older release may still create an actor in the atespace. The reconciler
//     leader holds a Postgres session advisory lock with the same key in every release (loop.go), so while this
//     process holds it, no other reconciler, old or new, passes or runs sandbox work. The clean-up runs only inside
//     one lead, starts only after Grace, and stops when the lead ends; it keeps nothing across leads. After Grace
//     every call of the previous leader is over: its lock connection is gone, so it was cancelled (the heartbeat
//     bound, LeaderHeartbeat+LeaderPingTimeout) or it exited. A pod of an old release that is still in the rollout
//     only waits for the lock. If it takes the lock after this lead ends, it works on atespaces that this install
//     no longer uses, and the next lead of this release starts the clean-up again from the beginning. No
//     Kubernetes read or Deployment status is needed.
//   - The order. The provisioner deletes the actors, then the tags, then the templates, then the atespace, one
//     bounded step per call, and it never goes on while an actor is left (a tag that an actor still uses would be
//     deleted with its home).
//   - Not in the pass. The work is a separate goroutine of the lead with its own bounded calls. The pass, the
//     gateway State and the revocation of a key never wait for it, and a failure of it never fails a pass.

const (
	// DefaultLegacyGrace is how long after the start of a lead the clean-up waits before its first call. It is
	// longer than the time a deposed leader can still work after it lost its lock connection (a heartbeat of 4 s
	// and a ping timeout of 4 s by default), and longer than the default drain of koinon-agentd (300 s) plus 30 s.
	// The chart sets it from agentd.drainDeadlineSeconds.
	DefaultLegacyGrace = 6 * time.Minute
	// DefaultLegacyHold is how long a legacy atespace stays after the clean-up first saw no row that names it.
	DefaultLegacyHold = 7 * 24 * time.Hour
	// DefaultLegacyPace is the least time between two calls to the provisioner. Every call waits for it, also a
	// call for an org that has no legacy atespace: each call costs the provisioner a TokenReview.
	DefaultLegacyPace = time.Second
	// DefaultLegacySweep is the time between two walks over the orgs.
	DefaultLegacySweep = time.Minute

	// legacyCallsPerVisit bounds the calls for one org in one visit. A legacy atespace with more objects (or an
	// actor that takes a while to go) continues at the next sweep.
	legacyCallsPerVisit = 12
	// legacyPage is the number of org IDs one page of the walk holds.
	legacyPage = 500
	// legacyMaxItems bounds the memory of the clean-up: the state of one org is a few words, and an install with
	// more orgs than this does not clean the rest until it restarts. It logs once.
	legacyMaxItems = 100_000

	legacyRetainedRecheck  = time.Hour
	legacyLeftAloneRecheck = 6 * time.Hour
	legacyHeldRecheck      = time.Hour
	legacyRunsRecheck      = 5 * time.Minute
	legacyBackoffBase      = 30 * time.Second
	legacyBackoffCap       = time.Hour
	legacyCallTimeout      = 2*time.Minute + 10*time.Second
)

// LegacyCleaner is the provisioner's removal of a legacy atespace (substrateauthz.Client). One call is one bounded
// step.
type LegacyCleaner interface {
	CleanLegacyAtespace(ctx context.Context, name string) (substrateauthz.CleanupStep, error)
}

// LegacyAtespaces configures the clean-up. The zero value is off.
type LegacyAtespaces struct {
	// Cleaner removes the atespaces. Nil turns the clean-up off, as does an empty Config.InstallOwner (an install
	// from before issue #1548 still uses the legacy names).
	Cleaner LegacyCleaner
	// Grace is the wait after the start of a lead before the first call. Zero is DefaultLegacyGrace; negative is none.
	Grace time.Duration
	// Hold is how long a legacy atespace stays after the clean-up first saw no row that names it. Zero is
	// DefaultLegacyHold; negative is none (an explicit zero in the chart).
	Hold time.Duration
	// Pace is the least time between two calls. Zero is DefaultLegacyPace.
	Pace time.Duration
	// Sweep is the time between two walks over the orgs. Zero is DefaultLegacySweep.
	Sweep time.Duration
}

// legacyState is what the clean-up knows of the legacy atespace of one org.
type legacyState uint8

const (
	legacyOpen     legacyState = iota // work is left, or the last call failed
	legacyDone                        // the atespace is gone
	legacyRetained                    // a sandbox row or the org_workspaces row names it
	legacyHeld                        // the hold is not over, or a run from before the hold is not finished
	legacyForeign                     // the policy of another install: left alone
	legacyUnproven                    // the policy does not prove it is ours: left alone
)

// The values of the result label of koinon_reconciler_legacy_atespaces_total.
const (
	legacyResultDeleted  = "deleted"
	legacyResultRetained = "retained"
	legacyResultForeign  = "foreign"
	legacyResultUnproven = "unproven"
	legacyResultError    = "error"
)

type legacyItem struct {
	state    legacyState
	next     time.Time // no call before this time
	failures int
	worked   bool // a call of this run found objects to delete
}

// legacyRun is the memory of one lead's clean-up: one small item per org that was visited.
type legacyRun struct {
	items    map[[16]byte]*legacyItem
	full     bool
	lastCall time.Time // the end of the last call to the provisioner (the monotonic clock)
}

func (r *Reconciler) legacyOn() bool {
	return r.cfg.LegacyAtespaces.Cleaner != nil && r.cfg.InstallOwner != ""
}

// RunLegacyCleanup removes the legacy atespaces until ctx ends. The lead calls it with its own context, so it
// ends with the lead (see the fence above).
func (r *Reconciler) RunLegacyCleanup(ctx context.Context) {
	if !r.legacyOn() {
		return
	}
	if !gateway.HasFence(ctx) {
		// CheckFence passes a context with no fence, so without one no call would be fenced.
		r.log.Error("legacy atespace clean-up: the context of the lead carries no fence; the clean-up does not run")
		return
	}
	c := r.cfg.LegacyAtespaces
	grace := c.Grace
	if grace == 0 {
		grace = DefaultLegacyGrace
	}
	if !r.legacySleep(ctx, max(grace, 0)) {
		return
	}
	sweep := c.Sweep
	if sweep <= 0 {
		sweep = DefaultLegacySweep
	}
	r.log.Info("legacy atespace clean-up starts: each legacy atespace stays for the hold after no row names it, and while a run from before the hold is not finished",
		"hold", r.legacyHold())
	run := &legacyRun{items: map[[16]byte]*legacyItem{}}
	for {
		r.legacySweep(ctx, run)
		if !r.legacySleep(ctx, sweep) {
			return
		}
	}
}

func (r *Reconciler) legacySleep(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// legacySweep walks the orgs once, page by page, and visits each one that is due.
func (r *Reconciler) legacySweep(ctx context.Context, run *legacyRun) {
	var after pgtype.UUID
	after.Valid = true // the zero UUID: below every ID
	for ctx.Err() == nil {
		ids, err := r.q.ListOrgIDsAfter(ctx, store.ListOrgIDsAfterParams{After: after, PageSize: legacyPage})
		if err != nil {
			if ctx.Err() == nil {
				r.log.Warn("legacy atespace clean-up: listing orgs failed", "err", err)
			}
			return
		}
		for _, id := range ids {
			if ctx.Err() != nil {
				return
			}
			if !r.legacyVisit(ctx, run, id) {
				return
			}
		}
		if len(ids) < legacyPage {
			return
		}
		after = ids[len(ids)-1]
	}
}

// legacyVisit makes the calls for the legacy atespace of one org, at most legacyCallsPerVisit of them. It returns
// false when the sweep must stop: the fence of the lead does not hold.
func (r *Reconciler) legacyVisit(ctx context.Context, run *legacyRun, org pgtype.UUID) bool {
	it := run.items[org.Bytes]
	if it == nil {
		if len(run.items) >= legacyMaxItems {
			if !run.full {
				run.full = true
				r.log.Warn("legacy atespace clean-up: more orgs than it can follow; the rest wait for a restart", "orgs", legacyMaxItems)
			}
			return true
		}
		it = &legacyItem{}
		run.items[org.Bytes] = it
	}
	if it.state == legacyDone || r.cfg.Now().Before(it.next) {
		return true
	}
	name := execution.WorkspaceName(org.Bytes)
	for range legacyCallsPerVisit {
		// Every call waits for the pace, so a new lead with many orgs does not burst the provisioner (and its
		// TokenReviews). The checks below come after the wait, so they are fresh when the call starts.
		if !r.legacyPaceWait(ctx, run) {
			return true
		}
		// A row that names the atespace keeps it. The check comes before every call, so a row made between two
		// calls (a restored database, a move that was undone) stops the clean-up at once.
		named, err := r.q.LegacyAtespaceNamed(ctx, store.LegacyAtespaceNamedParams{OrgID: org, Workspace: name})
		if err != nil {
			r.legacyFailed(ctx, it, name, "read the rows that name the atespace", err)
			return true
		}
		if named {
			if it.state != legacyRetained {
				// The database ended the hold already when the row started to name the atespace, and ends it again
				// when the row leaves (migration 00123). This delete only removes a record that a visit wrote in the
				// same moment as the row came: the end of the hold does not depend on it.
				if err := r.q.EndLegacyAtespaceHold(ctx, org); err != nil {
					r.legacyFailed(ctx, it, name, "end the hold", err)
					return true
				}
			}
			r.legacySettle(it, name, legacyRetained, legacyResultRetained, legacyRetainedRecheck,
				"a legacy atespace is kept: a sandbox row of the org names it (a retained home), or the org_workspaces row does")
			return true
		}
		wait, err := r.legacyHeldUntil(ctx, org, name)
		if err != nil {
			r.legacyFailed(ctx, it, name, "read the hold", err)
			return true
		}
		if !wait.IsZero() {
			it.state, it.failures, it.next = legacyHeld, 0, wait
			return true
		}
		// Every call can delete, so the fence of the lead comes first (gateway/fence.go, issue 635): a lead that is
		// stale makes no call.
		if err := gateway.CheckFence(ctx); err != nil {
			if ctx.Err() == nil {
				r.log.Warn("legacy atespace clean-up: the fence of the lead does not hold; the sweep stops", "atespace", name, "err", err)
			}
			return false
		}
		cctx, cancel := context.WithTimeout(ctx, legacyCallTimeout)
		step, err := r.cfg.LegacyAtespaces.Cleaner.CleanLegacyAtespace(cctx, name)
		cancel()
		run.lastCall = time.Now()
		switch {
		case ctx.Err() != nil:
			return true
		case errors.Is(err, execution.ErrForeign):
			r.legacySettle(it, name, legacyForeign, legacyResultForeign, legacyLeftAloneRecheck,
				"a legacy atespace is left alone: its access policy names a principal of another install; remove it by hand only after you confirm that no live install uses it")
			return true
		case errors.Is(err, execution.ErrUnproven):
			r.legacySettle(it, name, legacyUnproven, legacyResultUnproven, legacyLeftAloneRecheck,
				"a legacy atespace is left alone: its access policy does not prove that this install owns it; remove it by hand only after you confirm that no live install uses it")
			return true
		case errors.Is(err, execution.ErrBorrowed):
			// An actor was made after the provisioner listed the actors, and borrows a tag. This is not a
			// verdict on the atespace: a later call deletes that actor first, so back off as for a failure.
			r.legacyFailed(ctx, it, name, "clean up (a tag is borrowed)", err)
			return true
		case err != nil:
			r.legacyFailed(ctx, it, name, "clean up", err)
			return true
		case step.Gone():
			// Counted and logged only when this run removed something of it: an org that never had a legacy
			// atespace (most of them), or one that an earlier lead removed, is quiet.
			if step == substrateauthz.StepDone || it.worked {
				r.m.LegacyAtespaces.WithLabelValues(legacyResultDeleted).Inc()
				r.log.Info("a legacy atespace is deleted", "atespace", name)
			}
			it.state, it.failures = legacyDone, 0
			return true
		}
		it.state, it.failures, it.worked = legacyOpen, 0, true
	}
	it.next = r.cfg.Now() // more work: the next sweep goes on
	return true
}

// legacyHeldUntil reads (and records, the first time) the start of the hold of the org's legacy atespace, and
// returns when the next check is due while the atespace must stay: the hold is not over, or the org has a run
// that is not finished and that was made before the start of the hold. Zero: the atespace may go.
//
// The start of the hold is the first time this install saw no row that names the atespace, so it is after the
// move of the last row; it is in the database, so a new lead keeps it. A run made before it may have fixed the
// legacy atespace at the start of its turn (an agentd of an older release), so it keeps the atespace until it ends.
// The run check compares runs.created_at with the time the database recorded the hold, so both come from one clock.
//
// The start is read from the database at every check, never kept in memory: a row can name the atespace and leave
// again between two visits, and the database then ends the hold (migration 00123) with no visit to see it.
func (r *Reconciler) legacyHeldUntil(ctx context.Context, org pgtype.UUID, name string) (time.Time, error) {
	start, err := r.q.StartLegacyAtespaceHold(ctx, store.StartLegacyAtespaceHoldParams{
		OrgID: org, Workspace: name, Now: pgtype.Timestamptz{Time: r.cfg.Now(), Valid: true},
	})
	if err != nil {
		return time.Time{}, err
	}
	now := r.cfg.Now()
	if end := start.Time.Add(r.legacyHold()); now.Before(end) {
		return minTime(end, now.Add(legacyHeldRecheck)), nil
	}
	open, err := r.q.HasUnfinishedRunBeforeHold(ctx, org)
	if err != nil {
		return time.Time{}, err
	}
	if open {
		return now.Add(legacyRunsRecheck), nil
	}
	return time.Time{}, nil
}

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

func (r *Reconciler) legacyHold() time.Duration {
	switch h := r.cfg.LegacyAtespaces.Hold; {
	case h == 0:
		return DefaultLegacyHold
	case h < 0:
		return 0
	default:
		return h
	}
}

// legacyPaceWait waits until Pace has passed since the last call of this run. It returns false when ctx ended.
func (r *Reconciler) legacyPaceWait(ctx context.Context, run *legacyRun) bool {
	pace := r.cfg.LegacyAtespaces.Pace
	if pace <= 0 {
		pace = DefaultLegacyPace
	}
	if run.lastCall.IsZero() {
		return ctx.Err() == nil
	}
	return r.legacySleep(ctx, pace-time.Since(run.lastCall))
}

// legacySettle records that the atespace is left as it is for a while. The counter and the log line are for the
// first time in this state only, so a sweep every minute does not repeat them.
func (r *Reconciler) legacySettle(it *legacyItem, name string, s legacyState, result string, recheck time.Duration, msg string) {
	if it.state != s {
		r.m.LegacyAtespaces.WithLabelValues(result).Inc()
		r.log.Warn(msg, "atespace", name, "result", result)
	}
	it.state, it.failures = s, 0
	it.next = r.cfg.Now().Add(recheck)
}

// legacyFailed records a failed call and backs off for this org only. The state stays as it was, so an org that was
// retained, foreign or unproven before the failure is not counted and logged again when it is found so again.
func (r *Reconciler) legacyFailed(ctx context.Context, it *legacyItem, name, what string, err error) {
	if ctx.Err() != nil {
		return
	}
	d := legacyBackoffBase
	for i := 0; i < it.failures && d < legacyBackoffCap; i++ {
		d *= 2
	}
	d = min(d, legacyBackoffCap)
	it.failures++
	it.next = r.cfg.Now().Add(d)
	r.m.LegacyAtespaces.WithLabelValues(legacyResultError).Inc()
	r.log.Warn("legacy atespace clean-up: "+what+" failed; retried later", "atespace", name, "retry_in", d, "err", err)
}
