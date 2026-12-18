// SPDX-License-Identifier: Apache-2.0

import { create } from '@bufbuild/protobuf'
import { timestampFromDate } from '@bufbuild/protobuf/wkt'
import { Code, ConnectError, createRouterTransport } from '@connectrpc/connect'
import { screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { describe, expect, it } from 'vitest'
import { AgentService } from '@/gen/koinon/agent/v1alpha1/agent_pb'
import { AuthService, OrgRole } from '@/gen/koinon/auth/v1alpha1/auth_pb'
import {
  LoginScheme,
  RegistryConnectionSchema,
  RegistryConnectionService,
  RegistryFormat,
  type CreateRegistryConnectionRequest,
  type GrantRegistryConnectionRequest,
  type RegistryConnection,
  type UpdateRegistryConnectionRequest,
} from '@/gen/koinon/registry/v1alpha1/registry_pb'
import { agent, renderApp, whoAmI } from '@/test-utils'

// The private package registries of an org (ADR 0139 decision 9, #2005). The login is write-only: the page never
// shows it, a change keeps it unless a new one is typed, and the typed value leaves the page with the request.

const login = 'koinon_test_not-a-real-registry-login'
const artifactory = create(RegistryConnectionSchema, {
  id: 'rc-1',
  name: 'Artifactory',
  host: 'artifactory.example.com',
  port: 443,
  pathPrefixes: ['/artifactory/api/npm/'],
  formats: [RegistryFormat.NPM, RegistryFormat.MAVEN],
  placeholders: ['NPM_TOKEN'],
  loginScheme: LoginScheme.BASIC,
  loginUser: 'reader',
  agentIds: ['a-1'],
})

function setup(opts: { connections?: RegistryConnection[]; platformAdmin?: boolean; role?: OrgRole; failCreate?: string; failGrant?: string } = {}) {
  const calls = { creates: [] as CreateRegistryConnectionRequest[], updates: [] as UpdateRegistryConnectionRequest[], grants: [] as GrantRegistryConnectionRequest[], deletes: [] as string[] }
  let connections = opts.connections ?? [artifactory]
  const transport = createRouterTransport(({ service }) => {
    service(AuthService, { whoAmI: () => whoAmI({ platformAdmin: opts.platformAdmin, role: opts.role }) })
    service(AgentService, { listAgents: () => ({ agents: [agent('a-1', 'Builder'), agent('a-2', 'Reviewer')] }) })
    service(RegistryConnectionService, {
      listRegistryConnections: () => ({ connections }),
      createRegistryConnection: (req) => {
        calls.creates.push(req)
        if (opts.failCreate) throw new ConnectError(opts.failCreate, Code.PermissionDenied)
        const i = req.connection
        const c = create(RegistryConnectionSchema, {
          id: 'rc-new',
          name: i?.name,
          host: i?.host,
          port: i?.port || 443,
          pathPrefixes: i?.pathPrefixes,
          formats: i?.formats,
          downloadHosts: i?.downloadHosts,
          placeholders: i?.placeholders,
          loginScheme: i?.loginScheme,
          loginUser: i?.loginUser,
        })
        connections = [...connections, c]
        return { connection: c }
      },
      updateRegistryConnection: (req) => {
        calls.updates.push(req)
        return { connection: artifactory }
      },
      deleteRegistryConnection: (req) => {
        calls.deletes.push(req.id)
        connections = connections.filter((c) => c.id !== req.id)
        return {}
      },
      grantRegistryConnection: (req) => {
        calls.grants.push(req)
        if (opts.failGrant) throw new ConnectError(opts.failGrant, Code.FailedPrecondition)
        connections = connections.map((c) => (c.id === req.id ? create(RegistryConnectionSchema, { ...c, agentIds: [...c.agentIds, req.agentId] }) : c))
        return {}
      },
      revokeRegistryConnection: () => ({}),
    })
  })
  renderApp(transport, '/settings/registries')
  return calls
}

const itemOf = (el: HTMLElement) => el.closest('li') as HTMLElement

describe('Package registries page (#2005)', () => {
  it('lists the registries with their grants, says only that a login is set, and asks for a read-only login', async () => {
    setup()
    const item = itemOf(await screen.findByText('artifactory.example.com'))
    expect(within(item).getByText('npm')).toBeInTheDocument()
    expect(within(item).getByText('Maven')).toBeInTheDocument()
    expect(within(item).getByText('User reader, password or token set')).toBeInTheDocument()
    expect(within(within(item).getByRole('list', { name: 'Agents with the registry Artifactory' })).getByText('Builder')).toBeInTheDocument()
    expect(screen.getByText(/Use a read-only login: a registry can return the login in an answer/)).toBeInTheDocument()
    expect(screen.getByText(/A port other than 443, a private address and a company CA need the platform admin/)).toBeInTheDocument()
    expect(screen.getByText(/does not use these logins for requests yet/)).toBeInTheDocument()
  })

  it('adds a registry with its login, and clears the login from the page', async () => {
    const calls = setup()
    await userEvent.click(await screen.findByRole('button', { name: 'Add a registry' }))
    const form = screen.getByRole('form', { name: 'Add a registry' })
    expect(within(form).getByText(/Use a read-only login\. The gateway adds it to the requests of the agents\. A registry can return the login/)).toBeInTheDocument()
    await userEvent.type(within(form).getByLabelText('Name'), 'Nexus')
    await userEvent.type(within(form).getByLabelText('Host'), 'nexus.example.com')
    await userEvent.click(within(form).getByLabelText('PyPI'))
    await userEvent.type(within(form).getByLabelText('Download hosts'), 'cdn.example.com')
    await userEvent.type(within(form).getByLabelText('Token variables'), 'PIP_TOKEN')
    await userEvent.type(within(form).getByLabelText('User name'), 'ci-reader')
    await userEvent.type(within(form).getByLabelText('Password or token'), login)
    await userEvent.click(within(form).getByRole('button', { name: 'Add registry' }))
    await waitFor(() => expect(calls.creates).toHaveLength(1))
    expect(calls.creates[0].connection).toMatchObject({
      name: 'Nexus',
      host: 'nexus.example.com',
      port: 0,
      formats: [RegistryFormat.PYPI],
      downloadHosts: ['cdn.example.com'],
      placeholders: ['PIP_TOKEN'],
      loginScheme: LoginScheme.BASIC,
      loginUser: 'ci-reader',
      loginSecret: login,
    })
    expect(await screen.findByText('nexus.example.com')).toBeInTheDocument()
    expect(document.body.textContent).not.toContain(login)
  })

  it('refuses a port other than 443 for an org admin, and lets a platform admin save it', async () => {
    setup()
    await userEvent.click(await screen.findByRole('button', { name: 'Add a registry' }))
    const form = screen.getByRole('form', { name: 'Add a registry' })
    await userEvent.type(within(form).getByLabelText('Port'), '8443')
    expect(within(form).getByText('Only a platform admin can save a port other than 443.')).toBeInTheDocument()
    expect(within(form).getByRole('button', { name: 'Add registry' })).toBeDisabled()
  })

  it('lets a platform admin save a port other than 443', async () => {
    setup({ platformAdmin: true })
    await userEvent.click(await screen.findByRole('button', { name: 'Add a registry' }))
    const form = screen.getByRole('form', { name: 'Add a registry' })
    await userEvent.type(within(form).getByLabelText('Port'), '8443')
    expect(within(form).queryByText('Only a platform admin can save a port other than 443.')).toBeNull()
    expect(within(form).getByRole('button', { name: 'Add registry' })).toBeEnabled()
  })

  it('shows a refusal of the server and asks for the login again', async () => {
    setup({ failCreate: 'only a platform admin can save a port other than 443' })
    await userEvent.click(await screen.findByRole('button', { name: 'Add a registry' }))
    const form = screen.getByRole('form', { name: 'Add a registry' })
    await userEvent.type(within(form).getByLabelText('Name'), 'Nexus')
    await userEvent.type(within(form).getByLabelText('Host'), 'nexus.example.com')
    await userEvent.click(within(form).getByLabelText('npm'))
    await userEvent.selectOptions(within(form).getByLabelText('Kind of login'), String(LoginScheme.BEARER))
    await userEvent.type(within(form).getByLabelText('Token'), login)
    await userEvent.click(within(form).getByRole('button', { name: 'Add registry' }))
    expect(await within(form).findByRole('alert')).toHaveTextContent(/Type it again/)
    expect(within(form).getByLabelText('Token')).toHaveValue('')
  })

  it('shows a login lost with a lost gateway key and asks for it again', async () => {
    const lost = create(RegistryConnectionSchema, { ...artifactory, loginLostAt: timestampFromDate(new Date('2026-12-17T12:00:00Z')) })
    const calls = setup({ connections: [lost] })
    expect(await screen.findByText(/Lost with a lost gateway key/)).toBeInTheDocument()
    await userEvent.click(screen.getByRole('button', { name: 'Change the registry Artifactory' }))
    const form = screen.getByRole('form', { name: 'Change the registry Artifactory' })
    expect(within(form).getByLabelText('Password or token')).toHaveAccessibleDescription(/The login is lost with a lost gateway key. Enter it again./)
    await userEvent.click(within(form).getByRole('button', { name: 'Save changes' }))
    expect(within(form).getByText(/Enter the password or token/)).toBeInTheDocument()
    expect(calls.updates).toHaveLength(0)
  })

  it('asks for the login again for a new host, as the server does', async () => {
    const calls = setup()
    await userEvent.click(await screen.findByRole('button', { name: 'Change the registry Artifactory' }))
    const form = screen.getByRole('form', { name: 'Change the registry Artifactory' })
    await userEvent.clear(within(form).getByLabelText('Host'))
    await userEvent.type(within(form).getByLabelText('Host'), 'nexus.example.com')
    expect(within(form).getByLabelText('Password or token')).toHaveAccessibleDescription(/A new host, port, user name or kind of login needs/)
    await userEvent.click(within(form).getByRole('button', { name: 'Save changes' }))
    expect(within(form).getByText(/Enter the password or token/)).toBeInTheDocument()
    expect(calls.updates).toHaveLength(0)
  })

  it('changes a registry and keeps the stored login when none is typed, but asks for one for a new user name', async () => {
    const calls = setup()
    await userEvent.click(await screen.findByRole('button', { name: 'Change the registry Artifactory' }))
    const form = screen.getByRole('form', { name: 'Change the registry Artifactory' })
    expect(within(form).getByLabelText('Password or token')).toHaveValue('')
    expect(within(form).getByLabelText('Password or token')).toHaveAccessibleDescription(/A login is set. Leave empty to keep it./)
    await userEvent.clear(within(form).getByLabelText('User name'))
    await userEvent.type(within(form).getByLabelText('User name'), 'other')
    await userEvent.click(within(form).getByRole('button', { name: 'Save changes' }))
    expect(within(form).getByText(/Enter the password or token/)).toBeInTheDocument()
    expect(calls.updates).toHaveLength(0)
    await userEvent.clear(within(form).getByLabelText('User name'))
    await userEvent.type(within(form).getByLabelText('User name'), 'reader')
    await userEvent.click(within(form).getByRole('button', { name: 'Save changes' }))
    await waitFor(() => expect(calls.updates).toHaveLength(1))
    expect(calls.updates[0]).toMatchObject({ id: 'rc-1', connection: { loginUser: 'reader', loginSecret: '' } })
  })

  it('gives an agent the registry', async () => {
    const calls = setup()
    const item = itemOf(await screen.findByText('artifactory.example.com'))
    await userEvent.selectOptions(within(item).getByLabelText('Agent to give the registry Artifactory'), 'a-2')
    await userEvent.click(within(item).getByRole('button', { name: 'Give access' }))
    await waitFor(() => expect(calls.grants).toHaveLength(1))
    expect(calls.grants[0]).toMatchObject({ id: 'rc-1', agentId: 'a-2' })
    expect(await within(item).findByText('Reviewer')).toBeInTheDocument()
  })

  it('keeps the chosen agent when the grant fails', async () => {
    const calls = setup({ failGrant: 'the agent is not in the org' })
    const item = itemOf(await screen.findByText('artifactory.example.com'))
    const select = within(item).getByLabelText('Agent to give the registry Artifactory')
    await userEvent.selectOptions(select, 'a-2')
    await userEvent.click(within(item).getByRole('button', { name: 'Give access' }))
    await waitFor(() => expect(calls.grants).toHaveLength(1))
    expect(await screen.findByRole('alert')).toHaveTextContent(/the agent is not in the org/)
    expect(select).toHaveValue('a-2')
  })

  it('is for org admins only', async () => {
    setup({ role: OrgRole.MEMBER })
    expect(await screen.findByText(/package registries/i)).toBeInTheDocument()
    expect(screen.queryByRole('button', { name: 'Add a registry' })).toBeNull()
  })
})
