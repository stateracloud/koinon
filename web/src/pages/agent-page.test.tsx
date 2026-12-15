// SPDX-License-Identifier: Apache-2.0

import { create } from '@bufbuild/protobuf'
import { timestampFromMs } from '@bufbuild/protobuf/wkt'
import { Code, ConnectError, createRouterTransport } from '@connectrpc/connect'
import { screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { afterEach, describe, expect, it, vi } from 'vitest'
import { AgentSchema, AgentService, AgentStatus, type ActivateAgentRequest, type ResumeAgentRequest, type UpdateAgentRequest } from '@/gen/koinon/agent/v1alpha1/agent_pb'
import { ApprovalScopeSchema, ApprovalService, ScopeKind, type RevokeApprovalScopeRequest } from '@/gen/koinon/approval/v1alpha1/approval_pb'
import { AuthService, OrgRole } from '@/gen/koinon/auth/v1alpha1/auth_pb'
import { BudgetService, type SetAgentContinuationLimitsRequest, type SetAgentRunLimitsRequest } from '@/gen/koinon/budget/v1alpha1/budget_pb'
import { ConnectionService } from '@/gen/koinon/connection/v1alpha1/connection_pb'
import { CostSchema, RunSchema, RunService, RunState } from '@/gen/koinon/run/v1alpha1/run_pb'
import { ActorKind, TaskEventSchema, TaskSchema, TaskService, TaskState, type AppendMessageRequest } from '@/gen/koinon/task/v1alpha1/task_pb'
import { orgId, renderApp, whoAmI } from '@/test-utils'

function setup(opts: { role?: OrgRole; unhealthy?: boolean; draft?: boolean; resumeFails?: boolean; restarting?: number; scopes?: boolean; archived?: boolean; waitCause?: string; waitClears?: boolean; waitAppears?: boolean; unrestrictedNetwork?: boolean; tab?: string; tasks?: { id: string; title: string; agentId: string; state: TaskState; usd?: string }[]; instructions?: string; proposedFetchHosts?: string[]; approvedFetchHosts?: string[]; runs?: { id: string; taskId: string; state: RunState }[] } = {}) {
  const appends: AppendMessageRequest[] = []
  const resumes: ResumeAgentRequest[] = []
  const archives: { agentId: string }[] = []
  const revokes: RevokeApprovalScopeRequest[] = []
  let scopes = opts.scopes
    ? [
        create(ApprovalScopeSchema, {
          id: 'sc-1',
          orgId,
          agentId: 'a-1',
          connector: 'github',
          tool: 'create_pull_request',
          target: 'github:acme/widgets',
          kind: ScopeKind.AGENT,
          expiresAt: timestampFromMs(new Date(2099, 2, 4, 12).getTime()),
        }),
      ]
    : []
  const activates: ActivateAgentRequest[] = []
  const updates: UpdateAgentRequest[] = []
  const runLimitSets: SetAgentRunLimitsRequest[] = []
  const contSets: SetAgentContinuationLimitsRequest[] = []
  let contOverride: { maxContinuations?: number; taskSpendUsd: string } = { taskSpendUsd: '' }
  let runOverride = { maxModelRequests: 0n, maxSpendUsd: '', maxDurationSeconds: 0n }
  const template = { maxModelRequests: 300n, maxSpendUsd: '5.00', maxDurationSeconds: 1800n }
  let unhealthyAt = opts.unhealthy ? timestampFromMs(Date.now() - 60_000) : undefined
  let reads = 0
  let status = opts.draft ? AgentStatus.DRAFT : AgentStatus.ACTIVE
  const current = () =>
    create(AgentSchema, {
      id: 'a-1',
      orgId,
      displayName: 'Repo helper',
      instructions: opts.instructions ?? '',
      status,
      latestVersion: 2,
      activeVersion: opts.draft ? 1 : 2,
      sandboxWaitCause: opts.waitAppears && reads > 1 ? 'no_nodes' : opts.waitClears && reads > 1 ? '' : (opts.waitCause ?? ''),
      sandboxArchivedAt: opts.archived ? timestampFromMs(Date.now() - 60_000) : undefined,
      unhealthyAt,
      unhealthyReason: unhealthyAt ? 'its sandbox was recreated three times in a row' : '',
      proposedFetchHosts: opts.proposedFetchHosts ?? [],
      approvedFetchHosts: opts.approvedFetchHosts ?? [],
      unrestrictedNetwork: opts.unrestrictedNetwork ?? false,
    })
  const runLimitsView = () => ({
    agentId: 'a-1',
    templateDefault: template,
    override: runOverride,
    effective: {
      maxModelRequests: runOverride.maxModelRequests || template.maxModelRequests,
      maxSpendUsd: runOverride.maxSpendUsd || template.maxSpendUsd,
      maxDurationSeconds: runOverride.maxDurationSeconds || template.maxDurationSeconds,
    },
  })
  const contView = () => ({
    agentId: 'a-1',
    templateDefault: { maxContinuations: 3, taskSpendUsd: '20.00' },
    override: contOverride,
    effective: { maxContinuations: contOverride.maxContinuations ?? 3, taskSpendUsd: contOverride.taskSpendUsd || '20.00' },
  })
  const transport = createRouterTransport(({ service }) => {
    service(AuthService, { whoAmI: () => whoAmI({ role: opts.role }) })
    service(ConnectionService, { listConnections: () => ({ connections: [] }) })
    const taskOf = (t: NonNullable<typeof opts.tasks>[number]) => create(TaskSchema, { ...t, orgId, cost: create(CostSchema, { usd: t.usd ?? '0.50', priced: true }) })
    service(TaskService, {
      listTasks: () => ({ tasks: (opts.tasks ?? []).map(taskOf) }),
      getTask: (req) => {
        const t = (opts.tasks ?? []).find((x) => x.id === req.taskId)
        const base = Date.now() - 3_600_000
        const runs = (opts.runs ?? [])
          .filter((r) => r.taskId === req.taskId)
          .map((r, i) =>
            create(RunSchema, {
              id: r.id,
              ticketId: r.taskId,
              state: r.state,
              createdAt: timestampFromMs(base + i * 1000),
              startedAt: timestampFromMs(base + i * 1000),
              finishedAt: r.state === RunState.SUCCEEDED ? timestampFromMs(base + i * 1000 + 125_000) : undefined,
              cost: create(CostSchema, { usd: '0.50', priced: true }),
            }),
          )
        const events = [
          create(TaskEventSchema, { seq: 1n, kind: 'message', actorKind: ActorKind.USER, event: { event: { case: 'message', value: { text: `Hello from ${req.taskId}` } } }, createdAt: timestampFromMs(base + 500) }),
        ]
        return { task: t ? taskOf(t) : undefined, events, runs }
      },
      appendMessage: (req) => {
        appends.push(req)
        return {}
      },
    })
    service(RunService, {
      async *watchRun() {
        // No live events: the stored timeline is enough.
      },
    })
    service(BudgetService, {
      getAgentContinuationLimits: () => ({ limits: contView() }),
      setAgentContinuationLimits: (req) => {
        contSets.push(req)
        contOverride = { maxContinuations: req.override?.maxContinuations, taskSpendUsd: req.override?.taskSpendUsd ?? '' }
        return { limits: contView() }
      },
      getAgentRunLimits: () => ({ limits: runLimitsView() }),
      setAgentRunLimits: (req) => {
        runLimitSets.push(req)
        runOverride = { maxModelRequests: req.override?.maxModelRequests ?? 0n, maxSpendUsd: req.override?.maxSpendUsd ?? '', maxDurationSeconds: req.override?.maxDurationSeconds ?? 0n }
        return { limits: runLimitsView() }
      },
    })
    service(ApprovalService, {
      listApprovalScopes: () => ({ scopes }),
      revokeApprovalScope: (req) => {
        revokes.push(req)
        const gone = scopes.find((x) => x.id === req.scopeId)
        scopes = scopes.filter((x) => x.id !== req.scopeId)
        return { scope: gone }
      },
    })
    service(AgentService, {
      getAgent: () => {
        reads++
        return { agent: current() }
      },
      getAgentModel: () => ({ effective: 'claude-sonnet-5-5' }),
      getAgentEnvironment: () => ({ environment: {} }),
      archiveAgent: (req) => {
        archives.push({ agentId: req.agentId })
        status = AgentStatus.ARCHIVED
        return { agent: current() }
      },
      resumeAgent: (req) => {
        resumes.push(req)
        if (opts.resumeFails) throw new ConnectError('the agent is not unhealthy', Code.FailedPrecondition)
        unhealthyAt = undefined
        return { agent: current() }
      },
      updateAgent: (req) => {
        updates.push(req)
        return { agent: current() }
      },
      activateAgent: (req) => {
        activates.push(req)
        status = AgentStatus.ACTIVE
        return { agent: current(), ticketsRestarting: opts.restarting ?? 0 }
      },
    })
  })
  renderApp(transport, `/agents/a-1?tab=${opts.tab ?? 'settings'}`)
  return { appends, archives, resumes, activates, updates, revokes, runLimitSets, contSets }
}

describe('AgentPage sandbox wait', () => {
  afterEach(() => vi.useRealTimers())

  it('shows "Waiting for a free worker" as the one status word', async () => {
    setup({ waitCause: 'no_nodes' })
    expect(await screen.findByText('Waiting for a free worker')).toBeInTheDocument()
    expect(screen.getAllByTestId('status-badge')).toHaveLength(1)
  })

  it('reads the agent again every 5 seconds while it waits, and drops the badge when it is placed', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true })
    setup({ waitCause: 'no_nodes', waitClears: true })
    expect(await screen.findByText('Waiting for a free worker')).toBeInTheDocument()
    await vi.advanceTimersByTimeAsync(5000)
    await waitFor(() => expect(screen.queryByText('Waiting for a free worker')).not.toBeInTheDocument())
    expect(screen.getByText('Idle')).toBeInTheDocument()
  })

  it('reads an active agent every 30 seconds, so a wait that begins later shows', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true })
    setup({ waitAppears: true })
    await screen.findByText('Repo helper')
    expect(screen.queryByText('Waiting for a free worker')).not.toBeInTheDocument()
    await vi.advanceTimersByTimeAsync(30_000)
    expect(await screen.findByText('Waiting for a free worker')).toBeInTheDocument()
  })

  it('does not read a draft agent again on a timer', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true })
    setup({ draft: true, waitAppears: true })
    await screen.findByText('Repo helper')
    await vi.advanceTimersByTimeAsync(60_000)
    expect(screen.queryByText('Waiting for a free worker')).not.toBeInTheDocument()
  })

  it('shows nothing when the agent does not wait, or the cause is not known', async () => {
    setup({ waitCause: 'a_cause_of_a_newer_server' })
    await screen.findByText('Repo helper')
    expect(screen.queryByText(/Waiting for a free worker/)).not.toBeInTheDocument()
  })
})

// The page shows the server's flag unrestrictedNetwork as it comes. Which agents the server marks (the unrestricted
// level that the platform enabled, or an active * in effect) is specified in internal/agentenv/spec_test.go ("an agent
// outside the egress controls") and internal/api/agent_environment_test.go ("an agent marked as outside the egress
// controls").
describe('AgentPage unrestricted network', () => {
  it('shows the Unrestricted network badge with its warning when the server flags the agent as unrestrictedNetwork', async () => {
    setup({ unrestrictedNetwork: true })
    const badge = await screen.findByText('Unrestricted network')
    expect(badge.closest('[data-tone]')).toHaveAttribute('data-tone', 'attention')
    await userEvent.hover(badge)
    expect(await screen.findByRole('tooltip')).toHaveTextContent("Koinon's egress controls do not protect this agent")
  })

  it('shows no badge when the server does not flag the agent', async () => {
    setup({ unrestrictedNetwork: false })
    expect(await screen.findByRole('heading', { name: 'Repo helper' })).toBeInTheDocument()
    expect(screen.queryByText('Unrestricted network')).not.toBeInTheDocument()
  })
})

describe('AgentPage unhealthy', () => {
  it('shows the reason and lets an admin resume the agent, then refreshes', async () => {
    const { resumes } = setup({ unhealthy: true, role: OrgRole.ADMIN })
    const health = await screen.findByRole('region', { name: 'Agent health' })
    expect(within(health).getByRole('alert')).toHaveTextContent('This agent is unhealthy')
    expect(within(health).getByRole('alert')).toHaveTextContent('Reason: its sandbox was recreated three times in a row')
    await userEvent.click(within(health).getByRole('button', { name: 'Resume agent' }))
    await waitFor(() => expect(resumes).toEqual([expect.objectContaining({ orgId, agentId: 'a-1' })]))
    await waitFor(() => expect(screen.queryByRole('region', { name: 'Agent health' })).not.toBeInTheDocument())
  })

  it('shows no Resume button to a member', async () => {
    const { resumes } = setup({ unhealthy: true, role: OrgRole.MEMBER })
    const health = await screen.findByRole('region', { name: 'Agent health' })
    expect(within(health).getByRole('alert')).toHaveTextContent('Reason:')
    expect(screen.queryByRole('button', { name: 'Resume agent' })).not.toBeInTheDocument()
    expect(resumes).toHaveLength(0)
  })

  it('shows the error when resuming fails', async () => {
    setup({ unhealthy: true, resumeFails: true })
    await userEvent.click(await screen.findByRole('button', { name: 'Resume agent' }))
    expect(await screen.findByText('Could not resume the agent: the agent is not unhealthy')).toBeInTheDocument()
  })

  it('shows no health notice for a healthy agent', async () => {
    setup()
    await screen.findByRole('heading', { name: 'Repo helper' })
    expect(screen.queryByRole('region', { name: 'Agent health' })).not.toBeInTheDocument()
  })
})

describe('AgentPage archive', () => {
  it('says an archived sandbox restores on the next run', async () => {
    setup({ archived: true })
    await screen.findByRole('heading', { name: 'Repo helper' })
    expect(screen.getByText(/archived .*restores on next run/)).toBeInTheDocument()
  })

  it('says nothing about an archive otherwise', async () => {
    setup()
    await screen.findByRole('heading', { name: 'Repo helper' })
    expect(screen.queryByText(/restores on next run/)).not.toBeInTheDocument()
  })
})

describe('AgentPage activation', () => {
  const label = 'Apply to open tasks now (starts fresh sessions with a handoff)'

  it('has the checkbox off by default, with its help text, and sends false', async () => {
    const { activates } = setup({ draft: true })
    const box = await screen.findByLabelText(label)
    expect(box).not.toBeChecked()
    expect(box).toHaveAccessibleDescription(/The next run on each open task starts a new session with the agent's last notes and replies/)
    await userEvent.click(screen.getByRole('button', { name: 'Activate' }))
    await waitFor(() => expect(activates).toHaveLength(1))
    expect(activates[0]).toMatchObject({ agentId: 'a-1', version: 2, applyToOpenTickets: false })
  })

  it('sends applyToOpenTickets when ticked and says how many tasks restart', async () => {
    const { activates } = setup({ draft: true, restarting: 3 })
    await userEvent.click(await screen.findByLabelText(label))
    await userEvent.click(screen.getByRole('button', { name: 'Activate' }))
    await waitFor(() => expect(activates).toHaveLength(1))
    expect(activates[0].applyToOpenTickets).toBe(true)
    expect(await screen.findByRole('status')).toHaveTextContent('3 open tasks will start a fresh session at their next run.')
  })

  it('says nothing about tasks when none restart', async () => {
    setup({ draft: true, restarting: 0 })
    await userEvent.click(await screen.findByRole('button', { name: 'Activate' }))
    expect(await screen.findByRole('status')).toHaveTextContent('Activated.')
    expect(screen.queryByText(/will start a fresh session/)).not.toBeInTheDocument()
  })

  it('uses the singular for one task', async () => {
    setup({ draft: true, restarting: 1 })
    await userEvent.click(await screen.findByLabelText(label))
    await userEvent.click(screen.getByRole('button', { name: 'Activate' }))
    expect(await screen.findByRole('status')).toHaveTextContent('1 open task will start a fresh session at their next run.')
  })
})

describe('AgentPage declared fetch hosts (#1894)', () => {
  const term = 'Fetch hosts without the both-legs approval'

  it('shows the hosts a draft proposes in the summary that an admin reviews before activation', async () => {
    setup({ draft: true, proposedFetchHosts: ['*.api.partner.example', 'docs.partner.example'], approvedFetchHosts: [] })
    const summary = await screen.findByRole('region', { name: 'Agent summary' })
    expect(within(summary).getByText(term)).toBeInTheDocument()
    expect(within(summary).getByText('*.api.partner.example, docs.partner.example')).toBeInTheDocument()
    expect(within(summary).getByText(/The text match and the byte count still apply/)).toBeInTheDocument()
  })

  it('shows the hosts in effect for an active agent', async () => {
    setup({ proposedFetchHosts: ['docs.partner.example'], approvedFetchHosts: ['docs.partner.example'] })
    const summary = await screen.findByRole('region', { name: 'Agent summary' })
    expect(within(summary).getByText('docs.partner.example')).toBeInTheDocument()
  })

  it('says none when the agent declares no fetch host', async () => {
    setup({})
    const summary = await screen.findByRole('region', { name: 'Agent summary' })
    const dt = within(summary).getByText(term)
    expect(dt.nextElementSibling).toHaveTextContent('None')
  })

  it('lets a person propose hosts in the draft editor, one per line, as a new version', async () => {
    const { updates } = setup({ draft: true, tab: 'instructions', instructions: 'Read the docs.', proposedFetchHosts: ['docs.partner.example'] })
    await userEvent.click(await screen.findByRole('button', { name: 'Edit draft' }))
    const box = screen.getByLabelText('Fetch hosts (one per line)')
    expect(box).toHaveValue('docs.partner.example')
    expect(box).toHaveAccessibleDescription(/An admin or owner makes them take effect by activating the version/)
    await userEvent.clear(box)
    await userEvent.type(box, 'docs.partner.example{enter}*.api.partner.example{enter}')
    await userEvent.click(screen.getByRole('button', { name: 'Save draft' }))
    await waitFor(() => expect(updates).toHaveLength(1))
    expect(updates[0].updateMask?.paths).toEqual(['fetch_hosts'])
    expect(updates[0].definition?.fetchHosts).toEqual(['docs.partner.example', '*.api.partner.example'])
  })
})

describe('AgentPage scoped approvals', () => {
  it('lists the agent\'s active scopes and lets an admin revoke one', async () => {
    const { revokes } = setup({ scopes: true, tab: 'access' })
    const section = await screen.findByRole('region', { name: 'Scoped approvals' })
    const row = await within(section).findByTestId('approval-scope')
    expect(row).toHaveTextContent('create_pull_request on acme/widgets')
    expect(row).toHaveTextContent('For this agent, until')
    await userEvent.click(within(row).getByRole('button', { name: 'Revoke create_pull_request on acme/widgets' }))
    await waitFor(() => expect(revokes).toHaveLength(1))
    expect(revokes[0]).toMatchObject({ scopeId: 'sc-1' })
    expect(await within(section).findByText(/Every call that needs approval asks first/)).toBeInTheDocument()
  })

  it('shows scopes to a member without a revoke button', async () => {
    setup({ scopes: true, role: OrgRole.MEMBER, tab: 'access' })
    const section = await screen.findByRole('region', { name: 'Scoped approvals' })
    await within(section).findByTestId('approval-scope')
    expect(within(section).queryByRole('button', { name: /Revoke/ })).not.toBeInTheDocument()
  })
})

describe('AgentPage run limits (ADR 0081)', () => {
  it('shows an admin the limits of a run and lets them override the template, leaving a field empty to follow it', async () => {
    const { runLimitSets } = setup({ role: OrgRole.ADMIN })
    const region = await screen.findByRole('region', { name: 'Run limits' })
    expect(await within(region).findByText(/30m, 300 model requests, \$5\.00 per run/)).toBeInTheDocument()
    expect(region).toHaveTextContent('These are the template’s values')

    await userEvent.click(within(region).getByRole('button', { name: 'Change run limits' }))
    const form = within(region).getByRole('form', { name: 'Change run limits' })
    await userEvent.type(within(form).getByLabelText('Model requests'), '40')
    await userEvent.type(within(form).getByLabelText('Spend (USD)'), '0.25')
    await userEvent.click(within(form).getByRole('button', { name: 'Save run limits' }))

    await waitFor(() => expect(runLimitSets).toHaveLength(1))
    expect(runLimitSets[0]).toMatchObject({ orgId, agentId: 'a-1', override: { maxModelRequests: 40n, maxSpendUsd: '0.25', maxDurationSeconds: 0n } })
    expect(await within(region).findByText(/30m, 40 model requests, \$0\.25 per run/)).toBeInTheDocument()
    expect(region).toHaveTextContent("Changed from the template's 30m, 300 model requests, $5.00")
  })

  it('refuses a bad value before calling the server', async () => {
    const { runLimitSets } = setup({ role: OrgRole.ADMIN })
    const region = await screen.findByRole('region', { name: 'Run limits' })
    await userEvent.click(await within(region).findByRole('button', { name: 'Change run limits' }))
    await userEvent.type(within(region).getByLabelText('Model requests'), '0')
    await userEvent.click(within(region).getByRole('button', { name: 'Save run limits' }))
    expect(await within(region).findByText(/Model requests must be a whole number from 1 to 100,000/)).toBeInTheDocument()
    expect(runLimitSets).toHaveLength(0)
  })

  it('shows a member no editor', async () => {
    setup({ role: OrgRole.MEMBER })
    await screen.findByRole('heading', { name: 'Repo helper' })
    expect(screen.queryByRole('region', { name: 'Run limits' })).not.toBeInTheDocument()
  })
})

describe('AgentPage continuation limits', () => {
  it('lets an admin override the count and the cap, and switch continuation off', async () => {
    const { contSets } = setup({ role: OrgRole.ADMIN })
    const region = await screen.findByRole('region', { name: 'Continuation limits' })
    expect(await within(region).findByText(/Up to 3 continuation runs/)).toBeInTheDocument()
    await userEvent.click(within(region).getByRole('button', { name: 'Change continuation limits' }))
    await userEvent.type(within(region).getByLabelText('Continuation runs'), '11')
    await userEvent.click(within(region).getByRole('button', { name: 'Save continuation limits' }))
    expect(await within(region).findByText(/from 0 to 10/)).toBeInTheDocument()
    expect(contSets).toHaveLength(0)
    await userEvent.clear(within(region).getByLabelText('Continuation runs'))
    await userEvent.type(within(region).getByLabelText('Continuation runs'), '0')
    await userEvent.type(within(region).getByLabelText('Task spend cap (USD)'), '5')
    await userEvent.click(within(region).getByRole('button', { name: 'Save continuation limits' }))
    await waitFor(() => expect(contSets).toEqual([expect.objectContaining({ orgId, agentId: 'a-1', override: expect.objectContaining({ maxContinuations: 0, taskSpendUsd: '5' }) })]))
    expect(await within(region).findByText(/No continuation, \$5\.00 per task/)).toBeInTheDocument()
  })

  it('is not offered to a member', async () => {
    setup({ role: OrgRole.MEMBER })
    await screen.findByRole('heading', { name: 'Repo helper' })
    expect(screen.queryByRole('region', { name: 'Continuation limits' })).not.toBeInTheDocument()
  })
})

describe('AgentPage tabs', () => {
  it('shows the network, environment variable and setup script settings on the Settings tab (#616)', async () => {
    setup({ tab: 'settings' })
    const env = await screen.findByRole('region', { name: 'Network access' })
    for (const name of ['Environment variables', 'Setup script']) expect(within(env).getByRole('heading', { name })).toBeInTheDocument()
  })

  it('shows the resolved model and the one status word in the header', async () => {
    setup({ tab: 'activity', tasks: [{ id: 't-1', title: 'Fix it', agentId: 'a-1', state: TaskState.WORKING }] })
    expect(await screen.findByRole('heading', { name: 'Repo helper' })).toBeInTheDocument()
    expect(await screen.findByText('claude-sonnet-5-5')).toBeInTheDocument()
    expect(screen.queryByText('default')).not.toBeInTheDocument()
    expect(screen.getAllByTestId('status-badge')[0]).toHaveTextContent('Working')
  })

  it('lists the runs of this agent only, with state, length and cost', async () => {
    setup({
      tab: 'activity',
      tasks: [
        { id: 't-1', title: 'Fix the login bug', agentId: 'a-1', state: TaskState.COMPLETED, usd: '0.004' },
        { id: 't-2', title: 'Other agent task', agentId: 'a-2', state: TaskState.WORKING },
      ],
      runs: [
        { id: 'r-1', taskId: 't-1', state: RunState.SUCCEEDED },
        { id: 'r-2', taskId: 't-2', state: RunState.RUNNING },
      ],
    })
    const list = await screen.findByRole('list', { name: 'Runs of Repo helper' })
    const items = within(list).getAllByRole('listitem')
    expect(items).toHaveLength(1)
    expect(items[0]).toHaveTextContent('Fix the login bug')
    expect(within(items[0]).getByTestId('run-status')).toHaveTextContent('Completed')
    expect(items[0]).toHaveTextContent('2m 5s')
    expect(items[0]).toHaveTextContent('$0.50')
    expect(within(list).queryByText('Other agent task')).not.toBeInTheDocument()
  })

  it('shows the timeline of the selected run and sends a message from the pinned box', async () => {
    const { appends } = setup({
      tab: 'activity',
      tasks: [
        { id: 't-1', title: 'Fix the login bug', agentId: 'a-1', state: TaskState.WORKING },
        { id: 't-3', title: 'Write the notes', agentId: 'a-1', state: TaskState.WORKING },
      ],
      runs: [
        { id: 'r-1', taskId: 't-1', state: RunState.RUNNING },
        { id: 'r-3', taskId: 't-3', state: RunState.RUNNING },
      ],
    })
    const list = await screen.findByRole('list', { name: 'Runs of Repo helper' })
    await userEvent.click(within(list).getByRole('button', { name: /Fix the login bug/ }))
    expect(within(list).getByRole('button', { name: /Fix the login bug/ })).toHaveAttribute('aria-pressed', 'true')
    expect(await screen.findByText('Hello from t-1')).toBeInTheDocument()
    expect(screen.queryByText('Hello from t-3')).not.toBeInTheDocument()
    expect(screen.getByTestId('composer-pin')).toBeInTheDocument()
    await userEvent.type(screen.getByLabelText('Message'), 'Please hurry')
    await userEvent.click(screen.getByRole('button', { name: 'Send' }))
    await waitFor(() => expect(appends).toEqual([expect.objectContaining({ taskId: 't-1', text: 'Please hurry' })]))
  })

  it('shows the instructions as rendered Markdown on the Instructions tab, also for an active agent', async () => {
    setup({ tab: 'instructions', instructions: 'Be **careful**.\n\n- check twice' })
    expect(await screen.findByText('careful')).toBeInTheDocument()
    expect(screen.getByText('careful').tagName).toBe('STRONG')
    expect(screen.getByRole('listitem')).toHaveTextContent('check twice')
  })

  it('archives the agent from the danger zone after one confirmation, and not for a member', async () => {
    const { archives } = setup({ tab: 'settings' })
    const zone = await screen.findByRole('region', { name: 'Danger zone' })
    await userEvent.click(within(zone).getByRole('button', { name: /Archive agent/ }))
    await userEvent.click(within(zone).getByRole('button', { name: 'Archive agent' }))
    await waitFor(() => expect(archives).toEqual([{ agentId: 'a-1' }]))
  })

  it('shows a member no danger zone', async () => {
    setup({ tab: 'settings', role: OrgRole.MEMBER })
    await screen.findByRole('region', { name: 'Agent summary' })
    expect(screen.queryByRole('region', { name: 'Danger zone' })).not.toBeInTheDocument()
  })
})
