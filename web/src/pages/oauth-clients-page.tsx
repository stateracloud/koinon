// SPDX-License-Identifier: Apache-2.0

import { useQuery } from '@connectrpc/connect-query'
import { Link, useSearch } from '@tanstack/react-router'
import { KeyRoundIcon } from 'lucide-react'
import { useState } from 'react'
import { ConfirmAction } from '@/components/confirm-action'
import { OAuthClientForm } from '@/components/oauth-client-form'
import { RequireAdmin } from '@/components/require-admin'
import { Alert, AlertDescription } from '@/components/ui/alert'
import { Badge } from '@/components/ui/badge'
import { Breadcrumb, BreadcrumbItem, BreadcrumbLink, BreadcrumbList, BreadcrumbPage, BreadcrumbSeparator } from '@/components/ui/breadcrumb'
import { Button } from '@/components/ui/button'
import { EmptyState } from '@/components/ui/empty-state'
import { QueryError } from '@/components/ui/inline-error'
import { PageHeader } from '@/components/ui/page-header'
import { SkeletonRows } from '@/components/ui/skeleton'
import { ClientAuthMethod, McpOAuthClientService, type OAuthClient } from '@/gen/koinon/mcpserver/v1alpha1/oauth_client_pb'
import { useOAuthClientActions } from '@/hooks/use-oauth-client-actions'
import { assertionAudienceLabel, clientAuthLabel } from '@/lib/oauth-clients'
import { useOrg } from '@/lib/org-context'

/**
 * OAuthClientsPage keeps the OAuth clients that an org admin enters for MCP sign-in (#1827; ADR 0096 A6.3 and
 * A6.5): for an authorization server that supports neither a client ID metadata document nor dynamic client
 * registration. Org admins and owners only.
 */
export function OAuthClientsPage() {
  return (
    <div className="mx-auto grid max-w-3xl grid-cols-[minmax(0,1fr)] gap-4">
      <RequireAdmin what="OAuth clients">
        <OAuthClientsContent />
      </RequireAdmin>
    </div>
  )
}

/** Editing is the form on screen: a new client (with an issuer to fill in) or a client to replace. */
type Editing = { kind: 'new'; issuer: string } | { kind: 'replace'; client: OAuthClient } | undefined

function OAuthClientsContent() {
  const { org } = useOrg()
  const orgId = org.orgId
  const { issuer } = useSearch({ strict: false }) as { issuer?: string }
  const list = useQuery(McpOAuthClientService.method.listOAuthClients, { orgId })
  const actions = useOAuthClientActions(orgId)
  const clients = list.data?.clients ?? []
  // A link from the Servers page names the issuer: open the form for it, unless the org has a client for it.
  const [editing, setEditing] = useState<Editing>(() => (issuer ? { kind: 'new', issuer } : undefined))
  const [notice, setNotice] = useState<string>()
  const [refusal, setRefusal] = useState<string>()
  const existing = editing?.kind === 'new' && editing.issuer ? clients.find((c) => c.issuer === editing.issuer) : undefined

  return (
    <>
      <PageHeader
        title="OAuth clients"
        breadcrumb={
          <Breadcrumb>
            <BreadcrumbList>
              <BreadcrumbItem>
                <BreadcrumbLink asChild>
                  <Link to="/mcp-servers">MCP servers</Link>
                </BreadcrumbLink>
              </BreadcrumbItem>
              <BreadcrumbSeparator />
              <BreadcrumbItem>
                <BreadcrumbPage>OAuth clients</BreadcrumbPage>
              </BreadcrumbItem>
            </BreadcrumbList>
          </Breadcrumb>
        }
        description={
          <p>
            A remote MCP server can ask each user to sign in with OAuth. Koinon then needs a client at the server&apos;s authorization server. When the authorization server supports neither a client ID metadata document nor
            dynamic client registration, register a client there yourself and enter it here. The org has one client for each issuer.
          </p>
        }
        actions={
          !editing && (
            <Button size="sm" onClick={() => setEditing({ kind: 'new', issuer: '' })}>
              Enter a client
            </Button>
          )
        }
      />
      {notice && <p role="status">{notice}</p>}
      {refusal && (
        <Alert variant="destructive" role="alert">
          <AlertDescription>{refusal}</AlertDescription>
        </Alert>
      )}
      {editing && !existing && (
        <OAuthClientForm
          key={editing.kind === 'replace' ? editing.client.id : `new-${editing.issuer}`}
          client={editing.kind === 'replace' ? editing.client : undefined}
          issuer={editing.kind === 'new' ? editing.issuer : undefined}
          jwksUrl={list.data?.clientJwksUrl ?? ''}
          actions={actions}
          onDone={() => setEditing(undefined)}
          onSaved={(c) => setNotice(`Saved the client of ${c?.issuer ?? 'the issuer'}.`)}
        />
      )}
      {existing && (
        <p role="status">
          The org already has a client for {existing.issuer}. Replace it below.
        </p>
      )}
      <QueryError error={list.error ?? undefined} />
      {list.isPending ? (
        <SkeletonRows label="Loading OAuth clients…" />
      ) : clients.length === 0 ? (
        list.data && <EmptyState icon={KeyRoundIcon} title="No OAuth clients yet." description="Enter a client for an authorization server that needs one." />
      ) : (
        <ul className="grid gap-3" aria-label="OAuth clients">
          {clients.map((c) => (
            <li key={c.id} className="bg-card grid gap-2 rounded-md border p-3 text-sm">
              <div className="flex flex-wrap items-center gap-2">
                <span className="font-mono break-all">{c.issuer}</span>
                <Badge variant="outline">{c.source === 'dcr' ? 'Registered by the gateway' : 'Entered by an admin'}</Badge>
              </div>
              <dl className="grid grid-cols-[max-content_minmax(0,1fr)] gap-x-3 gap-y-1">
                <dt className="text-muted-foreground">Client ID</dt>
                <dd className="font-mono break-all">{c.clientId}</dd>
                <dt className="text-muted-foreground">Client authentication</dt>
                <dd className="font-mono">{clientAuthLabel(c.auth)}</dd>
                <dt className="text-muted-foreground">Client secret</dt>
                <dd>{c.secretSet ? 'Set' : 'None'}</dd>
                {c.auth === ClientAuthMethod.PRIVATE_KEY_JWT && (
                  <>
                    <dt className="text-muted-foreground">Audience</dt>
                    <dd>{assertionAudienceLabel(c.assertionAudience)}</dd>
                    <dt className="text-muted-foreground">Public keys</dt>
                    <dd className="font-mono break-all">{list.data?.clientJwksUrl || 'None: this install has no https public URL'}</dd>
                  </>
                )}
              </dl>
              <div className="flex flex-wrap gap-2">
                {c.source === 'admin' && (
                  <Button variant="outline" size="sm" aria-label={`Replace the client of ${c.issuer}`} onClick={() => {
                      setNotice(undefined)
                      setEditing({ kind: 'replace', client: c })
                    }}
                  >
                    Replace
                  </Button>
                )}
                <ConfirmAction
                  label="Delete"
                  subject={`the client of ${c.issuer}`}
                  consequence="Koinon can no longer sign in at this authorization server with this client."
                  confirmLabel="Delete client"
                  onConfirm={async () => {
                    setRefusal(undefined)
                    await actions.deleteClient(c.id)
                    setNotice(`Deleted the client of ${c.issuer}.`)
                    if (editing?.kind === 'replace' && editing.client.id === c.id) setEditing(undefined)
                  }}
                  onError={setRefusal}
                />
              </div>
            </li>
          ))}
        </ul>
      )}
    </>
  )
}
