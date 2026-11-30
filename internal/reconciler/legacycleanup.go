// SPDX-License-Identifier: Apache-2.0

package reconciler

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/stateracloud/koinon/internal/db/store"
	"github.com/stateracloud/koinon/internal/execution"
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
//     the status of its agent. The check is made again before every call.
//   - The fence. No reconciler of an older release may still create an actor in the atespace. The reconciler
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
	// and a ping timeout of 4 s by default).
	DefaultLegacyGrace = 2 * time.Minute
	// DefaultLegacyPace is the wait between two calls to the provisioner.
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
	// Pace is the wait between two calls. Zero is DefaultLegacyPace.
	Pace time.Duration
	// Sweep is the time between two walks over the orgs. Zero is DefaultLegacySweep.
	Sweep time.Duration
}

// legacyState is what the clean-up knows of the legacy atespace of one org.
type legacyState uint8

const (
	legacyOpen     legacyState = iota // work is left, or the last call failed
	legacyDone                        // the atespace is gone
	legacyRetained                    // a sandbox row names it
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
}

// legacyRun is the memory of one lead's clean-up: one small item per org that was visited.
type legacyRun struct {
	items map[[16]byte]*legacyItem
	full  bool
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
			r.legacyVisit(ctx, run, id)
		}
		if len(ids) < legacyPage {
			return
		}
		after = ids[len(ids)-1]
	}
}

// legacyVisit makes the calls for the legacy atespace of one org, at most legacyCallsPerVisit of them.
func (r *Reconciler) legacyVisit(ctx context.Context, run *legacyRun, org pgtype.UUID) {
	it := run.items[org.Bytes]
	if it == nil {
		if len(run.items) >= legacyMaxItems {
			if !run.full {
				run.full = true
				r.log.Warn("legacy atespace clean-up: more orgs than it can follow; the rest wait for a restart", "orgs", legacyMaxItems)
			}
			return
		}
		it = &legacyItem{}
		run.items[org.Bytes] = it
	}
	if it.state == legacyDone || r.cfg.Now().Before(it.next) {
		return
	}
	name := execution.WorkspaceName(org.Bytes)
	for range legacyCallsPerVisit {
		// A row that names the atespace keeps it. The check comes before every call, so a row made between two
		// calls (a restored database, a move that was undone) stops the clean-up at once.
		n, err := r.q.CountAgentSandboxesInWorkspace(ctx, store.CountAgentSandboxesInWorkspaceParams{OrgID: org, Workspace: name})
		if err != nil {
			r.legacyFailed(ctx, it, name, "count the sandbox rows", err)
			return
		}
		if n > 0 {
			r.legacySettle(it, name, legacyRetained, legacyResultRetained, legacyRetainedRecheck,
				"a legacy atespace is kept: a sandbox row of the org names it (a retained home)")
			return
		}
		cctx, cancel := context.WithTimeout(ctx, legacyCallTimeout)
		step, err := r.cfg.LegacyAtespaces.Cleaner.CleanLegacyAtespace(cctx, name)
		cancel()
		switch {
		case ctx.Err() != nil:
			return
		case errors.Is(err, execution.ErrForeign):
			r.legacySettle(it, name, legacyForeign, legacyResultForeign, legacyLeftAloneRecheck,
				"a legacy atespace is left alone: its access policy names a principal of another install; remove it by hand only after you confirm that no live install uses it")
			return
		case errors.Is(err, execution.ErrUnproven):
			r.legacySettle(it, name, legacyUnproven, legacyResultUnproven, legacyLeftAloneRecheck,
				"a legacy atespace is left alone: its access policy does not prove that this install owns it; remove it by hand only after you confirm that no live install uses it")
			return
		case err != nil:
			r.legacyFailed(ctx, it, name, "clean up", err)
			return
		case step == substrateauthz.StepDone:
			it.failures = 0
			if it.state != legacyDone {
				it.state = legacyDone
				r.m.LegacyAtespaces.WithLabelValues(legacyResultDeleted).Inc()
				r.log.Info("a legacy atespace is gone or was never there", "atespace", name)
			}
			return
		}
		it.state, it.failures = legacyOpen, 0
		if !r.legacySleep(ctx, r.legacyPace()) {
			return
		}
	}
	it.next = r.cfg.Now() // more work: the next sweep goes on
}

func (r *Reconciler) legacyPace() time.Duration {
	if p := r.cfg.LegacyAtespaces.Pace; p > 0 {
		return p
	}
	return DefaultLegacyPace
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

// legacyFailed records a failed call and backs off for this org only.
func (r *Reconciler) legacyFailed(ctx context.Context, it *legacyItem, name, what string, err error) {
	if ctx.Err() != nil {
		return
	}
	it.state = legacyOpen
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
