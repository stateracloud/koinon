// SPDX-License-Identifier: Apache-2.0

import { Code } from '@connectrpc/connect'
import { createConnectQueryKey, useMutation } from '@connectrpc/connect-query'
import { useQueryClient } from '@tanstack/react-query'
import { useId, useState, type FormEvent } from 'react'
import { MarkdownText } from '@/components/markdown-text'
import { Alert, AlertDescription } from '@/components/ui/alert'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import { Textarea } from '@/components/ui/textarea'
import { AgentService, type Agent } from '@/gen/koinon/agent/v1alpha1/agent_pb'
import { describeError } from '@/lib/api-error'

/**
 * AgentDraftEdit lets an admin or owner, or the member who created a never-activated draft, change
 * the draft's name and instructions before activation (UpdateAgent). The change is based on the
 * latest version, so an edit made at the same time in another tab is refused, not overwritten. The
 * form also holds the declared fetch hosts (#1894). The model, triggers and limits have their own sections.
 */
export function AgentDraftEdit({ agent, canEdit = true }: { agent: Agent; canEdit?: boolean }) {
  const [editing, setEditing] = useState(false)
  const headingId = useId()
  return (
    <section aria-labelledby={headingId} className="bg-card grid gap-2 rounded-lg border p-4 text-sm">
      <div className="flex items-center justify-between gap-2">
        <h2 id={headingId} className="font-semibold">
          {canEdit ? 'Draft instructions' : 'Instructions'}
        </h2>
        {canEdit && !editing && (
          <Button variant="outline" size="sm" onClick={() => setEditing(true)}>
            Edit draft
          </Button>
        )}
      </div>
      {editing ? (
        <EditForm agent={agent} onDone={() => setEditing(false)} />
      ) : agent.instructions ? (
        <MarkdownText text={agent.instructions} className="grid gap-2 break-words" />
      ) : (
        <p className="text-muted-foreground">None.</p>
      )}
    </section>
  )
}

/** hostLines is the hosts of the text, one per line, without blank lines. The server checks each. */
function hostLines(text: string): string[] {
  return text
    .split('\n')
    .map((l) => l.trim())
    .filter((l) => l !== '')
}

function EditForm({ agent, onDone }: { agent: Agent; onDone: () => void }) {
  const id = useId()
  const queryClient = useQueryClient()
  // The version the form was opened on. A refetch can move agent.latestVersion on while the fields
  // still hold the old text; basing the update on the opened version makes the server refuse it.
  const [base] = useState(agent)
  const [name, setName] = useState(base.displayName)
  const [instructions, setInstructions] = useState(base.instructions)
  const [hosts, setHosts] = useState(base.proposedFetchHosts.join('\n'))
  const [touched, setTouched] = useState(false)
  const update = useMutation(AgentService.method.updateAgent, {
    onSuccess: async () => {
      await queryClient.invalidateQueries({ queryKey: createConnectQueryKey({ schema: AgentService, cardinality: undefined }) })
      onDone()
    },
  })
  const problem = name.trim() === '' ? 'Give the agent a name.' : instructions.trim() === '' ? 'Write the instructions.' : undefined

  function submit(e: FormEvent) {
    e.preventDefault()
    setTouched(true)
    if (problem) return
    const paths: string[] = []
    if (name.trim() !== base.displayName) paths.push('display_name')
    if (instructions.trim() !== base.instructions) paths.push('instructions')
    const fetchHosts = hostLines(hosts)
    if (fetchHosts.join('\n') !== base.proposedFetchHosts.join('\n')) paths.push('fetch_hosts')
    if (paths.length === 0) return onDone()
    update.mutate({
      orgId: base.orgId,
      agentId: base.id,
      baseVersion: base.latestVersion,
      definition: { displayName: name.trim(), instructions: instructions.trim(), fetchHosts },
      updateMask: { paths },
    })
  }

  return (
    <form onSubmit={submit} noValidate aria-label="Edit draft" className="grid gap-2">
      <Label htmlFor={`${id}-name`}>Name</Label>
      <Input id={`${id}-name`} value={name} onChange={(e) => setName(e.target.value)} />
      <Label htmlFor={`${id}-instructions`}>Instructions</Label>
      <Textarea id={`${id}-instructions`} rows={8} value={instructions} onChange={(e) => setInstructions(e.target.value)} />
      <Label htmlFor={`${id}-hosts`}>Fetch hosts (one per line)</Label>
      <Textarea id={`${id}-hosts`} rows={3} value={hosts} onChange={(e) => setHosts(e.target.value)} aria-describedby={`${id}-hosts-help`} className="font-mono" />
      <p id={`${id}-hosts-help`} className="text-muted-foreground text-xs">
        Hosts such as docs.example.com, or *.example.com for its subdomains, that the agent may fetch without the both-legs approval of the leak guard. The text match and the byte
        count still apply. An admin or owner makes them take effect by activating the version. The agent cannot change them.
      </p>
      {touched && problem && (
        <p className="text-destructive text-sm" role="alert">
          {problem}
        </p>
      )}
      {update.error && (
        <Alert variant="destructive" role="alert">
          <AlertDescription>
            {describeError(update.error).code === Code.FailedPrecondition
              ? 'Someone changed this draft after you opened the form, or it is no longer a draft. Cancel, read the current version, then edit again.'
              : `Could not save the draft: ${describeError(update.error).message}`}
          </AlertDescription>
        </Alert>
      )}
      <div className="flex gap-2">
        <Button type="submit" size="sm" disabled={update.isPending}>
          Save draft
        </Button>
        <Button type="button" variant="ghost" size="sm" onClick={onDone}>
          Cancel
        </Button>
      </div>
    </form>
  )
}
