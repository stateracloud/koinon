// SPDX-License-Identifier: Apache-2.0

import { create } from '@bufbuild/protobuf'
import { Code, ConnectError, createRouterTransport } from '@connectrpc/connect'
import { screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { describe, expect, it } from 'vitest'
import { AgentSchema, AgentService, AgentStatus, GetAgentModelResponseSchema, ModelSource, type SetAgentToolSurfaceRequest } from '@/gen/koinon/agent/v1alpha1/agent_pb'
import { AuthService, OrgRole } from '@/gen/koinon/auth/v1alpha1/auth_pb'
import { ConnectionService } from '@/gen/koinon/connection/v1alpha1/connection_pb'
import { orgId, renderApp, whoAmI } from '@/test-utils'

function setup(role: OrgRole, start: { toolSurface?: string; status?: AgentStatus } = {}, opts: { failSet?: string } = {}) {
  const sets: SetAgentToolSurfaceRequest[] = []
  let agent = create(AgentSchema, { id: 'a-1', orgId, displayName: 'Repo helper', status: AgentStatus.ACTIVE, latestVersion: 1, activeVersion: 1, toolSurface: 'full', ...start })
  const transport = createRouterTransport(({ service }) => {
    service(AuthService, { whoAmI: () => whoAmI({ role }) })
    service(ConnectionService, { listConnections: () => ({ connections: [] }) })
    service(AgentService, {
      getAgent: () => ({ agent }),
      getAgentModel: () => create(GetAgentModelResponseSchema, { source: ModelSource.NONE }),
      setAgentToolSurface: (req) => {
        sets.push(req)
        if (opts.failSet) throw new ConnectError(opts.failSet, Code.FailedPrecondition)
        agent = create(AgentSchema, { ...agent, toolSurface: req.toolSurface })
        return { agent }
      },
    })
  })
  renderApp(transport, '/agents/a-1?tab=access')
  return { sets }
}

describe('AgentToolSurface', () => {
  it('shows full by default, and an admin sets progressive', async () => {
    const { sets } = setup(OrgRole.ADMIN)
    const full = await screen.findByRole('radio', { name: /^Full/ })
    expect(full).toBeChecked()
    await userEvent.click(screen.getByRole('radio', { name: /^Progressive/ }))
    await waitFor(() => expect(sets).toEqual([expect.objectContaining({ agentId: 'a-1', toolSurface: 'progressive' })]))
    await waitFor(() => expect(screen.getByRole('radio', { name: /^Progressive/ })).toBeChecked())
  })

  it('shows the saved surface', async () => {
    setup(OrgRole.OWNER, { toolSurface: 'progressive' })
    expect(await screen.findByRole('radio', { name: /^Progressive/ })).toBeChecked()
  })

  it('shows the surface to a member, who cannot change it', async () => {
    setup(OrgRole.MEMBER, { toolSurface: 'progressive' })
    const progressive = await screen.findByRole('radio', { name: /^Progressive/ })
    expect(progressive).toBeChecked()
    expect(progressive).toBeDisabled()
    expect(screen.getByText(/Only an admin or owner can change it/)).toBeInTheDocument()
  })

  it('cannot be changed on an archived agent', async () => {
    setup(OrgRole.ADMIN, { status: AgentStatus.ARCHIVED })
    expect(await screen.findByRole('radio', { name: /^Full/ })).toBeDisabled()
  })

  it('shows the server’s refusal', async () => {
    setup(OrgRole.ADMIN, {}, { failSet: 'the agent is archived' })
    await userEvent.click(await screen.findByRole('radio', { name: /^Progressive/ }))
    expect(await screen.findByText(/Could not save:\s*the agent is archived/)).toBeInTheDocument()
  })
})
