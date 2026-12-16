// SPDX-License-Identifier: Apache-2.0

import { create } from '@bufbuild/protobuf'
import { Code, ConnectError, createRouterTransport } from '@connectrpc/connect'
import { screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { describe, expect, it } from 'vitest'
import {
  AgentEnvironmentSchema,
  AgentSchema,
  AgentService,
  AgentStatus,
  EnvironmentCeilingSchema,
  EnvironmentEntrySchema,
  EnvironmentPresetSchema,
  GetAgentModelResponseSchema,
  ModelSource,
  type SetAgentEnvironmentRequest,
} from '@/gen/koinon/agent/v1alpha1/agent_pb'
import { AuthService, OrgRole } from '@/gen/koinon/auth/v1alpha1/auth_pb'
import { ConnectionService } from '@/gen/koinon/connection/v1alpha1/connection_pb'
import { orgId, renderApp, whoAmI } from '@/test-utils'

const ceiling = (unrestrictedEnabled = false) =>
  create(EnvironmentCeilingSchema, {
    unrestrictedEnabled,
    presets: { pypi: create(EnvironmentPresetSchema, { hosts: ['pypi.org', 'files.pythonhosted.org'] }), npm: create(EnvironmentPresetSchema, { hosts: ['registry.npmjs.org'] }) },
  })

function setup(role: OrgRole, opts: { entries?: ReturnType<typeof entry>[]; unrestricted?: boolean; failSet?: string; level?: string } = {}) {
  const sets: SetAgentEnvironmentRequest[] = []
  const revoked: string[] = []
  const decided: { id: string; approve: boolean }[] = []
  let env = create(AgentEnvironmentSchema, { level: opts.level ?? 'default', entries: opts.entries ?? [], ceiling: ceiling(opts.unrestricted) })
  const agent = create(AgentSchema, { id: 'a-1', orgId, displayName: 'Research agent', status: AgentStatus.ACTIVE, latestVersion: 1, activeVersion: 1 })
  const transport = createRouterTransport(({ service }) => {
    service(AuthService, { whoAmI: () => whoAmI({ role }) })
    service(ConnectionService, { listConnections: () => ({ connections: [] }) })
    service(AgentService, {
      getAgent: () => ({ agent }),
      getAgentModel: () => create(GetAgentModelResponseSchema, { source: ModelSource.NONE }),
      getAgentEnvironment: () => ({ environment: env }),
      setAgentEnvironment: (req) => {
        sets.push(req)
        if (opts.failSet) throw new ConnectError(opts.failSet, Code.InvalidArgument)
        env = create(AgentEnvironmentSchema, {
          level: req.level,
          ceiling: env.ceiling,
          entries: req.hosts.map((h, i) => entry({ id: `h${i}`, kind: 'network', source: 'operator', state: 'active', host: h })),
        })
        return { environment: env }
      },
      revokeAgentEnvironmentEntry: (req) => {
        revoked.push(req.entryId)
        return { environment: env }
      },
      decideAgentEnvironmentEntry: (req) => {
        decided.push({ id: req.entryId, approve: req.approve })
        return { environment: env }
      },
    })
  })
  renderApp(transport, '/agents/a-1?tab=settings')
  return { sets, revoked, decided }
}

function entry(p: Partial<{ id: string; kind: string; source: string; state: string; host: string; name: string; value: string; purpose: string; approvalId: string }>) {
  return create(EnvironmentEntrySchema, { id: 'e-1', kind: 'network', source: 'request', state: 'pending', ...p })
}

describe('AgentEnvironment', () => {
  it('shows nothing to an agent member and no host as the default', async () => {
    setup(OrgRole.MEMBER)
    await screen.findByText('Research agent')
    expect(screen.queryByText('Network access')).not.toBeInTheDocument()
  })

  it('says an empty list means no network, and an admin adds a preset and saves', async () => {
    const { sets } = setup(OrgRole.ADMIN)
    expect(await screen.findByText(/None\. The agent reaches no host\./)).toBeInTheDocument()
    await userEvent.click(screen.getByRole('button', { name: 'PyPI' }))
    const list = screen.getByRole('list', { name: 'Allowed hosts' })
    expect(within(list).getByText('pypi.org')).toBeInTheDocument()
    expect(within(list).getByText('files.pythonhosted.org')).toBeInTheDocument()
    await userEvent.click(screen.getByRole('button', { name: 'Save' }))
    await waitFor(() => expect(sets).toEqual([expect.objectContaining({ agentId: 'a-1', level: 'default', hosts: ['pypi.org', 'files.pythonhosted.org'] })]))
  })

  // ADR 0113 decision 8: the minimum age that agentd sets for each reachable registry is advisory.
  it('says that the minimum age of a package manager is advisory and that the agent can change it', async () => {
    setup(OrgRole.ADMIN)
    const note = await screen.findByRole('note', { name: 'Minimum package age' })
    expect(note).toHaveTextContent('three days')
    expect(note).toHaveTextContent('advisory')
    expect(note).toHaveTextContent('The agent can change or clear it')
  })

  it('accepts a glob and refuses a path, an IP address and * while the platform has not enabled it', async () => {
    setup(OrgRole.ADMIN)
    const input = await screen.findByLabelText('Allowed hosts', { selector: 'input' })
    const add = screen.getByRole('button', { name: 'Add host' })
    await userEvent.type(input, '*.pythonhosted.org')
    expect(add).toBeEnabled()
    await userEvent.clear(input)
    for (const bad of ['10.0.0.1', 'example.org/x', '*']) {
      await userEvent.clear(input)
      await userEvent.type(input, bad)
      expect(add).toBeDisabled()
    }
    expect(screen.getByText(/needs the unrestricted setting/)).toBeInTheDocument()
  })

  it('lets * through when the platform enabled it, and warns about the leak guard', async () => {
    setup(OrgRole.OWNER, { unrestricted: true })
    const input = await screen.findByLabelText('Allowed hosts', { selector: 'input' })
    await userEvent.type(input, '*')
    await userEvent.click(screen.getByRole('button', { name: 'Add host' }))
    expect(screen.getByRole('note', { name: 'Every host' })).toHaveTextContent(/leak guard cannot judge the destination/)
  })

  it('hides the host list at the off level and saves no host', async () => {
    const { sets } = setup(OrgRole.ADMIN, { level: 'custom' })
    await userEvent.selectOptions(await screen.findByLabelText('Network access level'), 'off')
    expect(screen.queryByRole('list', { name: 'Allowed hosts' })).not.toBeInTheDocument()
    await userEvent.click(screen.getByRole('button', { name: 'Save' }))
    await waitFor(() => expect(sets).toEqual([expect.objectContaining({ level: 'off', hosts: [] })]))
  })

  it('edits environment variables and the setup script, and sends them', async () => {
    const { sets } = setup(OrgRole.ADMIN)
    await userEvent.click(await screen.findByRole('button', { name: 'Add variable' }))
    await userEvent.type(screen.getByLabelText('Name'), 'PIP_NO_CACHE_DIR')
    await userEvent.type(screen.getByLabelText('Value'), '1')
    await userEvent.type(screen.getByLabelText('Setup script'), 'uv sync')
    await userEvent.click(screen.getByRole('button', { name: 'Save' }))
    await waitFor(() =>
      expect(sets).toEqual([expect.objectContaining({ env: [expect.objectContaining({ name: 'PIP_NO_CACHE_DIR', value: '1' })], setupScript: 'uv sync' })]),
    )
  })

  it('refuses a bad variable name before it is sent', async () => {
    setup(OrgRole.ADMIN)
    await userEvent.click(await screen.findByRole('button', { name: 'Add variable' }))
    await userEvent.type(screen.getByLabelText('Name'), '1BAD NAME')
    expect(screen.getByText(/A name has letters, digits and underscores/)).toBeInTheDocument()
    expect(screen.getByRole('button', { name: 'Save' })).toBeDisabled()
  })

  it('shows the reason when the platform refuses the save', async () => {
    setup(OrgRole.ADMIN, { failSet: 'invalid agent environment: secret_looking (API_TOKEN)' })
    await userEvent.click(await screen.findByRole('button', { name: 'npm' }))
    await userEvent.click(screen.getByRole('button', { name: 'Save' }))
    expect(await screen.findByText(/Could not save: .*secret_looking/)).toBeInTheDocument()
  })

  it('lists the agent requests, decides one without an approval and revokes an active one', async () => {
    const { decided, revoked } = setup(OrgRole.ADMIN, {
      entries: [
        entry({ id: 'p1', state: 'pending', host: 'docs.example.org', purpose: 'read the docs' }),
        entry({ id: 'p2', state: 'pending', host: 'wiki.example.org', approvalId: 'ap-1' }),
        entry({ id: 'a1', state: 'active', host: 'pypi.org' }),
      ],
    })
    const list = await screen.findByRole('list', { name: 'Requested by the agent' })
    expect(within(list).getByText(/Reason given by the agent: read the docs/)).toBeInTheDocument()
    expect(within(list).getByText('Waits in the approvals.')).toBeInTheDocument()
    expect(within(list).getAllByRole('button', { name: 'Approve' })).toHaveLength(1)
    await userEvent.click(within(list).getByRole('button', { name: 'Approve' }))
    await waitFor(() => expect(decided).toEqual([{ id: 'p1', approve: true }]))
    await userEvent.click(within(list).getByRole('button', { name: 'Revoke pypi.org' }))
    await waitFor(() => expect(revoked).toEqual(['a1']))
  })
})
