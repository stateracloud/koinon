// SPDX-License-Identifier: Apache-2.0

import { create } from '@bufbuild/protobuf'
import { timestampFromDate, timestampNow } from '@bufbuild/protobuf/wkt'
import { Code, ConnectError, createRouterTransport } from '@connectrpc/connect'
import { screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { describe, expect, it, vi } from 'vitest'
import { AuthService } from '@/gen/koinon/auth/v1alpha1/auth_pb'
import { McpServerService } from '@/gen/koinon/mcpserver/v1alpha1/mcpserver_pb'
import {
  AssertionAudience,
  AssertionKey,
  ClientAuthMethod,
  McpOAuthClientService,
  OAuthClientSchema,
  RSAKeySchema,
  SignInClientIdentity,
  type CreateOAuthClientRequest,
  type DeleteOAuthClientRequest,
  type OAuthClient,
  type ReplaceOAuthClientRequest,
  type RSAKey,
} from '@/gen/koinon/mcpserver/v1alpha1/oauth_client_pb'
import { oauthRefusalMessage } from '@/lib/oauth-clients'
import { formatTime } from '@/lib/providers'
import { renderApp, whoAmI } from '@/test-utils'

// The OAuth clients that an org admin enters for MCP sign-in (#1827). The secret is write-only: the page never
// shows it, a replace keeps it unless a new one is typed, and the typed value leaves the page with the request.

const secret = 'koinon_test_not-a-real-client-secret'
const entered = create(OAuthClientSchema, {
  id: 'oc-1',
  issuer: 'https://as.example.com',
  source: 'admin',
  clientId: 'koinon',
  auth: ClientAuthMethod.CLIENT_SECRET_BASIC,
  secretSet: true,
})
// A published RSA key: public material only, fake values.
const rsaKey = create(RSAKeySchema, {
  kid: 'koinon_test_not-a-real-kid-000000000000000',
  alg: 'PS256',
  state: 'current',
  publicKeyPem: '-----BEGIN PUBLIC KEY-----\nkoinon_test_not-a-real-public-key\n-----END PUBLIC KEY-----\n',
  certificatePem: '-----BEGIN CERTIFICATE-----\nkoinon_test_not-a-real-certificate\n-----END CERTIFICATE-----\n',
  x5tS256: 'koinon_test_not-a-real-thumbprint',
})
const registered = create(OAuthClientSchema, { id: 'oc-2', issuer: 'https://dcr.example.com', source: 'dcr', clientId: 'reg-1', auth: ClientAuthMethod.NONE })

/** itemOf is the list item of the OAuth client whose issuer is shown in el. */
const itemOf = (el: HTMLElement) => el.closest('li') as HTMLElement

function setup(path: string, opts: { clients?: OAuthClient[]; failCreate?: string; serverRefusal?: string; rsaKeys?: RSAKey[] } = {}) {
  const calls = { creates: [] as CreateOAuthClientRequest[], replaces: [] as ReplaceOAuthClientRequest[], deletes: [] as DeleteOAuthClientRequest[], discovered: [] as string[] }
  let clients = opts.clients ?? [entered, registered]
  const transport = createRouterTransport(({ service }) => {
    service(AuthService, { whoAmI: () => whoAmI() })
    service(McpServerService, {
      listServers: () => ({ servers: [] }),
      listTools: () => ({ tools: [] }),
      createServer: () => {
        throw new ConnectError(opts.serverRefusal ?? oauthRefusalMessage, Code.InvalidArgument)
      },
    })
    service(McpOAuthClientService, {
      listOAuthClients: () => ({ clients, clientJwksUrl: 'https://koinon.example.com/oauth/client-jwks.json', rsaKeys: opts.rsaKeys ?? [rsaKey] }),
      createOAuthClient: (req) => {
        calls.creates.push(req)
        if (opts.failCreate) throw new ConnectError(opts.failCreate, Code.AlreadyExists)
        const c = create(OAuthClientSchema, {
          id: 'oc-new',
          issuer: req.issuer,
          source: 'admin',
          clientId: req.clientId,
          auth: req.auth,
          secretSet: !!req.clientSecret,
          assertionAudience: req.assertionAudience,
          assertionKey: req.assertionKey,
        })
        clients = [...clients, c]
        return { client: c }
      },
      replaceOAuthClient: (req) => {
        calls.replaces.push(req)
        return { client: create(OAuthClientSchema, { ...entered, clientId: req.clientId, auth: req.auth }) }
      },
      deleteOAuthClient: (req) => {
        calls.deletes.push(req)
        clients = clients.filter((c) => c.id !== req.id)
        return {}
      },
      discoverOAuthClient: (req) => {
        calls.discovered.push(req.serverUrl)
        return { issuer: 'https://login.example.com', identity: SignInClientIdentity.NEEDS_CLIENT, reason: 'enter a client for its issuer' }
      },
    })
  })
  renderApp(transport, path)
  return calls
}

describe('OAuth clients page (#1827)', () => {
  it('lists the clients and says only that a secret is set', async () => {
    setup('/mcp-servers/oauth-clients')
    const item = itemOf(await screen.findByText('https://as.example.com'))
    expect(within(item).getByText('koinon')).toBeInTheDocument()
    expect(within(item).getByText('client_secret_basic')).toBeInTheDocument()
    expect(within(item).getByText('Set')).toBeInTheDocument()
    const dcr = itemOf(screen.getByText('https://dcr.example.com'))
    expect(within(dcr).getByText('Registered by the gateway')).toBeInTheDocument()
    expect(within(dcr).queryByRole('button', { name: /Replace/ })).toBeNull()
  })

  it('names the cause when the client secret is lost with a lost gateway key (#1829)', async () => {
    const lost = create(OAuthClientSchema, { ...entered, secretSet: false, secretLostAt: timestampNow() })
    setup('/mcp-servers/oauth-clients', { clients: [lost, registered] })
    const item = itemOf(await screen.findByText('https://as.example.com'))
    expect(within(item).getByText('Lost')).toBeInTheDocument()
    expect(within(item).getByText(/The gateway key that sealed the client secret is lost/)).toBeInTheDocument()
    expect(within(itemOf(screen.getByText('https://dcr.example.com'))).queryByText(/gateway key/)).toBeNull()
  })

  it('enters a client with its secret, and clears the secret from the page', async () => {
    const calls = setup('/mcp-servers/oauth-clients')
    await userEvent.click(await screen.findByRole('button', { name: 'Enter a client' }))
    const form = screen.getByRole('form', { name: 'Enter an OAuth client' })
    await userEvent.type(within(form).getByLabelText('Issuer'), 'https://new.example.com')
    await userEvent.type(within(form).getByLabelText('Client ID'), 'koinon-new')
    await userEvent.selectOptions(within(form).getByLabelText('Client authentication'), String(ClientAuthMethod.CLIENT_SECRET_POST))
    await userEvent.type(within(form).getByLabelText('Client secret'), secret)
    await userEvent.click(within(form).getByRole('button', { name: 'Save client' }))
    await waitFor(() => expect(calls.creates).toHaveLength(1))
    expect(calls.creates[0]).toMatchObject({ issuer: 'https://new.example.com', clientId: 'koinon-new', auth: ClientAuthMethod.CLIENT_SECRET_POST, clientSecret: secret })
    expect(await screen.findByText('https://new.example.com')).toBeInTheDocument()
    expect(document.body.textContent).not.toContain(secret)
  })

  it('enters a private_key_jwt client with no secret field, its audience, and names the URL of its public keys (#1806)', async () => {
    const calls = setup('/mcp-servers/oauth-clients')
    await userEvent.click(await screen.findByRole('button', { name: 'Enter a client' }))
    const form = screen.getByRole('form', { name: 'Enter an OAuth client' })
    await userEvent.type(within(form).getByLabelText('Issuer'), 'https://okta.example.com')
    await userEvent.type(within(form).getByLabelText('Client ID'), 'koinon-key')
    await userEvent.selectOptions(within(form).getByLabelText('Client authentication'), String(ClientAuthMethod.PRIVATE_KEY_JWT))
    expect(within(form).queryByLabelText('Client secret')).toBeNull()
    expect(within(form).getByText('https://koinon.example.com/oauth/client-jwks.json')).toBeInTheDocument()
    await userEvent.selectOptions(within(form).getByLabelText('Audience of the client assertion'), String(AssertionAudience.TOKEN_ENDPOINT))
    await userEvent.click(within(form).getByRole('button', { name: 'Save client' }))
    await waitFor(() => expect(calls.creates).toHaveLength(1))
    expect(calls.creates[0]).toMatchObject({
      issuer: 'https://okta.example.com',
      clientId: 'koinon-key',
      auth: ClientAuthMethod.PRIVATE_KEY_JWT,
      clientSecret: '',
      assertionAudience: AssertionAudience.TOKEN_ENDPOINT,
    })
    const item = itemOf(await screen.findByText('https://okta.example.com'))
    expect(within(item).getByText('private_key_jwt')).toBeInTheDocument()
    expect(within(item).getByText('The token endpoint')).toBeInTheDocument()
  })

  it('enters a private_key_jwt client with an RSA key, and offers the public key and the certificate to download (#1931)', async () => {
    const calls = setup('/mcp-servers/oauth-clients')
    const keys = await screen.findByRole('list', { name: 'RSA keys' })
    expect(within(keys).getByText('PS256')).toBeInTheDocument()
    expect(within(keys).getByText('koinon_test_not-a-real-thumbprint')).toBeInTheDocument()
    const saved: Blob[] = []
    const files: string[] = []
    const realCreate = URL.createObjectURL
    const realRevoke = URL.revokeObjectURL
    URL.createObjectURL = vi.fn((b: Blob) => {
      saved.push(b)
      return 'blob:koinon-test'
    })
    URL.revokeObjectURL = vi.fn()
    const click = vi.spyOn(HTMLAnchorElement.prototype, 'click').mockImplementation(function (this: HTMLAnchorElement) {
      files.push(this.download)
    })
    try {
      await userEvent.click(within(keys).getByRole('button', { name: `Download the public key ${rsaKey.kid}` }))
      await userEvent.click(within(keys).getByRole('button', { name: `Download the certificate ${rsaKey.kid}` }))
      expect(files).toEqual(['koinon-ps256-koinon_test_.pem', 'koinon-ps256-koinon_test_.crt'])
      expect(await Promise.all(saved.map((b) => b.text()))).toEqual([rsaKey.publicKeyPem, rsaKey.certificatePem])
    } finally {
      click.mockRestore()
      URL.createObjectURL = realCreate
      URL.revokeObjectURL = realRevoke
    }

    await userEvent.click(screen.getByRole('button', { name: 'Enter a client' }))
    const form = screen.getByRole('form', { name: 'Enter an OAuth client' })
    await userEvent.type(within(form).getByLabelText('Issuer'), 'https://login.example.com/tenant/v2.0')
    await userEvent.type(within(form).getByLabelText('Client ID'), 'koinon-rsa')
    await userEvent.selectOptions(within(form).getByLabelText('Client authentication'), String(ClientAuthMethod.PRIVATE_KEY_JWT))
    await userEvent.selectOptions(within(form).getByLabelText('Key of the client assertion'), String(AssertionKey.RSA))
    expect(within(form).queryByText('https://koinon.example.com/oauth/client-jwks.json')).toBeNull()
    await userEvent.click(within(form).getByRole('button', { name: 'Save client' }))
    await waitFor(() => expect(calls.creates).toHaveLength(1))
    expect(calls.creates[0]).toMatchObject({ clientId: 'koinon-rsa', auth: ClientAuthMethod.PRIVATE_KEY_JWT, assertionKey: AssertionKey.RSA })
    const item = itemOf(await screen.findByText('https://login.example.com/tenant/v2.0'))
    expect(within(item).getByText('RSA (PS256 or RS256)')).toBeInTheDocument()
  })

  // #1964: the times come from the key table (database time), never from the clock of the browser.
  const made = timestampFromDate(new Date('2026-12-01T09:00:00Z'))
  const due = timestampFromDate(new Date('2026-12-31T09:00:00Z'))
  const nextKey = create(RSAKeySchema, { ...rsaKey, kid: 'koinon_test_not-a-real-kid-next-0000000000000', state: 'next', x5tS256: 'koinon_test_not-a-real-thumbprint-next', createdAt: made, earliestCurrentAt: due })
  const rsaClient = create(OAuthClientSchema, { ...entered, id: 'oc-rsa', clientId: 'koinon-rsa', auth: ClientAuthMethod.PRIVATE_KEY_JWT, secretSet: false, assertionKey: AssertionKey.RSA })

  it('tells the admin to upload the next RSA key before it becomes current, while a client uses an RSA key (#1964)', async () => {
    setup('/mcp-servers/oauth-clients', { clients: [rsaClient], rsaKeys: [{ ...rsaKey, createdAt: made }, nextKey] })
    const notice = await screen.findByRole('status', { name: 'Upload the next RSA key' })
    expect(notice).toHaveTextContent('koinon_test_not-a-real-thumbprint-next')
    expect(notice).toHaveTextContent(formatTime(due))
    const keys = screen.getByRole('list', { name: 'RSA keys' })
    const next = within(keys).getByText('koinon_test_not-a-real-kid-next-0000000000000').closest('li') as HTMLElement
    expect(next).toHaveTextContent(`Made ${formatTime(made)}`)
    expect(next).toHaveTextContent(`Becomes current at the earliest ${formatTime(due)}`)
  })

  it('shows no upload notice when no client uses an RSA key, or when there is no next RSA key (#1964)', async () => {
    setup('/mcp-servers/oauth-clients', { clients: [entered], rsaKeys: [rsaKey, nextKey] })
    await screen.findByRole('list', { name: 'RSA keys' })
    expect(screen.queryByRole('status', { name: 'Upload the next RSA key' })).not.toBeInTheDocument()
  })

  it('shows no upload notice for a next RSA key that the rotation replaces: it has no time (#1964)', async () => {
    setup('/mcp-servers/oauth-clients', { clients: [rsaClient], rsaKeys: [rsaKey, { ...nextKey, earliestCurrentAt: undefined }] })
    await screen.findByRole('list', { name: 'RSA keys' })
    expect(screen.queryByRole('status', { name: 'Upload the next RSA key' })).not.toBeInTheDocument()
  })

  it('shows no upload notice for an RSA client while no next RSA key exists (#1964)', async () => {
    setup('/mcp-servers/oauth-clients', { clients: [rsaClient], rsaKeys: [rsaKey] })
    await screen.findByRole('list', { name: 'RSA keys' })
    expect(screen.queryByRole('status', { name: 'Upload the next RSA key' })).not.toBeInTheDocument()
  })

  it('asks for the secret of a client secret method, and refuses a secret for a public client, before sending', async () => {
    const calls = setup('/mcp-servers/oauth-clients')
    await userEvent.click(await screen.findByRole('button', { name: 'Enter a client' }))
    const form = screen.getByRole('form', { name: 'Enter an OAuth client' })
    await userEvent.type(within(form).getByLabelText('Issuer'), 'https://new.example.com/?tenant=a')
    await userEvent.type(within(form).getByLabelText('Client ID'), 'koinon-new')
    await userEvent.click(within(form).getByRole('button', { name: 'Save client' }))
    expect(within(form).getByText(/with no query or fragment/)).toBeInTheDocument()
    expect(within(form).getByText('Enter the client secret.')).toBeInTheDocument()
    await userEvent.selectOptions(within(form).getByLabelText('Client authentication'), String(ClientAuthMethod.NONE))
    expect(within(form).queryByLabelText('Client secret')).toBeNull()
    expect(calls.creates).toHaveLength(0)
  })

  it('replaces a client and keeps the stored secret when none is typed', async () => {
    const calls = setup('/mcp-servers/oauth-clients')
    await userEvent.click(await screen.findByRole('button', { name: 'Replace the client of https://as.example.com' }))
    const form = screen.getByRole('form', { name: 'Replace the OAuth client of https://as.example.com' })
    expect(within(form).getByLabelText('Issuer')).toBeDisabled()
    expect(within(form).getByLabelText('Client secret')).toHaveValue('')
    expect(within(form).getByLabelText('Client secret')).toHaveAccessibleDescription(/A secret is set. Leave empty to keep it./)
    await userEvent.clear(within(form).getByLabelText('Client ID'))
    await userEvent.type(within(form).getByLabelText('Client ID'), 'koinon-2')
    await userEvent.click(within(form).getByRole('button', { name: 'Replace client' }))
    await waitFor(() => expect(calls.replaces).toHaveLength(1))
    expect(calls.replaces[0]).toMatchObject({ id: 'oc-1', clientId: 'koinon-2', auth: ClientAuthMethod.CLIENT_SECRET_BASIC, clientSecret: '' })
  })

  it('shows a refusal, and the secret must be typed again', async () => {
    setup('/mcp-servers/oauth-clients', { failCreate: 'the org already has an OAuth client for this issuer: replace it or delete it' })
    await userEvent.click(await screen.findByRole('button', { name: 'Enter a client' }))
    const form = screen.getByRole('form', { name: 'Enter an OAuth client' })
    await userEvent.type(within(form).getByLabelText('Issuer'), 'https://other.example.com')
    await userEvent.type(within(form).getByLabelText('Client ID'), 'x')
    await userEvent.type(within(form).getByLabelText('Client secret'), secret)
    await userEvent.click(within(form).getByRole('button', { name: 'Save client' }))
    expect(await within(form).findByRole('alert')).toHaveTextContent(/already has an OAuth client.*Type it again/)
    expect(within(form).getByLabelText('Client secret')).toHaveValue('')
  })

  it("says that an OAuth client's issuer and client ID belong to one org when the create is refused", async () => {
    const rule = "an OAuth client's issuer and client ID belong to one org: enter the client ID that the authorization server registered for this org"
    setup('/mcp-servers/oauth-clients', { failCreate: rule })
    await userEvent.click(await screen.findByRole('button', { name: 'Enter a client' }))
    const form = screen.getByRole('form', { name: 'Enter an OAuth client' })
    await userEvent.type(within(form).getByLabelText('Issuer'), 'https://other.example.com')
    await userEvent.type(within(form).getByLabelText('Client ID'), 'x')
    await userEvent.type(within(form).getByLabelText('Client secret'), secret)
    await userEvent.click(within(form).getByRole('button', { name: 'Save client' }))
    expect(await within(form).findByRole('alert')).toHaveTextContent(rule)
  })

  it('confirms before deleting a client', async () => {
    const calls = setup('/mcp-servers/oauth-clients')
    await userEvent.click(await screen.findByRole('button', { name: 'Delete the client of https://as.example.com' }))
    expect(calls.deletes).toHaveLength(0)
    await userEvent.click(screen.getByRole('button', { name: 'Delete client' }))
    await waitFor(() => expect(calls.deletes).toEqual([expect.objectContaining({ id: 'oc-1' })]))
  })

  it('says on the Servers page when a server needs an admin-entered client, and links to the form with the issuer', async () => {
    const calls = setup('/mcp-servers/new', { clients: [] })
    const form = await screen.findByRole('form', { name: 'Connect a remote server' })
    await userEvent.type(within(form).getByLabelText('Name'), 'oauthy')
    await userEvent.type(within(form).getByLabelText('URL'), 'https://oauth.example.com/mcp')
    await userEvent.click(within(form).getByRole('button', { name: 'Connect server' }))
    const link = await within(form).findByRole('link', { name: 'Enter an OAuth client for https://login.example.com' })
    expect(calls.discovered).toEqual(['https://oauth.example.com/mcp'])
    expect(within(form).getByText(/supports neither a client ID metadata document nor dynamic client registration/)).toBeInTheDocument()
    await userEvent.click(link)
    const entry = await screen.findByRole('form', { name: 'Enter an OAuth client' })
    expect(within(entry).getByLabelText('Issuer')).toHaveValue('https://login.example.com')
  })

  it('asks discovery only for the exact OAuth refusal, not for another refusal that names OAuth', async () => {
    const calls = setup('/mcp-servers/new', { clients: [], serverRefusal: 'the OAuth metadata URL is not allowed by the egress policy' })
    const form = await screen.findByRole('form', { name: 'Connect a remote server' })
    await userEvent.type(within(form).getByLabelText('Name'), 'oauthy')
    await userEvent.type(within(form).getByLabelText('URL'), 'https://oauth.example.com/mcp')
    await userEvent.click(within(form).getByRole('button', { name: 'Connect server' }))
    expect(await within(form).findByRole('alert')).toHaveTextContent('egress policy')
    expect(within(form).queryByRole('link', { name: /Enter an OAuth client/ })).toBeNull()
    expect(calls.discovered).toEqual([])
  })
})
