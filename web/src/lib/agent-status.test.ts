// SPDX-License-Identifier: Apache-2.0

import { timestampFromMs } from '@bufbuild/protobuf/wkt'
import { describe, expect, it } from 'vitest'
import { RunState } from '@/gen/koinon/run/v1alpha1/run_pb'
import { TaskState } from '@/gen/koinon/task/v1alpha1/task_pb'
import { agentActivity, agentActivityLabels, couldNotFinish, isEmptyRun, runOutcomeLabel, runStatusLabel, taskStatusLabel } from '@/lib/agent-status'
import { runText } from '@/lib/overview'
import { movedText } from '@/lib/timeline'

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

describe('one word for one moment', () => {
  // The agent card badge, the card's run line, the task pill, the run line of the task page and the timeline note.
  it.each([
    ['starting', RunState.STARTING, TaskState.SUBMITTED, 'submitted', 'Starting'],
    ['working', RunState.RUNNING, TaskState.WORKING, 'working', 'Working'],
    ['waiting-you', RunState.PARKED, TaskState.INPUT_REQUIRED, 'input_required', 'Waiting on you'],
  ] as const)('says %s the same on every surface', (activity, run, task, taskName, word) => {
    const summary = { ...base, lastRunState: run, runningRuns: run === RunState.PARKED ? 0 : 1 }
    expect(agentActivityLabels[agentActivity(summary, now)]).toBe(word)
    expect(runText(summary, now)).toBe(word)
    expect(taskStatusLabel(task)).toBe(word)
    expect(runStatusLabel(run)).toBe(word)
    expect(movedText('', taskName)).toBe(`Task is now ${word}`)
    expect(agentActivity(summary, now)).toBe(activity)
  })
})

describe('outcomes of a run and of a task (#1594)', () => {
  it('calls a succeeded run with no model request "No new work"', () => {
    expect(runOutcomeLabel(RunState.SUCCEEDED, { requests: 0n })).toBe('No new work')
    expect(runOutcomeLabel(RunState.SUCCEEDED, { requests: 2n })).toBe('Completed')
    expect(runOutcomeLabel(RunState.SUCCEEDED, undefined)).toBe('Completed')
    expect(isEmptyRun(RunState.FAILED, { requests: 0n })).toBe(false)
  })

  it('says "could not finish" only for a completed task whose newest run failed', () => {
    expect(couldNotFinish(TaskState.COMPLETED, [{ state: RunState.SUCCEEDED }, { state: RunState.FAILED }])).toBe(true)
    expect(couldNotFinish(TaskState.COMPLETED, [{ state: RunState.FAILED }, { state: RunState.SUCCEEDED }])).toBe(false)
    expect(couldNotFinish(TaskState.WORKING, [{ state: RunState.FAILED }])).toBe(false)
    expect(couldNotFinish(TaskState.COMPLETED, [])).toBe(false)
  })
})
