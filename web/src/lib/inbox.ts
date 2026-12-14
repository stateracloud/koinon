// SPDX-License-Identifier: Apache-2.0

import type { Agent } from '@/gen/koinon/agent/v1alpha1/agent_pb'
import { AgentStatus } from '@/gen/koinon/agent/v1alpha1/agent_pb'
import type { Approval } from '@/gen/koinon/approval/v1alpha1/approval_pb'
import type { SignInWait } from '@/gen/koinon/mcpserver/v1alpha1/mcpserver_pb'
import { QuestionState, type Question } from '@/gen/koinon/question/v1alpha1/question_pb'
import { TaskState, type Task } from '@/gen/koinon/task/v1alpha1/task_pb'
import { targetRepo } from '@/lib/approvals'

// The inbox is what needs a person (ADR 0065): every item is something a person has to act on.
// A new kind of item (an ask_user question, a reply to validate, a report to read) is a new member
// of InboxItem plus a renderer in components/inbox.tsx; the list, the count and the badge need no
// change.

type Common = {
  /** Unique across kinds: "<kind>:<id>". */
  key: string
  taskId: string
  taskTitle: string
  /** The agent the item is about, for its avatar; empty when unknown. */
  agentId: string
  agentName?: string
  /** When the item appeared, in ms; 0 when unknown. Newest first. */
  at: number
}

/** An agent's request that an admin or owner decides (approve a pull request, run a tool). */
export type ApprovalItem = Common & {
  kind: 'approval'
  approval: Approval
  label: string
}

/** A task in input-required that no approval above explains: the agent waits for a person. */
export type TaskInputItem = Common & {
  kind: 'task-input'
}

/**
 * A question an agent asked the viewer with ask_user (ADR 0065): choices, a draft to accept or edit,
 * free text, or dismissal, which applies the safe default the agent named.
 */
export type QuestionItem = Common & {
  kind: 'question'
  question: Question
}

/**
 * An agent that is marked unhealthy and takes no runs until an admin resumes it (ADR 0065 amendment
 * 2026-10-28). Derived from Agent.unhealthyAt, so it goes away when the agent is resumed.
 */
export type AgentHealthItem = Common & {
  kind: 'agent-unhealthy'
  reason: string
}

/**
 * An MCP server whose sign-in cannot be used while runs or held triggers wait for it (ADR 0096 A3.1, A3.2): an admin
 * signs in again on the server's page, the runs resume and the holds end. Derived from the waits of ListSignIns, so it
 * goes away when nothing waits.
 */
export type SignInItem = Common & {
  kind: 'sign-in-required'
  serverId: string
  serverName: string
  waitingRuns: number
  /** The triggers held until the sign-in, with the due times each skipped. */
  heldTriggers: readonly { agentId: string; agentName: string; triggerId: string; skipped: number }[]
}

export type InboxItem = ApprovalItem | QuestionItem | TaskInputItem | AgentHealthItem | SignInItem

export type InboxInput = {
  tasks: readonly Task[]
  approvals: readonly Approval[]
  /** The viewer's open questions (QuestionService.ListQuestions). */
  questions?: readonly Question[]
  /** Every agent of the org; admins get an item for each unhealthy one that is not archived. */
  agents?: readonly Agent[]
  /** Whether the viewer is an admin or owner (who can resume an agent, and sign in to an MCP server). */
  isAdmin?: boolean
  /** The servers that parked runs wait for a sign-in to (ListSignInsResponse.waits); admins get an item for each. */
  signInWaits?: readonly SignInWait[]
  /** The names of the org's MCP servers, by ID. */
  serverNames?: ReadonlyMap<string, string>
  agentNames: ReadonlyMap<string, string>
  /** The signed-in user. Input-required tasks without an item above are the viewer's own. */
  userId: string
}

const ms = (t?: { seconds: bigint; nanos: number }) => (t ? Number(t.seconds) * 1000 + Math.floor(t.nanos / 1e6) : 0)

/** buildInbox lists what waits on the viewer: decidable approvals, then input-required tasks they do not explain. */
export function buildInbox({
  tasks,
  approvals,
  questions = [],
  agents = [],
  isAdmin = false,
  signInWaits = [],
  serverNames = new Map(),
  agentNames,
  userId,
}: InboxInput): InboxItem[] {
  const byId = new Map(tasks.map((t) => [t.id, t]))
  const items: InboxItem[] = []
  const covered = new Set<string>()
  for (const a of approvals) {
    // An approval explains its task whoever may decide it; only deciders get an item.
    covered.add(a.ticketId)
    if (!a.canDecide) continue
    const task = byId.get(a.ticketId)
    items.push({
      kind: 'approval',
      key: `approval:${a.id}`,
      taskId: a.ticketId,
      taskTitle: task?.title ?? 'Unknown task',
      agentId: a.agentId || (task?.agentId ?? ''),
      agentName: agentNames.get(a.agentId) ?? agentNames.get(task?.agentId ?? ''),
      at: ms(a.createdAt),
      approval: a,
      label: `${a.tool} on ${targetRepo(a.target)}`,
    })
  }
  for (const qn of questions) {
    // Only the viewer's open questions; the server lists no others, this keeps the rule in one place.
    if (qn.state !== QuestionState.OPEN || !qn.canAnswer) continue
    covered.add(qn.taskId)
    const task = byId.get(qn.taskId)
    items.push({
      kind: 'question',
      key: `question:${qn.id}`,
      taskId: qn.taskId,
      taskTitle: task?.title ?? 'Unknown task',
      agentId: qn.agentId || (task?.agentId ?? ''),
      agentName: agentNames.get(qn.agentId) ?? agentNames.get(task?.agentId ?? ''),
      // The age counts from when the question started waiting on the viewer; a reminder does not reset it.
      at: ms(qn.waitingSince) || ms(qn.openedAt),
      question: qn,
    })
  }
  for (const t of tasks) {
    if (t.state !== TaskState.INPUT_REQUIRED || covered.has(t.id)) continue
    if (t.createdBy?.userId !== userId) continue
    // Waiting on someone else's question: the creator cannot act, so it is not their item.
    if (t.waitingOnUserIds.length > 0 && !t.waitingOnUserIds.includes(userId)) continue
    items.push({ kind: 'task-input', key: `task-input:${t.id}`, taskId: t.id, taskTitle: t.title, agentId: t.agentId, agentName: agentNames.get(t.agentId), at: ms(t.updatedAt) })
  }
  if (isAdmin) {
    for (const a of agents) {
      // An archived agent cannot be resumed, so its item would never go away.
      if (!a.unhealthyAt || a.status === AgentStatus.ARCHIVED) continue
      items.push({
        kind: 'agent-unhealthy',
        key: `agent-unhealthy:${a.id}`,
        taskId: '',
        taskTitle: '',
        agentName: a.displayName,
        at: ms(a.unhealthyAt),
        agentId: a.id,
        reason: a.unhealthyReason,
      })
    }
    for (const w of signInWaits) {
      if (w.runs <= 0 && w.heldTriggers.length === 0) continue
      items.push({
        kind: 'sign-in-required',
        key: `sign-in-required:${w.serverId}`,
        taskId: '',
        taskTitle: '',
        agentId: '',
        at: ms(w.since),
        serverId: w.serverId,
        serverName: serverNames.get(w.serverId) ?? 'an MCP server',
        waitingRuns: w.runs,
        heldTriggers: w.heldTriggers.map((h) => ({ agentId: h.agentId, agentName: h.agentName, triggerId: h.triggerId, skipped: h.skipped })),
      })
    }
  }
  return items.sort((a, b) => b.at - a.at)
}

/**
 * stableOrder keeps the rows in the order they were first shown: rows that stay keep their place, rows
 * that are gone drop out, new rows go last. The inbox sorts by urgency, and a re-sort under the pointer
 * moves a button between pointer-down and click, so Approve would hit another row.
 */
export function stableOrder(items: readonly InboxItem[], shown: readonly string[]): InboxItem[] {
  const byKey = new Map(items.map((i) => [i.key, i]))
  const kept = shown.flatMap((k) => byKey.get(k) ?? [])
  const known = new Set(shown)
  return [...kept, ...items.filter((i) => !known.has(i.key))]
}

/**
 * InboxTab is a tab of the inbox (ADR 0126 section 3; issue #1276). "Blocked on you" lists the items above (what the
 * viewer must act on); Open, Done and All list the org's tasks by state. The URL carries it as ?tab= (Blocked on
 * you, the default, has none).
 */
export type InboxTab = 'blocked' | 'open' | 'done' | 'all'

export const inboxTabs: readonly { value: InboxTab; label: string }[] = [
  { value: 'blocked', label: 'Blocked on you' },
  { value: 'open', label: 'Open' },
  { value: 'done', label: 'Done' },
  { value: 'all', label: 'All' },
]

export function parseInboxTab(v: unknown): InboxTab | undefined {
  return inboxTabs.some((t) => t.value === v) ? (v as InboxTab) : undefined
}

/** A task that can still change: it waits to start, runs, or waits for a person. */
const openStates: ReadonlySet<TaskState> = new Set([TaskState.SUBMITTED, TaskState.WORKING, TaskState.INPUT_REQUIRED])
/** A task that has ended: it cannot change again. */
const doneStates: ReadonlySet<TaskState> = new Set([TaskState.COMPLETED, TaskState.FAILED, TaskState.CANCELED])

/** taskAt is the time a task row shows its age from: when it ended, or else its last change; in ms, 0 when unknown. */
export function taskAt(t: Task): number {
  return (doneStates.has(t.state) && ms(t.finishedAt)) || ms(t.updatedAt)
}

/**
 * tasksForTab lists the tasks of a task tab, newest first. Open and Done split the known states; All also has a
 * task in a state this UI does not know (a newer server), so no task is lost.
 */
export function tasksForTab(tasks: readonly Task[], tab: Exclude<InboxTab, 'blocked'>): Task[] {
  const keep = tab === 'open' ? (t: Task) => openStates.has(t.state) : tab === 'done' ? (t: Task) => doneStates.has(t.state) : () => true
  return tasks.filter(keep).sort((a, b) => taskAt(b) - taskAt(a))
}

/** InboxFilter is a chip of the inbox list: one kind of item. */
export type InboxFilter = 'all' | InboxItem['kind']

export const inboxFilters: readonly { value: InboxFilter; label: string }[] = [
  { value: 'all', label: 'All' },
  { value: 'approval', label: 'Approvals' },
  { value: 'question', label: 'Questions' },
  { value: 'task-input', label: 'Needs input' },
  { value: 'agent-unhealthy', label: 'Unhealthy agents' },
  { value: 'sign-in-required', label: 'Sign-ins' },
]

/** inboxFilterCounts is the number of items under each chip. */
export function inboxFilterCounts(items: readonly InboxItem[]): Record<InboxFilter, number> {
  const out: Record<InboxFilter, number> = { all: items.length, approval: 0, question: 0, 'task-input': 0, 'agent-unhealthy': 0, 'sign-in-required': 0 }
  for (const i of items) out[i.kind]++
  return out
}

/** filterInbox keeps the items of one kind and one agent ('' is every agent), oldest first or newest first. */
export function filterInbox(items: readonly InboxItem[], opts: { kind: InboxFilter; agentId: string; oldestFirst: boolean }): InboxItem[] {
  const kept = items.filter((i) => (opts.kind === 'all' || i.kind === opts.kind) && (opts.agentId === '' || i.agentId === opts.agentId))
  // An item with no known time (0) goes last either way.
  const at = (i: InboxItem) => (i.at > 0 ? i.at : opts.oldestFirst ? Infinity : -Infinity)
  return kept.sort((a, b) => (opts.oldestFirst ? at(a) - at(b) : at(b) - at(a)) || 0)
}
