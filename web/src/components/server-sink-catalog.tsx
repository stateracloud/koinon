// SPDX-License-Identifier: Apache-2.0

import { Code } from '@connectrpc/connect'
import { useQuery } from '@connectrpc/connect-query'
import { useState } from 'react'
import { ConfirmAction } from '@/components/confirm-action'
import { Alert, AlertDescription } from '@/components/ui/alert'
import { Button } from '@/components/ui/button'
import { QueryError } from '@/components/ui/inline-error'
import { Label } from '@/components/ui/label'
import { NativeSelect } from '@/components/ui/native-select'
import { McpServerService, type Server } from '@/gen/koinon/mcpserver/v1alpha1/mcpserver_pb'
import type { McpActions } from '@/hooks/use-mcp-actions'
import { describeError } from '@/lib/api-error'
import { entryFits } from '@/lib/mcp-servers'
import { formatTime } from '@/lib/providers'

/**
 * ServerSinkCatalog shows the sink catalog entry a server is linked to (ADR 0092 amendment 2026-12-14, #1930) and
 * lets an admin link, change and unlink it. A linked entry gives each tool it reviewed, at a reviewed tool hash, the
 * entry's declaration and suggested tier, unless an admin declared or tiered the tool. Unlinking puts back what the
 * entry set.
 */
export function ServerSinkCatalog({ server: s, orgId, actions }: { server: Server; orgId: string; actions: Pick<McpActions, 'linkSinkCatalog' | 'unlinkSinkCatalog'> }) {
  const catalog = useQuery(McpServerService.method.getSinkCatalog, { orgId })
  // NOT_FOUND is the answer for a server with no link: no retry, and no error to show.
  const link = useQuery(McpServerService.method.getServerSinkCatalog, { orgId, serverId: s.id }, { retry: false })
  const unlinked = !!link.error && describeError(link.error).code === Code.NotFound
  const [editing, setEditing] = useState(false)
  const [entry, setEntry] = useState('')
  const [pending, setPending] = useState(false)
  const [error, setError] = useState<string>()

  const entries = catalog.data?.catalog?.entries ?? []
  const fitting = entries.filter((e) => entryFits(e, s.url))
  // After an unlink the refetch answers NOT_FOUND, and the query keeps the last data: the error wins.
  const current = unlinked ? undefined : link.data?.link
  const currentEntry = entries.find((e) => e.id === current?.entry)

  function open() {
    // Preselect the linked entry only when the form offers it: a newer catalog can drop an entry that a link still names.
    const linked = current?.entry
    setEntry(linked && fitting.some((e) => e.id === linked) ? linked : (fitting[0]?.id ?? ''))
    setError(undefined)
    setEditing(true)
  }
  async function save() {
    setPending(true)
    setError(undefined)
    try {
      await actions.linkSinkCatalog(s.id, entry)
      setEditing(false)
    } catch (e) {
      setError(describeError(e).message)
    } finally {
      setPending(false)
    }
  }

  if (catalog.isPending || link.isPending) return <p className="text-muted-foreground text-sm">Loading the sink catalog…</p>
  const failed = catalog.error ?? (unlinked ? undefined : link.error)
  if (failed) return <QueryError error={failed} />

  if (!editing) {
    return (
      <div className="grid gap-2 text-sm">
        {current ? (
          <p>
            Linked to <strong>{currentEntry?.title ?? current.entry}</strong> ({current.entry}) by {current.linkedBy}
            {current.linkedAt && <>, {formatTime(current.linkedAt)}</>}. Catalog version {current.catalogVersion}. The tools the entry reviewed get its declaration and
            suggested tier, unless an admin set them.
          </p>
        ) : (
          <p>Not linked. Each tool keeps the default: external, free text, and the Ask tier, until an admin declares it.</p>
        )}
        <div className="flex flex-wrap gap-2">
          <Button variant="outline" size="sm" onClick={open} disabled={fitting.length === 0}>
            {/* The name starts with the visible text (WCAG 2.5.3, label in name); the server's name is for screen readers. */}
            {current ? 'Change catalog entry' : 'Link to catalog entry'}{' '}<span className="sr-only">of {s.name}</span>
          </Button>
          {current && (
            <ConfirmAction
              label="Unlink"
              subject={`the sink catalog entry of ${s.name}`}
              consequence={`Unlink ${s.name} from ${currentEntry?.title ?? current.entry}? Each declaration and tier the entry set goes back to the default. What an admin set stays.`}
              confirmLabel="Unlink entry"
              onConfirm={() => actions.unlinkSinkCatalog(s.id)}
              onError={setError}
            />
          )}
        </div>
        {fitting.length === 0 && <p className="text-muted-foreground text-xs">No entry of the catalog applies to a server at this URL.</p>}
        {error && (
          <Alert variant="destructive" role="alert">
            <AlertDescription>{error}</AlertDescription>
          </Alert>
        )}
      </div>
    )
  }
  const chosen = entries.find((e) => e.id === entry)
  return (
    <form
      aria-label={`Sink catalog entry of ${s.name}`}
      className="grid gap-2 rounded-md border p-3"
      onSubmit={(e) => {
        e.preventDefault()
        void save()
      }}
    >
      <div className="grid gap-1.5">
        <Label htmlFor={`sink-catalog-${s.id}`}>Catalog entry</Label>
        <NativeSelect id={`sink-catalog-${s.id}`} value={entry} onChange={(e) => setEntry(e.target.value)}>
          {fitting.map((e) => (
            <option key={e.id} value={e.id}>
              {e.title} ({e.id})
            </option>
          ))}
        </NativeSelect>
        {chosen && (
          <p className="text-muted-foreground text-xs">
            {chosen.tools.length} reviewed {chosen.tools.length === 1 ? 'tool' : 'tools'}; releases {chosen.releases.join(', ') || 'none'}; source {chosen.source}. A tool applies only at a
            reviewed tool hash. A changed server URL removes the link.
          </p>
        )}
      </div>
      {error && (
        <Alert variant="destructive" role="alert">
          <AlertDescription>{error}</AlertDescription>
        </Alert>
      )}
      <div className="flex justify-end gap-2">
        <Button type="button" variant="outline" size="sm" disabled={pending} onClick={() => setEditing(false)}>
          Cancel
        </Button>
        <Button type="submit" size="sm" disabled={pending || !entry}>
          Save entry
        </Button>
      </div>
    </form>
  )
}
