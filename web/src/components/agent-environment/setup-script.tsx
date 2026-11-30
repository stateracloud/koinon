// SPDX-License-Identifier: Apache-2.0

import { Label } from '@/components/ui/label'
import { Textarea } from '@/components/ui/textarea'
import { maxScript } from './validate'

export interface SetupScriptProps {
  script: string
  onScript: (s: string) => void
  disabled?: boolean
}

/**
 * SetupScript edits the setup script of an agent (ADR 0129 decision 7). It runs once in each new or restored
 * sandbox, after mise install --locked, as the agent user and with the agent's own network rules. It must be
 * safe to run again. It holds no secret.
 */
export function SetupScript({ script, onScript, disabled }: SetupScriptProps) {
  const size = new TextEncoder().encode(script).length
  return (
    <div className="grid gap-1.5">
      <Label htmlFor="agent-env-script">Setup script</Label>
      <Textarea
        id="agent-env-script"
        className="font-mono"
        rows={5}
        value={script}
        disabled={disabled}
        aria-invalid={size > maxScript}
        aria-describedby="agent-env-script-help"
        onChange={(e) => onScript(e.target.value)}
      />
      <p id="agent-env-script-help" className={size > maxScript ? 'text-destructive text-xs' : 'text-muted-foreground text-xs'}>
        {size > maxScript
          ? `The script is ${size} bytes. The limit is ${maxScript}.`
          : 'Runs in each new or restored sandbox, after mise install --locked, as the agent user. It must be safe to run again. The agent reaches only the hosts allowed above. Do not put a secret here.'}
      </p>
    </div>
  )
}
