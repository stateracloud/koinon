// SPDX-License-Identifier: Apache-2.0

package reconciler

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/stateracloud/koinon/internal/db/store"
)

// Test hooks for the external suite.
var (
	LockBlocking = lockBlocking
	RetryDelay   = retryDelay
	NextFailures = nextFailures
)

const (
	RetryBase = retryBase
	RetryCap  = retryCap
)

// ProbeTickForTest runs one interval probe now.
func (r *Reconciler) ProbeTickForTest(ctx context.Context) { r.probeTick(ctx) }

// EnsureWorkspaceForTest runs ensureWorkspace for org with a new workspaces map, as a sandbox job does.
func (r *Reconciler) EnsureWorkspaceForTest(ctx context.Context, org pgtype.UUID) error {
	_, err := r.ensureWorkspace(ctx, store.ListOrgsToReconcileRow{ID: org, Slug: "test"}, map[string]string{})
	return err
}

// PrepareWorkspaceForTest runs prepareWorkspace for org with a new workspaces map, as the prepare phase does.
func (r *Reconciler) PrepareWorkspaceForTest(ctx context.Context, org pgtype.UUID) error {
	_, err := r.prepareWorkspace(ctx, store.ListOrgsToReconcileRow{ID: org, Slug: "test"}, map[string]string{})
	return err
}

// PrepWorkspaceTimeout is the bound of one prepare-phase ensureWorkspace call.
const PrepWorkspaceTimeout = prepWorkspaceTimeout

// EndLeadForTest runs what the end of a lead does to the crash path state (lead needs a lock connection).
func (r *Reconciler) EndLeadForTest() { r.endLeadFleet() }

// LegacySweepForTest runs one walk of the legacy atespace clean-up, with no grace wait, on a run that keeps its
// memory between calls (a lead's).
func (r *Reconciler) LegacySweepForTest(ctx context.Context, run *LegacyRunForTest) {
	r.legacySweep(ctx, (*legacyRun)(run))
}

// LegacyRunForTest is the memory of one lead's clean-up.
type LegacyRunForTest legacyRun

// NewLegacyRunForTest starts a lead's clean-up memory.
func NewLegacyRunForTest() *LegacyRunForTest {
	return &LegacyRunForTest{items: map[[16]byte]*legacyItem{}}
}

// WrapQueriesForTest puts wrap between the reconciler's queries and its database; nil puts the database back.
func (r *Reconciler) WrapQueriesForTest(wrap func(store.DBTX) store.DBTX) {
	if wrap == nil {
		r.q = store.New(r.db)
		return
	}
	r.q = store.New(wrap(r.db))
}

// SetForgeReadHookForTest makes recordForge call hook between its read of the acks and its read of the gateway
// fault lists; nil removes it.
func (r *Reconciler) SetForgeReadHookForTest(hook func()) { r.forgeReadHook = hook }

// SetNowForTest replaces the clock of the reconciler.
func (r *Reconciler) SetNowForTest(now func() time.Time) { r.cfg.Now = now }

// ActorAckedForTest reports whether every live gateway copy acked State revision rev for each half that it serves.
func (r *Reconciler) ActorAckedForTest(ctx context.Context, rev int64) bool {
	return r.newKeyGate(ctx, map[string]bool{}).actorAckedRev(ctx, rev)
}
