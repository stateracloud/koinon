// SPDX-License-Identifier: Apache-2.0

import { create, type MessageInitShape } from '@bufbuild/protobuf'
import { createRouterTransport } from '@connectrpc/connect'
import { screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { describe, expect, it } from 'vitest'
import { AgentService, AgentStatus, AgentSummarySchema } from '@/gen/koinon/agent/v1alpha1/agent_pb'
import { AuthService, OrgRole } from '@/gen/koinon/auth/v1alpha1/auth_pb'
import { RunState } from '@/gen/koinon/run/v1alpha1/run_pb'
import { renderApp, whoAmI } from '@/test-utils'

const summary = (id: string, name: string, patch: MessageInitShape<typeof AgentSummarySchema> = {}) =>
  create(AgentSummarySchema, { agentId: id, displayName: name, status: AgentStatus.ACTIVE, model: 'claude-sonnet-5-5', spentTodayUsd: '0.004', ...patch })

function setup(role = OrgRole.ADMIN) {
  const archived: string[] = []
  const transport = createRouterTransport(({ service }) => {
    service(AuthService, { whoAmI: () => whoAmI({ role }) })
    service(AgentService, {
      listAgentSummaries: () => ({
        agents: [summary('a-1', 'Repo helper', { lastRunState: RunState.RUNNING, runningRuns: 1, team: 'Dev' }), summary('a-2', 'Docs writer', { model: 'default' })],
      }),
      archiveAgent: (req) => {
        archived.push(req.agentId)
        return {}
      },
    })
  })
  renderApp(transport, '/agents')
  return archived
}

describe('AgentsPage', () => {
  it('lists the agents with the one status, the model and the spend, each opening its history', async () => {
    setup()
    const table = await screen.findByRole('table', { name: 'Agents' })
    const row = within(table).getByRole('rowheader', { name: /Repo helper/ }).closest('tr')!
    expect(within(row).getByRole('link', { name: 'Repo helper' })).toHaveAttribute('href', '/agents/a-1')
    expect(row).toHaveTextContent('Working')
    expect(row).toHaveTextContent('Dev')
    expect(row).toHaveTextContent('<$0.01')
    expect(within(table).getByRole('rowheader', { name: /Docs writer/ }).closest('tr')).toHaveTextContent('Org default model')
  })

  it('searches by name', async () => {
    setup()
    await screen.findByRole('table', { name: 'Agents' })
    await userEvent.type(screen.getByRole('searchbox', { name: 'Search agents' }), 'docs')
    expect(screen.queryByRole('rowheader', { name: /Repo helper/ })).not.toBeInTheDocument()
    expect(screen.getByRole('rowheader', { name: /Docs writer/ })).toBeInTheDocument()
  })

  it('archives an agent after one confirmation, for an admin only', async () => {
    const archived = setup()
    const table = await screen.findByRole('table', { name: 'Agents' })
    const row = within(table).getByRole('rowheader', { name: /Repo helper/ }).closest('tr')!
    await userEvent.click(within(row).getByRole('button', { name: /Archive/ }))
    await userEvent.click(within(row).getByRole('button', { name: 'Archive agent' }))
    await waitFor(() => expect(archived).toEqual(['a-1']))
  })

  it('offers a member no archive button', async () => {
    setup(OrgRole.MEMBER)
    await screen.findByRole('table', { name: 'Agents' })
    expect(screen.queryByRole('button', { name: /Archive/ })).not.toBeInTheDocument()
    expect(screen.getAllByRole('link', { name: /^Edit / })).toHaveLength(2)
  })
})
