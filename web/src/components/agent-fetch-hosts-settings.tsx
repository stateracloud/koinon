// SPDX-License-Identifier: Apache-2.0

import { createConnectQueryKey, useMutation, useQuery } from '@connectrpc/connect-query'
import { useQueryClient } from '@tanstack/react-query'
import { Alert, AlertDescription } from '@/components/ui/alert'
import { OrgSettingsService } from '@/gen/koinon/orgsettings/v1alpha1/orgsettings_pb'
import { describeError } from '@/lib/api-error'

/**
 * AgentFetchHostsSettings is where an org admin forbids per-agent fetch hosts (issue #1894, ADR 0091
 * amendment 2026-12-14). It is off by default. When it is on, the leak guard ignores the fetch hosts
 * that an agent's version declares, and an edit cannot propose them. Every change is audited.
 */
export function AgentFetchHostsSettings({ orgId }: { orgId: string }) {
  const queryClient = useQueryClient()
  const query = useQuery(OrgSettingsService.method.getForbidAgentFetchHosts, { orgId })
  const save = useMutation(OrgSettingsService.method.setForbidAgentFetchHosts, {
    onSuccess: () => queryClient.invalidateQueries({ queryKey: createConnectQueryKey({ schema: OrgSettingsService, cardinality: undefined }) }),
  })

  if (query.error) {
    return (
      <Alert variant="destructive" role="alert">
        <AlertDescription>Could not load the fetch host setting: {describeError(query.error).message}</AlertDescription>
      </Alert>
    )
  }
  if (!query.data) return <p role="status">Loading the fetch host setting…</p>
  const on = query.data.on

  return (
    <section aria-labelledby="agent-fetch-hosts" className="bg-card grid gap-2 rounded-lg border p-4 text-sm">
      <h2 id="agent-fetch-hosts" className="font-semibold">
        Fetch hosts of agents
      </h2>
      <label className="flex items-center gap-2">
        <input
          type="checkbox"
          checked={on}
          disabled={save.isPending}
          onChange={(e) => save.mutate({ orgId, on: e.target.checked })}
          aria-describedby="agent-fetch-hosts-help"
        />
        Forbid per-agent fetch hosts
      </label>
      <p id="agent-fetch-hosts-help" className="text-muted-foreground text-xs">
        A person can declare hosts in an agent&apos;s version that the agent may fetch without the both-legs approval of the leak guard. They take effect when an admin or owner
        activates the version. The text match and the byte count still apply to them. An agent cannot ask for these hosts. When this setting is on, Koinon ignores them and an
        edit cannot add them. The org&apos;s fetch-trusted list still applies.
      </p>
      {save.error && (
        <Alert variant="destructive" role="alert">
          <AlertDescription>Could not save: {describeError(save.error).message}</AlertDescription>
        </Alert>
      )}
    </section>
  )
}
