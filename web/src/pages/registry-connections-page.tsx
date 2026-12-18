// SPDX-License-Identifier: Apache-2.0

import { useQuery } from '@connectrpc/connect-query'
import { PackageIcon } from 'lucide-react'
import { useState } from 'react'
import { ConfirmAction } from '@/components/confirm-action'
import { RegistryConnectionForm } from '@/components/registry-connection-form'
import { RequireAdmin } from '@/components/require-admin'
import { Alert, AlertDescription } from '@/components/ui/alert'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { EmptyState } from '@/components/ui/empty-state'
import { QueryError } from '@/components/ui/inline-error'
import { NativeSelect } from '@/components/ui/native-select'
import { PageHeader } from '@/components/ui/page-header'
import { SkeletonRows } from '@/components/ui/skeleton'
import { AuthService } from '@/gen/koinon/auth/v1alpha1/auth_pb'
import { LoginScheme, RegistryConnectionService, type RegistryConnection } from '@/gen/koinon/registry/v1alpha1/registry_pb'
import { useAllAgents } from '@/hooks/use-all-agents'
import { useRegistryConnectionActions, type RegistryConnectionActions } from '@/hooks/use-registry-connection-actions'
import { describeError } from '@/lib/api-error'
import { useOrg } from '@/lib/org-context'
import { formatLabel, hostPort } from '@/lib/registry-connections'

/**
 * RegistryConnectionsPage keeps the private package registries of the org (ADR 0139 decision 9, #2005): the host,
 * the paths and formats, and a read-only login that only the gateway can read. An agent gets a registry by a grant.
 * Org admins and owners only.
 */
export function RegistryConnectionsPage() {
  return (
    <div className="mx-auto grid max-w-3xl grid-cols-[minmax(0,1fr)] gap-4">
      <RequireAdmin what="package registries">
        <RegistryConnectionsContent />
      </RequireAdmin>
    </div>
  )
}

type Editing = { kind: 'new' } | { kind: 'change'; connection: RegistryConnection } | undefined

function RegistryConnectionsContent() {
  const { org } = useOrg()
  const orgId = org.orgId
  const who = useQuery(AuthService.method.whoAmI, {}, { retry: false })
  const platformAdmin = !!who.data?.platformAdmin
  const list = useQuery(RegistryConnectionService.method.listRegistryConnections, { orgId })
  const agents = useAllAgents(orgId)
  const actions = useRegistryConnectionActions(orgId)
  const connections = list.data?.connections ?? []
  const [editing, setEditing] = useState<Editing>()
  const [notice, setNotice] = useState<string>()
  const [refusal, setRefusal] = useState<string>()
  const agentName = (id: string) => agents.data?.agents.find((a) => a.id === id)?.displayName || id

  return (
    <>
      <PageHeader
        title="Package registries"
        description={
          <>
            <p>
              Add the private registries that the agents of the org download packages from, for example Artifactory or Nexus. The agents run their normal install commands. In a later release, the gateway will add the login to
              each request to the registry, outside the sandbox, so that the agent never holds it. Now, the gateway does
              not add the login.
            </p>
            <p className="mt-2">
              Use a read-only login: a registry can return the login in an answer, and the agent can read every answer. A port other than 443, a private address and a company CA need the platform admin.
            </p>
          </>
        }
        actions={
          !editing && (
            <Button
              size="sm"
              onClick={() => {
                setNotice(undefined)
                setEditing({ kind: 'new' })
              }}
            >
              Add a registry
            </Button>
          )
        }
      />
      <Alert role="note">
        <AlertDescription>The gateway does not use these logins for requests yet. A later release turns them on.</AlertDescription>
      </Alert>
      {notice && <p role="status">{notice}</p>}
      {refusal && (
        <Alert variant="destructive" role="alert">
          <AlertDescription>{refusal}</AlertDescription>
        </Alert>
      )}
      {editing && (
        <RegistryConnectionForm
          key={editing.kind === 'change' ? editing.connection.id : 'new'}
          connection={editing.kind === 'change' ? editing.connection : undefined}
          platformAdmin={platformAdmin}
          actions={actions}
          onDone={() => setEditing(undefined)}
          onSaved={(c) => setNotice(`Saved the registry ${c?.name ?? ''}.`.replace(' .', '.'))}
        />
      )}
      <QueryError error={list.error ?? undefined} />
      {list.isPending ? (
        <SkeletonRows label="Loading package registries…" />
      ) : connections.length === 0 ? (
        list.data && <EmptyState icon={PackageIcon} title="No package registries yet." description="Add a registry to let agents install private packages." />
      ) : (
        <ul className="grid gap-3" aria-label="Package registries">
          {connections.map((c) => (
            <li key={c.id} className="bg-card grid gap-2 rounded-md border p-3 text-sm">
              <div className="flex flex-wrap items-center gap-2">
                <span className="font-semibold">{c.name}</span>
                <span className="font-mono break-all">{hostPort(c)}</span>
                {c.formats.map((f) => (
                  <Badge key={f} variant="outline">
                    {formatLabel(f)}
                  </Badge>
                ))}
              </div>
              <dl className="grid grid-cols-[max-content_minmax(0,1fr)] gap-x-3 gap-y-1">
                <dt className="text-muted-foreground">Paths</dt>
                <dd className={c.pathPrefixes.length ? 'font-mono break-all' : undefined}>{c.pathPrefixes.length ? c.pathPrefixes.join(', ') : 'Every path'}</dd>
                {c.downloadHosts.length > 0 && (
                  <>
                    <dt className="text-muted-foreground">Download hosts</dt>
                    <dd className="font-mono break-all">{c.downloadHosts.join(', ')}</dd>
                  </>
                )}
                {c.goHosts.length > 0 && (
                  <>
                    <dt className="text-muted-foreground">Private Go modules</dt>
                    <dd className="font-mono break-all">{c.goHosts.join(', ')}</dd>
                  </>
                )}
                {c.placeholders.length > 0 && (
                  <>
                    <dt className="text-muted-foreground">Token variables</dt>
                    <dd className="font-mono break-all">{c.placeholders.join(', ')}</dd>
                  </>
                )}
                <dt className="text-muted-foreground">Login</dt>
                <dd>
                  {c.loginLostAt ? (
                    <span className="text-destructive">
                      Lost with a lost gateway key. The gateway gets no login for this registry. Change the registry and enter the {c.loginScheme === LoginScheme.BASIC ? 'password or token' : 'token'} again.
                    </span>
                  ) : c.loginScheme === LoginScheme.BASIC ? (
                    `User ${c.loginUser}, password or token set`
                  ) : (
                    'Token set'
                  )}
                </dd>
              </dl>
              <Grants connection={c} agents={agents.data?.agents.map((a) => ({ id: a.id, name: a.displayName || a.id })) ?? []} agentName={agentName} actions={actions} onError={setRefusal} />
              <div className="flex flex-wrap gap-2">
                <Button
                  variant="outline"
                  size="sm"
                  aria-label={`Change the registry ${c.name}`}
                  onClick={() => {
                    setNotice(undefined)
                    setEditing({ kind: 'change', connection: c })
                  }}
                >
                  Change
                </Button>
                <ConfirmAction
                  label="Remove"
                  subject={`the registry ${c.name}`}
                  consequence="The agents with a grant lose the registry, and Koinon deletes its login."
                  confirmLabel="Remove registry"
                  onConfirm={async () => {
                    setRefusal(undefined)
                    await actions.remove(c.id)
                    setNotice(`Removed the registry ${c.name}.`)
                    if (editing?.kind === 'change' && editing.connection.id === c.id) setEditing(undefined)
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

/** Grants lists the agents that have a grant of the connection, and gives or takes away a grant. */
function Grants({
  connection,
  agents,
  agentName,
  actions,
  onError,
}: {
  connection: RegistryConnection
  agents: { id: string; name: string }[]
  agentName: (id: string) => string
  actions: Pick<RegistryConnectionActions, 'grant' | 'revoke'>
  onError: (m: string) => void
}) {
  const [pick, setPick] = useState('')
  const [pending, setPending] = useState(false)
  const candidates = agents.filter((a) => !connection.agentIds.includes(a.id))
  const selectId = `registry-grant-${connection.id}`
  // run reports a failure with onError and returns whether the action succeeded.
  const run = async (p: Promise<unknown>): Promise<boolean> => {
    setPending(true)
    try {
      await p
      return true
    } catch (e) {
      onError(describeError(e).message)
      return false
    } finally {
      setPending(false)
    }
  }
  return (
    <div className="grid gap-2">
      <p className="text-muted-foreground">Agents</p>
      {connection.agentIds.length === 0 ? (
        <p>No agent has this registry.</p>
      ) : (
        <ul className="flex flex-wrap gap-2" aria-label={`Agents with the registry ${connection.name}`}>
          {connection.agentIds.map((id) => (
            <li key={id} className="flex items-center gap-1 rounded-md border px-2 py-0.5">
              <span>{agentName(id)}</span>
              <Button variant="ghost" size="sm" className="h-6 px-1" disabled={pending} aria-label={`Remove ${agentName(id)} from the registry ${connection.name}`} onClick={() => void run(actions.revoke(connection.id, id))}>
                Remove
              </Button>
            </li>
          ))}
        </ul>
      )}
      {candidates.length > 0 && (
        <div className="flex flex-wrap items-center gap-2">
          <label htmlFor={selectId} className="sr-only">
            Agent to give the registry {connection.name}
          </label>
          <NativeSelect id={selectId} value={pick} onChange={(e) => setPick(e.target.value)} className="w-auto">
            <option value="">Choose an agent</option>
            {candidates.map((a) => (
              <option key={a.id} value={a.id}>
                {a.name}
              </option>
            ))}
          </NativeSelect>
          <Button
            variant="outline"
            size="sm"
            disabled={!pick || pending}
            onClick={() =>
              void run(actions.grant(connection.id, pick)).then((ok) => {
                if (ok) setPick('')
              })
            }
          >
            Give access
          </Button>
        </div>
      )}
    </div>
  )
}
