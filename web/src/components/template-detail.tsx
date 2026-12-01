// SPDX-License-Identifier: Apache-2.0

import { useState } from 'react'
import { MarkdownText } from '@/components/markdown-text'
import { Dialog, DialogContent, DialogDescription, DialogHeader, DialogTitle, DialogTrigger } from '@/components/ui/dialog'
import type { Template } from '@/gen/koinon/template/v1alpha1/template_pb'

/**
 * TemplateDetail opens from the name of a template row (the rc.35 UI pass, #1594): what an operator needs to read
 * before they trust a template: its description, its instructions, the connections it asks for, its limits and its
 * triggers. A template holds no network rules; they are set per agent, so the dialog says where to find them.
 */
export function TemplateDetail({ template: t }: { template: Template }) {
  const [open, setOpen] = useState(false)
  const name = t.displayName || t.slug
  const limits = [
    t.runLimits?.maxDurationSeconds ? `${Number(t.runLimits.maxDurationSeconds) / 60} min` : '',
    t.runLimits?.maxModelRequests ? `${t.runLimits.maxModelRequests} requests` : '',
    t.runLimits?.maxSpendUsd ? `$${t.runLimits.maxSpendUsd} a run` : '',
    t.spendLimitUsd ? `$${t.spendLimitUsd} a day` : '',
  ].filter(Boolean)
  return (
    <Dialog open={open} onOpenChange={setOpen}>
      <DialogTrigger asChild>
        <button type="button" aria-label={`Open template ${name}`} className="text-link text-left font-medium hover:underline">
          {name}
        </button>
      </DialogTrigger>
      <DialogContent className="max-h-[85vh] overflow-y-auto sm:max-w-2xl">
        <DialogHeader>
          <DialogTitle>{name}</DialogTitle>
          <DialogDescription>{t.description || 'No description.'}</DialogDescription>
        </DialogHeader>
        <dl className="grid grid-cols-[max-content_minmax(0,1fr)] gap-x-4 gap-y-1 text-sm">
          <dt className="text-muted-foreground">Version</dt>
          <dd>{t.version || 'none'}</dd>
          <dt className="text-muted-foreground">Harness</dt>
          <dd>{t.allowedHarnesses.join(', ') || t.defaultHarness || 'default'}</dd>
          <dt className="text-muted-foreground">Model</dt>
          <dd>{t.model}</dd>
          <dt className="text-muted-foreground">Run limits</dt>
          <dd>{limits.join(' · ') || 'the org defaults'}</dd>
          <dt className="text-muted-foreground">Connections</dt>
          <dd>{t.grants.length === 0 ? 'none' : t.grants.map((g) => `${g.connector}${g.scopes.length ? ` (${g.scopes.join(', ')})` : ''}`).join(', ')}</dd>
          <dt className="text-muted-foreground">Triggers</dt>
          <dd>{t.triggers.length === 0 ? 'none' : t.triggers.length}</dd>
          <dt className="text-muted-foreground">Network</dt>
          <dd>Set per agent, on the Settings tab of its page.</dd>
        </dl>
        <section aria-label="Instructions" className="grid gap-1">
          <h3 className="text-sm font-semibold">Instructions</h3>
          <div className="max-h-80 overflow-y-auto rounded-md border p-3 text-sm">
            <MarkdownText text={t.instructions} />
          </div>
        </section>
      </DialogContent>
    </Dialog>
  )
}
