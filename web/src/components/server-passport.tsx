// SPDX-License-Identifier: Apache-2.0

import { useId, useState } from 'react'
import { Alert, AlertDescription } from '@/components/ui/alert'
import { Label } from '@/components/ui/label'
import { Switch } from '@/components/ui/switch'
import type { Server } from '@/gen/koinon/mcpserver/v1alpha1/mcpserver_pb'
import type { McpActions } from '@/hooks/use-mcp-actions'
import { describeError } from '@/lib/api-error'

/**
 * ServerPassport shows whether the gateway sends a server an agent passport with each call (ADR 0073 decision 8) and
 * lets an admin change it. It is off for every server an org connects: a passport names the agent, its run and who
 * asked for the work, so sending it is a choice. Each change is in the audit log.
 */
export function ServerPassport({ server: s, actions }: { server: Server; actions: Pick<McpActions, 'setServerPassport'> }) {
  const id = useId()
  const [pending, setPending] = useState(false)
  const [error, setError] = useState<string>()

  async function set(on: boolean) {
    setPending(true)
    setError(undefined)
    try {
      await actions.setServerPassport(s.id, on)
    } catch (e) {
      setError(describeError(e).message)
    } finally {
      setPending(false)
    }
  }

  return (
    <div className="grid gap-2">
      <div className="flex items-center gap-2">
        <Switch id={id} checked={s.passport} disabled={pending} onCheckedChange={(on) => void set(on)} />
        <Label htmlFor={id}>Send an agent passport</Label>
      </div>
      {error && (
        <Alert variant="destructive" role="alert">
          <AlertDescription>{error}</AlertDescription>
        </Alert>
      )}
    </div>
  )
}
