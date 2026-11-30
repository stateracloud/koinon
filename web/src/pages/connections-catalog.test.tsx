// SPDX-License-Identifier: Apache-2.0

import { create } from '@bufbuild/protobuf'
import { createRouterTransport } from '@connectrpc/connect'
import { screen, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { describe, expect, it } from 'vitest'
import { AuthService, OrgRole } from '@/gen/koinon/auth/v1alpha1/auth_pb'
import { ConnectionService } from '@/gen/koinon/connection/v1alpha1/connection_pb'
import { Health, McpServerService, ServerSchema } from '@/gen/koinon/mcpserver/v1alpha1/mcpserver_pb'
import { renderApp, whoAmI } from '@/test-utils'

function setup(role = OrgRole.ADMIN, path = '/connections') {
  const transport = createRouterTransport(({ service }) => {
    service(AuthService, { whoAmI: () => whoAmI({ role }) })
    service(ConnectionService, { listConnections: () => ({ connections: [] }), listMyGitHubLinks: () => ({ links: [] }), listGitHubLinks: () => ({ links: [] }) })
    service(McpServerService, {
      listServers: () => ({
        servers: [create(ServerSchema, { id: 's-1', name: 'web-fetch', health: Health.UNHEALTHY, healthReason: 'Not served: the url\'s host "nope.example.test" does not exist' })],
      }),
    })
  })
  renderApp(transport, path)
}

describe('Connections catalog', () => {
  it('opens the catalog from Add connection, with search and categories', async () => {
    setup()
    await userEvent.click(await screen.findByRole('button', { name: 'Add connection' }))
    const dialog = await screen.findByRole('dialog', { name: 'Add connection' })
    const list = within(dialog).getByRole('list', { name: 'Services' })
    expect(within(list).getByRole('link', { name: 'Add GitHub' })).toHaveAttribute('href', '/connections/new/github')
    expect(within(list).getByRole('link', { name: 'Add MCP server' })).toHaveAttribute('href', '/mcp-servers/new')
    expect(within(list).getAllByText('Coming soon').length).toBeGreaterThan(5)

    await userEvent.click(within(dialog).getByRole('button', { name: /^Chat and alerts/ }))
    expect(within(list).getAllByRole('listitem').map((li) => li.textContent)).toEqual(expect.arrayContaining([expect.stringContaining('Slack')]))
    expect(within(list).queryByText('GitHub')).not.toBeInTheDocument()

    await userEvent.click(within(dialog).getByRole('button', { name: /^All/ }))
    await userEvent.type(within(dialog).getByLabelText('Search services'), 'linear')
    expect(within(list).getAllByRole('listitem')).toHaveLength(1)
    await userEvent.type(within(dialog).getByLabelText('Search services'), 'zzz')
    expect(await within(dialog).findByText('No service matches the search.')).toBeInTheDocument()
  })

  it('shows the Not served reason of an MCP server under Connections', async () => {
    setup()
    const list = await screen.findByRole('list', { name: 'MCP servers' })
    expect(within(list).getByText('Not served')).toBeInTheDocument()
    expect(within(list).getByText(/does not exist/)).toBeInTheDocument()
  })

  it('gives a member no Add connection button', async () => {
    setup(OrgRole.MEMBER)
    expect(await screen.findByRole('heading', { name: 'Connections' })).toBeInTheDocument()
    expect(screen.queryByRole('button', { name: 'Add connection' })).not.toBeInTheDocument()
  })

  it('says Coming soon on the Teams and Skills pages', async () => {
    setup(OrgRole.ADMIN, '/teams')
    expect(await screen.findByText(/Anyone in the org can answer for a team/)).toBeInTheDocument()
    expect(screen.getAllByText('Coming soon').length).toBeGreaterThan(0)
    await userEvent.click(screen.getByRole('tab', { name: 'Org chart' }))
    expect(await screen.findByText(/The chart needs teams/)).toBeInTheDocument()
  })

  it('says Coming soon on the Skills page', async () => {
    setup(OrgRole.ADMIN, '/skills')
    expect(await screen.findByRole('heading', { name: 'Skills' })).toBeInTheDocument()
    expect(screen.getByText('Coming soon')).toBeInTheDocument()
  })
})
