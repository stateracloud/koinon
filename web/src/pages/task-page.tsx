// SPDX-License-Identifier: Apache-2.0

import { createConnectQueryKey, useMutation, useQuery, useTransport } from '@connectrpc/connect-query'
import { useQueryClient } from '@tanstack/react-query'
import { getRouteApi, Link, useCanGoBack, useRouter } from '@tanstack/react-router'
import { useEffect, useState } from 'react'
import { AgentNotes } from '@/components/agent-notes'
import { ApprovalView } from '@/components/approval-view'
import { Composer } from '@/components/composer'
import { ConfirmAction } from '@/components/confirm-action'
import { RunStatus } from '@/components/run-status'
import { Timeline } from '@/components/timeline'
import { Alert, AlertDescription } from '@/components/ui/alert'
import { CouldNotFinishBadge, StatusBadge } from '@/components/status-badge'
import { AuthService, OrgRole } from '@/gen/koinon/auth/v1alpha1/auth_pb'
import type { Cost, Run, RunState } from '@/gen/koinon/run/v1alpha1/run_pb'
import { TaskService, TaskState } from '@/gen/koinon/task/v1alpha1/task_pb'
import { useAllAgents } from '@/hooks/use-all-agents'
import { useFollowBottom } from '@/hooks/use-follow-bottom'
import { useTaskConversation } from '@/hooks/use-task-conversation'
import { describeError } from '@/lib/api-error'
import { costDetail, costLabel, estimateNote, runProgress } from '@/lib/cost'
import { activeRunLabel, couldNotFinish, runOutcomeLabel } from '@/lib/agent-status'
import { isEnded, runFinished } from '@/lib/labels'
import { useOrg } from '@/lib/org-context'
import { workspaceWidth } from '@/lib/layout'

const route = getRouteApi('/app/org/tasks/$taskId')

// sentence ends a message with a full stop when it has no end punctuation, so the link after it does not run on.
const sentence = (m: string) => (/[.!?]$/.test(m) ? m : `${m}.`)

export function TaskPage() {
  const { taskId } = route.useParams()
  const { org } = useOrg()
  const orgId = org.orgId
  const canEdit = org.role >= OrgRole.MEMBER
  const router = useRouter()
  const canGoBack = useCanGoBack()
  const transport = useTransport()
  const queryClient = useQueryClient()

  const { task: taskQuery, watches, items, refresh: refreshTask } = useTaskConversation(orgId, taskId)
  const agents = useAllAgents(orgId)
  const who = useQuery(AuthService.method.whoAmI, {})

  const append = useMutation(TaskService.method.appendMessage, { onSuccess: refreshTask })
  const cancel = useMutation(TaskService.method.cancelTask, {
    onSuccess: async () => {
      await refreshTask()
      await queryClient.invalidateQueries({
        queryKey: createConnectQueryKey({ schema: TaskService.method.listTasks, transport, cardinality: undefined }),
      })
    },
  })

  const { unseen, jump } = useFollowBottom(items.length, !taskQuery.isPending)

  if (taskQuery.isPending) return <p role="status">Loading task…</p>
  if (taskQuery.isError) {
    return (
      <Alert variant="destructive" role="alert">
        <AlertDescription>
          {sentence(describeError(taskQuery.error).message)}{' '}
          <Link to="/inbox" className="underline">
            Back to the inbox
          </Link>
        </AlertDescription>
      </Alert>
    )
  }

  const t = taskQuery.data.task
  const agent = agents.data?.agents.find((a) => a.id === t?.agentId)
  const agentName = agent?.displayName
  const runs = taskQuery.data.runs.map((r) => watches[r.id]?.run ?? r)
  // Costs come from GetTask only: watched runs carry none.
  const runCosts = taskQuery.data.runs.map((r, i) => ({ id: r.id, state: runs[i].state, cost: r.cost, run: runs[i] }))
  const active = runs.filter((r) => !runFinished(r.state))

  return (
    <div className={workspaceWidth}>
      <div className="flex flex-wrap items-start gap-3">
        <div className="grid gap-1">
          {canGoBack ? (
            <button type="button" onClick={() => router.history.back()} className="text-muted-foreground w-fit text-sm hover:underline">
              ← Back
            </button>
          ) : (
            <Link to="/inbox" className="text-muted-foreground text-sm hover:underline">
              ← Inbox
            </Link>
          )}
          <h1 className="text-xl font-semibold">{t?.title}</h1>
          <p className="text-muted-foreground text-sm">
            {couldNotFinish(t?.state ?? TaskState.UNSPECIFIED, runs) ? <CouldNotFinishBadge /> : <StatusBadge state={t?.state ?? TaskState.UNSPECIFIED} />} {agentName && <>· {agentName}</>}
            {t?.cost && (
              <>
                {' '}
                · <span title={costDetail(t.cost)}>Cost {costLabel(t.cost)}{estimateNote(t.cost) && ` (${estimateNote(t.cost)})`}</span>
              </>
            )}
          </p>
          <RunCosts runs={runCosts} />
          {runs.length > 0 && (
            // A run's trace needs the trace destination's link, which no API sends yet (#1594).
            <button type="button" disabled title="Coming soon: a link from a run to its trace." className="text-muted-foreground w-fit text-xs">
              View trace (coming soon)
            </button>
          )}
        </div>
        {canEdit && t && !isEnded(t.state) && (
          <div className="ml-auto">
            <ConfirmAction
              label="Cancel task"
              subject={t.title}
              consequence="Cancel this task? Its runs stop and it cannot be reopened."
              confirmLabel="Cancel task"
              onConfirm={() => cancel.mutateAsync({ orgId, taskId })}
            />
          </div>
        )}
      </div>

      {agent?.unhealthyAt && (
        <Alert variant="destructive" role="alert">
          <AlertDescription className="grid gap-1">
            <span className="font-medium">This agent is unhealthy: runs on this task wait until it is resumed.</span>
            {agent.unhealthyReason && <span>Reason: {agent.unhealthyReason}</span>}
            {org.role >= OrgRole.ADMIN ? (
              <Link to="/agents/$agentId" params={{ agentId: agent.id }} className="underline">
                Open the agent to resume it
              </Link>
            ) : (
              <span>An org admin or owner can resume it.</span>
            )}
          </AlertDescription>
        </Alert>
      )}

      <RunStatus runs={active.map((r) => ({ id: r.id, state: activeRunLabel(r.state), watch: watches[r.id] }))} />

      <AgentNotes summary={t?.agentSummary ?? ''} at={t?.agentSummaryAt} />

      <Timeline items={items} meUserId={who.data?.user?.id} renderApproval={(id) => <ApprovalView approvalId={id} showPermalink />} />

      {unseen > 0 && (
        <button
          type="button"
          onClick={jump}
          className="bg-primary text-primary-foreground sticky bottom-28 z-10 mx-auto w-fit rounded-full px-3 py-1 text-xs font-medium shadow-md"
        >
          New messages
        </button>
      )}

      {canEdit && (
        // Pinned to the bottom of the window, so the box is in reach on a long task (the page scrolls, the box stays).
        <div data-testid="composer-pin" className="bg-background sticky bottom-0 z-10 -mx-4 border-t px-4 pt-3 pb-4 md:-mx-6 md:px-6">
          <Composer
            pending={append.isPending}
            error={append.error ? describeError(append.error).message : undefined}
            onSend={(text) => append.mutateAsync({ orgId, taskId, text })}
          />
        </div>
      )}
      {cancel.error && (
        <Alert variant="destructive" role="alert">
          <AlertDescription>Could not cancel the task: {describeError(cancel.error).message}</AlertDescription>
        </Alert>
      )}
    </div>
  )
}

function RunCosts({ runs }: { runs: { id: string; state: RunState; cost?: Cost; run: Run }[] }) {
  // The elapsed time of a running run moves on its own.
  const [now, setNow] = useState(() => new Date())
  useEffect(() => {
    const t = setInterval(() => setNow(new Date()), 15_000)
    return () => clearInterval(t)
  }, [])
  if (!runs.some((r) => r.cost)) return null
  return (
    <section aria-label="Run costs" className="text-muted-foreground text-sm">
      <ul className="grid gap-0.5">
        {runs.map((r) => (
          <li key={r.id}>
            Run {r.id.slice(0, 8)} · {runOutcomeLabel(r.state, r.cost)} ·{' '}
            {r.cost ? <span title={costDetail(r.cost)}>{costLabel(r.cost)}{estimateNote(r.cost) && ` (${estimateNote(r.cost)})`}</span> : 'no cost recorded'}
            {/* The run's use of its limits (ADR 0081): the first one reached ends it. */}
            {runProgress(r.run, r.cost, now).length > 0 && (
              <span title="Requests, spend and time against the run's limits. The first limit reached ends the run; tokens are reported, not limited.">
                {' '}
                · {runProgress(r.run, r.cost, now).join(' · ')}
              </span>
            )}
          </li>
        ))}
      </ul>
    </section>
  )
}
