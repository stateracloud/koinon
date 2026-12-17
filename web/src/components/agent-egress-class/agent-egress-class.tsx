// SPDX-License-Identifier: Apache-2.0

import { createConnectQueryKey, useMutation, useQuery } from '@connectrpc/connect-query'
import { useQueryClient } from '@tanstack/react-query'
import { Alert, AlertDescription } from '@/components/ui/alert'
import { Label } from '@/components/ui/label'
import { Switch } from '@/components/ui/switch'
import { AgentService, AgentStatus, type Agent } from '@/gen/koinon/agent/v1alpha1/agent_pb'
import { describeError } from '@/lib/api-error'
import { kindLabels, reasonText } from './reasons'

/**
 * AgentEgressClass is the agent settings section that shows the listed or open class of the agent, its reasons and
 * the known-host list in effect (ADR 0139 decisions 6 and 7, issue #2004). An org admin can make the agent stricter;
 * the change is audited. No route or policy uses the class yet.
 */
export function AgentEgressClass({ agent }: { agent: Agent }) {
  const queryClient = useQueryClient()
  const res = useQuery(AgentService.method.getAgentEgressClass, { orgId: agent.orgId, agentId: agent.id })
  const setStrict = useMutation(AgentService.method.setAgentEgressClassStrict, {
    onSuccess: () => queryClient.invalidateQueries({ queryKey: createConnectQueryKey({ schema: AgentService, cardinality: undefined }) }),
  })
  if (res.error) {
    return (
      <Alert variant="destructive" role="alert">
        <AlertDescription>Could not load the class: {describeError(res.error).message}</AlertDescription>
      </Alert>
    )
  }
  const c = res.data?.egressClass
  if (!c) return <p role="status">Loading the class…</p>
  const listed = c.class !== 'open'
  const archived = agent.status === AgentStatus.ARCHIVED
  return (
    <section aria-labelledby="agent-egress-class-title" className="bg-card grid gap-3 rounded-lg border p-4 text-sm">
      <h2 id="agent-egress-class-title" className="font-semibold">
        Private data class
      </h2>
      <p data-testid="egress-class">
        <span className="font-medium">{listed ? 'Listed' : 'Open'}</span>
        {c.adminOpened && <span className="text-muted-foreground"> (opened by the unrestricted network level)</span>}
      </p>
      <p className="text-muted-foreground">
        {listed
          ? 'A listed agent has, or can have, private data. Later, it can reach only hosts that are on a list.'
          : 'An open agent has no private data.'}{' '}
        Text and files that a person or a trigger gives the agent do not change the class.
      </p>
      <ul aria-label="Reasons" className="list-disc pl-5">
        {c.reasons.map((r, i) => (
          <li key={`${r.code}-${r.sourceKind}-${r.sourceName}-${i}`}>{reasonText(r)}</li>
        ))}
      </ul>
      <div className="flex items-center gap-2">
        <Switch
          id="agent-egress-class-strict"
          checked={c.strict}
          disabled={archived || setStrict.isPending}
          onCheckedChange={(strict) => setStrict.mutate({ orgId: agent.orgId, agentId: agent.id, strict })}
        />
        <Label htmlFor="agent-egress-class-strict">Always listed</Label>
      </div>
      <p className="text-muted-foreground text-xs">An org admin can make the agent stricter. The change is recorded in the audit log.</p>
      {setStrict.error && (
        <Alert variant="destructive" role="alert">
          <AlertDescription>Could not save: {describeError(setStrict.error).message}</AlertDescription>
        </Alert>
      )}
      <details>
        <summary className="cursor-pointer font-medium">Known hosts ({c.knownHosts.length})</summary>
        <p className="text-muted-foreground mt-2 text-xs">The platform admin sets this list. Each entry is an exact host name with its source.</p>
        <table className="mt-2 w-full text-left text-xs">
          <thead>
            <tr>
              <th className="py-1 pr-2 font-medium">Host</th>
              <th className="py-1 pr-2 font-medium">Kind</th>
              <th className="py-1 font-medium">Source</th>
            </tr>
          </thead>
          <tbody>
            {c.knownHosts.map((h) => (
              <tr key={h.host} className="border-t">
                <td className="py-1 pr-2 font-mono">{h.host}</td>
                <td className="py-1 pr-2">{kindLabels[h.kind] ?? h.kind}</td>
                <td className="text-muted-foreground py-1">{h.source}</td>
              </tr>
            ))}
          </tbody>
        </table>
      </details>
    </section>
  )
}
