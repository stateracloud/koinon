// SPDX-License-Identifier: Apache-2.0

import type { AgentSummary } from '@/gen/koinon/agent/v1alpha1/agent_pb'
import { type AgentActivity, agentActivity, agentActivityLabels } from '@/lib/agent-status'
import { cardState } from '@/lib/overview'

/** AgentFilter is a status chip on the Agents tab of the Overview: one group of the one status vocabulary. */
export type AgentFilter = 'all' | 'working' | 'starting' | 'waiting-worker' | 'waiting-you' | 'problem' | 'ready'

export const agentFilterOrder: readonly AgentFilter[] = ['all', 'working', 'starting', 'waiting-worker', 'waiting-you', 'problem', 'ready']

export const agentFilterLabels: Record<AgentFilter, string> = {
  all: 'All',
  working: agentActivityLabels.working,
  starting: agentActivityLabels.starting,
  'waiting-worker': 'Waiting for a worker',
  'waiting-you': agentActivityLabels['waiting-you'],
  problem: 'Stalled or failed',
  ready: agentActivityLabels.ready,
}

/** filterOf is the chip an activity belongs to; Idle belongs to no chip but All. */
function filterOf(a: AgentActivity): AgentFilter | undefined {
  switch (a) {
    case 'stalled':
    case 'failed':
      return 'problem'
    case 'idle':
      return undefined
    default:
      return a
  }
}

/** matchesFilter says whether an agent shows under a chip. A draft has no activity: only All shows it. */
export function matchesFilter(a: AgentSummary, f: AgentFilter, now: number): boolean {
  if (f === 'all') return true
  if (cardState(a) === 'draft') return false
  return filterOf(agentActivity(a, now)) === f
}

/** filterCounts is the number of agents under each chip. */
export function filterCounts(agents: readonly AgentSummary[], now: number): Record<AgentFilter, number> {
  const out: Record<AgentFilter, number> = { all: agents.length, working: 0, starting: 0, 'waiting-worker': 0, 'waiting-you': 0, problem: 0, ready: 0 }
  for (const a of agents) {
    if (cardState(a) === 'draft') continue
    const f = filterOf(agentActivity(a, now))
    if (f) out[f]++
  }
  return out
}
