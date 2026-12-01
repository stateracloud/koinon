// SPDX-License-Identifier: Apache-2.0

import AxeBuilder from '@axe-core/playwright'
import { expect, test, type Page } from '@playwright/test'
import { agentSummaries, mockApi, type Handlers, type Stream } from './mock-api.ts'

// The rc.35 UI pass (issue #1594): the Agents page (table, one status word, archive), the agent history (a run list, the
// timeline of the selected run, the message box) and the pinned message box on a long task. Each is checked on a narrow
// and a wide window for reflow and for axe.

type Json = Record<string, unknown>

const org = 'org-1'
const now = Date.now()
const iso = (offsetMs: number) => new Date(now + offsetMs).toISOString()

async function expectAccessible(page: Page) {
  const results = await new AxeBuilder({ page }).withTags(['wcag2a', 'wcag2aa', 'wcag21a', 'wcag21aa', 'wcag22aa']).analyze()
  expect(results.violations.map((v) => `${v.id}: ${v.nodes.map((n) => n.target.join(' ')).join(' | ')}`)).toEqual([])
}

async function expectNoHorizontalScroll(page: Page) {
  const overflow = await page.evaluate<number>('document.documentElement.scrollWidth - document.documentElement.clientWidth')
  expect(overflow).toBeLessThanOrEqual(0)
}

const agents: Json[] = [
  { id: 'a-1', orgId: org, displayName: 'Repo helper', harness: 'opencode', status: 'AGENT_STATUS_ACTIVE', latestVersion: 1, activeVersion: 1, model: 'claude-sonnet-5-5' },
  { id: 'a-2', orgId: org, displayName: 'Docs writer', harness: 'opencode', status: 'AGENT_STATUS_ACTIVE', latestVersion: 1, activeVersion: 1, model: 'claude-sonnet-5-5' },
]

const message = (seq: number, text: string, actor = 'ACTOR_KIND_USER') => ({ seq: String(seq), kind: 'message', actorKind: actor, event: { message: { text } }, createdAt: iso(-3_000_000 + seq * 1000) })

function api() {
  const archived: Json[] = []
  const appended: Json[] = []
  const longEvents = Array.from({ length: 60 }, (_, i) => message(i + 1, `Message number ${i + 1} on a long task`, i % 2 ? 'ACTOR_KIND_AGENT' : 'ACTOR_KIND_USER'))
  const tasks = [
    { id: 't-1', orgId: org, title: 'Fix the login bug', state: 'TASK_STATE_WORKING', agentId: 'a-1', updatedAt: iso(-60_000), cost: { usd: '0.5', priced: true } },
    { id: 't-2', orgId: org, title: 'Write the release notes', state: 'TASK_STATE_COMPLETED', agentId: 'a-1', updatedAt: iso(-120_000), cost: { usd: '0.004', priced: true } },
    { id: 't-long', orgId: org, title: 'A long task', state: 'TASK_STATE_WORKING', agentId: 'a-1', updatedAt: iso(-180_000) },
  ]
  const runs: Record<string, Json[]> = {
    't-1': [{ id: 'r-1', orgId: org, ticketId: 't-1', agentId: 'a-1', state: 'RUN_STATE_RUNNING', createdAt: iso(-600_000), startedAt: iso(-600_000), cost: { usd: '0.5', priced: true } }],
    't-2': [{ id: 'r-2', orgId: org, ticketId: 't-2', agentId: 'a-1', state: 'RUN_STATE_SUCCEEDED', createdAt: iso(-1_200_000), startedAt: iso(-1_200_000), finishedAt: iso(-1_080_000), cost: { usd: '0.004', priced: true } }],
    't-long': [],
  }
  const handlers: Handlers = {
    unary: {
      'koinon.auth.v1alpha1.AuthService/WhoAmI': () => ({
        user: { id: 'u-1', email: 'admin@example.test', displayName: 'Admin' },
        memberships: [{ orgId: org, orgSlug: 'default', orgDisplayName: 'Default', role: 'ORG_ROLE_OWNER' }],
      }),
      'koinon.agent.v1alpha1.AgentService/ListAgents': () => ({ agents }),
      'koinon.agent.v1alpha1.AgentService/ListAgentSummaries': agentSummaries(agents, { 'a-1': { runningRuns: 1, lastRunState: 'RUN_STATE_STARTING', team: 'Platform' } }),
      'koinon.agent.v1alpha1.AgentService/GetAgent': (req) => ({ agent: agents.find((a) => a.id === req.agentId) }),
      'koinon.agent.v1alpha1.AgentService/GetAgentModel': () => ({ effective: 'claude-sonnet-5-5' }),
      'koinon.agent.v1alpha1.AgentService/ArchiveAgent': (req) => {
        archived.push(req)
        return { agent: agents.find((a) => a.id === req.agentId) }
      },
      'koinon.connection.v1alpha1.ConnectionService/ListConnections': () => ({ connections: [] }),
      'koinon.budget.v1alpha1.BudgetService/ListNotifications': () => ({ notifications: [] }),
      'koinon.task.v1alpha1.TaskService/ListTasks': () => ({ tasks }),
      'koinon.task.v1alpha1.TaskService/GetTask': (req) => ({
        task: tasks.find((t) => t.id === req.taskId),
        events: req.taskId === 't-long' ? longEvents : [message(1, `Hello from ${String(req.taskId)}`)],
        runs: runs[String(req.taskId)] ?? [],
      }),
      'koinon.task.v1alpha1.TaskService/AppendMessage': (req) => {
        appended.push(req)
        return { event: message(99, String(req.text)) }
      },
      'koinon.approval.v1alpha1.ApprovalService/ListApprovals': () => ({ approvals: [] }),
    },
    stream: { 'koinon.run.v1alpha1.RunService/WatchRun': (): Stream => ({ messages: [] }) },
  }
  return { handlers, archived, appended }
}

const viewports = [
  { name: '320px', width: 320, height: 640 },
  { name: '390px', width: 390, height: 780 },
  { name: 'desktop', width: 1280, height: 800 },
]

for (const vp of viewports) {
  test.describe(`at ${vp.name}`, () => {
    test.beforeEach(async ({ page }) => {
      await page.setViewportSize({ width: vp.width, height: vp.height })
    })

    test('the Agents page lists the agents with one status word and archives one', async ({ page }) => {
      const { handlers, archived } = api()
      await mockApi(page, handlers)
      await page.goto('/agents')
      const table = page.getByRole('table', { name: 'Agents' })
      const row = table.getByRole('row', { name: /Repo helper/ })
      await expect(row.getByTestId('status-badge')).toHaveText('Starting')
      await expect(table.getByRole('row', { name: /Docs writer/ }).getByTestId('status-badge')).toHaveText('Idle')
      await expectNoHorizontalScroll(page)
      await expectAccessible(page)

      await row.getByRole('button', { name: /Archive/ }).click()
      await page.getByRole('button', { name: 'Archive agent' }).click()
      await expect.poll(() => archived).toEqual([expect.objectContaining({ agentId: 'a-1' })])
    })

    test('the agent history lists the runs, shows the selected run and sends a message', async ({ page }) => {
      const { handlers, appended } = api()
      await mockApi(page, handlers)
      await page.goto('/agents/a-1?tab=activity')
      const list = page.getByRole('list', { name: 'Runs of Repo helper' })
      await expect(list.getByRole('listitem')).toHaveCount(2)
      await expect(list.getByRole('button', { name: /Write the release notes/ })).toContainText('Completed')
      await expect(list.getByRole('button', { name: /Write the release notes/ })).toContainText('2m 0s')
      await list.getByRole('button', { name: /Fix the login bug/ }).click()
      await expect(page.getByText('Hello from t-1')).toBeVisible()
      await expect(page.getByTestId('composer-pin')).toBeInViewport()
      await expectNoHorizontalScroll(page)
      await expectAccessible(page)

      await page.getByRole('textbox', { name: 'Message' }).fill('Please hurry')
      await page.getByRole('button', { name: 'Send' }).click()
      await expect.poll(() => appended).toEqual([expect.objectContaining({ taskId: 't-1', text: 'Please hurry' })])
    })

    test('the message box stays in the window on a long task', async ({ page }) => {
      const { handlers } = api()
      await mockApi(page, handlers)
      await page.goto('/tasks/t-long')
      await expect(page.getByText('Message number 60 on a long task')).toBeAttached()
      // At the top of a page of 60 messages the box is in the window already; scrolled to the end it still is.
      await expect(page.getByTestId('composer-pin')).toBeInViewport()
      await page.mouse.wheel(0, 100_000)
      await expect(page.getByText('Message number 60 on a long task')).toBeInViewport()
      await expect(page.getByTestId('composer-pin')).toBeInViewport()
      await page.getByRole('textbox', { name: 'Message' }).scrollIntoViewIfNeeded()
      await expect(page.getByRole('textbox', { name: 'Message' })).toBeInViewport()
      await expectNoHorizontalScroll(page)
      await expectAccessible(page)
    })
  })
}
