// SPDX-License-Identifier: Apache-2.0

import { createConnectQueryKey, useMutation, useQuery } from '@connectrpc/connect-query'
import { useQueryClient } from '@tanstack/react-query'
import { useState } from 'react'
import { Alert, AlertDescription } from '@/components/ui/alert'
import { Button } from '@/components/ui/button'
import { AgentService, AgentStatus, type Agent, type AgentEnvironment as Env } from '@/gen/koinon/agent/v1alpha1/agent_pb'
import { describeError } from '@/lib/api-error'
import { EnvironmentVariables } from './environment-variables'
import { NetworkAccess } from './network-access'
import { RequestedEntries } from './requested-entries'
import { SetupScript } from './setup-script'
import { checkPattern, checkVariable, maxScript, type Level, type Variable } from './validate'

interface Draft {
  level: Level
  hosts: string[]
  vars: Variable[]
  script: string
}

/** operatorOf is what the operator set: the active rows of source "operator". */
function operatorOf(env: Env): Draft {
  const live = env.entries.filter((e) => e.source === 'operator' && e.state === 'active')
  return {
    level: (env.level || 'default') as Level,
    hosts: live.filter((e) => e.kind === 'network').map((e) => e.host),
    vars: live.filter((e) => e.kind === 'env_var').map((e) => ({ name: e.name, value: e.value })),
    script: live.find((e) => e.kind === 'setup_step')?.command ?? '',
  }
}

/**
 * AgentEnvironment is the agent settings section for the agent's network access, non-secret environment
 * variables and setup script (ADR 0129, issue #616). An admin or owner edits it; it is a setting of the
 * agent, not a new version, and every change is audited. The agent's own requests show below it.
 */
export function AgentEnvironment({ agent }: { agent: Agent }) {
  const queryClient = useQueryClient()
  const res = useQuery(AgentService.method.getAgentEnvironment, { orgId: agent.orgId, agentId: agent.id })
  const [picked, setPicked] = useState<Partial<Draft>>()
  const refresh = () => queryClient.invalidateQueries({ queryKey: createConnectQueryKey({ schema: AgentService, cardinality: undefined }) })
  const save = useMutation(AgentService.method.setAgentEnvironment, {
    onSuccess: async () => {
      setPicked(undefined)
      await refresh()
    },
  })
  const revoke = useMutation(AgentService.method.revokeAgentEnvironmentEntry, { onSuccess: refresh })
  const decide = useMutation(AgentService.method.decideAgentEnvironmentEntry, { onSuccess: refresh })
  if (res.error) {
    return (
      <Alert variant="destructive" role="alert">
        <AlertDescription>Could not load the environment: {describeError(res.error).message}</AlertDescription>
      </Alert>
    )
  }
  const env = res.data?.environment
  if (!env) return <p role="status">Loading the environment…</p>
  const stored = operatorOf(env)
  const value: Draft = { ...stored, ...picked }
  const ceiling = env.ceiling
  const presets = Object.fromEntries(Object.entries(ceiling?.presets ?? {}).map(([k, v]) => [k, v.hosts]))
  const unrestricted = ceiling?.unrestrictedEnabled ?? false
  const archived = agent.status === AgentStatus.ARCHIVED
  const invalid =
    value.hosts.some((h) => checkPattern(h, unrestricted) !== '') ||
    value.vars.some((v) => checkVariable(v) !== '') ||
    new TextEncoder().encode(value.script).length > maxScript
  const dirty = picked !== undefined && JSON.stringify(value) !== JSON.stringify(stored)
  const busy = save.isPending || revoke.isPending || decide.isPending
  const set = (patch: Partial<Draft>) => setPicked({ ...picked, ...patch })
  const mutationError = save.error ?? revoke.error ?? decide.error
  return (
    <section aria-labelledby="agent-environment-title" className="bg-card grid gap-4 rounded-lg border p-4 text-sm">
      <h2 id="agent-environment-title" className="font-semibold">
        Network access
      </h2>
      <NetworkAccess
        level={value.level}
        onLevel={(level) => set({ level })}
        hosts={value.hosts}
        onHosts={(hosts) => set({ hosts })}
        presets={presets}
        unrestrictedEnabled={unrestricted}
        disabled={archived || busy}
      />
      <h2 className="font-semibold">Environment variables</h2>
      <EnvironmentVariables vars={value.vars} onVars={(vars) => set({ vars })} disabled={archived || busy} />
      <h2 className="font-semibold">Setup script</h2>
      <SetupScript script={value.script} onScript={(script) => set({ script })} disabled={archived || busy} />
      <div className="flex items-center gap-2">
        <Button
          type="button"
          disabled={archived || busy || !dirty || invalid}
          onClick={() =>
            save.mutate({
              orgId: agent.orgId,
              agentId: agent.id,
              level: value.level,
              hosts: value.level === 'off' ? [] : value.hosts,
              env: value.vars.filter((v) => v.name !== '').map((v) => ({ name: v.name, value: v.value })),
              setupScript: value.script,
            })
          }
        >
          Save
        </Button>
        {dirty && (
          <Button type="button" variant="ghost" disabled={busy} onClick={() => setPicked(undefined)}>
            Discard changes
          </Button>
        )}
      </div>
      <p className="text-muted-foreground text-xs">A change applies to the running sandbox at the next reconcile, and the setup runs again in the next new or restored sandbox. Changes are recorded in the audit log.</p>
      {mutationError && (
        <Alert variant="destructive" role="alert">
          <AlertDescription>Could not save: {describeError(mutationError).message}</AlertDescription>
        </Alert>
      )}
      <h2 className="font-semibold">Requests of the agent</h2>
      <RequestedEntries
        entries={env.entries}
        disabled={archived || busy}
        onRevoke={(entryId) => revoke.mutate({ orgId: agent.orgId, agentId: agent.id, entryId })}
        onDecide={(entryId, approve) => decide.mutate({ orgId: agent.orgId, agentId: agent.id, entryId, approve })}
      />
    </section>
  )
}
