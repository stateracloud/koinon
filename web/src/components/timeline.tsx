// SPDX-License-Identifier: Apache-2.0

import type { ReactNode } from 'react'
import { MarkdownText } from '@/components/markdown-text'
import { ActorKind } from '@/gen/koinon/task/v1alpha1/task_pb'
import { isMine, type TimelineItem } from '@/lib/timeline'
import { cn } from '@/lib/utils'

const platformNames: Record<string, string> = { slack: 'Slack', teams: 'Teams' }

/** The label of a person without a Koinon account (ADR 0130): the platform and its user ID, never a name. */
function externalLabel(x?: { platform: string; platformUserId: string }): string {
  const platform = (x && platformNames[x.platform]) || 'Chat'
  return x?.platformUserId ? `${platform} user ${x.platformUserId}` : `${platform} user`
}

function actorLabel(a: ActorKind, mine: boolean, name?: string, external?: { platform: string; platformUserId: string }): string {
  switch (a) {
    case ActorKind.USER:
      return mine ? 'You' : name || 'Another member'
    case ActorKind.AGENT:
      return 'Agent'
    case ActorKind.EXTERNAL:
      return externalLabel(external)
    default:
      return 'Koinon'
  }
}

function time(at: number): string {
  return at ? new Date(at).toLocaleTimeString([], { hour: '2-digit', minute: '2-digit' }) : ''
}

export type TimelineProps = {
  items: readonly TimelineItem[]
  /** Renders the approval card for a request a human decides (plan item W2). */
  renderApproval?: (approvalId: string) => ReactNode
  /** The WhoAmI user: only this person's messages read "You" and sit on the right. */
  meUserId?: string
}

/** Timeline renders a task's conversation and run activity in one list. */
export function Timeline({ items, renderApproval, meUserId }: TimelineProps) {
  if (items.length === 0) return <p className="text-muted-foreground text-sm">No activity yet.</p>
  return (
    <ol aria-label="Timeline" className="grid gap-3">
      {items.map((it) => (
        <li key={it.key} data-testid="timeline-item" data-kind={it.type}>
          <TimelineEntry item={it} renderApproval={renderApproval} meUserId={meUserId} />
        </li>
      ))}
    </ol>
  )
}

function TimelineEntry({ item, renderApproval, meUserId }: { item: TimelineItem; renderApproval?: (approvalId: string) => ReactNode; meUserId?: string }) {
  switch (item.type) {
    case 'message': {
      const mine = isMine(item, meUserId)
      return (
        <article className={cn('max-w-prose rounded-lg border p-3', mine ? 'bg-secondary ml-auto' : 'bg-card')}>
          <header className="text-muted-foreground mb-1 flex gap-2 text-xs">
            <span className="text-foreground font-medium">{actorLabel(item.actor, mine, item.actorName, item.external)}</span>
            {item.actor === ActorKind.EXTERNAL && <span data-testid="external-actor">No Koinon account</span>}
            <time dateTime={new Date(item.at).toISOString()}>{time(item.at)}</time>
          </header>
          {item.actor === ActorKind.AGENT ? <MarkdownText text={item.text} /> : <p className="whitespace-pre-wrap">{item.text}</p>}
        </article>
      )
    }
    case 'agent-text':
      return (
        <article className={cn('bg-card max-w-prose rounded-lg border p-3', item.thought && 'text-muted-foreground italic')}>
          <header className="text-muted-foreground mb-1 flex gap-2 text-xs">
            <span className="text-foreground font-medium">{item.thought ? 'Agent (thinking)' : 'Agent'}</span>
            <time dateTime={new Date(item.at).toISOString()}>{time(item.at)}</time>
          </header>
          {item.thought ? <p className="whitespace-pre-wrap">{item.text}</p> : <MarkdownText text={item.text} />}
        </article>
      )
    case 'tool':
      return <ToolLine title={item.title} status={item.status} />
    case 'approval':
      if (item.ask && item.approvalId && renderApproval) return renderApproval(item.approvalId)
      return (
        <p className="text-sm">
          {item.text}
          {item.url && (
            <>
              {' '}
              <a className="underline" href={item.url} target="_blank" rel="noreferrer">
                {item.url}
              </a>
            </>
          )}{' '}
          <time className="text-muted-foreground text-xs" dateTime={new Date(item.at).toISOString()}>
            {time(item.at)}
          </time>
        </p>
      )
    case 'note':
      return (
        <p className="text-muted-foreground text-center text-xs">
          {item.text} <time dateTime={new Date(item.at).toISOString()}>{time(item.at)}</time>
        </p>
      )
  }
}

/** ToolLine is one tool call on one line; a long title (a raw shell line with a full URL) opens in full on click. */
function ToolLine({ title, status }: { title: string; status?: string }) {
  const long = title.length > 80 || title.includes('\n')
  const line = title.split('\n')[0]
  const short = long ? `${line.slice(0, 80)}…` : line
  return (
    <details className="text-muted-foreground font-mono text-xs">
      <summary className={long ? 'cursor-pointer' : 'list-none'}>
        Tool: {short}
        {status && ` (${status})`}
      </summary>
      {long && <pre className="mt-1 break-all whitespace-pre-wrap">{title}</pre>}
    </details>
  )
}
