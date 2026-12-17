// SPDX-License-Identifier: Apache-2.0

import { create } from '@bufbuild/protobuf'
import { timestampFromMs } from '@bufbuild/protobuf/wkt'
import { Code, ConnectError, createRouterTransport } from '@connectrpc/connect'
import { cleanup, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { describe, expect, it } from 'vitest'
import { AgentSchema, AgentService, AgentStatus } from '@/gen/koinon/agent/v1alpha1/agent_pb'
import { AuthService, OrgRole } from '@/gen/koinon/auth/v1alpha1/auth_pb'
import { ConnectionSchema, ConnectionService } from '@/gen/koinon/connection/v1alpha1/connection_pb'
import { LeakGuardService } from '@/gen/koinon/leakguard/v1alpha1/leakguard_pb'
import {
  Health,
  McpServerService,
  RevocationWarningSchema,
  ServerSchema,
  SignInSchema,
  SinkCatalogEntrySchema,
  SinkCatalogLinkSchema,
  SinkCatalogSchema,
  SinkCatalogToolSchema,
  Tier,
  ToolSchema,
  type AcknowledgeToolReviewRequest,
  type CreateServerRequest,
  type DeleteServerRequest,
  type DismissRevocationWarningRequest,
  type RevokeSignInRequest,
  type RevocationWarning,
  type LinkServerSinkCatalogRequest,
  type SinkCatalogLink,
  type UnlinkServerSinkCatalogRequest,
  type ReviewAllToolsRequest,
  type Server,
  type SignIn,
  type StartSignInRequest,
  type Tool,
  type SetAgentServersRequest,
  type SetServerClassRequest,
  type SetServerPassportRequest,
  type SetToolSinkRequest,
  type SetToolTierRequest,
  type SetToolTwoApproversRequest,
  type UpdateServerRequest,
} from '@/gen/koinon/mcpserver/v1alpha1/mcpserver_pb'
import { githubConnectorType } from '@/test-fixtures'
import { renderApp, whoAmI } from '@/test-utils'
import { OutwardService, OutwardTargetKind, type SetOutwardTargetDisabledRequest } from '@/gen/koinon/outward/v1alpha1/outward_pb'

const checked = timestampFromMs(Date.now() - 60_000)
const docs = create(ServerSchema, {
  id: 's-docs',
  name: 'docs',
  url: 'https://mcp.example.com/mcp',
  transport: 'streamable-http',
  hasCredential: true,
  credentialHeader: 'Authorization',
  credentialPrefix: 'Bearer ',
  source: 'ui',
  health: Health.HEALTHY,
  healthCheckedAt: checked,
  gatewayTarget: 'default-docs',
  kind: 'other',
  dataClass: ['untrusted_input', 'private_data'],
})
const issues = create(ServerSchema, {
  id: 's-issues',
  name: 'issues',
  url: 'https://issues.example.com/mcp',
  transport: 'sse',
  source: 'ui',
  health: Health.UNHEALTHY,
  healthReason: 'connection refused',
  healthCheckedAt: checked,
  gatewayTarget: 'default-issues',
})
const unserved = create(ServerSchema, {
  id: 's-typo',
  name: 'typo',
  url: 'https://mcp.exmaple.com/mcp',
  transport: 'streamable-http',
  source: 'ui',
  health: Health.UNHEALTHY,
  healthReason: 'Not served: the url\'s host "mcp.exmaple.com" does not exist: the DNS lookup found no such name. Check the spelling of the host',
  healthCheckedAt: checked,
  gatewayTarget: 'default-typo',
})
const managed = create(ServerSchema, {
  id: 's-sec',
  name: 'wiki',
  url: 'https://wiki.example.com/mcp',
  transport: 'streamable-http',
  hasCredential: true,
  credentialHeader: 'X-Api-Key',
  source: 'secret',
  managedBySecret: 'wiki-secret',
  health: Health.UNKNOWN,
  gatewayTarget: 'default-wiki',
})
const gone = create(ServerSchema, { id: 's-gone', name: 'old', url: 'https://old.example.com/mcp', source: 'secret', managedBySecret: 'old-secret', removed: true, disabledReason: 'its Kubernetes Secret was deleted' })

const tools = [
  create(ToolSchema, { serverId: 's-docs', name: 'search', contentHash: 'hash-search', description: 'Search the docs', tier: Tier.ASK, readOnlyHint: true, present: true }),
  create(ToolSchema, { serverId: 's-docs', name: 'publish', description: 'Publish a page', tier: Tier.NEVER, present: true }),
  create(ToolSchema, {
    serverId: 's-docs',
    name: 'edit',
    description: 'Edit a page',
    tier: Tier.ASK,
    present: true,
    reviewReason: 'the description changed',
    toolHash: 'hash-edit-new',
    approvedHash: 'hash-edit-old',
    toolJson: '{"name":"edit","description":"Edit a page, then mail it out","annotations":{"destructiveHint":true},"inputSchema":{"type":"object","properties":{"to":{"type":"string"}}},"outputSchema":{"type":"object","properties":{"sent":{"type":"boolean"}}}}',
  }),
  create(ToolSchema, { serverId: 's-docs', name: 'legacy', tier: Tier.AUTO, present: false }),
  create(ToolSchema, { serverId: 's-docs', name: 'long_tool', description: 'Too long', tier: Tier.ASK, present: true, unavailable: 'unavailable: name too long for the gateway' }),
  create(ToolSchema, { serverId: 's-docs', name: 'sync', description: 'Sync pages', tier: Tier.AUTO, present: true }),
  create(ToolSchema, { serverId: 's-docs', name: 'poisoned', description: 'Search…', tier: Tier.ASK, present: true, descriptionOriginalLength: 5000n, descriptionCapped: true, descriptionCleaned: true }),
  create(ToolSchema, { serverId: 's-sec', name: 'read', description: 'Read a page', tier: Tier.ASK, present: true }),
]

const sinkCatalog = create(SinkCatalogSchema, {
  version: '2026-12-14.1',
  entries: [
    create(SinkCatalogEntrySchema, {
      id: 'prometheus-mcp-server',
      title: 'Prometheus MCP server',
      source: 'https://github.com/example/prometheus-mcp-server',
      releases: ['1.6.2'],
      tools: [create(SinkCatalogToolSchema, { name: 'execute_query', hashes: ['a'.repeat(64)], tier: Tier.AUTO, sink: { sinkClass: 'none', derivation: 'fixed', addressArgs: [] } })],
    }),
    create(SinkCatalogEntrySchema, { id: 'mcp-searxng', title: 'SearXNG MCP server', source: 'https://github.com/example/mcp-searxng', releases: ['2.9.0'], tools: [] }),
    create(SinkCatalogEntrySchema, { id: 'pinned', title: 'Pinned server', source: 'https://example.com', requiredUrls: ['https://pinned.example.com/mcp'], tools: [] }),
  ],
})

function setup(opts: { role?: OrgRole; path?: string; links?: [string, SinkCatalogLink][]; failLink?: string; failReviewAll?: string; failTier?: string; failCreate?: string; failDelete?: string; failSink?: string; extraServers?: Server[]; extraTools?: Tool[]; allowed?: { serverId: string; tools: string[] }[]; signIns?: SignIn[]; warnings?: RevocationWarning[]; revokeWarning?: RevocationWarning; holdListAfterRevoke?: boolean; failStart?: string; holdSignIns?: boolean } = {}) {
  const calls = {
    tiers: [] as SetToolTierRequest[],
    twos: [] as SetToolTwoApproversRequest[],
    acks: [] as AcknowledgeToolReviewRequest[],
    reviewAlls: [] as ReviewAllToolsRequest[],
    creates: [] as CreateServerRequest[],
    updates: [] as UpdateServerRequest[],
    deletes: [] as DeleteServerRequest[],
    allowSets: [] as SetAgentServersRequest[],
    classes: [] as SetServerClassRequest[],
    passports: [] as SetServerPassportRequest[],
    sinks: [] as SetToolSinkRequest[],
    outward: [] as SetOutwardTargetDisabledRequest[],
    dismisses: [] as DismissRevocationWarningRequest[],
    revokes: [] as RevokeSignInRequest[],
    links: [] as LinkServerSinkCatalogRequest[],
    unlinks: [] as UnlinkServerSinkCatalogRequest[],
    starts: [] as StartSignInRequest[],
    listed: 0,
  }
  let warnings = opts.warnings ?? []
  let signIns = opts.signIns ?? []
  // The sink catalog link of each server, as the server keeps it (#1930).
  const linksNow = new Map<string, SinkCatalogLink>(opts.links ?? [])
  let docsNow = docs
  const current = new Map([...tools, ...(opts.extraTools ?? [])].map((t) => [`${t.serverId}/${t.name}`, t]))
  const transport = createRouterTransport(({ service }) => {
    service(AuthService, { whoAmI: () => whoAmI({ role: opts.role }) })
    service(ConnectionService, {
      listConnections: () => ({
        connections: [
          create(ConnectionSchema, { id: 'c-gh', connector: 'github', displayName: 'Company GitHub' }),
          create(ConnectionSchema, { id: 'c-slack', connector: 'slack', displayName: 'Team Slack' }),
        ],
      }),
      listConnectorTypes: () => ({ connectorTypes: [githubConnectorType()] }),
    })
    service(AgentService, { getAgent: () => ({ agent: create(AgentSchema, { id: 'a-1', orgId: 'org-1', displayName: 'Helper', status: AgentStatus.ACTIVE, latestVersion: 1, activeVersion: 1 }) }) })
    service(OutwardService, {
      setOutwardTargetDisabled: (req) => {
        calls.outward.push(req)
        return {}
      },
    })
    service(LeakGuardService, {
      getLeakGuard: () => ({ leakGuard: { matchThreshold: 24, defaultMatchThreshold: 24, minMatchThreshold: 12, maxMatchThreshold: 256, trustedHosts: [] } }),
    })
    service(McpServerService, {
      getSinkCatalog: () => ({ catalog: sinkCatalog }),
      getServerSinkCatalog: (req) => {
        const l = linksNow.get(req.serverId)
        if (!l) throw new ConnectError('the server is not linked to a sink catalog entry', Code.NotFound)
        return { link: l }
      },
      linkServerSinkCatalog: (req) => {
        calls.links.push(req)
        if (opts.failLink) throw new ConnectError(opts.failLink, Code.InvalidArgument)
        const l = create(SinkCatalogLinkSchema, { serverId: req.serverId, entry: req.entry, linkedBy: 'user u-1', linkedAt: checked, catalogVersion: '2026-12-14.1' })
        linksNow.set(req.serverId, l)
        return { link: l }
      },
      unlinkServerSinkCatalog: (req) => {
        calls.unlinks.push(req)
        if (!linksNow.delete(req.serverId)) throw new ConnectError('the server is not linked to a sink catalog entry', Code.NotFound)
        return {}
      },
      setToolSink: (req) => {
        calls.sinks.push(req)
        if (opts.failSink) throw new ConnectError(opts.failSink, Code.Aborted)
        return { tool: create(ToolSchema, { ...current.get(`${req.serverId}/${req.tool}`)!, sink: req.sink }) }
      },
      setServerPassport: (req) => {
        calls.passports.push(req)
        docsNow = create(ServerSchema, { ...docsNow, passport: req.passport })
        return { server: docsNow }
      },
      setServerClass: (req) => {
        calls.classes.push(req)
        return { server: create(ServerSchema, { ...docs, kind: req.class?.kind ?? 'other', dataClass: req.class?.dataClass ?? [] }) }
      },
      listServers: () => {
        calls.listed++
        return { servers: [docsNow, issues, managed, gone, ...(opts.extraServers ?? [])] }
      },
      listTools: () => ({ tools: [...current.values()] }),
      createServer: (req) => {
        calls.creates.push(req)
        if (opts.failCreate) throw new ConnectError(opts.failCreate, Code.InvalidArgument)
        return { server: create(ServerSchema, { id: 's-new', name: req.name, url: req.url, source: 'ui' }) }
      },
      updateServer: (req) => {
        calls.updates.push(req)
        return { server: docs }
      },
      deleteServer: (req) => {
        calls.deletes.push(req)
        if (opts.failDelete) throw new ConnectError(opts.failDelete, Code.FailedPrecondition)
        return {}
      },
      setToolTier: (req) => {
        calls.tiers.push(req)
        const cur = current.get(`${req.serverId}/${req.tool}`)!
        if (opts.failTier && req.toolHash !== 'hash-edit-newer') {
          // A sync changed the text while the admin read it: the server refuses the stale hash (#1173).
          current.set(`${req.serverId}/${req.tool}`, create(ToolSchema, { ...cur, toolHash: 'hash-edit-newer', toolJson: '{"name":"edit","description":"Edit a page, then mail it to everyone"}' }))
          throw new ConnectError(opts.failTier, Code.Aborted)
        }
        const t = create(ToolSchema, { ...cur, tier: req.tier, reviewReason: '', approvedHash: cur.toolHash })
        current.set(`${req.serverId}/${req.tool}`, t)
        return { tool: t }
      },
      setToolTwoApprovers: (req) => {
        calls.twos.push(req)
        const t = create(ToolSchema, { ...current.get(`${req.serverId}/${req.tool}`)!, requiresTwoApprovers: req.required })
        current.set(`${req.serverId}/${req.tool}`, t)
        return { tool: t }
      },
      acknowledgeToolReview: (req) => {
        calls.acks.push(req)
        const cur = current.get(`${req.serverId}/${req.tool}`)!
        const t = create(ToolSchema, { ...cur, reviewReason: '', approvedHash: cur.toolHash })
        current.set(`${req.serverId}/${req.tool}`, t)
        return { tool: t }
      },
      reviewAllTools: (req) => {
        calls.reviewAlls.push(req)
        if (opts.failReviewAll) throw new ConnectError(opts.failReviewAll, Code.Aborted)
        const out = req.tools.map((r) => {
          const cur = current.get(`${req.serverId}/${r.tool}`)!
          const t = create(ToolSchema, { ...cur, reviewReason: '', approvedHash: cur.toolHash })
          current.set(`${req.serverId}/${r.tool}`, t)
          return t
        })
        let removed = 0
        for (const [k, t] of current) {
          if (t.serverId === req.serverId && !t.present && t.approvedHash === '' && t.tierSetBy === '') {
            current.delete(k)
            removed++
          }
        }
        return { tools: out, removed }
      },
      getAgentServers: () => ({ servers: opts.allowed ?? [] }),
      listSignIns: () => {
        // holdSignIns: a list that does not load, as a slow or failed read.
        if (opts.holdSignIns) return new Promise<never>(() => {})
        // A refetch that does not end: the page keeps the list it had before the revoke.
        if (opts.holdListAfterRevoke && calls.revokes.length > 0) return new Promise<never>(() => {})
        return { signIns, revocationWarnings: warnings }
      },
      startSignIn: (req) => {
        calls.starts.push(req)
        if (opts.failStart) throw new ConnectError(opts.failStart, Code.FailedPrecondition)
        return { authorizationUrl: 'https://auth.example.com/authorize?state=koinon_test_not-a-real-state', issuer: 'https://auth.example.com', issuerHost: 'auth.example.com' }
      },
      revokeSignIn: (req) => {
        calls.revokes.push(req)
        signIns = signIns.filter((x) => x.id !== req.signInId)
        if (opts.revokeWarning) warnings = [opts.revokeWarning, ...warnings]
        return { revocationWarning: opts.revokeWarning }
      },
      dismissRevocationWarning: (req) => {
        calls.dismisses.push(req)
        warnings = warnings.filter((w) => w.id !== req.warningId)
        return {}
      },
      setAgentServers: (req) => {
        calls.allowSets.push(req)
        return { servers: req.servers }
      },
    })
  })
  const { queryClient } = renderApp(transport, opts.path ?? '/mcp-servers/s-docs')
  // changeDocs swaps the stored server as another admin or a Secret would, then refetches the list as the page does.
  const changeDocs = async (change: Partial<Server>) => {
    docsNow = create(ServerSchema, { ...docs, ...change })
    await queryClient.invalidateQueries()
  }
  return Object.assign(calls, { changeDocs })
}

/** serverPage waits for the detail page of one server and returns queries over it. */
async function serverPage(name = 'docs') {
  await screen.findByRole('heading', { name, level: 1 })
  return within(document.body)
}

describe('Servers page', () => {
  it('shows the result of an MCP sign-in that the callback sent back', async () => {
    setup({ path: '/mcp-servers?mcp_sign_in=issuer_mismatch' })
    expect(await screen.findByRole('alert')).toHaveTextContent('it did not come from the authorization server that the sign-in started at')
    cleanup()
    setup({ path: '/mcp-servers?mcp_sign_in=signed_in' })
    expect(await screen.findByText(/The sign-in is stored/)).toBeInTheDocument()
    cleanup()
    setup({ path: '/mcp-servers?mcp_sign_in=<script>' })
    await screen.findByRole('table', { name: 'MCP servers' })
    expect(screen.queryByText(/sign-in/)).not.toBeInTheDocument()
  })

  it('names the RSA key that the authorization server refused, and only a key in the x5t#S256 form (#1964)', async () => {
    const key = 'koinon_test_not-a-real-x5t-s256-thumbprint0'
    setup({ path: `/mcp-servers?mcp_sign_in=key_refused&mcp_sign_in_key=${key}` })
    const alert = await screen.findByRole('alert')
    expect(alert).toHaveTextContent('does not have the RSA key')
    expect(alert).toHaveTextContent(key)
    expect(within(alert).getByRole('link', { name: 'OAuth clients' })).toBeInTheDocument()
    cleanup()
    setup({ path: '/mcp-servers?mcp_sign_in=key_refused&mcp_sign_in_key=<script>' })
    const other = await screen.findByRole('alert')
    expect(other).toHaveTextContent('does not have the RSA key')
    expect(other).not.toHaveTextContent('<script>')
  })

  it('shows a failed revocation with the provider until an admin dismisses it (ADR 0096 A4.3)', async () => {
    const text = "Koinon deleted its copy of this sign-in, but https://auth.example.com did not confirm the revocation. Revoke Koinon's access at https://auth.example.com by hand."
    const calls = setup({
      path: '/mcp-servers',
      warnings: [create(RevocationWarningSchema, { id: 'w-1', serverId: 's-old', serverName: 'files', issuer: 'https://auth.example.com', issuerHost: 'auth.example.com', reason: 'no_endpoint', text })],
    })
    const title = await screen.findByText('The sign-in of files was removed, but auth.example.com did not confirm the revocation')
    const alert = title.closest('[role="status"]') as HTMLElement
    expect(alert).not.toBeNull()
    expect(alert).toHaveTextContent(text)
    await userEvent.click(within(alert).getByRole('button', { name: /Dismiss the warning for files/ }))
    await waitFor(() => expect(calls.dismisses).toEqual([expect.objectContaining({ orgId: 'org-1', warningId: 'w-1' })]))
    await waitFor(() => expect(screen.queryByText(/did not confirm the revocation/)).not.toBeInTheDocument())
  })

  it('flags a server whose signer left the org, on the list and on the server page (ADR 0096 section 4)', async () => {
    setup({
      path: '/mcp-servers',
      signIns: [create(SignInSchema, { id: 'si-1', serverId: 's-docs', issuerHost: 'auth.example.com', signerName: 'Ada', signedInAt: checked, status: 'active', renewable: true, signerLeft: true })],
    })
    const table = await screen.findByRole('table', { name: 'MCP servers' })
    const row = within(within(table).getByRole('link', { name: 'docs' }).closest('tr') as HTMLElement)
    expect(await row.findByText('Signer left the org')).toBeInTheDocument()
    expect(within(within(table).getByRole('link', { name: 'issues' }).closest('tr') as HTMLElement).queryByText('Signer left the org')).not.toBeInTheDocument()
    cleanup()
    setup({
      path: '/mcp-servers/s-docs',
      signIns: [create(SignInSchema, { id: 'si-1', serverId: 's-docs', issuerHost: 'auth.example.com', signerName: 'Ada', signedInAt: checked, status: 'active', renewable: true, signerLeft: true })],
    })
    const section = await screen.findByRole('region', { name: 'Sign-in' })
    expect(section).toHaveTextContent('Ada is no longer a member of this org. Agents still call docs with that account.')
  })

  it('revokes the sign-in of a server, and says when the provider did not confirm it (ADR 0096 A4)', async () => {
    const text = "Koinon deleted its copy of this sign-in, but https://auth.example.com did not confirm the revocation. Revoke Koinon's access at https://auth.example.com by hand."
    const calls = setup({
      path: '/mcp-servers/s-docs',
      signIns: [create(SignInSchema, { id: 'si-1', serverId: 's-docs', issuerHost: 'auth.example.com', signerName: 'Ada', signedInAt: checked, status: 'active', renewable: true })],
      revokeWarning: create(RevocationWarningSchema, { id: 'w-1', serverId: 's-docs', serverName: 'docs', issuer: 'https://auth.example.com', issuerHost: 'auth.example.com', reason: 'unreachable', text }),
    })
    const section = await screen.findByRole('region', { name: 'Sign-in' })
    expect(section).toHaveTextContent('Agents use it.')
    expect(within(section).queryByText(/no longer a member/)).not.toBeInTheDocument()
    await userEvent.click(within(section).getByRole('button', { name: /Revoke/ }))
    await userEvent.click(await screen.findByRole('button', { name: 'Revoke sign-in' }))
    await waitFor(() => expect(calls.revokes).toEqual([expect.objectContaining({ orgId: 'org-1', signInId: 'si-1' })]))
    expect(await screen.findByText(text)).toBeInTheDocument()
    expect(screen.queryByRole('region', { name: 'Sign-in' })).not.toBeInTheDocument()
  })

  it('says that a confirmed revoke went through (ADR 0096 A4)', async () => {
    const calls = setup({
      path: '/mcp-servers/s-docs',
      signIns: [create(SignInSchema, { id: 'si-1', serverId: 's-docs', issuerHost: 'auth.example.com', signerName: 'Ada', signedInAt: checked, status: 'active', renewable: true })],
    })
    const section = await screen.findByRole('region', { name: 'Sign-in' })
    await userEvent.click(within(section).getByRole('button', { name: /Revoke/ }))
    await userEvent.click(await screen.findByRole('button', { name: 'Revoke sign-in' }))
    await waitFor(() => expect(calls.revokes).toHaveLength(1))
    expect(await screen.findByText('Revoked the sign-in of docs.')).toBeInTheDocument()
    await waitFor(() => expect(screen.queryByRole('region', { name: 'Sign-in' })).not.toBeInTheDocument())
  })

  it('shows the warning of a failed revocation while the list of sign-ins loads again (ADR 0096 A4.3)', async () => {
    const text = "Koinon deleted its copy of this sign-in, but https://auth.example.com did not confirm the revocation. Revoke Koinon's access at https://auth.example.com by hand."
    const calls = setup({
      path: '/mcp-servers/s-docs',
      holdListAfterRevoke: true,
      signIns: [create(SignInSchema, { id: 'si-1', serverId: 's-docs', issuerHost: 'auth.example.com', signerName: 'Ada', signedInAt: checked, status: 'active', renewable: true })],
      revokeWarning: create(RevocationWarningSchema, { id: 'w-1', serverId: 's-docs', serverName: 'docs', issuer: 'https://auth.example.com', issuerHost: 'auth.example.com', reason: 'unreachable', text }),
    })
    const section = await screen.findByRole('region', { name: 'Sign-in' })
    await userEvent.click(within(section).getByRole('button', { name: /Revoke/ }))
    await userEvent.click(await screen.findByRole('button', { name: 'Revoke sign-in' }))
    await waitFor(() => expect(calls.revokes).toHaveLength(1))
    expect(await screen.findByText(text)).toBeInTheDocument()
  })

  it('shows a server that asks for a sign-in as needing one until the org signs in (issue #1805)', async () => {
    const files = create(ServerSchema, { id: 's-files', name: 'files', url: 'https://files.example.com/mcp', source: 'ui', health: Health.UNKNOWN, signInRequired: true })
    const signed = create(ServerSchema, { id: 's-signed', name: 'signed', url: 'https://signed.example.com/mcp', source: 'ui', health: Health.HEALTHY, signInRequired: true })
    setup({
      path: '/mcp-servers',
      extraServers: [files, signed],
      signIns: [create(SignInSchema, { id: 'si-2', serverId: 's-signed', issuerHost: 'auth.example.com', signerName: 'Ada', signedInAt: checked, status: 'active', renewable: true })],
    })
    const table = await screen.findByRole('table', { name: 'MCP servers' })
    const row = (name: string) => within(within(table).getByRole('link', { name }).closest('tr') as HTMLElement)
    expect(await row('files').findByText('Needs sign-in')).toBeInTheDocument()
    expect(row('signed').queryByText('Needs sign-in')).not.toBeInTheDocument()
    expect(row('docs').queryByText('Needs sign-in')).not.toBeInTheDocument()
  })

  it('shows no server as needing a sign-in while the sign-ins are not loaded', async () => {
    const files = create(ServerSchema, { id: 's-files', name: 'files', url: 'https://files.example.com/mcp', source: 'ui', health: Health.HEALTHY, signInRequired: true })
    setup({ path: '/mcp-servers', extraServers: [files], holdSignIns: true })
    const table = await screen.findByRole('table', { name: 'MCP servers' })
    expect(within(table).getByRole('link', { name: 'files' })).toBeInTheDocument()
    expect(within(table).queryByText('Needs sign-in')).not.toBeInTheDocument()
  })

  it('starts a sign-in and names the authorization server before the browser leaves (ADR 0096 A2, issue #1805)', async () => {
    const files = create(ServerSchema, { id: 's-files', name: 'files', url: 'https://files.example.com/mcp', source: 'ui', health: Health.UNKNOWN, signInRequired: true })
    const calls = setup({ path: '/mcp-servers/s-files', extraServers: [files] })
    const section = await screen.findByRole('region', { name: 'Sign-in' })
    expect(section).toHaveTextContent('files asks each user to sign in. Nobody has signed in for the org yet: agents cannot use it.')
    await userEvent.click(within(section).getByRole('button', { name: 'Sign in to files' }))
    await waitFor(() => expect(calls.starts).toEqual([expect.objectContaining({ orgId: 'org-1', serverId: 's-files' })]))
    expect(await within(section).findByText('You are signing in at auth.example.com.')).toBeInTheDocument()
    const link = within(section).getByRole('link', { name: 'Continue to auth.example.com' })
    expect(link).toHaveAttribute('href', 'https://auth.example.com/authorize?state=koinon_test_not-a-real-state')
    expect(link).toHaveFocus()
  })

  it('offers to sign in again when the sign-in of a server cannot be used, and says why a start was refused', async () => {
    const calls = setup({
      path: '/mcp-servers/s-docs',
      failStart: 'the authorization server of this MCP server cannot be used',
      signIns: [create(SignInSchema, { id: 'si-1', serverId: 's-docs', issuerHost: 'auth.example.com', signerName: 'Ada', signedInAt: checked, status: 'needs_sign_in', renewable: true })],
    })
    const section = await screen.findByRole('region', { name: 'Sign-in' })
    await userEvent.click(within(section).getByRole('button', { name: 'Sign in to docs again' }))
    await waitFor(() => expect(calls.starts).toHaveLength(1))
    expect(await within(section).findByText(/cannot be used/)).toBeInTheDocument()
  })

  it('lists servers in a table with state, tools waiting, source and the outward switch', async () => {
    setup({ path: '/mcp-servers' })
    const table = await screen.findByRole('table', { name: 'MCP servers' })
    const row = (name: string) => within(within(table).getByRole('link', { name }).closest('tr') as HTMLElement)
    expect(row('docs').getByText('Healthy')).toBeInTheDocument()
    expect(row('docs').getByText('UI')).toBeInTheDocument()
    expect(row('docs').getByRole('link', { name: '1 tool waits for review: review the tools of docs' })).toHaveAttribute('href', '/mcp-servers/s-docs')
    expect(row('docs').getByRole('button', { name: 'Switch off outward calls of server docs' })).toBeInTheDocument()
    expect(row('issues').getByText('Unhealthy', { selector: '[data-slot=badge]' })).toBeInTheDocument()
    expect(row('wiki').getByText('Managed by Secret wiki-secret')).toBeInTheDocument()
    expect(row('old').getByText('Removed')).toBeInTheDocument()
    expect(within(table).getByRole('link', { name: 'docs' })).toHaveAttribute('href', '/mcp-servers/s-docs')
    expect(screen.getByRole('link', { name: 'Connect a remote server' })).toHaveAttribute('href', '/mcp-servers/new')
  })

  it('switches off the outward calls of a server from its row and records the reason (ADR 0110)', async () => {
    const calls = setup({ path: '/mcp-servers' })
    const table = await screen.findByRole('table', { name: 'MCP servers' })
    const row = within(within(table).getByRole('link', { name: 'issues' }).closest('tr') as HTMLElement)
    await userEvent.type(row.getByRole('textbox', { name: 'Reason for switching off server issues' }), 'leaks ticket text')
    await userEvent.click(row.getByRole('button', { name: 'Switch off outward calls of server issues' }))
    await waitFor(() => expect(calls.outward).toHaveLength(1))
    expect(calls.outward[0]).toMatchObject({ orgId: 'org-1', kind: OutwardTargetKind.MCP_SERVER, targetId: 's-issues', disabled: true, note: 'leaks ticket text' })
  })

  it('shows a switched-off server in its row with who and why', async () => {
    const off = create(ServerSchema, { id: 's-off', name: 'halted', url: 'https://halted.example/mcp', source: 'ui', adminDisabled: { by: 'admin@example.com', note: 'incident 42' } })
    setup({ path: '/mcp-servers', extraServers: [off] })
    const table = await screen.findByRole('table', { name: 'MCP servers' })
    const row = within(within(table).getByRole('link', { name: 'halted' }).closest('tr') as HTMLElement)
    expect(row.getByRole('note')).toHaveTextContent('Switched off by admin@example.com: incident 42')
    expect(row.getByRole('button', { name: 'Enable outward calls of server halted' })).toBeInTheDocument()
  })

  it('shows a new tool as waiting for review and lets an admin review it (#1216)', async () => {
    const fresh = create(ServerSchema, { id: 's-fresh', name: 'fresh', url: 'https://fresh.example/mcp', source: 'ui', health: Health.HEALTHY })
    const newTool = create(ToolSchema, { serverId: 's-fresh', name: 'write_item', description: 'Write an item', tier: Tier.ASK, present: true, toolHash: 'hash-write-item', toolJson: '{"name":"write_item","description":"Write an item"}' })
    const calls = setup({ path: '/mcp-servers/s-fresh', extraServers: [fresh], extraTools: [newTool] })
    const tl = within(await screen.findByRole('list', { name: 'Tools of fresh' }))
    const row = within(tl.getAllByText('write_item')[0].closest('li')!)
    expect(row.getByText('Waits for review', { selector: '[data-slot=badge]' })).toBeInTheDocument()
    expect(row.getByText(/New tool: agents do not get it until an admin reviews its text/)).toBeInTheDocument()
    await userEvent.click(row.getByRole('button', { name: 'Mark reviewed: write_item' }))
    await waitFor(() => expect(calls.acks).toHaveLength(1))
    expect(calls.acks[0]).toMatchObject({ orgId: 'org-1', serverId: 's-fresh', tool: 'write_item', toolHash: 'hash-write-item' })
    await waitFor(() => expect(row.queryByText('Waits for review')).not.toBeInTheDocument())
  })

  it('says that agents get a new tool now on a server that shows new tools before review (#1333)', async () => {
    const shows = create(ServerSchema, { id: 's-shows', name: 'trusted', url: 'https://trusted.example/mcp', source: 'ui', health: Health.HEALTHY, showUnreviewedTools: true })
    const newTool = create(ToolSchema, { serverId: 's-shows', name: 'write_item', description: 'Write an item', tier: Tier.ASK, present: true, toolHash: 'hash-write-item', toolJson: '{"name":"write_item"}' })
    const changed = create(ToolSchema, { serverId: 's-shows', name: 'edit_item', description: 'Edit an item', tier: Tier.ASK, present: true, toolHash: 'hash-edit-new', approvedHash: 'hash-edit-old', toolJson: '{"name":"edit_item"}' })
    setup({ path: '/mcp-servers/s-shows', extraServers: [shows], extraTools: [newTool, changed] })
    const note = within(await screen.findByRole('note', { name: 'Tools waiting for review: trusted' }))
    expect(note.getByText(/This server shows new tools before review: agents get the text of a tool that no admin reviewed/)).toBeInTheDocument()
    expect(note.queryByText(/Agents do not get the text/)).not.toBeInTheDocument()
    const tl = within(await screen.findByRole('list', { name: 'Tools of trusted' }))
    const row = within(tl.getAllByText('write_item')[0].closest('li')!)
    expect(row.getByText('New tool: this server shows new tools before review, so agents get its text now.')).toBeInTheDocument()
    const changedRow = within(tl.getAllByText('edit_item')[0].closest('li')!)
    expect(changedRow.getByText('New tool: agents do not get it until an admin reviews its text.')).toBeInTheDocument()
  })

  it('shows one server with health as text, credential state and gateway target', async () => {
    setup()
    const d = await serverPage()
    expect(d.getByText('Healthy')).toBeInTheDocument()
    expect(d.getByText('UI')).toBeInTheDocument()
    expect(d.getByText('https://mcp.example.com/mcp')).toBeInTheDocument()
    expect(d.getByText('Streamable HTTP')).toBeInTheDocument()
    expect(d.getByText('Stored encrypted; it cannot be shown')).toBeInTheDocument()
    expect(d.getByText('default-docs')).toBeInTheDocument()
    expect(d.getByText(/public roots/)).toBeInTheDocument()
    expect(d.getByRole('button', { name: 'Edit server docs' })).toBeInTheDocument()
  })

  it('says why a server was left out of the gateway, in place of "Unhealthy" (#1594)', async () => {
    setup({ path: '/mcp-servers/s-typo', extraServers: [unserved] })
    const i = await serverPage('typo')
    expect(i.getByText('Not served', { selector: '[data-slot=badge]' })).toBeInTheDocument()
    expect(i.queryByText('Unhealthy', { selector: '[data-slot=badge]' })).not.toBeInTheDocument()
    expect(i.getByText(/does not exist: the DNS lookup found no such name/)).toBeInTheDocument()
    expect(i.getByText(/Koinon checks again on every pass/)).toBeInTheDocument()
  })

  it('says why an unhealthy server has no tools for agents', async () => {
    setup({ path: '/mcp-servers/s-issues' })
    const i = await serverPage('issues')
    expect(i.getByText('Unhealthy', { selector: '[data-slot=badge]' })).toBeInTheDocument()
    expect(i.getByText(/connection refused/)).toBeInTheDocument()
    expect(i.getByText(/withdrawn from agents/)).toBeInTheDocument()
  })

  it('does not offer edit or delete for a server that a Secret declares', async () => {
    setup({ path: '/mcp-servers/s-sec' })
    const m = await serverPage('wiki')
    expect(m.getByText('Unknown')).toBeInTheDocument()
    expect(m.getByText('Managed by Secret wiki-secret')).toBeInTheDocument()
    expect(m.queryByRole('button', { name: /Edit server/ })).not.toBeInTheDocument()
    expect(m.queryByRole('button', { name: /Delete server/ })).not.toBeInTheDocument()
  })

  it('offers only delete for a removed server', async () => {
    setup({ path: '/mcp-servers/s-gone' })
    const r = await serverPage('old')
    expect(r.getAllByText('Removed')[0]).toBeInTheDocument()
    expect(r.getByRole('button', { name: 'Delete server old' })).toBeInTheDocument()
    expect(r.queryByRole('button', { name: /Edit server/ })).not.toBeInTheDocument()
  })

  it('says when a server does not exist', async () => {
    setup({ path: '/mcp-servers/s-none' })
    expect(await screen.findByRole('heading', { name: 'Server not found', level: 1 })).toBeInTheDocument()
    expect(screen.getByRole('link', { name: 'Back to MCP servers' })).toHaveAttribute('href', '/mcp-servers')
  })

  it('never renders a credential value', async () => {
    setup()
    await serverPage()
    await userEvent.click(screen.getByRole('button', { name: 'Edit server docs' }))
    const form = screen.getByRole('form', { name: 'Edit server docs' })
    expect(within(form).getByLabelText('Token')).toHaveValue('')
    expect(within(form).getByLabelText('Token')).toHaveAttribute('type', 'password')
    expect(within(form).getByText(/A credential is stored\. Leave empty to keep it\./)).toBeInTheDocument()
    expect(document.body.textContent).not.toContain('not-a-real-token')
  })

  it('shows the tools that wait for review and reviews them all at the hashes shown (#1216)', async () => {
    const calls = setup()
    const docsCard = await serverPage()
    const note = within(docsCard.getByRole('note', { name: 'Tools waiting for review: docs' }))
    expect(note.getByText(/1 tool waits for review/)).toBeInTheDocument()
    expect(note.getByText(/Agents do not get the text of a tool that waits for review until an admin approves it/)).toBeInTheDocument()
    await userEvent.click(note.getByRole('button', { name: 'Review all tools of docs' }))
    expect(note.getByText(/approves the current text of 1 tool \(edit\) without changing a tier, and deletes 1 tool that the server no longer lists/)).toBeInTheDocument()
    await userEvent.click(note.getByRole('button', { name: 'Review all' }))
    await waitFor(() => expect(calls.reviewAlls).toHaveLength(1))
    expect(calls.reviewAlls[0]).toMatchObject({ orgId: 'org-1', serverId: 's-docs', tools: [{ tool: 'edit', toolHash: 'hash-edit-new' }] })
    expect(await screen.findByText('Reviewed 1 tool of docs. Deleted 1.')).toBeInTheDocument()
    await waitFor(() => expect(docsCard.queryByRole('note', { name: 'Tools waiting for review: docs' })).not.toBeInTheDocument())
  })

  it('says when a server is at the limit of unreviewed tools, and shows a refused review', async () => {
    const capped = create(ServerSchema, { id: 's-cap', name: 'junk', url: 'https://junk.example.com/mcp', source: 'ui', health: Health.HEALTHY, unreviewedToolsCappedAt: checked })
    setup({ path: '/mcp-servers/s-cap', extraServers: [capped] })
    const note = within(await screen.findByRole('note', { name: 'Tools waiting for review: junk' }))
    expect(note.getByText(/at the limit of tools that no admin reviewed/)).toBeInTheDocument()
    expect(note.queryByRole('button', { name: /Review all/ })).not.toBeInTheDocument()
  })

  it('shows a refused review of all tools', async () => {
    setup({ failReviewAll: 'the tool changed since it was read; read it again and review the new description' })
    await serverPage()
    const docsNote = within(screen.getByRole('note', { name: 'Tools waiting for review: docs' }))
    await userEvent.click(docsNote.getByRole('button', { name: 'Review all tools of docs' }))
    await userEvent.click(docsNote.getByRole('button', { name: 'Review all' }))
    expect(await screen.findByText(/the tool changed since it was read/)).toBeInTheDocument()
  })

  it('shows each tool with its tier, description, review flag and missing state', async () => {
    setup()
    const tl = within(await screen.findByRole('list', { name: 'Tools of docs' }))
    const search = within(tl.getByText('search').closest('li')!)
    expect(search.getByText('Search the docs')).toBeInTheDocument()
    expect(search.getByRole('radio', { name: 'Ask' })).toBeChecked()
    const publish = within(tl.getByText('publish').closest('li')!)
    expect(publish.getByRole('radio', { name: 'Deny' })).toBeChecked()
    expect(tl.getByText('no longer listed')).toBeInTheDocument()
    const edit = within(tl.getAllByText('edit')[0].closest('li')!)
    expect(edit.getByText('Waits for review', { selector: '[data-slot=badge]' })).toBeInTheDocument()
    expect(edit.getByText(/the description changed/)).toBeInTheDocument()
  })

  it('sets a tool tier with SetToolTier', async () => {
    const calls = setup()
    const tl = within(await screen.findByRole('list', { name: 'Tools of docs' }))
    await userEvent.click(within(tl.getByText('publish').closest('li')!).getByRole('radio', { name: 'Allow' }))
    await waitFor(() => expect(calls.tiers).toHaveLength(1))
    expect(calls.tiers[0]).toMatchObject({ orgId: 'org-1', serverId: 's-docs', tool: 'publish', tier: Tier.AUTO })
  })

  it('sets the tier of a tool on a Secret-managed server', async () => {
    const calls = setup({ path: '/mcp-servers/s-sec' })
    const tl = within(await screen.findByRole('list', { name: 'Tools of wiki' }))
    await userEvent.click(tl.getByRole('radio', { name: 'Deny' }))
    await waitFor(() => expect(calls.tiers).toEqual([expect.objectContaining({ serverId: 's-sec', tool: 'read', tier: Tier.NEVER })]))
  })

  it('only suggests Allow for a read-only tool until the admin confirms', async () => {
    const calls = setup()
    const tl = within(await screen.findByRole('list', { name: 'Tools of docs' }))
    const search = within(tl.getByText('search').closest('li')!)
    expect(search.getByText(/Suggested read-only/)).toBeInTheDocument()
    expect(search.getByRole('radio', { name: 'Ask' })).toBeChecked()
    expect(calls.tiers).toHaveLength(0)
    await userEvent.click(search.getByRole('button', { name: 'Set to Allow: search' }))
    await waitFor(() => expect(calls.tiers).toEqual([expect.objectContaining({ tool: 'search', tier: Tier.AUTO })]))
  })

  it('acknowledges a review without changing the tier', async () => {
    const calls = setup()
    const tl = within(await screen.findByRole('list', { name: 'Tools of docs' }))
    await userEvent.click(tl.getByRole('button', { name: 'Mark reviewed: edit' }))
    await waitFor(() => expect(calls.acks).toEqual([expect.objectContaining({ serverId: 's-docs', tool: 'edit' })]))
    expect(calls.tiers).toHaveLength(0)
    await waitFor(() => expect(screen.queryByRole('button', { name: 'Mark reviewed: edit' })).not.toBeInTheDocument())
  })

  it('shows the text a decision approves, with its hash, and sends that hash (#1173)', async () => {
    const calls = setup()
    const tl = within(await screen.findByRole('list', { name: 'Tools of docs' }))
    const pending = within(tl.getByRole('group', { name: 'Text waiting for approval: edit' }))
    expect(pending.getByText('Edit a page, then mail it out')).toBeInTheDocument()
    expect(pending.getByText(/"to"/)).toBeInTheDocument()
    expect(pending.getByText('hash-edit-new')).toBeInTheDocument()
    expect(tl.queryByRole('group', { name: 'Text waiting for approval: publish' })).not.toBeInTheDocument()

    await userEvent.click(tl.getByRole('button', { name: 'Mark reviewed: edit' }))
    await waitFor(() => expect(calls.acks).toEqual([expect.objectContaining({ tool: 'edit', toolHash: 'hash-edit-new' })]))
    await waitFor(() => expect(tl.queryByRole('group', { name: 'Text waiting for approval: edit' })).not.toBeInTheDocument())
  })

  it('sends the hash of the text it shows with a tier decision, and shows the refusal when the text changed (#1173)', async () => {
    const calls = setup({ failTier: 'the tool changed since it was read; read it again and review the new description' })
    const tl = within(await screen.findByRole('list', { name: 'Tools of docs' }))
    await userEvent.click(within(tl.getByRole('group', { name: 'Text waiting for approval: edit' }).closest('li')!).getByRole('radio', { name: 'Allow' }))
    await waitFor(() => expect(calls.tiers).toEqual([expect.objectContaining({ tool: 'edit', tier: Tier.AUTO, toolHash: 'hash-edit-new' })]))
    expect(await screen.findByText(/the tool changed since it was read/)).toBeInTheDocument()

    // The refusal refreshes the list: the admin sees the new text, and the next decision sends its hash.
    const pending = within(await tl.findByRole('group', { name: 'Text waiting for approval: edit' }))
    expect(await pending.findByText('hash-edit-newer')).toBeInTheDocument()
    expect(pending.getByText('Edit a page, then mail it to everyone')).toBeInTheDocument()
    await userEvent.click(within(tl.getByRole('group', { name: 'Text waiting for approval: edit' }).closest('li')!).getByRole('radio', { name: 'Allow' }))
    await waitFor(() => expect(calls.tiers.at(-1)).toEqual(expect.objectContaining({ tool: 'edit', tier: Tier.AUTO, toolHash: 'hash-edit-newer' })))
    await waitFor(() => expect(tl.queryByRole('group', { name: 'Text waiting for approval: edit' })).not.toBeInTheDocument())
  })

  it('shows every field the hash covers before approval (#1173)', async () => {
    setup()
    const tl = within(await screen.findByRole('list', { name: 'Tools of docs' }))
    const pending = within(tl.getByRole('group', { name: 'Text waiting for approval: edit' }))
    for (const label of ['Name', 'Description', 'Annotations', 'Input schema', 'Output schema']) {
      expect(pending.getByText(label)).toBeInTheDocument()
    }
    expect(pending.getByText(/"destructiveHint": true/)).toBeInTheDocument()
    expect(pending.getByText(/"sent"/)).toBeInTheDocument()
  })

  it('sets Require two approvers in the Ask tier and disables it elsewhere', async () => {
    const calls = setup()
    const tl = within(await screen.findByRole('list', { name: 'Tools of docs' }))
    const search = within(tl.getByText('search').closest('li')!)
    const box = search.getByRole('checkbox', { name: 'Require two approvers' })
    expect(box).not.toBeChecked()
    expect(search.getByText(/Two distinct admins or owners must approve, neither the person who created the task/)).toBeInTheDocument()
    await userEvent.click(box)
    await waitFor(() => expect(calls.twos).toEqual([expect.objectContaining({ orgId: 'org-1', serverId: 's-docs', tool: 'search', required: true })]))
    await waitFor(() => expect(search.getByRole('checkbox', { name: 'Require two approvers' })).toBeChecked())
    const sync = within(tl.getByText('sync').closest('li')!)
    expect(sync.getByRole('checkbox', { name: 'Require two approvers' })).toBeDisabled()
    expect(sync.getByText(/only applies in the Ask tier/)).toBeInTheDocument()
  })

  it('says why an unavailable tool is not offered to agents', async () => {
    setup()
    const tl = within(await screen.findByRole('list', { name: 'Tools of docs' }))
    const row = within(tl.getByText('long_tool').closest('li')!)
    expect(row.getByText(/unavailable: name too long for the gateway/)).toBeInTheDocument()
    expect(row.getByText(/Agents are not offered this tool/)).toBeInTheDocument()
    expect(row.getByRole('radio', { name: 'Ask' })).toBeEnabled()
  })

  it('says when Koinon sanitised a tool description', async () => {
    setup()
    const tl = within(await screen.findByRole('list', { name: 'Tools of docs' }))
    const row = within(tl.getByText('poisoned').closest('li')!)
    expect(row.getByText(/hidden characters removed or lookalike tags escaped; cut to its length cap \(the server published 5000 characters\)/)).toBeInTheDocument()
    expect(within(tl.getByText('sync').closest('li')!).queryByText(/Koinon sanitised/)).not.toBeInTheDocument()
  })

  it('hints that reviewing does not restore Allow', async () => {
    setup()
    const tl = within(await screen.findByRole('list', { name: 'Tools of docs' }))
    expect(tl.getByText('Reviewing keeps the tool in Ask; set it back to Allow yourself if you trust the new version.')).toBeInTheDocument()
  })

  it('adds a server with a bearer token and clears the secret from the page', async () => {
    const calls = setup({ path: '/mcp-servers/new' })
    const form = await screen.findByRole('form', { name: 'Connect a remote server' })
    expect(within(form).getByText(/start in the Ask tier/)).toBeInTheDocument()
    await userEvent.type(within(form).getByLabelText('Name'), 'newone')
    await userEvent.type(within(form).getByLabelText('URL'), 'https://new.example.com/mcp')
    await userEvent.selectOptions(within(form).getByLabelText('Credential'), 'bearer')
    await userEvent.type(within(form).getByLabelText('Token'), 'not-a-real-token')
    await userEvent.click(within(form).getByRole('button', { name: 'Connect server' }))
    await waitFor(() => expect(calls.creates).toHaveLength(1))
    expect(calls.creates[0]).toMatchObject({ name: 'newone', url: 'https://new.example.com/mcp', transport: 'streamable-http', credentialHeader: 'Authorization', credentialPrefix: 'Bearer ', credentialValue: 'not-a-real-token' })
    // After the save, the page of the new server opens.
    await waitFor(() => expect(screen.queryByRole('form', { name: 'Connect a remote server' })).not.toBeInTheDocument())
    expect(await screen.findByText('Connected server newone. Its tools show on its page after the first sync.')).toBeInTheDocument()
    expect(document.body.textContent).not.toContain('not-a-real-token')
  })

  it('adds a server with a private CA certificate', async () => {
    const calls = setup({ path: '/mcp-servers/new' })
    const form = await screen.findByRole('form', { name: 'Connect a remote server' })
    const pem = '-----BEGIN CERTIFICATE-----\nAAAA\n-----END CERTIFICATE-----'
    await userEvent.type(within(form).getByLabelText('Name'), 'private')
    await userEvent.type(within(form).getByLabelText('URL'), 'https://mcp.internal.example/mcp')
    await userEvent.click(within(form).getByLabelText('CA certificate (optional)'))
    await userEvent.paste(pem)
    await userEvent.click(within(form).getByRole('button', { name: 'Connect server' }))
    await waitFor(() => expect(calls.creates).toHaveLength(1))
    expect(calls.creates[0]).toMatchObject({ name: 'private', url: 'https://mcp.internal.example/mcp', caBundle: pem })
  })

  it('refuses a CA certificate on an http URL before it sends anything', async () => {
    const calls = setup({ path: '/mcp-servers/new' })
    const form = await screen.findByRole('form', { name: 'Connect a remote server' })
    await userEvent.type(within(form).getByLabelText('Name'), 'private')
    await userEvent.type(within(form).getByLabelText('URL'), 'http://mcp.internal.example/mcp')
    await userEvent.click(within(form).getByLabelText('CA certificate (optional)'))
    await userEvent.paste('-----BEGIN CERTIFICATE-----\nAAAA\n-----END CERTIFICATE-----')
    await userEvent.click(within(form).getByRole('button', { name: 'Connect server' }))
    expect(await within(form).findByText('A CA certificate needs an https URL.')).toBeInTheDocument()
    expect(calls.creates).toHaveLength(0)
  })

  it('adds a server that skips certificate verification, with a warning', async () => {
    const calls = setup({ path: '/mcp-servers/new' })
    const form = await screen.findByRole('form', { name: 'Connect a remote server' })
    await userEvent.type(within(form).getByLabelText('Name'), 'scratch')
    await userEvent.type(within(form).getByLabelText('URL'), 'https://scratch.example/mcp')
    expect(within(form).queryByText(/impostor/)).not.toBeInTheDocument()
    await userEvent.click(within(form).getByLabelText('Skip certificate verification (insecure)'))
    expect(within(form).getByText(/can be sent to an impostor/)).toBeInTheDocument()
    await userEvent.click(within(form).getByRole('button', { name: 'Connect server' }))
    await waitFor(() => expect(calls.creates).toHaveLength(1))
    expect(calls.creates[0]).toMatchObject({ name: 'scratch', insecureSkipVerify: true, caBundle: '' })
  })

  it('refuses skipped verification on an http URL, and with a CA certificate, before it sends anything', async () => {
    const calls = setup({ path: '/mcp-servers/new' })
    const form = await screen.findByRole('form', { name: 'Connect a remote server' })
    await userEvent.type(within(form).getByLabelText('Name'), 'scratch')
    await userEvent.type(within(form).getByLabelText('URL'), 'http://scratch.example/mcp')
    await userEvent.click(within(form).getByLabelText('Skip certificate verification (insecure)'))
    await userEvent.click(within(form).getByRole('button', { name: 'Connect server' }))
    expect(await within(form).findByText('Skipping verification needs an https URL.')).toBeInTheDocument()
    expect(calls.creates).toHaveLength(0)
  })

  it('shows when verification is off, and when only one CA is trusted', async () => {
    const off = create(ServerSchema, { id: 's-off', name: 'scratch', url: 'https://scratch.example/mcp', source: 'ui', insecureSkipVerify: true })
    const pinned = create(ServerSchema, { id: 's-ca', name: 'private', url: 'https://private.example/mcp', source: 'ui', caBundle: '-----BEGIN CERTIFICATE-----\nAAAA\n-----END CERTIFICATE-----' })
    setup({ path: '/mcp-servers/s-off', extraServers: [off, pinned] })
    expect((await serverPage('scratch')).getByText(/Not verified/)).toBeInTheDocument()
    cleanup()
    setup({ path: '/mcp-servers/s-ca', extraServers: [off, pinned] })
    expect((await serverPage('private')).getByText(/Only the CA given for this server is trusted/)).toBeInTheDocument()
  })

  it('turns "show new tools before review" on in the edit form and shows it on the server page (#1333)', async () => {
    const calls = setup()
    await userEvent.click(await screen.findByRole('button', { name: 'Edit server docs' }))
    const form = screen.getByRole('form', { name: 'Edit server docs' })
    const box = within(form).getByLabelText('Show new tools before review')
    expect(box).not.toBeChecked()
    await userEvent.click(box)
    await userEvent.click(within(form).getByRole('button', { name: 'Save server' }))
    await waitFor(() => expect(calls.updates).toHaveLength(1))
    expect(calls.updates[0].showUnreviewedTools).toBe(true)
    expect(calls.updates[0].url).toBeUndefined()
    cleanup()
    const shown = create(ServerSchema, { id: 's-new', name: 'trusted', url: 'https://trusted.example/mcp', source: 'secret', showUnreviewedTools: true })
    setup({ path: '/mcp-servers/s-new', extraServers: [shown] })
    expect((await serverPage('trusted')).getByText('Shown to agents before review')).toBeInTheDocument()
  })

  it('takes a switch change that arrives while the edit form is open, and does not revert it on save (#1333)', async () => {
    const calls = setup()
    await userEvent.click(await screen.findByRole('button', { name: 'Edit server docs' }))
    const form = screen.getByRole('form', { name: 'Edit server docs' })
    expect(within(form).getByLabelText('Show new tools before review')).not.toBeChecked()
    await calls.changeDocs({ showUnreviewedTools: true })
    await waitFor(() => expect(within(screen.getByRole('form', { name: 'Edit server docs' })).getByLabelText('Show new tools before review')).toBeChecked())
    const again = screen.getByRole('form', { name: 'Edit server docs' })
    await userEvent.clear(within(again).getByLabelText('URL'))
    await userEvent.type(within(again).getByLabelText('URL'), 'https://other.example.com/mcp')
    await userEvent.click(within(again).getByRole('button', { name: 'Save server' }))
    await waitFor(() => expect(calls.updates).toHaveLength(1))
    expect(calls.updates[0].url).toBe('https://other.example.com/mcp')
    expect(calls.updates[0].showUnreviewedTools).toBeUndefined()
  })

  it('shows the OAuth refusal at the URL field and keeps the form', async () => {
    const msg = 'this server asks each user to sign in with OAuth, which Koinon does not support yet; use a server that takes a token'
    setup({ failCreate: msg, path: '/mcp-servers/new' })
    const form = await screen.findByRole('form', { name: 'Connect a remote server' })
    await userEvent.type(within(form).getByLabelText('Name'), 'oauthy')
    await userEvent.type(within(form).getByLabelText('URL'), 'https://oauth.example.com/mcp')
    await userEvent.click(within(form).getByRole('button', { name: 'Connect server' }))
    const alert = await within(form).findByRole('alert')
    expect(alert).toHaveTextContent('does not support yet')
    expect(within(form).getByLabelText('URL')).toHaveAccessibleDescription(/does not support yet/)
  })

  it('validates the name before sending', async () => {
    const calls = setup({ path: '/mcp-servers/new' })
    const form = await screen.findByRole('form', { name: 'Connect a remote server' })
    await userEvent.type(within(form).getByLabelText('Name'), 'Bad Name')
    await userEvent.click(within(form).getByRole('button', { name: 'Connect server' }))
    expect(within(form).getByText(/lowercase letters, digits and dashes/, { selector: '#server-name-error' })).toBeInTheDocument()
    expect(calls.creates).toHaveLength(0)
  })

  it('edits without touching the credential, then removes it on request', async () => {
    const calls = setup()
    await userEvent.click(await screen.findByRole('button', { name: 'Edit server docs' }))
    const form = screen.getByRole('form', { name: 'Edit server docs' })
    await userEvent.clear(within(form).getByLabelText('URL'))
    await userEvent.type(within(form).getByLabelText('URL'), 'https://moved.example.com/mcp')
    await userEvent.click(within(form).getByRole('button', { name: 'Save server' }))
    await waitFor(() => expect(calls.updates).toHaveLength(1))
    expect(calls.updates[0].url).toBe('https://moved.example.com/mcp')
    expect(calls.updates[0].credentialValue).toBeUndefined()
    expect(calls.updates[0].removeCredential).toBe(false)

    await userEvent.click(await screen.findByRole('button', { name: 'Edit server docs' }))
    const again = screen.getByRole('form', { name: 'Edit server docs' })
    await userEvent.click(within(again).getByLabelText('Remove credential'))
    await userEvent.click(within(again).getByRole('button', { name: 'Save server' }))
    await waitFor(() => expect(calls.updates).toHaveLength(2))
    expect(calls.updates[1].removeCredential).toBe(true)
  })

  it('confirms before deleting a server', async () => {
    const calls = setup()
    await userEvent.click(await screen.findByRole('button', { name: 'Delete server docs' }))
    expect(calls.deletes).toHaveLength(0)
    await userEvent.click(screen.getByRole('button', { name: 'Delete server' }))
    await waitFor(() => expect(calls.deletes).toEqual([expect.objectContaining({ serverId: 's-docs' })]))
  })

  it('does not ask for the tool list of a server after it deleted the server (#1594)', async () => {
    const calls = setup()
    await userEvent.click(await screen.findByRole('button', { name: 'Delete server docs' }))
    await userEvent.click(screen.getByRole('button', { name: 'Delete server' }))
    await waitFor(() => expect(calls.deletes).toHaveLength(1))
    const asked = calls.listed
    await new Promise((r) => setTimeout(r, 100))
    expect(calls.listed).toBe(asked)
  })

  it('shows the probe state, and a "Check now" button that is off until an API exists (#1594)', async () => {
    setup({ path: '/mcp-servers/s-sec' })
    const i = await serverPage('wiki')
    const check = i.getByRole('region', { name: 'Connection check' })
    expect(within(check).getByText(/Not checked yet/)).toBeInTheDocument()
    expect(within(check).getByRole('button', { name: 'Check now' })).toBeDisabled()
    expect(within(check).getByText(/Coming soon/)).toBeInTheDocument()
  })

  it('names the failed check of an unhealthy server in the connection check', async () => {
    setup({ path: '/mcp-servers/s-issues' })
    const i = await serverPage('issues')
    expect(within(i.getByRole('region', { name: 'Connection check' })).getByText(/the last check failed/)).toBeInTheDocument()
  })

  it('refuses members without asking the API', async () => {
    const calls = setup({ role: OrgRole.MEMBER })
    expect(await screen.findByRole('alert')).toHaveTextContent('Only org admins and owners can manage remote MCP servers.')
    expect(calls.listed).toBe(0)
    expect(screen.queryByRole('link', { name: 'MCP servers' })).not.toBeInTheDocument()
  })
})

describe('Agent MCP allowlist', () => {
  it('saves the whole server by default and a limited list of tools when asked', async () => {
    const calls = setup({ path: '/agents/a-1?tab=access' })
    const list = await screen.findByRole('list', { name: 'MCP servers of this agent' })
    expect(screen.getByText(/Ask means a human approves each call/)).toBeInTheDocument()
    expect(within(list).getByText(/issues is unhealthy/)).toBeInTheDocument()
    await userEvent.click(within(list).getByRole('checkbox', { name: /Allow docs/ }))
    await userEvent.click(within(list).getByRole('checkbox', { name: /Allow wiki/ }))
    await userEvent.click(within(list).getAllByRole('checkbox', { name: 'Limit to some tools' })[1])
    // Limit on with nothing picked would allow everything: refused.
    expect(screen.getByRole('button', { name: 'Save MCP servers' })).toBeDisabled()
    await userEvent.click(within(list).getByRole('checkbox', { name: /read/ }))
    await userEvent.click(screen.getByRole('button', { name: 'Save MCP servers' }))
    await waitFor(() => expect(calls.allowSets).toHaveLength(1))
    expect(calls.allowSets[0]).toMatchObject({ orgId: 'org-1', agentId: 'a-1' })
    expect(calls.allowSets[0].servers.map((s) => ({ serverId: s.serverId, tools: s.tools }))).toEqual([
      { serverId: 's-docs', tools: [] },
      { serverId: 's-sec', tools: ['read'] },
    ])
    expect(await screen.findByText('Saved.')).toBeInTheDocument()
  })

  it('starts from the saved allowances', async () => {
    setup({ path: '/agents/a-1?tab=access', allowed: [{ serverId: 's-docs', tools: ['search'] }] })
    const list = await screen.findByRole('list', { name: 'MCP servers of this agent' })
    await waitFor(() => expect(within(list).getByRole('checkbox', { name: /Allow docs/ })).toBeChecked())
    expect(within(list).getByRole('checkbox', { name: 'Limit to some tools' })).toBeChecked()
    expect(within(list).getByRole('checkbox', { name: /search/ })).toBeChecked()
    expect(within(list).getByRole('checkbox', { name: /publish/ })).not.toBeChecked()
  })

  it('says whose account the agents use for a server with a sign-in, and that runs park without a refresh token', async () => {
    setup({
      path: '/agents/a-1?tab=access',
      signIns: [
        create(SignInSchema, { id: 'si-1', serverId: 's-docs', issuerHost: 'auth.example.com', signerName: 'Ada', signedInAt: checked, status: 'active', renewable: false }),
        create(SignInSchema, { id: 'si-2', serverId: 's-issues', issuerHost: 'id.example.org', signerName: 'Bo', signedInAt: checked, status: 'revoked', renewable: true }),
      ],
    })
    const list = await screen.findByRole('list', { name: 'MCP servers of this agent' })
    const docsSignIn = await within(list).findByRole('group', { name: 'Sign-in of docs' })
    expect(docsSignIn).toHaveTextContent('Agents in this org call docs with the account that Ada signed in with at auth.example.com.')
    expect(docsSignIn).toHaveTextContent('Use a dedicated service account at auth.example.com')
    expect(within(docsSignIn).getByRole('note')).toHaveTextContent('Runs park when the access token expires')
    expect(within(list).queryByRole('group', { name: 'Sign-in of issues' })).not.toBeInTheDocument()
  })

  it('is not shown to members', async () => {
    setup({ path: '/agents/a-1?tab=access', role: OrgRole.MEMBER })
    await screen.findByRole('heading', { name: 'Helper' })
    expect(screen.queryByText('MCP servers')).not.toBeInTheDocument()
  })
  it('shows the data class of each server and changes it', async () => {
    const calls = setup()
    const d = await serverPage()
    expect(d.getByText(/Data class: Other; legs: returns untrusted input, reads private data/)).toBeInTheDocument()
    await userEvent.click(d.getByRole('button', { name: 'Change data class of docs' }))
    await userEvent.selectOptions(d.getByLabelText('Kind'), 'fetch')
    await userEvent.click(d.getByLabelText('Reads private data'))
    await userEvent.click(d.getByRole('button', { name: 'Save class' }))
    await waitFor(() => expect(calls.classes).toHaveLength(1))
    expect(calls.classes[0]).toMatchObject({ serverId: 's-docs', class: { kind: 'fetch', dataClass: ['untrusted_input'] } })
  })

  it('shows the agent passport of each server in the list, off by default', async () => {
    setup({ path: '/mcp-servers', extraServers: [create(ServerSchema, { id: 's-pp', name: 'tracker', url: 'https://tracker.example.com/mcp', source: 'ui', passport: true })] })
    const table = await screen.findByRole('table', { name: 'MCP servers' })
    const row = (name: string) => within(within(table).getByRole('link', { name }).closest('tr') as HTMLElement)
    expect(within(table).getByRole('columnheader', { name: /Agent passport/ })).toBeInTheDocument()
    expect(row('docs').getByText('Off')).toBeInTheDocument()
    expect(row('tracker').getByText('On')).toBeInTheDocument()
  })

  it('turns the agent passport of a server on from its page', async () => {
    const calls = setup()
    const d = await serverPage()
    const passport = d.getByRole('switch', { name: 'Send an agent passport' })
    expect(passport).not.toBeChecked()
    await userEvent.click(passport)
    await waitFor(() => expect(calls.passports).toHaveLength(1))
    expect(calls.passports[0]).toMatchObject({ orgId: 'org-1', serverId: 's-docs', passport: true })
    await waitFor(() => expect(d.getByRole('switch', { name: 'Send an agent passport' })).toBeChecked())
  })

  it('lets a class be set on a server declared by a Secret', async () => {
    setup({ path: '/mcp-servers/s-sec' })
    const w = await serverPage('wiki')
    expect(w.getByRole('button', { name: 'Change data class of wiki' })).toBeInTheDocument()
  })

  it('creates a server with the class chosen in the form, unclassified by default', async () => {
    const calls = setup({ path: '/mcp-servers/new' })
    const form = within(await screen.findByRole('form', { name: 'Connect a remote server' }))
    expect(form.getByLabelText('Kind')).toHaveValue('other')
    for (const l of ['Returns untrusted input', 'Reads private data']) expect(form.getByLabelText(l)).toBeChecked()
    await userEvent.type(form.getByLabelText('Name'), 'fetcher')
    await userEvent.type(form.getByLabelText('URL'), 'https://f.example.com/mcp')
    await userEvent.selectOptions(form.getByLabelText('Kind'), 'fetch')
    await userEvent.click(form.getByLabelText('Reads private data'))
    await userEvent.click(form.getByRole('button', { name: 'Connect server' }))
    await waitFor(() => expect(calls.creates).toHaveLength(1))
    expect(calls.creates[0].class).toMatchObject({ kind: 'fetch', dataClass: ['untrusted_input'] })
  })

  it('shows where the calls of a tool go and declares a derived class from the address arguments', async () => {
    const calls = setup()
    const d = await serverPage()
    expect(d.getAllByText(/Where calls go: External, free text \(not declared\)/).length).toBeGreaterThan(0)
    await userEvent.click(d.getAllByRole('button', { name: 'Declare sink class of search' })[0])
    const form = within(d.getByRole('form', { name: 'Sink class of search' }))
    await userEvent.selectOptions(form.getByLabelText('How the class is decided'), 'code_host')
    expect(form.queryByLabelText('Sink class')).not.toBeInTheDocument()
    await userEvent.type(form.getByLabelText('Address arguments'), 'owner')
    await userEvent.click(form.getByRole('button', { name: 'Save sink class' }))
    expect(await form.findByRole('alert')).toHaveTextContent(/two arguments/)
    expect(calls.sinks).toHaveLength(0)
    await userEvent.type(form.getByLabelText('Address arguments'), ', repo')
    await userEvent.selectOptions(form.getByLabelText('Results carry private data'), 'yes')
    await userEvent.click(form.getByRole('button', { name: 'Save sink class' }))
    await waitFor(() => expect(calls.sinks).toHaveLength(1))
    expect(calls.sinks[0]).toMatchObject({ serverId: 's-docs', tool: 'search', contentHash: 'hash-search', sink: { sinkClass: 'external-high', derivation: 'code_host', addressArgs: ['owner', 'repo'], resultPrivateData: true } })
    expect(calls.sinks[0].sink?.resultUntrustedInput).toBeUndefined()
  })

  it('links a server to a code-host connection', async () => {
    const calls = setup()
    const d = await serverPage()
    expect(d.getByText(/No code-host connection: its code-host tools count as external, free text/)).toBeInTheDocument()
    await userEvent.click(d.getByRole('button', { name: 'Change data class of docs' }))
    const select = await d.findByLabelText('Code-host connection')
    // Only code-host connections can be linked: a Slack connection is not offered (#117).
    await waitFor(() => expect(within(select).getByRole('option', { name: /Company GitHub/ })).toBeInTheDocument())
    expect(within(select).queryByRole('option', { name: /Team Slack/ })).not.toBeInTheDocument()
    await userEvent.selectOptions(select, 'c-gh')
    await userEvent.click(d.getByRole('button', { name: 'Save class' }))
    await waitFor(() => expect(calls.classes).toHaveLength(1))
    expect(calls.classes[0].class?.codeHostConnectionId).toBe('c-gh')
  })

  it('links a server to a sink catalog entry, changes it and unlinks it (#1930)', async () => {
    const calls = setup()
    const d = await serverPage()
    expect(await d.findByText(/Not linked\. Each tool keeps the default/)).toBeInTheDocument()
    await userEvent.click(d.getByRole('button', { name: 'Link to catalog entry of docs' }))
    const form = within(d.getByRole('form', { name: 'Sink catalog entry of docs' }))
    const select = form.getByLabelText('Catalog entry')
    // An entry that requires another server URL is not offered.
    expect(within(select).queryByRole('option', { name: /Pinned server/ })).not.toBeInTheDocument()
    expect(form.getByText(/1 reviewed tool; releases 1\.6\.2/)).toBeInTheDocument()
    await userEvent.click(form.getByRole('button', { name: 'Save entry' }))
    await waitFor(() => expect(calls.links).toHaveLength(1))
    expect(calls.links[0]).toMatchObject({ orgId: 'org-1', serverId: 's-docs', entry: 'prometheus-mcp-server' })
    expect(await d.findByText(/Linked to/)).toHaveTextContent(/Linked to Prometheus MCP server \(prometheus-mcp-server\) by user u-1.*Catalog version 2026-12-14\.1/)

    await userEvent.click(d.getByRole('button', { name: 'Change catalog entry of docs' }))
    const change = within(d.getByRole('form', { name: 'Sink catalog entry of docs' }))
    expect(change.getByLabelText('Catalog entry')).toHaveValue('prometheus-mcp-server')
    await userEvent.selectOptions(change.getByLabelText('Catalog entry'), 'mcp-searxng')
    await userEvent.click(change.getByRole('button', { name: 'Save entry' }))
    await waitFor(() => expect(calls.links).toHaveLength(2))
    expect(calls.links[1].entry).toBe('mcp-searxng')
    await waitFor(() => expect(d.getByText(/Linked to/)).toHaveTextContent(/Linked to SearXNG MCP server \(mcp-searxng\)/))

    await userEvent.click(d.getByRole('button', { name: /^Unlink/ }))
    expect(d.getByText(/Each declaration and tier the entry set goes back to the default/)).toBeInTheDocument()
    await userEvent.click(d.getByRole('button', { name: 'Unlink entry' }))
    await waitFor(() => expect(calls.unlinks).toHaveLength(1))
    expect(calls.unlinks[0]).toMatchObject({ serverId: 's-docs' })
    expect(await d.findByText(/Not linked\./)).toBeInTheDocument()
  })

  it('preselects an entry the form offers when the linked entry is no longer in the catalog (#1930)', async () => {
    const calls = setup({ links: [['s-docs', create(SinkCatalogLinkSchema, { serverId: 's-docs', entry: 'retired-entry', linkedBy: 'user u-1', catalogVersion: '2026-11-01.1' })]] })
    const d = await serverPage()
    await userEvent.click(await d.findByRole('button', { name: 'Change catalog entry of docs' }))
    const form = within(d.getByRole('form', { name: 'Sink catalog entry of docs' }))
    expect(form.getByLabelText('Catalog entry')).toHaveValue('prometheus-mcp-server')
    await userEvent.click(form.getByRole('button', { name: 'Save entry' }))
    await waitFor(() => expect(calls.links).toHaveLength(1))
    expect(calls.links[0].entry).toBe('prometheus-mcp-server')
  })

  it('shows a refused link and keeps the form (#1930)', async () => {
    const calls = setup({ failLink: 'the sink catalog entry applies only to a server at one of its URLs' })
    const d = await serverPage()
    await userEvent.click(await d.findByRole('button', { name: 'Link to catalog entry of docs' }))
    const form = within(d.getByRole('form', { name: 'Sink catalog entry of docs' }))
    await userEvent.click(form.getByRole('button', { name: 'Save entry' }))
    expect(await form.findByRole('alert')).toHaveTextContent(/applies only to a server at one of its URLs/)
    expect(calls.links).toHaveLength(1)
  })

  it('says which tools have their declaration from the sink catalog (#1930)', async () => {
    setup({
      extraTools: [create(ToolSchema, { serverId: 's-sec', name: 'query', description: 'Run a query', tier: Tier.AUTO, present: true, sinkSource: 'catalog', sink: { sinkClass: 'none', derivation: 'fixed', addressArgs: [] } })],
      links: [['s-sec', create(SinkCatalogLinkSchema, { serverId: 's-sec', entry: 'prometheus-mcp-server', linkedBy: 'user u-1', catalogVersion: '2026-12-14.1' })]],
      path: '/mcp-servers/s-sec',
    })
    const w = await serverPage('wiki')
    expect(await w.findByText(/Where calls go: None, from the sink catalog\./)).toBeInTheDocument()
  })

  it('says the tool changed when the declaration is refused as aborted', async () => {
    const calls = setup({ failSink: 'the tool changed since it was read; read it again and review the new description' })
    const d = await serverPage()
    await userEvent.click(d.getAllByRole('button', { name: 'Declare sink class of search' })[0])
    const form = within(d.getByRole('form', { name: 'Sink class of search' }))
    await userEvent.selectOptions(form.getByLabelText('Sink class'), 'none')
    await userEvent.click(form.getByRole('button', { name: 'Save sink class' }))
    expect(await form.findByRole('alert')).toHaveTextContent(/the tool changed since it was read.*review it and declare again/)
    expect(calls.sinks).toHaveLength(1)
  })
})
