// SPDX-License-Identifier: Apache-2.0

import { timestampMs } from '@bufbuild/protobuf/wkt'
import { useMutation, useQuery } from '@connectrpc/connect-query'
import { Link } from '@tanstack/react-router'
import { useEffect, useState } from 'react'
import { ApprovalView } from '@/components/approval-view'
import { Composer } from '@/components/composer'
import { RunStatus } from '@/components/run-status'
import { Timeline } from '@/components/timeline'
import type { Agent } from '@/gen/koinon/agent/v1alpha1/agent_pb'
import { AuthService } from '@/gen/koinon/auth/v1alpha1/auth_pb'
import { TaskService, TaskState, type Task } from '@/gen/koinon/task/v1alpha1/task_pb'
import { useAgentRuns, type AgentRun } from '@/hooks/use-agent-runs'
import { useDirectMessage } from '@/hooks/use-direct-message'
import { useTaskConversation } from '@/hooks/use-task-conversation'
import { describeError } from '@/lib/api-error'
import { activeRunLabel, runOutcomeLabel } from '@/lib/agent-status'
import { itemsOfRun, runDuration } from '@/lib/agent-runs'
import { costLabel } from '@/lib/cost'
import { isReplyThread, noDirectMessagesText, takesDirectMessages } from '@/lib/direct-message'
import { isEnded, runFinished } from '@/lib/labels'
import { age } from '@/lib/time'
import { cn } from '@/lib/utils'

export type AgentActivityProps = { orgId: string; agent: Agent; tasks: readonly Task[]; canEdit: boolean; isPending: boolean; error: Error | null }

/**
 * AgentActivity is the Activity tab of the agent page (the agent's history): a list of its runs with state, length and
 * cost, the timeline of the selected run, and a message box pinned to the bottom of the window.
 */
export function AgentActivity({ orgId, agent, tasks, canEdit, isPending, error }: AgentActivityProps) {
  const { runs, isPending: runsPending, error: runsError } = useAgentRuns(orgId, tasks)
  const [selectedId, setSelectedId] = useState<string>()
  if (isPending || runsPending) return <p role="status">Loading activity…</p>
  const failed = error ?? runsError
  if (failed) return <p role="alert" className="text-sm">Could not load the activity: {describeError(failed).message}</p>
  const selected = runs.find((r) => r.run.id === selectedId) ?? runs[0]
  // The newest task takes the message when there is no run to select (the agent has not run yet).
  const target = selected?.task ?? tasks[0]
  return (
    <div className="grid gap-4">
      {runs.length === 0 ? (
        <p className="text-muted-foreground text-sm">
          {agent.displayName} has no runs yet. <Link to="/inbox" className="text-link underline">Start a task from the Inbox.</Link>
        </p>
      ) : (
        <>
          <RunList runs={runs} selectedId={selected?.run.id} onSelect={setSelectedId} agentName={agent.displayName} />
          {selected && <SelectedRun key={selected.run.id} orgId={orgId} entry={selected} />}
        </>
      )}
      {canEdit && <AgentMessage key={target?.id ?? 'new'} orgId={orgId} agent={agent} task={target} />}
    </div>
  )
}

function RunList({ runs, selectedId, onSelect, agentName }: { runs: readonly AgentRun[]; selectedId?: string; onSelect: (id: string) => void; agentName: string }) {
  // The length of a running run moves on its own.
  const [now, setNow] = useState(() => Date.now())
  useEffect(() => {
    const t = setInterval(() => setNow(Date.now()), 15_000)
    return () => clearInterval(t)
  }, [])
  return (
    <ul aria-label={`Runs of ${agentName}`} className="grid gap-2">
      {runs.map(({ run, task, cost }) => {
        const at = run.createdAt ? timestampMs(run.createdAt) : undefined
        const parts = [runDuration(run, now), costLabel(cost), at ? `${age(at, now)} ago` : ''].filter(Boolean)
        return (
          <li key={run.id}>
            <button
              type="button"
              aria-pressed={run.id === selectedId}
              onClick={() => onSelect(run.id)}
              className={cn('bg-card hover:bg-accent flex w-full flex-wrap items-center gap-x-3 gap-y-1 rounded-lg border p-3 text-left text-sm', run.id === selectedId && 'border-ring bg-accent')}
            >
              <span className="min-w-0 flex-1 font-medium break-words">{task.title || 'Untitled task'}</span>
              <span data-testid="run-status" className="font-medium">{runFinished(run.state) ? runOutcomeLabel(run.state, cost) : activeRunLabel(run.state)}</span>
              <span className="text-muted-foreground tabular-nums">{parts.join(' · ')}</span>
            </button>
          </li>
        )
      })}
    </ul>
  )
}

/** SelectedRun shows the timeline of one run, with a link to its whole task. */
function SelectedRun({ orgId, entry }: { orgId: string; entry: AgentRun }) {
  const { task, run } = entry
  const { task: query, watches, items } = useTaskConversation(orgId, task.id)
  const who = useQuery(AuthService.method.whoAmI, {})
  const live = watches[run.id]?.run ?? run
  return (
    <section aria-label={`Timeline of ${task.title || 'the selected run'}`} className="grid gap-3">
      <div className="flex flex-wrap items-center gap-2">
        <h2 className="font-semibold">{task.title || 'Untitled task'}</h2>
        <Link to="/tasks/$taskId" params={{ taskId: task.id }} className="text-link ml-auto text-sm hover:underline">
          Open task
        </Link>
      </div>
      {query.isError ? (
        <p role="alert" className="text-sm">{describeError(query.error).message}</p>
      ) : query.isPending ? (
        <p role="status">Loading the run…</p>
      ) : (
        <>
          {!runFinished(live.state) && <RunStatus runs={[{ id: run.id, state: activeRunLabel(live.state), watch: watches[run.id] }]} />}
          <Timeline items={itemsOfRun(items, live, query.data?.runs)} meUserId={who.data?.user?.id} renderApproval={(id) => <ApprovalView approvalId={id} showPermalink />} />
        </>
      )}
    </section>
  )
}

/**
 * AgentMessage is the box pinned to the bottom of the window. A message goes to the selected run's task while it is open;
 * with no open task it starts a direct-message thread when the agent takes one.
 */
function AgentMessage({ orgId, agent, task }: { orgId: string; agent: Agent; task?: Task }) {
  const append = useMutation(TaskService.method.appendMessage)
  const direct = useDirectMessage(orgId)
  const takes = takesDirectMessages(agent)
  const open = task && !isEnded(task.state) && task.state !== TaskState.INPUT_REQUIRED
  const reply = task && isReplyThread(task)
  const viaDirect = takes && (!open || reply || !task)
  const canSend = viaDirect || open
  return (
    <div data-testid="composer-pin" className="bg-background sticky bottom-0 z-10 -mx-4 grid gap-2 border-t px-4 pt-3 pb-4 md:-mx-6 md:px-6">
      {!canSend && (
        <p role="status" className="text-muted-foreground text-sm">
          {task?.state === TaskState.INPUT_REQUIRED ? 'This run waits on you: answer it in the Inbox first.' : noDirectMessagesText(agent.displayName)}
        </p>
      )}
      {canSend && (
        <Composer
          idPrefix="agent-composer"
          pending={viaDirect ? direct.pending : append.isPending}
          error={viaDirect ? direct.error : append.error ? describeError(append.error).message : undefined}
          onSend={(text) => (viaDirect ? direct.send({ agentId: agent.id, taskId: reply ? task?.id : undefined, text }) : append.mutateAsync({ orgId, taskId: task?.id ?? '', text }))}
        />
      )}
    </div>
  )
}
