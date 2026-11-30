// SPDX-License-Identifier: Apache-2.0

import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import { checkVariable, type Variable } from './validate'

export interface EnvironmentVariablesProps {
  vars: Variable[]
  onVars: (v: Variable[]) => void
  disabled?: boolean
}

/**
 * EnvironmentVariables edits the non-secret environment variables of an agent's sandbox (ADR 0129). A value
 * that looks like a secret is refused by the server. Credentials stay in the gateway: use a connection.
 */
export function EnvironmentVariables({ vars, onVars, disabled }: EnvironmentVariablesProps) {
  const set = (i: number, patch: Partial<Variable>) => onVars(vars.map((v, j) => (j === i ? { ...v, ...patch } : v)))
  return (
    <div className="grid gap-2">
      <p className="text-muted-foreground text-xs">
        Variables are visible to everyone who can read this page and to the agent. Do not put a key, token or password here: the platform refuses a value that looks like one. Credentials belong
        in a connection.
      </p>
      {vars.map((v, i) => {
        const problem = checkVariable(v)
        return (
          <div key={i} className="grid gap-1">
            <div className="flex items-end gap-2">
              <div className="grid flex-1 gap-1">
                <Label htmlFor={`agent-env-var-name-${i}`}>Name</Label>
                <Input id={`agent-env-var-name-${i}`} value={v.name} disabled={disabled} aria-invalid={problem !== ''} onChange={(e) => set(i, { name: e.target.value })} />
              </div>
              <div className="grid flex-1 gap-1">
                <Label htmlFor={`agent-env-var-value-${i}`}>Value</Label>
                <Input id={`agent-env-var-value-${i}`} value={v.value} disabled={disabled} onChange={(e) => set(i, { value: e.target.value })} />
              </div>
              <Button type="button" variant="ghost" size="sm" disabled={disabled} aria-label={`Remove variable ${v.name || i + 1}`} onClick={() => onVars(vars.filter((_, j) => j !== i))}>
                Remove
              </Button>
            </div>
            {problem && <p className="text-destructive text-xs">{problem}</p>}
          </div>
        )
      })}
      <div>
        <Button type="button" variant="outline" size="sm" disabled={disabled} onClick={() => onVars([...vars, { name: '', value: '' }])}>
          Add variable
        </Button>
      </div>
    </div>
  )
}
