// SPDX-License-Identifier: Apache-2.0

import { AgentStatus } from '@/gen/koinon/agent/v1alpha1/agent_pb'
import { TaskState } from '@/gen/koinon/task/v1alpha1/task_pb'
import { type AgentActivity, agentActivityLabels, couldNotFinishLabel, taskStatusLabel } from '@/lib/agent-status'
import { agentStatusLabel } from '@/lib/labels'
import type { TokenStatus } from '@/lib/providers'
import { Tooltip, TooltipContent, TooltipTrigger } from '@/components/ui/tooltip'
import { cn } from '@/lib/utils'

// ADR 0126 section 3. A badge is a tinted fill with a dot and the name as text: colour is never the only signal.
// Only role tokens (index.css); `web/src/lib/contrast.test.ts` checks every text and fill pair in both themes.
const tones = {
  submitted: 'bg-state-submitted-bg text-info',
  working: 'bg-state-working-bg text-link',
  attention: 'bg-attention text-attention-foreground',
  completed: 'bg-state-completed-bg text-success',
  failed: 'bg-state-failed-bg text-danger',
  // Hollow: no fill, a control border.
  neutral: 'border-input text-muted-foreground',
} as const

type Tone = keyof typeof tones

const taskTones: Partial<Record<TaskState, Tone>> = {
  [TaskState.SUBMITTED]: 'submitted',
  [TaskState.WORKING]: 'working',
  [TaskState.INPUT_REQUIRED]: 'attention',
  [TaskState.COMPLETED]: 'completed',
  [TaskState.FAILED]: 'failed',
  [TaskState.CANCELED]: 'neutral',
}

function Pill({ tone, label, testId, spinner = false }: { tone: Tone; label: string; testId?: string; spinner?: boolean }) {
  return (
    <span
      data-slot="status-badge"
      data-tone={tone}
      data-testid={testId}
      className={cn('inline-flex w-fit shrink-0 items-center gap-1.5 rounded-full border border-transparent px-2 py-0.5 text-xs font-medium whitespace-nowrap', tones[tone])}
    >
      {spinner ? (
        <span aria-hidden data-testid="status-spinner" className="size-2.5 shrink-0 animate-spin rounded-full border-2 border-current border-t-transparent motion-reduce:animate-none" />
      ) : (
        <span aria-hidden className="size-1.5 rounded-full bg-current" />
      )}
      {label}
    </span>
  )
}

/**
 * StatusBadge shows one task state: its name as text, a dot and the colour of ADR 0126 section 3. The words are the one
 * status vocabulary (taskStatusLabel); the board column keeps its own title. When `onViewer` is false, the task waits on
 * someone else: the badge then shows the general name ("Input required") and keeps the attention tone.
 */
export function StatusBadge({ state, onViewer = true }: { state: TaskState; onViewer?: boolean }) {
  return <Pill tone={taskTones[state] ?? 'neutral'} label={taskStatusLabel(state, onViewer)} testId="status-badge" />
}

/** CouldNotFinishBadge is the amber outcome of a closed task whose agent could not do the work (#1594). */
export function CouldNotFinishBadge() {
  return <Pill tone="attention" label={couldNotFinishLabel} testId="status-badge" />
}

const activityTones: Record<AgentActivity, Tone> = {
  starting: 'submitted',
  ready: 'completed',
  idle: 'neutral',
  working: 'working',
  'waiting-worker': 'neutral',
  'waiting-you': 'attention',
  stalled: 'failed',
  failed: 'failed',
}

/** AgentActivityBadge shows the one status of an agent (Starting, Ready, Idle, Working, Waiting for a free worker, Waiting on you, Stalled, Failed): the same word on every page. */
export function AgentActivityBadge({ activity }: { activity: AgentActivity }) {
  return <Pill tone={activityTones[activity]} label={agentActivityLabels[activity]} testId="status-badge" spinner={activity === 'starting'} />
}

/** AgentStatusBadge shows an agent's status for the cards: Active (green), Draft (hollow) or Unhealthy (red). */
export function AgentStatusBadge({ status, unhealthy = false }: { status: AgentStatus; unhealthy?: boolean }) {
  if (unhealthy) return <Pill tone="failed" label="Unhealthy" testId="status-badge" />
  return <Pill tone={status === AgentStatus.ACTIVE ? 'completed' : 'neutral'} label={agentStatusLabel(status)} testId="status-badge" />
}

const tokenTones = { active: 'completed', expired: 'neutral', revoked: 'failed' } as const satisfies Record<TokenStatus, Tone>
const tokenLabels: Record<TokenStatus, string> = { active: 'Active', expired: 'Expired', revoked: 'Revoked' }

/** TokenStatusBadge shows an API token's status: Active (green), Expired (hollow) or Revoked (red). */
export function TokenStatusBadge({ status }: { status: TokenStatus }) {
  return <Pill tone={tokenTones[status]} label={tokenLabels[status]} testId="status-badge" />
}

/** unrestrictedNetworkHint is the warning of the Unrestricted network badge (ADR 0113 decision 6). */
export const unrestrictedNetworkHint = "Koinon's egress controls do not protect this agent"

/**
 * UnrestrictedNetworkBadge marks an agent that the server marks as unrestrictedNetwork (ADR 0113 decision 6, ADR 0129
 * decision 9): its effective level is unrestricted, or an active * is in effect. The agent can send data to any host. The
 * badge takes keyboard focus, so its warning shows on focus as on hover.
 */
export function UnrestrictedNetworkBadge() {
  return (
    <Tooltip>
      <TooltipTrigger asChild>
        <span tabIndex={0} aria-description={unrestrictedNetworkHint} className="focus-visible:ring-ring/50 w-fit rounded-full outline-none focus-visible:ring-[3px]">
          <Pill tone="attention" label="Unrestricted network" testId="unrestricted-network-badge" />
        </span>
      </TooltipTrigger>
      <TooltipContent>{unrestrictedNetworkHint}</TooltipContent>
    </Tooltip>
  )
}
