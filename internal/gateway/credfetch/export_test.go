// SPDX-License-Identifier: Apache-2.0

package credfetch

import "context"

// RetryForTest runs one retry pass, as one tick of Run does.
func (s *Store) RetryForTest(ctx context.Context) { s.retry(ctx) }

// WaitingForTest is the number of Syncs that wait for the lock of a running Sync or retry.
func (s *Store) WaitingForTest() int32 { return s.waiting.Load() }
