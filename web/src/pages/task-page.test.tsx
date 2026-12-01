// SPDX-License-Identifier: Apache-2.0

import { create, type MessageInitShape } from '@bufbuild/protobuf'
import { timestampFromMs } from '@bufbuild/protobuf/wkt'
import { Code, ConnectError, createRouterTransport } from '@connectrpc/connect'
import { screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { describe, expect, it } from 'vitest'
import { ErrorInfoSchema } from '@/gen/google/rpc/error_details_pb'
import { AgentService } from '@/gen/koinon/agent/v1alpha1/agent_pb'
import { AuthService, OrgRole } from '@/gen/koinon/auth/v1alpha1/auth_pb'
import { CostSchema, RunEventSchema, RunSchema, RunService, RunState, type WatchRunRequest } from '@/gen/koinon/run/v1alpha1/run_pb'
import { ActorKind, TaskEventSchema, TaskSchema, TaskService, TaskState, type TaskEvent } from '@/gen/koinon/task/v1alpha1/task_pb'
import { TimelineEventSchema } from '@/gen/koinon/task/v1alpha1/timeline_pb'
import { agent, orgId, renderApp, task, whoAmI } from '@/test-utils'

const t0 = Date.now() - 60_000

function chunk(seq: number, text: string) {
  return create(RunEventSchema, {
    runId: 'r-1',
    seq: BigInt(seq),
    kind: 'acp.agent_message_chunk',
    payload: { sessionUpdate: 'agent_message_chunk', content: { type: 'text', text } },
    createdAt: timestampFromMs(t0 + 1000 * (seq + 1)),
  })
}

// A task event as the API sends it: its kind and its typed body (#735).
function taskEvent(seq: number, kind: string, body: MessageInitShape<typeof TimelineEventSchema>['event'], actor = ActorKind.USER) {
  return create(TaskEventSchema, { seq: BigInt(seq), kind, actorKind: actor, event: { event: body }, createdAt: timestampFromMs(t0 + seq) })
}

describe('TaskPage message authors', () => {
  // The name comes on the task event, so it does not depend on the role (#1031).
  it.each([
    ['a member', OrgRole.MEMBER],
    ['a viewer', OrgRole.VIEWER],
  ])('names another person who wrote a message for %s', async (_label, role) => {
    const transport = createRouterTransport(({ service }) => {
      service(AuthService, { whoAmI: () => whoAmI({ role }) })
      service(AgentService, { listAgents: () => ({ agents: [agent('a-1', 'Repo helper')] }) })
      service(TaskService, {
        getTask: () => ({
          task: task('t-1', 'Say hello', TaskState.WORKING),
          events: [
            create(TaskEventSchema, {
              seq: 1n,
              kind: 'message',
              actorKind: ActorKind.USER,
              actorUserId: 'u-2',
              actorDisplayName: 'Sam Example',
              event: { event: { case: 'message', value: { text: 'hello from Sam' } } },
              createdAt: timestampFromMs(t0),
            }),
          ],
          runs: [],
        }),
      })
    })
    renderApp(transport, '/tasks/t-1')
    const article = (await screen.findByText('hello from Sam')).closest('article')
    expect(article).toHaveTextContent('Sam Example')
    expect(article).not.toHaveTextContent('Another member')
  })
})

describe('TaskPage', () => {
  it('asks once before it cancels the task', async () => {
    const canceled: string[] = []
    const transport = createRouterTransport(({ service }) => {
      service(AuthService, { whoAmI: () => whoAmI() })
      service(AgentService, { listAgents: () => ({ agents: [agent('a-1', 'Repo helper')] }) })
      service(TaskService, {
        getTask: () => ({ task: task('t-1', 'Say hello', TaskState.WORKING), events: [], runs: [] }),
        cancelTask: (req) => {
          canceled.push(req.taskId)
          return {}
        },
      })
    })
    renderApp(transport, '/tasks/t-1')
    await userEvent.click(await screen.findByRole('button', { name: 'Cancel task Say hello' }))
    expect(canceled).toEqual([])
    // Keeping it closes the question and cancels nothing.
    await userEvent.click(screen.getByRole('button', { name: 'Keep it' }))
    expect(canceled).toEqual([])
    await userEvent.click(await screen.findByRole('button', { name: 'Cancel task Say hello' }))
    await userEvent.click(screen.getByRole('button', { name: 'Cancel task' }))
    await waitFor(() => expect(canceled).toEqual(['t-1']))
  })

  it('streams run events into the timeline and resumes after a drop without duplicates', async () => {
    const watchCalls: WatchRunRequest[] = []
    const run = (state: RunState) => create(RunSchema, { id: 'r-1', orgId, ticketId: 't-1', state })
    const events: TaskEvent[] = [
      taskEvent(1, 'task.created', { case: 'taskCreated', value: { title: 'Say hello' } }, ActorKind.SYSTEM),
      taskEvent(2, 'message', { case: 'message', value: { text: 'Please say hello' } }),
    ]
    const transport = createRouterTransport(({ service }) => {
      service(AuthService, { whoAmI: () => whoAmI() })
      service(AgentService, { listAgents: () => ({ agents: [agent('a-1', 'Repo helper')] }) })
      service(TaskService, {
        getTask: () => ({ task: task('t-1', 'Say hello', TaskState.WORKING), events, runs: [run(RunState.RUNNING)] }),
        appendMessage: (req) => {
          const ev = taskEvent(events.length + 1, 'message', { case: 'message', value: { text: req.text } })
          events.push(ev)
          return { event: ev }
        },
      })
      service(RunService, {
        async *watchRun(req) {
          watchCalls.push(req)
          if (watchCalls.length === 1) {
            yield { item: { case: 'run', value: run(RunState.RUNNING) } }
            yield { item: { case: 'event', value: chunk(1, 'Hel') } }
            yield { item: { case: 'event', value: chunk(2, 'lo ') } }
            throw new ConnectError('connection reset', Code.Unavailable)
          }
          // The server must resume after seq 2; even if it repeats seq 2,
          // the timeline must not.
          yield { item: { case: 'run', value: run(RunState.RUNNING) } }
          yield { item: { case: 'event', value: chunk(2, 'lo ') } }
          yield { item: { case: 'event', value: chunk(3, 'world') } }
          yield { item: { case: 'run', value: run(RunState.SUCCEEDED) } }
        },
      })
    })

    renderApp(transport, '/tasks/t-1')
    expect(await screen.findByRole('heading', { name: 'Say hello' })).toBeInTheDocument()
    expect(await screen.findByText('Please say hello')).toBeInTheDocument()

    await waitFor(() => expect(screen.getByText('Hello world')).toBeInTheDocument(), { timeout: 3000 })
    expect(watchCalls.map((c) => c.afterSeq)).toEqual([0n, 2n])
    const agentItems = screen.getAllByTestId('timeline-item').filter((li) => li.dataset.kind === 'agent-text')
    expect(agentItems).toHaveLength(1)
    expect(agentItems[0]).toHaveTextContent(/^Agent.*Hello world$/)

    // A finished, drained run is not watched again.
    await new Promise((r) => setTimeout(r, 50))
    expect(watchCalls).toHaveLength(2)

    await userEvent.type(screen.getByRole('textbox', { name: 'Message' }), 'Thanks!')
    await userEvent.click(screen.getByRole('button', { name: 'Send' }))
    expect(await screen.findByText('Thanks!')).toBeInTheDocument()
    expect(screen.getByRole('textbox', { name: 'Message' })).toHaveValue('')
  })

  it('pins the message box to the window bottom, names the run with the one status word and falls back to the Inbox link', async () => {
    const run = (state: RunState) => create(RunSchema, { id: 'r-1', orgId, ticketId: 't-1', state })
    const transport = createRouterTransport(({ service }) => {
      service(AuthService, { whoAmI: () => whoAmI() })
      service(AgentService, { listAgents: () => ({ agents: [agent('a-1', 'Repo helper')] }) })
      service(TaskService, { getTask: () => ({ task: task('t-1', 'Say hello', TaskState.SUBMITTED), events: [], runs: [run(RunState.STARTING)] }) })
      service(RunService, {
        async *watchRun() {
          yield { item: { case: 'run', value: run(RunState.STARTING) } }
        },
      })
    })
    renderApp(transport, '/tasks/t-1')
    expect(await screen.findByRole('heading', { name: 'Say hello' })).toBeInTheDocument()
    expect(screen.getByTestId('composer-pin').className).toContain('sticky')
    expect(screen.getByTestId('composer-pin')).toContainElement(screen.getByRole('textbox', { name: 'Message' }))
    expect(await screen.findByText(/Run r-1: Starting/)).toBeInTheDocument()
    expect(screen.getByRole('link', { name: '← Inbox' })).toHaveAttribute('href', '/inbox')
  })

  it('shows "Could not finish" in amber when a closed task ended on a failed run, and "No new work" for an empty run', async () => {
    const cost = (requests: bigint) => create(CostSchema, { requests, usd: '0.00', priced: true })
    const runs = [
      create(RunSchema, { id: 'r-1aaaaaaa-0', orgId, ticketId: 't-1', state: RunState.SUCCEEDED, cost: cost(0n) }),
      create(RunSchema, { id: 'r-2bbbbbbb-0', orgId, ticketId: 't-1', state: RunState.FAILED, cost: cost(3n) }),
    ]
    const transport = createRouterTransport(({ service }) => {
      service(AuthService, { whoAmI: () => whoAmI() })
      service(AgentService, { listAgents: () => ({ agents: [agent('a-1', 'Repo helper')] }) })
      service(TaskService, { getTask: () => ({ task: { ...task('t-1', 'Say hello', TaskState.COMPLETED), cost: cost(3n) }, events: [], runs }) })
      service(RunService, {
        async *watchRun(req) {
          const r = runs.find((x) => x.id === req.runId)
          if (r) yield { item: { case: 'run', value: { ...r, cost: undefined } } }
        },
      })
    })
    renderApp(transport, '/tasks/t-1')
    expect(await screen.findByRole('heading', { name: 'Say hello' })).toBeInTheDocument()
    const badge = screen.getByText('Could not finish')
    expect(badge.closest('[data-slot="status-badge"]')).toHaveAttribute('data-tone', 'attention')
    expect(screen.queryByText('Completed', { selector: '[data-slot="status-badge"]' })).not.toBeInTheDocument()
    const list = screen.getByRole('region', { name: 'Run costs' })
    expect(list).toHaveTextContent('Run r-1aaaaa · No new work')
    expect(list).toHaveTextContent('Run r-2bbbbb · Failed')
  })

  it('shows the task total and each run\'s cost in USD', async () => {
    const cost = (usd: string, priced = true) => create(CostSchema, { requests: 2n, inputTokens: 1500n, outputTokens: 90n, usd, priced })
    const runs = [
      create(RunSchema, { id: 'r-1aaaaaaa-0', orgId, ticketId: 't-1', state: RunState.SUCCEEDED, cost: cost('0.0021') }),
      create(RunSchema, { id: 'r-2bbbbbbb-0', orgId, ticketId: 't-1', state: RunState.FAILED, cost: cost('1234.50', false) }),
    ]
    const transport = createRouterTransport(({ service }) => {
      service(AuthService, { whoAmI: () => whoAmI() })
      service(AgentService, { listAgents: () => ({ agents: [agent('a-1', 'Repo helper')] }) })
      service(TaskService, {
        getTask: () => ({
          task: { ...task('t-1', 'Say hello', TaskState.COMPLETED), cost: cost('1234.5021', false) },
          events: [taskEvent(1, 'task.created', { case: 'taskCreated', value: { title: 'Say hello' } }, ActorKind.SYSTEM)],
          runs,
        }),
      })
      service(RunService, {
        // A watched run carries no cost; the page keeps GetTask's.
        async *watchRun(req) {
          const r = runs.find((x) => x.id === req.runId)
          if (r) yield { item: { case: 'run', value: { ...r, cost: undefined } } }
        },
      })
    })

    renderApp(transport, '/tasks/t-1')
    expect(await screen.findByRole('heading', { name: 'Say hello' })).toBeInTheDocument()
    expect(screen.getByText('Cost at least $1,234.50')).toHaveAttribute('title', '2 model requests, 1500 input and 90 output tokens; some requests had no price')
    const list = screen.getByRole('region', { name: 'Run costs' })
    expect(list).toHaveTextContent('Run r-1aaaaa · Completed · <$0.01')
    expect(list).toHaveTextContent('Run r-2bbbbb · Failed · at least $1,234.50')
  })

  describe('agent notes', () => {
    const summary = 'Fixed the typo.\n\n<b>not bold</b> **not markdown**\n- next: add a test'
    function setup(agentSummary: string, role = OrgRole.OWNER) {
      const transport = createRouterTransport(({ service }) => {
        service(AuthService, { whoAmI: () => whoAmI({ role }) })
        service(AgentService, { listAgents: () => ({ agents: [agent('a-1', 'Repo helper')] }) })
        service(TaskService, {
          getTask: () => ({
            task: create(TaskSchema, { ...task('t-1', 'Say hello', TaskState.WORKING), agentSummary, agentSummaryAt: agentSummary ? timestampFromMs(t0) : undefined }),
            events: [],
            runs: [],
          }),
        })
      })
      renderApp(transport, '/tasks/t-1')
    }

    it('is collapsed by default, opens to plain preformatted text with the time, and injects no HTML', async () => {
      setup(summary)
      const notes = await screen.findByTestId('agent-notes')
      expect((notes as HTMLDetailsElement).open).toBe(false)
      expect(screen.getByText("Agent's notes")).toBeInTheDocument()
      await userEvent.click(screen.getByText("Agent's notes"))
      expect((notes as HTMLDetailsElement).open).toBe(true)
      const text = screen.getByTestId('agent-notes-text')
      expect(text.textContent).toBe(summary)
      expect(text).toHaveClass('whitespace-pre-wrap')
      expect(text.querySelector('b')).toBeNull()
      expect(notes.querySelector('time')).toBeInTheDocument()
    })

    it('is shown to a viewer too', async () => {
      setup(summary, OrgRole.VIEWER)
      expect(await screen.findByTestId('agent-notes')).toBeInTheDocument()
    })

    it('renders nothing without a summary', async () => {
      setup('')
      await screen.findByRole('heading', { name: 'Say hello' })
      expect(screen.queryByTestId('agent-notes')).not.toBeInTheDocument()
      expect(screen.queryByText("Agent's notes")).not.toBeInTheDocument()
    })
  })

  describe('an unhealthy agent', () => {
    function setup(role: OrgRole) {
      const transport = createRouterTransport(({ service }) => {
        service(AuthService, { whoAmI: () => whoAmI({ role }) })
        service(AgentService, {
          listAgents: () => ({ agents: [{ ...agent('a-1', 'Repo helper'), unhealthyAt: timestampFromMs(t0), unhealthyReason: 'sandbox stuck three times' }] }),
        })
        service(TaskService, { getTask: () => ({ task: task('t-1', 'Say hello', TaskState.SUBMITTED), events: [], runs: [] }) })
      })
      renderApp(transport, '/tasks/t-1')
    }

    it('says why the run waits and links admins to Resume', async () => {
      setup(OrgRole.ADMIN)
      const alert = await screen.findByRole('alert')
      expect(alert).toHaveTextContent('runs on this task wait until it is resumed')
      expect(alert).toHaveTextContent('sandbox stuck three times')
      expect(screen.getByRole('link', { name: 'Open the agent to resume it' })).toHaveAttribute('href', '/agents/a-1')
    })

    it('tells a member that an admin can resume it, without a link', async () => {
      setup(OrgRole.MEMBER)
      const alert = await screen.findByRole('alert')
      expect(alert).toHaveTextContent('An org admin or owner can resume it.')
      expect(screen.queryByRole('link', { name: 'Open the agent to resume it' })).not.toBeInTheDocument()
    })
  })
})

describe('TaskPage errors', () => {
  // The page words an error with describeError: a reason that has copy shows the copy, not the server's text (#778).
  it('shows the copy of a reason when the task does not load', async () => {
    const transport = createRouterTransport(({ service }) => {
      service(AuthService, { whoAmI: () => whoAmI({ role: OrgRole.MEMBER }) })
      service(AgentService, { listAgents: () => ({ agents: [agent('a-1', 'Repo helper')] }) })
      service(TaskService, {
        getTask: () => {
          const err = new ConnectError('raw server text', Code.PermissionDenied)
          err.details.push({ desc: ErrorInfoSchema, value: create(ErrorInfoSchema, { reason: 'ADMIN_REQUIRED', domain: 'koinon.dev' }) })
          throw err
        },
      })
    })
    renderApp(transport, '/tasks/t-1')
    expect(await screen.findByRole('alert')).toHaveTextContent('Only org admins and owners can do that.')
    expect(screen.queryByText(/raw server text/)).not.toBeInTheDocument()
  })
})
