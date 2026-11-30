// SPDX-License-Identifier: Apache-2.0

import { timestampMs } from '@bufbuild/protobuf/wkt'
import { createClient } from '@connectrpc/connect'
import { createConnectQueryKey, useTransport } from '@connectrpc/connect-query'
import { useQueries } from '@tanstack/react-query'
import { useMemo } from 'react'
import type { Cost, Run } from '@/gen/koinon/run/v1alpha1/run_pb'
import { TaskService, type Task } from '@/gen/koinon/task/v1alpha1/task_pb'

/** The runs shown on the agent page come from this many of its newest tasks: the API has no run list per agent. */
const taskLimit = 8

export type AgentRun = { run: Run; task: Task; cost?: Cost }

/** useAgentRuns lists the runs of an agent's newest tasks, newest first, each with its task. */
export function useAgentRuns(orgId: string, tasks: readonly Task[]) {
  const transport = useTransport()
  const recent = tasks.slice(0, taskLimit)
  const queries = useQueries({
    queries: recent.map((t) => ({
      queryKey: createConnectQueryKey({ schema: TaskService.method.getTask, input: { orgId, taskId: t.id }, transport, cardinality: 'finite' }),
      queryFn: () => createClient(TaskService, transport).getTask({ orgId, taskId: t.id }),
      refetchInterval: 10_000,
    })),
  })
  // The queries array is new on every render; the data it holds changes only when a query refetches.
  const updated = queries.map((q) => q.dataUpdatedAt).join(',')
  const key = recent.map((t) => t.id).join(',')
  const runs = useMemo(() => {
    const out: AgentRun[] = []
    recent.forEach((t, i) => {
      const d = queries[i]?.data
      for (const r of d?.runs ?? []) out.push({ run: r, task: d?.task ?? t, cost: r.cost })
    })
    return out.sort((a, b) => (b.run.createdAt ? timestampMs(b.run.createdAt) : 0) - (a.run.createdAt ? timestampMs(a.run.createdAt) : 0))
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [key, updated])
  return { runs, isPending: queries.some((q) => q.isPending) && recent.length > 0, error: queries.find((q) => q.error)?.error ?? null }
}
