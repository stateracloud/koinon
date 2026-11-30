// SPDX-License-Identifier: Apache-2.0

import { timestampMs } from '@bufbuild/protobuf/wkt'
import { useQuery } from '@connectrpc/connect-query'
import { Link } from '@tanstack/react-router'
import { useMemo } from 'react'
import { StatusBadge } from '@/components/status-badge'
import { TaskService, type Task } from '@/gen/koinon/task/v1alpha1/task_pb'
import { describeError } from '@/lib/api-error'
import { costLabel } from '@/lib/cost'
import { age } from '@/lib/time'

/** The tasks of one agent, newest first. ListTasks has no agent filter, so the page filters the org's list. */
export function useAgentTasks(orgId: string, agentId: string) {
  const q = useQuery(TaskService.method.listTasks, { orgId }, { refetchInterval: 10_000 })
  const tasks = useMemo(
    () => (q.data?.tasks ?? []).filter((t) => t.agentId === agentId).sort((a, b) => (b.updatedAt ? timestampMs(b.updatedAt) : 0) - (a.updatedAt ? timestampMs(a.updatedAt) : 0)),
    [q.data, agentId],
  )
  return { tasks, isPending: q.isPending, error: q.error }
}

/** AgentActivity is the Activity tab of the agent page: the agent's tasks with their state, cost and age, each opening its history. */
export function AgentActivity({ tasks, isPending, error, agentName }: { tasks: readonly Task[]; isPending: boolean; error: Error | null; agentName: string }) {
  if (isPending) return <p role="status">Loading activity…</p>
  if (error) return <p role="alert" className="text-sm">Could not load the activity: {describeError(error).message}</p>
  if (tasks.length === 0) {
    return (
      <p className="text-muted-foreground text-sm">
        {agentName} has no tasks yet. <Link to="/inbox" className="text-link underline">Start a task from the Inbox.</Link>
      </p>
    )
  }
  return (
    <ul aria-label={`Tasks of ${agentName}`} className="grid gap-2">
      {tasks.map((t) => {
        const cost = costLabel(t.cost)
        const at = t.updatedAt ? timestampMs(t.updatedAt) : undefined
        return (
          <li key={t.id} className="bg-card flex flex-wrap items-center gap-x-3 gap-y-1 rounded-lg border p-3 text-sm">
            <Link to="/tasks/$taskId" params={{ taskId: t.id }} className="text-link min-w-0 flex-1 font-medium break-words hover:underline">
              {t.title || 'Untitled task'}
            </Link>
            <StatusBadge state={t.state} />
            <span className="text-muted-foreground tabular-nums">{[cost, at ? `${age(at)} ago` : ''].filter(Boolean).join(' · ')}</span>
          </li>
        )
      })}
    </ul>
  )
}
