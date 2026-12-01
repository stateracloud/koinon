// SPDX-License-Identifier: Apache-2.0

import type { AgentSummary } from '@/gen/koinon/agent/v1alpha1/agent_pb'
import { RunState } from '@/gen/koinon/run/v1alpha1/run_pb'
import { TaskState } from '@/gen/koinon/task/v1alpha1/task_pb'
import { timestampMs } from '@bufbuild/protobuf/wkt'

/**
 * AgentActivity is the one status vocabulary of the UI (the rc.35 UI pass): the same word on the Overview card, the
 * agent page and the task page, for one moment. "ready" (a sandbox is up with no task) and "stalled" (a run with no
 * output) need facts the API does not send yet (#573 sends the start steps); the type has them so a card can show
 * them without a rename.
 */
export type AgentActivity = 'starting' | 'ready' | 'idle' | 'working' | 'waiting-worker' | 'waiting-you' | 'stalled' | 'failed'

export const agentActivityLabels: Record<AgentActivity, string> = {
  starting: 'Starting',
  ready: 'Ready',
  idle: 'Idle',
  working: 'Working',
  'waiting-worker': 'Waiting for a free worker',
  'waiting-you': 'Waiting on you',
  stalled: 'Stalled',
  failed: 'Failed',
}

/** A failed last run shows as the agent's status for this long; after that the agent is idle again. */
const failedStaysMs = 24 * 60 * 60 * 1000

/**
 * agentActivity derives the one status of an agent from its summary. Precedence: an unhealthy agent is Failed; a person's
 * pending answer or approval is Waiting on you; then the newest run decides (queued, starting, running, parked, failed
 * within a day); else Idle.
 */
export function agentActivity(a: Pick<AgentSummary, 'unhealthyAt' | 'waitingOnYou' | 'lastRunState' | 'lastRunAt' | 'runningRuns'>, now: number = Date.now()): AgentActivity {
  if (a.unhealthyAt) return 'failed'
  if (a.waitingOnYou > 0 || a.lastRunState === RunState.PARKED) return 'waiting-you'
  switch (a.lastRunState) {
    case RunState.QUEUED:
      return 'waiting-worker'
    case RunState.STARTING:
      return 'starting'
    case RunState.RUNNING:
      return 'working'
    case RunState.FAILED: {
      const at = a.lastRunAt ? timestampMs(a.lastRunAt) : undefined
      return at !== undefined && now - at <= failedStaysMs ? 'failed' : 'idle'
    }
    default:
      return a.runningRuns > 0 ? 'working' : 'idle'
  }
}

/**
 * activityFromTasks is the one status of an agent from its tasks (the agent page has no summary): a task waiting on a
 * person wins, then working, then submitted (the sandbox and harness are starting); else idle.
 */
export function activityFromTasks(tasks: readonly { state: TaskState }[]): AgentActivity {
  if (tasks.some((t) => t.state === TaskState.INPUT_REQUIRED)) return 'waiting-you'
  if (tasks.some((t) => t.state === TaskState.WORKING)) return 'working'
  if (tasks.some((t) => t.state === TaskState.SUBMITTED)) return 'starting'
  return 'idle'
}

/** activeRunLabel is the status word of an unfinished run, from the same vocabulary as the agent card and the task. */
export function activeRunLabel(s: RunState): string {
  switch (s) {
    case RunState.QUEUED:
      return agentActivityLabels['waiting-worker']
    case RunState.STARTING:
      return agentActivityLabels.starting
    case RunState.RUNNING:
      return agentActivityLabels.working
    case RunState.PARKED:
      return agentActivityLabels['waiting-you']
    default:
      return agentActivityLabels.idle
  }
}

/** runStatusLabel is the status word of any run, finished or not, from the same vocabulary as the card and the task. */
export function runStatusLabel(s: RunState): string {
  switch (s) {
    case RunState.SUCCEEDED:
      return 'Completed'
    case RunState.FAILED:
      return agentActivityLabels.failed
    case RunState.CANCELED:
      return 'Canceled'
    default:
      return activeRunLabel(s)
  }
}

/**
 * taskStatusLabel is the status word of a task: the same words as the agent card and the run line. A task waiting on
 * its viewer says "Waiting on you"; waiting on someone else it says "Input required".
 */
export function taskStatusLabel(s: TaskState, onViewer = true): string {
  switch (s) {
    case TaskState.SUBMITTED:
      return agentActivityLabels.starting
    case TaskState.WORKING:
      return agentActivityLabels.working
    case TaskState.INPUT_REQUIRED:
      return onViewer ? agentActivityLabels['waiting-you'] : 'Input required'
    case TaskState.COMPLETED:
      return 'Completed'
    case TaskState.CANCELED:
      return 'Canceled'
    case TaskState.FAILED:
      return agentActivityLabels.failed
    default:
      return 'Unknown'
  }
}

/** noNewWork is the label of a run that ended well but used no model request: an empty follow-up run (#1594). */
export const noNewWorkLabel = 'No new work'

/** isEmptyRun says whether a run succeeded without one model request. A run with no cost record yet is not empty. */
export function isEmptyRun(state: RunState, cost?: { requests: bigint; usd?: string }): boolean {
  return state === RunState.SUCCEEDED && cost !== undefined && cost.requests === 0n && !(Number(cost.usd) > 0)
}

/** runOutcomeLabel is runStatusLabel, but "No new work" for an empty run. */
export function runOutcomeLabel(state: RunState, cost?: { requests: bigint; usd?: string }): string {
  return isEmptyRun(state, cost) ? noNewWorkLabel : runStatusLabel(state)
}

/** couldNotFinishLabel is the amber outcome of a task that is closed but whose newest run failed (#1594). */
export const couldNotFinishLabel = 'Could not finish'

/**
 * couldNotFinish says whether a task is closed as completed although its newest run failed: the agent could not do the
 * work, so the green "Completed" would mislead. Runs are in the order the API sends them (oldest first).
 */
export function couldNotFinish(task: TaskState, runs: readonly { state: RunState }[]): boolean {
  if (task !== TaskState.COMPLETED || runs.length === 0) return false
  return runs[runs.length - 1].state === RunState.FAILED
}
