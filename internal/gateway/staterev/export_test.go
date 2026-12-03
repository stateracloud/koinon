// SPDX-License-Identifier: Apache-2.0

package staterev

import "context"

// PruneForTest runs the retention that Publish runs after its commit, alone.
func (p Publisher) PruneForTest(ctx context.Context) error { return p.prune(ctx) }
