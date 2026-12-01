// SPDX-License-Identifier: Apache-2.0

import { Badge } from '@/components/ui/badge'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import { Textarea } from '@/components/ui/textarea'

/**
 * AgentEnvironment holds the three settings of the agent environment that the rc.35 mockups show: network access,
 * environment variables and a setup script (#1594, backend in #616). No API exists for them yet, so every field is off
 * and the section says so: a person sees where the setting will be and is not sent to a dead end. It builds no backend.
 */
export function AgentEnvironment() {
  return (
    <section aria-label="Environment" data-slot="agent-environment" className="bg-card grid gap-4 rounded-lg border p-4 text-sm">
      <div className="flex flex-wrap items-center gap-2">
        <h2 className="font-semibold">Environment</h2>
        <Badge variant="secondary">Coming soon</Badge>
      </div>
      <div className="grid gap-1.5">
        <Label htmlFor="agent-network-hosts">Network access</Label>
        <Textarea id="agent-network-hosts" rows={3} disabled placeholder={'api.example.com\n*.example.org'} />
        <p className="text-muted-foreground text-xs">One host pattern per line. A pattern can use a glob, such as *.example.org. A single * allows every host.</p>
      </div>
      <div className="grid gap-1.5">
        <Label htmlFor="agent-env-vars">Environment variables</Label>
        <Textarea id="agent-env-vars" rows={3} disabled placeholder="NAME=value" />
        <p className="text-muted-foreground text-xs">Plain values only. Secrets stay in connections; a sandbox never holds a credential.</p>
      </div>
      <div className="grid gap-1.5">
        <Label htmlFor="agent-setup-script">Setup script</Label>
        <Input id="agent-setup-script" disabled placeholder="Runs once when the sandbox starts" />
      </div>
    </section>
  )
}
