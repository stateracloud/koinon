// SPDX-License-Identifier: Apache-2.0

import AxeBuilder from '@axe-core/playwright'
import { expect, test, type Page } from '@playwright/test'
import { agentSummaries, mockApi, type Handlers } from './mock-api.ts'

// The package registries page of an org (ADR 0139 decision 9, #2005): the list and the open form pass axe in the
// dark and the light theme, and the page never shows a login.

type Json = Record<string, unknown>

const agents: Json[] = [
  { id: 'a-1', orgId: 'org-1', displayName: 'Repo helper', harness: 'opencode', status: 'AGENT_STATUS_ACTIVE' },
  { id: 'a-2', orgId: 'org-1', displayName: 'Release builder', harness: 'opencode', status: 'AGENT_STATUS_ACTIVE' },
]
const registries: Json[] = [
  {
    id: 'rc-1',
    name: 'Artifactory',
    host: 'artifactory.example.com',
    port: 443,
    pathPrefixes: ['/artifactory/api/npm/npm-remote/', '/artifactory/api/pypi/pypi-remote/'],
    formats: ['REGISTRY_FORMAT_NPM', 'REGISTRY_FORMAT_PYPI'],
    downloadHosts: ['artifactory-cdn.example.com'],
    placeholders: ['NPM_TOKEN'],
    loginScheme: 'LOGIN_SCHEME_BASIC',
    loginUser: 'ci-reader',
    agentIds: ['a-1'],
  },
  {
    id: 'rc-2',
    name: 'Go modules',
    host: 'goproxy.example.com',
    port: 443,
    formats: ['REGISTRY_FORMAT_GO'],
    goHosts: ['git.example.com/platform'],
    loginScheme: 'LOGIN_SCHEME_BEARER',
    agentIds: [],
  },
]

function registryHandlers(): Handlers {
  return {
    unary: {
      'koinon.auth.v1alpha1.AuthService/WhoAmI': () => ({
        user: { id: 'u-1', email: 'admin@example.test', displayName: 'Admin', personalOrgId: 'org-p' },
        memberships: [{ orgId: 'org-1', orgSlug: 'acme', orgDisplayName: 'Acme', role: 'ORG_ROLE_OWNER' }],
      }),
      'koinon.agent.v1alpha1.AgentService/ListAgents': () => ({ agents }),
      'koinon.agent.v1alpha1.AgentService/ListAgentSummaries': agentSummaries(agents),
      'koinon.task.v1alpha1.TaskService/ListTasks': () => ({ tasks: [] }),
      'koinon.approval.v1alpha1.ApprovalService/ListApprovals': () => ({ approvals: [] }),
      'koinon.question.v1alpha1.QuestionService/ListQuestions': () => ({ questions: [] }),
      'koinon.budget.v1alpha1.BudgetService/ListNotifications': () => ({ notifications: [] }),
      'koinon.registry.v1alpha1.RegistryConnectionService/ListRegistryConnections': () => ({ connections: registries }),
    },
    stream: {},
  }
}

async function expectAccessible(page: Page) {
  const results = await new AxeBuilder({ page }).withTags(['wcag2a', 'wcag2aa', 'wcag21a', 'wcag21aa', 'wcag22aa']).analyze()
  expect(results.violations.map((v) => `${v.id}: ${v.nodes.map((n) => n.target.join(' ')).join(' | ')}`)).toEqual([])
}

for (const scheme of ['dark', 'light'] as const) {
  test(`the package registries page and its form pass axe in the ${scheme} theme`, async ({ page }) => {
    await page.emulateMedia({ colorScheme: scheme, reducedMotion: 'reduce' })
    await mockApi(page, registryHandlers())
    await page.goto('/settings/registries')
    await expect(page.getByRole('heading', { level: 1, name: 'Package registries' })).toBeVisible()
    await expect(page.getByText('artifactory.example.com')).toBeVisible()
    await expect(page.getByText('User ci-reader, password or token set')).toBeVisible()
    await expectAccessible(page)

    await page.getByRole('button', { name: 'Add a registry' }).click()
    const form = page.getByRole('form', { name: 'Add a registry' })
    await expect(form.getByText(/Use a read-only login/)).toBeVisible()
    await form.getByLabel('Port').fill('8443')
    await expect(form.getByText('Only a platform admin can save a port other than 443.')).toBeVisible()
    await expectAccessible(page)
  })
}
