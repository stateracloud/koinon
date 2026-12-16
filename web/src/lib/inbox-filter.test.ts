// SPDX-License-Identifier: Apache-2.0

import { describe, expect, it } from 'vitest'
import { filterInbox, inboxFilterCounts, type InboxItem } from '@/lib/inbox'

const item = (key: string, kind: InboxItem['kind'], agentId: string, at: number) => ({ key, kind, agentId, at, taskId: '', taskTitle: '' }) as unknown as InboxItem

const items = [item('a', 'approval', 'x', 30), item('b', 'question', 'y', 10), item('c', 'approval', 'y', 0), item('d', 'agent-unhealthy', 'x', 20)]

describe('inbox filters', () => {
  it('counts the items of each kind', () => {
    expect(inboxFilterCounts(items)).toEqual({ all: 4, approval: 2, question: 1, 'task-input': 0, 'agent-unhealthy': 1, 'sign-in-required': 0 })
  })
  it('keeps one kind and one agent', () => {
    expect(filterInbox(items, { kind: 'approval', agentId: '', oldestFirst: true }).map((i) => i.key)).toEqual(['a', 'c'])
    expect(filterInbox(items, { kind: 'all', agentId: 'y', oldestFirst: true }).map((i) => i.key)).toEqual(['b', 'c'])
  })
  it('sorts by waiting time and puts an unknown time last', () => {
    expect(filterInbox(items, { kind: 'all', agentId: '', oldestFirst: true }).map((i) => i.key)).toEqual(['b', 'd', 'a', 'c'])
    expect(filterInbox(items, { kind: 'all', agentId: '', oldestFirst: false }).map((i) => i.key)).toEqual(['a', 'd', 'b', 'c'])
  })
})
