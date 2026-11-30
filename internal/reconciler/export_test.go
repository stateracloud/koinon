// SPDX-License-Identifier: Apache-2.0

package reconciler

import (
	"context"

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
