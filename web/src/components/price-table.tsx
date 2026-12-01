// SPDX-License-Identifier: Apache-2.0

import { TagIcon } from 'lucide-react'
import { XIcon } from 'lucide-react'
import { type ReactNode, useEffect, useMemo, useRef, useState } from 'react'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { DataTable } from '@/components/ui/data-table'
import { EmptyState } from '@/components/ui/empty-state'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import type { Rates } from '@/gen/koinon/budget/v1alpha1/price_pb'
import { dataTableColumns, type DataTableColumn } from '@/lib/data-table'
import {
  matchesPriceSearch,
  rateSortValue,
  rateText,
  sourceLabels,
  sourceLegend,
  unpricedText,
  type PriceRow,
  type PriceSource,
  type RateKey,
} from '@/lib/price-table'

const col = dataTableColumns<PriceRow>()

const rateColumns: { key: RateKey; header: string }[] = [
  { key: 'input', header: 'Input' },
  { key: 'output', header: 'Output' },
  { key: 'cacheRead', header: 'Cache read' },
  { key: 'cacheWrite', header: 'Cache write' },
]

const sourceOrder: Record<PriceSource | '', number> = { org: 0, platform: 1, default: 2, '': 3 }

/** SourceBadge is the badge of one price layer (ADR 0126 section 6). */
export function SourceBadge({ source }: { source: PriceSource }) {
  return <Badge variant={source === 'org' ? 'default' : source === 'platform' ? 'secondary' : 'outline'}>{sourceLabels[source]}</Badge>
}

/** PriceLegend is the one-line legend above the table: what each badge means. */
export function PriceLegend({ sources = ['org', 'platform', 'default'] }: { sources?: PriceSource[] }) {
  return (
    <ul aria-label="Price sources" className="text-muted-foreground flex flex-wrap gap-x-4 gap-y-1 text-sm">
      {sourceLegend
        .filter((l) => sources.includes(l.source))
        .map((l) => (
          <li key={l.source} className="flex items-center gap-1.5">
            <SourceBadge source={l.source} /> <span>{l.help}</span>
          </li>
        ))}
    </ul>
  )
}

function RateCell({ row, k }: { row: PriceRow; k: RateKey }) {
  if (!row.source) return null
  const now = row.rates?.[k]
  const was = row.replaced?.[k]
  const replacedLabel = row.replacedSource ? sourceLabels[row.replacedSource] : ''
  const replacedTitle = replacedLabel ? `${replacedLabel} price: ${rateText(was)}` : undefined
  const changed = row.replaced !== undefined && (was ?? '') !== (now ?? '')
  return (
    <span className="whitespace-nowrap tabular-nums">
      {changed && (
        <>
          <del className="text-muted-foreground mr-1.5" title={replacedTitle}>
            <span className="sr-only">{replacedLabel ? `${replacedLabel} price was ` : 'was '}</span>
            {rateText(was)}
          </del>
          <span className="sr-only">, now </span>
        </>
      )}
      {rateText(now)}
    </span>
  )
}

function rateOf(r: PriceRow, k: RateKey): Rates[RateKey] | undefined {
  return r.source ? r.rates?.[k] : undefined
}

export type PriceTableProps = {
  rows: PriceRow[]
  /** The table's accessible name. */
  caption: string
  /** The search field's id, unique on the page. */
  searchId: string
  /** Adds an "Override" button to Platform and Default rows (and rows with no price). Org rows have none. */
  onOverride?: (row: PriceRow) => void
  /** What shows when there are no rows at all. */
  emptyTitle: string
  /**
   * Makes each model name open a details panel beside the table (the rc.35 UI pass). The function draws the panel body
   * of the selected row; the table draws the heading and the close button.
   */
  renderDetails?: (row: PriceRow) => ReactNode
}

/**
 * PriceTable is the model prices table with three source badges (ADR 0126 section 6, issue #1277): Model, Provider,
 * Source, Input, Output, Cache read and Cache write, in USD per million tokens. An org override row shows the price
 * it replaces, struck through. Search finds a row by model or provider; every column sorts. The org prices page and
 * the platform prices page use it.
 */
export function PriceTable({ rows, caption, searchId, onOverride, emptyTitle, renderDetails }: PriceTableProps) {
  const [q, setQ] = useState('')
  const [hidden, setHidden] = useState<ReadonlySet<string>>(new Set())
  const [maxInput, setMaxInput] = useState('')
  const [selectedId, setSelectedId] = useState<string>()
  const providers = useMemo(() => {
    const counts = new Map<string, number>()
    for (const r of rows) counts.set(r.provider, (counts.get(r.provider) ?? 0) + 1)
    return [...counts].sort(([a], [b]) => a.localeCompare(b))
  }, [rows])
  const shown = useMemo(() => rows.filter((r) => matchesPriceSearch(r, q) && !hidden.has(r.provider) && inputAtMost(r, maxInput)), [rows, q, hidden, maxInput])
  const selected = renderDetails ? rows.find((r) => r.id === selectedId) : undefined
  // The columns must not depend on the identity of a callback: a parent that passes an inline renderDetails would
  // rebuild them on every render, React would remount every cell and a button would leave the DOM under a click.
  const hasDetails = !!renderDetails
  const hasOverride = !!onOverride
  const overrideRef = useRef(onOverride)
  useEffect(() => {
    overrideRef.current = onOverride
  }, [onOverride])
  const columns = useMemo<DataTableColumn<PriceRow>[]>(() => {
    const cols: DataTableColumn<PriceRow>[] = [
      col.accessor('model', {
        header: 'Model',
        sortFn: 'text',
        meta: { rowHeader: true, className: 'max-w-72' },
        cell: (c) =>
          hasDetails ? (
            <button
              type="button"
              aria-label={`Details of ${c.getValue()} (${c.row.original.provider})`}
              aria-pressed={c.row.original.id === selectedId}
              className="focus-visible:ring-ring/50 rounded text-left outline-none hover:underline focus-visible:ring-[3px]"
              onClick={() => setSelectedId(c.row.original.id)}
            >
              <code className="font-mono text-xs break-all">{c.getValue()}</code>
            </button>
          ) : (
            <code className="font-mono text-xs break-all">{c.getValue()}</code>
          ),
      }),
      col.accessor('provider', {
        header: 'Provider',
        sortFn: 'text',
        cell: (c) => (
          <span className="grid">
            <span>{c.getValue()}</span>
            {c.row.original.providerType && c.row.original.providerType !== c.getValue() && (
              <span className="text-muted-foreground text-xs">{c.row.original.providerType}</span>
            )}
          </span>
        ),
      }),
      col.accessor((r) => sourceOrder[r.source], {
        id: 'source',
        header: 'Source',
        sortFn: 'basic',
        sortDescFirst: false,
        cell: (c) => {
          const r = c.row.original
          return r.source ? <SourceBadge source={r.source} /> : <span className="text-destructive text-sm">{unpricedText(r.unpricedReason)}</span>
        },
      }),
      ...rateColumns.map((rc) =>
        col.accessor((r) => rateSortValue(rateOf(r, rc.key)), {
          id: rc.key,
          header: rc.header,
          sortFn: 'basic',
          sortDescFirst: false,
          sortUndefined: 'last',
          meta: { className: 'text-right' },
          cell: (c) => <RateCell row={c.row.original} k={rc.key} />,
        }),
      ),
    ]
    if (hasOverride) {
      cols.push(
        col.display({
          id: 'actions',
          header: () => <span className="sr-only">Actions</span>,
          cell: (c) => {
            const r = c.row.original
            if (r.source === 'org') return null
            return (
              <Button variant="outline" size="sm" aria-label={`Override the price of ${r.model} (${r.provider})`} onClick={() => overrideRef.current?.(r)}>
                Override
              </Button>
            )
          },
        }),
      )
    }
    return cols
  }, [hasOverride, hasDetails, selectedId])

  return (
    <div className="flex flex-wrap items-start gap-6">
      <aside aria-label="Filters" className="grid w-full gap-4 sm:w-56 sm:shrink-0">
        <div className="grid gap-1.5">
          <Label htmlFor={searchId}>Search models</Label>
          <Input id={searchId} type="search" placeholder="Model or provider" value={q} onChange={(e) => setQ(e.target.value)} autoComplete="off" />
        </div>
        {providers.length > 1 && (
          <fieldset className="grid gap-1.5 border-t pt-3">
            <legend className="text-muted-foreground text-xs font-semibold">Provider</legend>
            {providers.map(([name, n]) => (
              <label key={name} className="flex items-center gap-2 text-sm">
                <input
                  type="checkbox"
                  checked={!hidden.has(name)}
                  onChange={(e) => setHidden((h) => (e.target.checked ? new Set([...h].filter((x) => x !== name)) : new Set([...h, name])))}
                />
                {name} <span className="text-muted-foreground ml-auto">{n}</span>
              </label>
            ))}
          </fieldset>
        )}
        <div className="grid gap-1.5 border-t pt-3">
          <Label htmlFor={`${searchId}-max`} className="text-muted-foreground text-xs font-semibold">
            Highest input price ($ per 1M)
          </Label>
          <Input id={`${searchId}-max`} inputMode="decimal" placeholder="No limit" value={maxInput} onChange={(e) => setMaxInput(e.target.value)} autoComplete="off" />
        </div>
      </aside>
      <div className="grid min-w-0 flex-1 basis-96 gap-3">
        <p className="text-muted-foreground text-xs" role="status">
          {shown.length} of {rows.length} {rows.length === 1 ? 'model' : 'models'}. Prices are in USD per million tokens.{renderDetails ? ' Click a model for details.' : ''}
        </p>
        <DataTable
          caption={caption}
          columns={columns}
          data={shown}
          getRowId={(r) => r.id}
          initialSorting={[{ id: 'model', desc: false }]}
          empty={<EmptyState icon={TagIcon} title={q.trim() && rows.length > 0 ? 'No model matches the search.' : rows.length > 0 ? 'No model matches the filters.' : emptyTitle} />}
        />
      </div>
      {selected && renderDetails && (
        <aside aria-label={`Details of ${selected.model}`} className="bg-card grid w-full content-start gap-3 rounded-lg border p-4 text-sm sm:w-80 sm:shrink-0">
          <div className="flex items-start gap-2">
            <h3 className="min-w-0 flex-1 text-base font-semibold break-all">{selected.model}</h3>
            <Button variant="ghost" size="icon-sm" aria-label="Close details" onClick={() => setSelectedId(undefined)}>
              <XIcon />
            </Button>
          </div>
          {renderDetails(selected)}
        </aside>
      )}
    </div>
  )
}

/** inputAtMost keeps a row whose input price is at most the typed limit; an empty or invalid limit keeps every row. */
function inputAtMost(r: PriceRow, max: string): boolean {
  const limit = Number(max)
  if (!max.trim() || !Number.isFinite(limit)) return true
  const v = rateSortValue(r.source ? r.rates?.input : undefined)
  return v !== undefined && v <= limit
}
