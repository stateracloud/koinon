// SPDX-License-Identifier: Apache-2.0

import { createConnectQueryKey, useMutation } from '@connectrpc/connect-query'
import { useQueryClient } from '@tanstack/react-query'
import { Alert, AlertDescription } from '@/components/ui/alert'
import { AgentService, AgentStatus, type Agent } from '@/gen/koinon/agent/v1alpha1/agent_pb'
import { describeError } from '@/lib/api-error'

const choices = [
  { value: 'full', label: 'Full', help: 'The agent sees every tool it may call.' },
  {
    value: 'progressive',
    label: 'Progressive',
    help: 'The agent sees two tools: search_tools finds a tool by what it does, and call_tool calls it. Use it when the agent has many tools.',
  },
] as const

/**
 * AgentToolSurface shows and sets the agent's MCP tool surface (ADR 0132, amendment of 2026-12-14 for #1918;
 * #1920). Full lists every tool the agent may call; progressive lists only search_tools and call_tool. A setting
 * of the agent, not a new version; audited. Only an admin or owner can change it.
 */
export function AgentToolSurface({ agent, canEdit }: { agent: Agent; canEdit: boolean }) {
  const queryClient = useQueryClient()
  const save = useMutation(AgentService.method.setAgentToolSurface, {
    onSuccess: () => queryClient.invalidateQueries({ queryKey: createConnectQueryKey({ schema: AgentService, cardinality: undefined }) }),
  })
  const current = agent.toolSurface || 'full'
  const disabled = !canEdit || save.isPending || agent.status === AgentStatus.ARCHIVED
  return (
    <section aria-labelledby="agent-tool-surface-title" className="bg-card grid gap-2 rounded-lg border p-4 text-sm">
      <h2 id="agent-tool-surface-title" className="font-semibold">
        Tool surface
      </h2>
      <fieldset className="grid gap-2" aria-describedby="agent-tool-surface-help" disabled={disabled}>
        <legend className="sr-only">Tool surface</legend>
        {choices.map((c) => (
          <label key={c.value} className="flex items-start gap-2">
            <input
              type="radio"
              name="agent-tool-surface"
              value={c.value}
              checked={current === c.value}
              onChange={() => save.mutate({ orgId: agent.orgId, agentId: agent.id, toolSurface: c.value })}
            />
            <span>
              <span className="font-medium">{c.label}</span>
              <span className="text-muted-foreground block text-xs">{c.help}</span>
            </span>
          </label>
        ))}
      </fieldset>
      <p id="agent-tool-surface-help" className="text-muted-foreground text-xs">
        The agent can always call a tool by its full name. A change applies to the agent&apos;s next tool list and is recorded in the audit log.
        {!canEdit && ' Only an admin or owner can change it.'}
      </p>
      {save.error && (
        <Alert variant="destructive" role="alert">
          <AlertDescription>Could not save: {describeError(save.error).message}</AlertDescription>
        </Alert>
      )}
    </section>
  )
}
