// SPDX-License-Identifier: Apache-2.0

import { useState } from 'react'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import { checkPattern, levelLabels, type Level } from './validate'

/** presetLabel is the name an operator reads on a preset button. */
function presetLabel(name: string): string {
  return name === 'pypi' ? 'PyPI' : name === 'npm' ? 'npm' : name === 'go' ? 'Go' : name === 'mise' ? 'mise' : name === 'github' ? 'GitHub' : name === 'crates' ? 'crates.io' : name
}

export interface NetworkAccessProps {
  level: Level
  onLevel: (l: Level) => void
  hosts: string[]
  onHosts: (h: string[]) => void
  /** presets maps a preset name to the hosts it fills in. */
  presets: Record<string, string[]>
  unrestrictedEnabled: boolean
  disabled?: boolean
}

/**
 * NetworkAccess edits the level and the host pattern list of one agent (ADR 0129). A pattern is an exact
 * host, a *.suffix glob or *. An empty list means no network. Every request still goes through the gateway.
 */
export function NetworkAccess({ level, onLevel, hosts, onHosts, presets, unrestrictedEnabled, disabled }: NetworkAccessProps) {
  const [draft, setDraft] = useState('')
  const problem = draft === '' ? '' : checkPattern(draft.trim(), unrestrictedEnabled)
  const add = (list: string[]) => {
    const next = [...hosts]
    for (const h of list) if (!next.includes(h)) next.push(h)
    onHosts(next)
  }
  return (
    <div className="grid gap-3">
      <div className="grid gap-1.5">
        <Label htmlFor="agent-env-level">Network access level</Label>
        <select
          id="agent-env-level"
          className="border-input bg-background h-9 rounded-md border px-2"
          value={level}
          disabled={disabled}
          onChange={(e) => onLevel(e.target.value as Level)}
        >
          {(Object.keys(levelLabels) as Level[]).map((l) => (
            <option key={l} value={l} disabled={l === 'unrestricted' && !unrestrictedEnabled}>
              {levelLabels[l]}
            </option>
          ))}
        </select>
      </div>
      {level !== 'off' && (
        <>
          <div className="grid gap-1.5">
            <Label htmlFor="agent-env-host">Allowed hosts</Label>
            <ul aria-label="Allowed hosts" className="grid gap-1">
              {hosts.length === 0 && <li className="text-muted-foreground text-xs">None. The agent reaches no host.</li>}
              {hosts.map((h) => (
                <li key={h} className="flex items-center justify-between gap-2 rounded border px-2 py-1">
                  <code>{h}</code>
                  <Button type="button" variant="ghost" size="sm" disabled={disabled} aria-label={`Remove ${h}`} onClick={() => onHosts(hosts.filter((x) => x !== h))}>
                    Remove
                  </Button>
                </li>
              ))}
            </ul>
            <div className="flex gap-2">
              <Input
                id="agent-env-host"
                value={draft}
                placeholder="pypi.org, *.pythonhosted.org or *"
                disabled={disabled}
                aria-invalid={problem !== ''}
                aria-describedby="agent-env-host-help"
                onChange={(e) => setDraft(e.target.value)}
              />
              <Button
                type="button"
                variant="outline"
                disabled={disabled || draft.trim() === '' || problem !== ''}
                onClick={() => {
                  add([draft.trim()])
                  setDraft('')
                }}
              >
                Add host
              </Button>
            </div>
            <p id="agent-env-host-help" className={problem ? 'text-destructive text-xs' : 'text-muted-foreground text-xs'}>
              {problem ||
                'An exact host, a glob such as *.example.org (one or more labels below example.org, not example.org itself), or * for every host. An empty list means no network. GET and HEAD only; every request goes through the gateway.'}
            </p>
          </div>
          <div className="flex flex-wrap items-center gap-2" role="group" aria-label="Presets">
            <span className="text-muted-foreground text-xs">Add a preset:</span>
            {Object.keys(presets)
              .sort()
              .map((name) => (
                <Button key={name} type="button" variant="outline" size="sm" disabled={disabled} onClick={() => add(presets[name])}>
                  {presetLabel(name)}
                </Button>
              ))}
          </div>
          <p role="note" aria-label="Minimum package age" className="text-muted-foreground text-xs">
            For each registry that the agent can reach, pip, uv and npm get a minimum package age of three days: they do not install a
            release that is newer. This setting is advisory. The agent can change or clear it, and only a package proxy can enforce an age.
          </p>
          {hosts.includes('*') && (
            <p role="note" aria-label="Every host" className="text-xs">
              With <code>*</code> the agent can fetch from any public host. The leak guard cannot judge the destination of such a request.
            </p>
          )}
        </>
      )}
    </div>
  )
}
