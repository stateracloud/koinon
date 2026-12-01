// SPDX-License-Identifier: Apache-2.0

import { timestampMs } from '@bufbuild/protobuf/wkt'
import type { Run } from '@/gen/koinon/run/v1alpha1/run_pb'
import { runFinished } from '@/lib/labels'
import type { TimelineItem } from '@/lib/timeline'

/** durationText formats a run's length as "45s", "12m 5s" or "2h 3m". */
export function durationText(ms: number): string {
  const total = Math.max(0, Math.floor(ms / 1000))
  const h = Math.floor(total / 3600)
  const m = Math.floor((total % 3600) / 60)
  const s = total % 60
  if (h > 0) return `${h}h ${m}m`
  if (m > 0) return `${m}m ${s}s`
  return `${s}s`
}

/** runDuration is the time a run took, or has taken so far; empty when it has not started. */
export function runDuration(run: Pick<Run, 'state' | 'startedAt' | 'createdAt' | 'finishedAt'>, now: number = Date.now()): string {
  const from = run.startedAt ?? run.createdAt
  if (!from) return ''
  const end = runFinished(run.state) ? (run.finishedAt ? timestampMs(run.finishedAt) : undefined) : now
  return end === undefined ? '' : durationText(end - timestampMs(from))
}

/**
 * itemsOfRun keeps the part of a task's timeline that belongs to one run: its own events, and the messages and notes
 * with no run from the end of the run before it (or the start of the task) to its own end, so the message that
 * started the run shows with it.
 */
export function itemsOfRun(items: readonly TimelineItem[], run: Pick<Run, 'id' | 'state' | 'createdAt' | 'finishedAt'>, siblings: readonly Pick<Run, 'id' | 'state' | 'createdAt' | 'finishedAt'>[] = []): TimelineItem[] {
  const created = run.createdAt ? timestampMs(run.createdAt) : 0
  const before = siblings
    .filter((r) => r.id !== run.id && r.createdAt && timestampMs(r.createdAt) < created)
    .map((r) => (r.finishedAt ? timestampMs(r.finishedAt) : timestampMs(r.createdAt!)))
  const from = before.length > 0 ? Math.max(...before) : 0
  const to = runFinished(run.state) && run.finishedAt ? timestampMs(run.finishedAt) + 1000 : Number.POSITIVE_INFINITY
  return items.filter((it) => (it.runId ? it.runId === run.id : it.at >= from && it.at <= to))
}
