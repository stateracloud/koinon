// SPDX-License-Identifier: Apache-2.0

import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import type { EnvironmentEntry } from '@/gen/koinon/agent/v1alpha1/agent_pb'
import { entryText } from './validate'

export interface RequestedEntriesProps {
  entries: EnvironmentEntry[]
  onRevoke: (id: string) => void
  onDecide: (id: string, approve: boolean) => void
  disabled?: boolean
}

/**
 * RequestedEntries lists what the agent asked for with the tool environment_request, and the rows an operator
 * set, with their state. A pending row that waits in the approval flow is decided there; one without an
 * approval is decided here. A live row can be revoked at once.
 */
export function RequestedEntries({ entries, onRevoke, onDecide, disabled }: RequestedEntriesProps) {
  const live = entries.filter((e) => e.source === 'request' || e.state === 'pending')
  if (live.length === 0) return <p className="text-muted-foreground text-xs">The agent has not asked for anything.</p>
  return (
    <ul aria-label="Requested by the agent" className="grid gap-1">
      {live.map((e) => (
        <li key={e.id} className="grid gap-1 rounded border px-2 py-1">
          <div className="flex flex-wrap items-center justify-between gap-2">
            <span className="flex items-center gap-2">
              <Badge variant={e.state === 'active' ? 'default' : 'secondary'}>{e.state}</Badge>
              <code>{entryText(e)}</code>
            </span>
            <span className="flex gap-1">
              {e.state === 'pending' && !e.approvalId && (
                <>
                  <Button type="button" size="sm" disabled={disabled} onClick={() => onDecide(e.id, true)}>
                    Approve
                  </Button>
                  <Button type="button" size="sm" variant="outline" disabled={disabled} onClick={() => onDecide(e.id, false)}>
                    Deny
                  </Button>
                </>
              )}
              {e.state === 'pending' && e.approvalId && <span className="text-muted-foreground text-xs">Waits in the approvals.</span>}
              {(e.state === 'active' || e.state === 'pending') && (
                <Button type="button" size="sm" variant="ghost" disabled={disabled} aria-label={`Revoke ${entryText(e)}`} onClick={() => onRevoke(e.id)}>
                  Revoke
                </Button>
              )}
            </span>
          </div>
          {e.purpose && <p className="text-muted-foreground text-xs">Reason given by the agent: {e.purpose}</p>}
          {e.decisionReason && e.state !== 'active' && <p className="text-muted-foreground text-xs">Decision: {e.decisionReason}</p>}
        </li>
      ))}
    </ul>
  )
}
