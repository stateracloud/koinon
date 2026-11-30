// SPDX-License-Identifier: Apache-2.0

import { timestampMs } from '@bufbuild/protobuf/wkt'
import { useQuery } from '@connectrpc/connect-query'
import { useMemo } from 'react'
import { TaskService } from '@/gen/koinon/task/v1alpha1/task_pb'

/** The tasks of one agent, newest first. ListTasks has no agent filter, so the page filters the org's list. */
export function useAgentTasks(orgId: string, agentId: string) {
  const q = useQuery(TaskService.method.listTasks, { orgId }, { refetchInterval: 10_000 })
  const tasks = useMemo(
    () => (q.data?.tasks ?? []).filter((t) => t.agentId === agentId).sort((a, b) => (b.updatedAt ? timestampMs(b.updatedAt) : 0) - (a.updatedAt ? timestampMs(a.updatedAt) : 0)),
    [q.data, agentId],
  )
  return { tasks, isPending: q.isPending, error: q.error }
}
