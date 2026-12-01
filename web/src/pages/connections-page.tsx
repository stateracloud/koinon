// SPDX-License-Identifier: Apache-2.0

import { skipToken, useQuery } from '@connectrpc/connect-query'
import { getRouteApi, Link } from '@tanstack/react-router'
import { AddConnection } from '@/components/connection-catalog'
import { HealthBadge, isNotServed } from '@/components/server-tools'
import { GitHubLinks } from '@/components/github-links'
import { Alert, AlertDescription } from '@/components/ui/alert'
import { Badge } from '@/components/ui/badge'
import { ConnectionService, ConnectionStatus } from '@/gen/koinon/connection/v1alpha1/connection_pb'
import { McpServerService } from '@/gen/koinon/mcpserver/v1alpha1/mcpserver_pb'
import { describeError } from '@/lib/api-error'
import { isApprover } from '@/lib/approvals'
import { connectionStatusLabel } from '@/lib/labels'
import { useOrg } from '@/lib/org-context'
import { settingsWidth } from '@/lib/layout'

const route = getRouteApi('/app/org/connections')

/** ConnectionsPage lists the org's connections (ADR 0007). */
export function ConnectionsPage() {
  const { org } = useOrg()
  const list = useQuery(ConnectionService.method.listConnections, { orgId: org.orgId })
  const admin = isApprover(org.role)
  // MCP servers are connections too; only admins may list them.
  const servers = useQuery(McpServerService.method.listServers, admin ? { orgId: org.orgId } : skipToken)
  const { github_link: linkResult } = route.useSearch()

  return (
    <div className={settingsWidth}>
      <div className="flex items-center gap-3">
        <div>
          <h1 className="text-xl font-semibold">Connections</h1>
          <p className="text-muted-foreground text-sm">Apps and services your agents can use. Koinon keeps the credentials; agents never see them.</p>
        </div>
        {admin && (
          <div className="ml-auto">
            <AddConnection />
          </div>
        )}
      </div>
      {list.isError && (
        <Alert variant="destructive" role="alert">
          <AlertDescription>{describeError(list.error).message}</AlertDescription>
        </Alert>
      )}
      {list.isPending ? (
        <p role="status">Loading connections…</p>
      ) : list.data?.connections.length ? (
        <ul className="grid gap-2">
          {list.data.connections.map((c) => (
            <li key={c.id} className="bg-card flex items-center gap-3 rounded-md border p-3">
              <Link to="/connections/$connectionId" params={{ connectionId: c.id }} className="font-medium hover:underline">
                {c.displayName}
              </Link>
              <span className="text-muted-foreground text-sm">{c.connector}</span>
              {c.source === 'secret' && (
                <span className="text-muted-foreground text-sm">{c.removed ? `Removed (Secret ${c.managedBySecret} deleted)` : `Managed by Secret ${c.managedBySecret}`}</span>
              )}
              {c.credentialLostAt && (
                <Badge variant="destructive" className="ml-auto">
                  Credential lost
                </Badge>
              )}
              <Badge variant={c.status === ConnectionStatus.FAILING ? 'destructive' : 'secondary'} className={c.credentialLostAt ? undefined : 'ml-auto'}>
                {connectionStatusLabel(c.status)}
              </Badge>
            </li>
          ))}
        </ul>
      ) : (
        <p className="text-muted-foreground text-sm">
          No connections yet. {admin ? 'Choose Add connection to connect GitHub, Gitea or an MCP server.' : 'An org admin or owner can connect GitHub or Gitea.'}
        </p>
      )}
      {admin && servers.data && servers.data.servers.length > 0 && (
        <section aria-labelledby="mcp-connections" className="grid gap-2">
          <h2 id="mcp-connections" className="text-sm font-semibold">
            MCP servers
          </h2>
          <ul className="grid gap-2" aria-label="MCP servers">
            {servers.data.servers.map((sv) => (
              <li key={sv.id} className="bg-card grid gap-1 rounded-md border p-3">
                <div className="flex items-center gap-3">
                  <Link to="/mcp-servers/$serverId" params={{ serverId: sv.id }} className="font-medium hover:underline">
                    {sv.name}
                  </Link>
                  <span className="text-muted-foreground text-sm">MCP server</span>
                  <span className="ml-auto">
                    <HealthBadge health={sv.health} reason={sv.healthReason} />
                  </span>
                </div>
                {isNotServed(sv) && <p className="text-destructive text-sm">{sv.healthReason}</p>}
              </li>
            ))}
          </ul>
        </section>
      )}
      <GitHubLinks orgId={org.orgId} admin={admin} result={linkResult} hasGitHubConnection={Boolean(list.data?.connections.some((c) => c.connector === 'github'))} />
    </div>
  )
}
