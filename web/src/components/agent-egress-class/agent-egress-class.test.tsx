// SPDX-License-Identifier: Apache-2.0

import { create } from '@bufbuild/protobuf'
import { createRouterTransport } from '@connectrpc/connect'
import { screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { describe, expect, it } from 'vitest'
import { AgentEnvironmentSchema, AgentSchema, AgentService, AgentStatus, GetAgentModelResponseSchema, ModelSource } from '@/gen/koinon/agent/v1alpha1/agent_pb'
import { AgentEgressClassSchema, EgressClassReasonSchema, KnownHostSchema, type SetAgentEgressClassStrictRequest } from '@/gen/koinon/agent/v1alpha1/egress_class_pb'
import { AuthService, OrgRole } from '@/gen/koinon/auth/v1alpha1/auth_pb'
import { ConnectionService } from '@/gen/koinon/connection/v1alpha1/connection_pb'
import { orgId, renderApp, whoAmI } from '@/test-utils'

const hosts = [
  create(KnownHostSchema, { host: 'pypi.org', kind: 'registry', source: 'pip 24.0, index.py' }),
  create(KnownHostSchema, { host: 'packages.example.test', kind: '', source: 'platform admin' }),
]

function setup(role: OrgRole, initial: { cls: string; reasons: { code: string; sourceKind?: string; sourceName?: string }[] }) {
  const sets: SetAgentEgressClassStrictRequest[] = []
  let cls = create(AgentEgressClassSchema, {
    class: initial.cls,
    reasons: initial.reasons.map((r) => create(EgressClassReasonSchema, r)),
    knownHosts: hosts,
  })
  const agent = create(AgentSchema, { id: 'a-1', orgId, displayName: 'Research agent', status: AgentStatus.ACTIVE, latestVersion: 1, activeVersion: 1 })
  const transport = createRouterTransport(({ service }) => {
    service(AuthService, { whoAmI: () => whoAmI({ role }) })
    service(ConnectionService, { listConnections: () => ({ connections: [] }) })
    service(AgentService, {
      getAgent: () => ({ agent }),
      getAgentModel: () => create(GetAgentModelResponseSchema, { source: ModelSource.NONE }),
      getAgentEnvironment: () => ({ environment: create(AgentEnvironmentSchema, { level: 'default' }) }),
      getAgentEgressClass: () => ({ egressClass: cls }),
      setAgentEgressClassStrict: (req) => {
        sets.push(req)
        const reasons = req.strict ? [create(EgressClassReasonSchema, { code: 'admin_stricter' }), ...cls.reasons] : cls.reasons.filter((r) => r.code !== 'admin_stricter')
        cls = create(AgentEgressClassSchema, { ...cls, class: req.strict ? 'listed' : initial.cls, strict: req.strict, reasons })
        return { egressClass: cls }
      },
    })
  })
  renderApp(transport, '/agents/a-1?tab=settings')
  return { sets }
}

describe('AgentEgressClass', () => {
  it('shows nothing to an agent member', async () => {
    setup(OrgRole.MEMBER, { cls: 'open', reasons: [{ code: 'no_private_data' }] })
    await screen.findByText('Research agent')
    expect(screen.queryByText('Private data class')).not.toBeInTheDocument()
  })

  it('shows a listed agent with its reasons and the known hosts with their sources', async () => {
    setup(OrgRole.ADMIN, {
      cls: 'listed',
      reasons: [{ code: 'source', sourceKind: 'mcp_server', sourceName: 'crm' }, { code: 'source', sourceKind: 'unidentified_sender', sourceName: 'direct_message' }, { code: 'home_held' }],
    })
    const section = await screen.findByRole('region', { name: 'Private data class' })
    expect(within(section).getByTestId('egress-class')).toHaveTextContent('Listed')
    const reasons = within(section).getByRole('list', { name: 'Reasons' })
    expect(reasons).toHaveTextContent('Org MCP server crm gives it private data.')
    expect(reasons).toHaveTextContent('It accepts work from a sender that Koinon cannot identify.')
    expect(reasons).toHaveTextContent('It stays listed until it has a new, empty home.')
    expect(within(section).getByText('pypi.org')).toBeInTheDocument()
    expect(within(section).getByText('pip 24.0, index.py')).toBeInTheDocument()
    const adminRow = within(section).getByText('packages.example.test').closest('tr')
    expect(adminRow).not.toBeNull()
    expect(within(adminRow as HTMLElement).getAllByRole('cell')[1]).toHaveTextContent('Added by the platform admin')
    expect(section).toHaveTextContent('Text and files that a person or a trigger gives the agent do not change the class.')
  })

  it('lets an admin make an open agent stricter and undo it', async () => {
    const user = userEvent.setup()
    const { sets } = setup(OrgRole.ADMIN, { cls: 'open', reasons: [{ code: 'no_private_data' }] })
    const section = await screen.findByRole('region', { name: 'Private data class' })
    expect(within(section).getByTestId('egress-class')).toHaveTextContent('Open')
    const toggle = within(section).getByRole('switch', { name: 'Always listed' })
    await user.click(toggle)
    await waitFor(() => expect(within(section).getByTestId('egress-class')).toHaveTextContent('Listed'))
    expect(within(section).getByText('An org admin made this agent stricter.')).toBeInTheDocument()
    await user.click(within(section).getByRole('switch', { name: 'Always listed' }))
    await waitFor(() => expect(within(section).getByTestId('egress-class')).toHaveTextContent('Open'))
    expect(sets.map((s) => s.strict)).toEqual([true, false])
  })
})
