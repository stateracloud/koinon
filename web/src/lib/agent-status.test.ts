// SPDX-License-Identifier: Apache-2.0

import { timestampFromMs } from '@bufbuild/protobuf/wkt'
import { describe, expect, it } from 'vitest'
import { RunState } from '@/gen/koinon/run/v1alpha1/run_pb'
import { agentActivity, agentActivityLabels } from '@/lib/agent-status'

const now = Date.UTC(2026, 10, 30, 12)
const base = { unhealthyAt: undefined, waitingOnYou: 0, lastRunState: RunState.UNSPECIFIED, lastRunAt: undefined, runningRuns: 0 }

describe('agentActivity', () => {
  it.each([
    ['no run', {}, 'idle'],
    ['a queued run', { lastRunState: RunState.QUEUED, runningRuns: 1 }, 'waiting-worker'],
    ['a starting run', { lastRunState: RunState.STARTING, runningRuns: 1 }, 'starting'],
    ['a running run', { lastRunState: RunState.RUNNING, runningRuns: 1 }, 'working'],
    ['a parked run', { lastRunState: RunState.PARKED }, 'waiting-you'],
    ['an item waiting on the viewer', { waitingOnYou: 1, lastRunState: RunState.RUNNING }, 'waiting-you'],
    ['an unhealthy agent', { unhealthyAt: timestampFromMs(now), lastRunState: RunState.RUNNING }, 'failed'],
    ['a run that failed an hour ago', { lastRunState: RunState.FAILED, lastRunAt: timestampFromMs(now - 3_600_000) }, 'failed'],
    ['a run that failed two days ago', { lastRunState: RunState.FAILED, lastRunAt: timestampFromMs(now - 2 * 86_400_000) }, 'idle'],
    ['a finished run', { lastRunState: RunState.SUCCEEDED, lastRunAt: timestampFromMs(now - 60_000) }, 'idle'],
  ])('%s is %s', (_name, patch, want) => {
    expect(agentActivity({ ...base, ...patch }, now)).toBe(want)
  })

  it('names the statuses with the one vocabulary', () => {
    expect(Object.values(agentActivityLabels)).toEqual(['Starting', 'Ready', 'Idle', 'Working', 'Waiting for a free worker', 'Waiting on you', 'Stalled', 'Failed'])
  })
})
