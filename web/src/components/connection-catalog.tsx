// SPDX-License-Identifier: Apache-2.0

import { Link } from '@tanstack/react-router'
import { useMemo, useState } from 'react'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Dialog, DialogContent, DialogDescription, DialogHeader, DialogTitle, DialogTrigger } from '@/components/ui/dialog'
import { Input } from '@/components/ui/input'
import { connectionCatalog, connectionCategories, isAvailable, searchCatalog, type CatalogEntry, type ConnectionCategory } from '@/lib/connection-catalog'
import { cn } from '@/lib/utils'

/** Initials is the tile of a catalog entry: no logo files, so a name's first letters. */
function Tile({ name }: { name: string }) {
  return (
    <span aria-hidden className="bg-muted text-muted-foreground inline-flex size-9 shrink-0 items-center justify-center rounded-md text-sm font-semibold">
      {name.slice(0, 2)}
    </span>
  )
}

/** CatalogCard is one service of the catalog: how it connects, and the action or "Coming soon". */
export function CatalogCard({ entry }: { entry: CatalogEntry }) {
  return (
    <li className="bg-card flex items-start gap-3 rounded-md border p-3">
      <Tile name={entry.name} />
      <div className="grid min-w-0 flex-1 gap-0.5">
        <span className="font-medium">{entry.name}</span>
        <span className="text-muted-foreground text-sm">{entry.description}</span>
        <div className="mt-1 flex flex-wrap items-center gap-2">
          <Badge variant="outline">{entry.via}</Badge>
          {isAvailable(entry) ? (
            <Button asChild size="sm" variant="outline" className="ms-auto">
              <Link to={entry.to!} aria-label={`Add ${entry.name}`}>
                Add
              </Link>
            </Button>
          ) : (
            <Badge variant="secondary" className="ms-auto">
              Coming soon
            </Badge>
          )}
        </div>
      </div>
    </li>
  )
}

/** CatalogBrowser is the search, the category chips and the cards. */
export function CatalogBrowser({ entries = connectionCatalog, initialCategory = 'all' }: { entries?: readonly CatalogEntry[]; initialCategory?: ConnectionCategory | 'all' }) {
  const [text, setText] = useState('')
  const [category, setCategory] = useState<ConnectionCategory | 'all'>(initialCategory)
  const shown = useMemo(() => searchCatalog(entries, { text, category }), [entries, text, category])
  const counts = useMemo(() => {
    const c = new Map<ConnectionCategory, number>()
    for (const e of searchCatalog(entries, { text, category: 'all' })) c.set(e.category, (c.get(e.category) ?? 0) + 1)
    return c
  }, [entries, text])
  const all = [...counts.values()].reduce((a, b) => a + b, 0)
  const chip = (active: boolean) =>
    cn(
      'focus-visible:ring-ring inline-flex h-8 items-center gap-1.5 rounded-full border px-3 text-sm font-medium focus-visible:ring-2 focus-visible:outline-none',
      active ? 'border-primary bg-state-working-bg text-foreground' : 'text-muted-foreground hover:text-foreground',
    )
  return (
    <div className="grid gap-3">
      <Input type="search" aria-label="Search services" placeholder="Search services" value={text} onChange={(e) => setText(e.target.value)} />
      <div role="group" aria-label="Category" className="flex flex-wrap gap-2">
        <button type="button" aria-pressed={category === 'all'} onClick={() => setCategory('all')} className={chip(category === 'all')}>
          All <span className="tabular-nums">{all}</span>
        </button>
        {connectionCategories.map((c) => (
          <button key={c} type="button" aria-pressed={category === c} onClick={() => setCategory(c)} className={chip(category === c)}>
            {c} <span className="tabular-nums">{counts.get(c) ?? 0}</span>
          </button>
        ))}
      </div>
      {shown.length === 0 ? (
        <p role="status" className="text-muted-foreground text-sm">
          No service matches the search.
        </p>
      ) : (
        <ul aria-label="Services" className="grid gap-2 sm:grid-cols-2">
          {[...shown].sort((a, b) => Number(isAvailable(b)) - Number(isAvailable(a))).map((e) => (
            <CatalogCard key={e.id} entry={e} />
          ))}
        </ul>
      )}
      <p className="text-muted-foreground text-xs">Each item says how it connects: Built in, App, MCP (the service&apos;s own tool server), Webhook or API key. Koinon keeps every credential; agents never see it.</p>
    </div>
  )
}

/** AddConnection is the "Add connection" button with the catalog in a dialog. */
export function AddConnection() {
  return (
    <Dialog>
      <DialogTrigger asChild>
        <Button size="sm">Add connection</Button>
      </DialogTrigger>
      <DialogContent className="max-h-[85vh] overflow-y-auto sm:max-w-3xl">
        <DialogHeader>
          <DialogTitle>Add connection</DialogTitle>
          <DialogDescription>Choose a service. A service marked Coming soon has no connector yet.</DialogDescription>
        </DialogHeader>
        <CatalogBrowser />
      </DialogContent>
    </Dialog>
  )
}
