// SPDX-License-Identifier: Apache-2.0

import AxeBuilder from '@axe-core/playwright'
import { expect, test, type Page } from '@playwright/test'
import { mockApi, type Handlers, type Json } from './mock-api.ts'

const org = 'org-1'
const agentId = 'a-1'

async function expectAccessible(page: Page) {
  const results = await new AxeBuilder({ page }).withTags(['wcag2a', 'wcag2aa', 'wcag21a', 'wcag21aa', 'wcag22aa']).analyze()
  expect(results.violations.map((v) => `${v.id}: ${v.nodes.map((n) => n.target.join(' ')).join(' | ')}`)).toEqual([])
}

function api() {
  let strict = false
  const seen: Json[] = []
  const knownHosts = [
    { host: 'pypi.org', kind: 'registry', source: 'pip 24.0, src/pip/_internal/models/index.py: PyPI.url' },
    { host: 'registry.npmjs.org', kind: 'registry', source: 'npm 10.9.9, @npmcli/config definitions.js: registry default' },
    { host: 'github.com', kind: 'code_host', source: 'Go 1.27.5, src/cmd/go/internal/vcs/vcs.go: vcsPaths' },
  ]
  const egressClass = (): Json => ({
    class: 'listed',
    strict,
    knownHosts,
    reasons: [
      ...(strict ? [{ code: 'admin_stricter' }] : []),
      { code: 'source', sourceKind: 'code_host', sourceName: 'github' },
      { code: 'source', sourceKind: 'mcp_server', sourceName: 'crm' },
      { code: 'source', sourceKind: 'unidentified_sender', sourceName: 'direct_message' },
      { code: 'home_held' },
    ],
  })
  const handlers: Handlers = {
    unary: {
      'koinon.auth.v1alpha1.AuthService/WhoAmI': () => ({
        user: { id: 'u-1', email: 'admin@example.test', displayName: 'Admin' },
        memberships: [{ orgId: org, orgSlug: 'default', orgDisplayName: 'Default', role: 'ORG_ROLE_OWNER' }],
      }),
      'koinon.connection.v1alpha1.ConnectionService/ListConnections': () => ({ connections: [] }),
      'koinon.budget.v1alpha1.BudgetService/ListNotifications': () => ({ notifications: [] }),
      'koinon.mcpserver.v1alpha1.McpServerService/GetAgentServers': () => ({ servers: [] }),
      'koinon.mcpserver.v1alpha1.McpServerService/ListServers': () => ({ servers: [] }),
      'koinon.approval.v1alpha1.ApprovalService/ListApprovalScopes': () => ({ scopes: [] }),
      'koinon.agent.v1alpha1.AgentService/GetAgent': () => ({
        agent: { id: agentId, orgId: org, displayName: 'Repo helper', status: 'AGENT_STATUS_ACTIVE', harness: 'opencode', latestVersion: 1, activeVersion: 1, createdAt: new Date().toISOString() },
      }),
      'koinon.task.v1alpha1.TaskService/ListTasks': () => ({ tasks: [] }),
      'koinon.agent.v1alpha1.AgentService/GetAgentModel': () => ({ source: 'MODEL_SOURCE_NONE' }),
      'koinon.agent.v1alpha1.AgentService/GetAgentEnvironment': () => ({ environment: { level: 'default', ceiling: { presets: {} } } }),
      'koinon.agent.v1alpha1.AgentService/GetAgentEgressClass': () => ({ egressClass: egressClass() }),
      'koinon.agent.v1alpha1.AgentService/SetAgentEgressClassStrict': (req) => {
        seen.push(req)
        strict = req.strict === true
        return { egressClass: egressClass() }
      },
    },
    stream: {},
  }
  return { handlers, seen }
}

test('agent page: the class, its reasons and the known hosts, and an admin makes the agent stricter', async ({ page }) => {
  await page.setViewportSize({ width: 1280, height: 800 })
  const { handlers, seen } = api()
  await mockApi(page, handlers)
  await page.goto(`/agents/${agentId}?tab=settings`)

  const section = page.getByRole('region', { name: 'Private data class' })
  await expect(section.getByTestId('egress-class')).toHaveText('Listed')
  await expect(section.getByRole('list', { name: 'Reasons' })).toContainText('It accepts work from a sender that Koinon cannot identify.')
  await section.getByText(/^Known hosts/).click()
  await expect(section).toContainText('registry.npmjs.org')
  await expectAccessible(page)

  await section.getByRole('switch', { name: 'Always listed' }).click()
  await expect(section).toContainText('An org admin made this agent stricter.')
  await expect(section.getByRole('switch', { name: 'Always listed' })).toBeEnabled()
  expect(seen).toEqual([expect.objectContaining({ agentId, strict: true })])
  await expectAccessible(page)
  if (process.env.KOINON_SHOT_DIR) await section.screenshot({ path: `${process.env.KOINON_SHOT_DIR}/agent-egress-class.png` })
})
