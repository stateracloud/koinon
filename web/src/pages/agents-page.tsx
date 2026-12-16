// SPDX-License-Identifier: Apache-2.0

import { createConnectQueryKey, useMutation } from '@connectrpc/connect-query'
import { useQueryClient } from '@tanstack/react-query'
import { Link } from '@tanstack/react-router'
import { useMemo, useState } from 'react'
import { AgentAvatar } from '@/components/agent-avatar'
import { ConfirmAction } from '@/components/confirm-action'
import { AgentActivityBadge, AgentStatusBadge, UnrestrictedNetworkBadge } from '@/components/status-badge'
import { Alert, AlertDescription } from '@/components/ui/alert'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { AgentService, AgentStatus } from '@/gen/koinon/agent/v1alpha1/agent_pb'
import { useAgentSummaries } from '@/hooks/use-agent-summaries'
import { describeError } from '@/lib/api-error'
import { modelText } from '@/lib/agent-model'
import { agentActivity } from '@/lib/agent-status'
import { formatUSD } from '@/lib/cost'
import { isApprover } from '@/lib/approvals'
import { workspaceWidth } from '@/lib/layout'
import { useOrg } from '@/lib/org-context'

/**
 * AgentsPage is the "Agents" item of the sidebar: every agent of the org in one searchable table with its one status,
 * its model and today's spend. A row opens the agent's history; an admin archives an agent from its row.
 */
export function AgentsPage() {
  const { org } = useOrg()
  const queryClient = useQueryClient()
  const list = useAgentSummaries(org.orgId, { all: true })
  const [query, setQuery] = useState('')
  const archive = useMutation(AgentService.method.archiveAgent, {
    onSuccess: () => queryClient.invalidateQueries({ queryKey: createConnectQueryKey({ schema: AgentService, cardinality: undefined }) }),
  })
  const [now] = useState(() => Date.now())
  const rows = useMemo(() => {
    const q = query.trim().toLowerCase()
    return (list.agents ?? []).filter((a) => !q || a.displayName.toLowerCase().includes(q) || a.team.toLowerCase().includes(q))
  }, [list.agents, query])
  const admin = isApprover(org.role)
  return (
    <div className={workspaceWidth}>
      <header className="flex flex-wrap items-center gap-3">
        <h1 className="flex-1 text-xl font-semibold">Agents</h1>
        <Button asChild>
          <Link to="/agents/new">New agent</Link>
        </Button>
      </header>
      <Input type="search" aria-label="Search agents" placeholder="Search agents or teams" value={query} onChange={(e) => setQuery(e.target.value)} className="max-w-sm" />
      {list.isError && (
        <Alert variant="destructive" role="alert">
          <AlertDescription>{describeError(list.error).message}</AlertDescription>
        </Alert>
      )}
      {archive.error && (
        <Alert variant="destructive" role="alert">
          <AlertDescription>Could not archive the agent: {describeError(archive.error).message}</AlertDescription>
        </Alert>
      )}
      {list.isPending ? (
        <p role="status">Loading agents…</p>
      ) : rows.length === 0 ? (
        <p className="text-muted-foreground text-sm">{query ? 'No agent matches.' : 'No agents yet. Create one to start.'}</p>
      ) : (
        <div className="bg-card relative overflow-x-auto rounded-md border">
          <table aria-label="Agents" className="w-full min-w-[720px] text-sm">
            <thead>
              <tr className="text-muted-foreground text-left text-xs">
                <th scope="col" className="px-4 py-2 font-medium">Agent</th>
                <th scope="col" className="px-4 py-2 font-medium">Status</th>
                <th scope="col" className="px-4 py-2 font-medium">Model</th>
                <th scope="col" className="px-4 py-2 font-medium">Team</th>
                <th scope="col" className="px-4 py-2 text-right font-medium">Today</th>
                <th scope="col" className="px-4 py-2 text-right font-medium">
                  <span className="sr-only">Actions</span>
                </th>
              </tr>
            </thead>
            <tbody>
              {rows.map((a) => (
                <tr key={a.agentId} className="border-t">
                  <th scope="row" className="px-4 py-2 text-left font-medium">
                    <span className="flex items-center gap-2">
                      <AgentAvatar agentId={a.agentId} name={a.displayName} />
                      <Link to="/agents/$agentId" params={{ agentId: a.agentId }} className="text-link hover:underline">
                        {a.displayName}
                      </Link>
                    </span>
                  </th>
                  <td className="px-4 py-2">
                    <span className="flex flex-wrap items-center gap-1.5">
                      {a.status === AgentStatus.DRAFT ? <AgentStatusBadge status={a.status} /> : <AgentActivityBadge activity={agentActivity(a, now)} />}
                      {a.unrestrictedNetwork && <UnrestrictedNetworkBadge />}
                    </span>
                  </td>
                  <td className="text-muted-foreground px-4 py-2">{modelText(a.model)}</td>
                  <td className="text-muted-foreground px-4 py-2">{a.team || 'No team'}</td>
                  <td className="px-4 py-2 text-right tabular-nums">{formatUSD(a.spentTodayUsd || '0')}</td>
                  <td className="px-4 py-2 text-right">
                    <span className="inline-flex flex-wrap justify-end gap-2">
                      <Button asChild variant="outline" size="xs">
                        <Link to="/agents/$agentId" params={{ agentId: a.agentId }} search={{ tab: 'settings' }} aria-label={`Edit ${a.displayName}`}>
                          Edit
                        </Link>
                      </Button>
                      {admin && (
                        <ConfirmAction
                          label="Archive"
                          subject={a.displayName}
                          consequence={`${a.displayName} stops and its unfinished runs are canceled. This cannot be undone.`}
                          confirmLabel="Archive agent"
                          onConfirm={() => archive.mutateAsync({ orgId: org.orgId, agentId: a.agentId })}
                        />
                      )}
                    </span>
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      )}
      {list.hasMore && <p className="text-muted-foreground text-sm">Loading more agents…</p>}
    </div>
  )
}
