// SPDX-License-Identifier: Apache-2.0

import { render, screen } from '@testing-library/react'
import { describe, expect, it } from 'vitest'
import { Timeline } from '@/components/timeline'
import { ActorKind } from '@/gen/koinon/task/v1alpha1/task_pb'
import type { TimelineItem } from '@/lib/timeline'

const msg = (key: string, actorUserId: string, actor = ActorKind.USER, actorName = ''): TimelineItem => ({ key, at: 1000, type: 'message', actor, actorUserId, actorName, text: `text ${key}` })

describe('Timeline message authors', () => {
  it('says You only for the viewer and names the other member', () => {
    render(<Timeline meUserId="u-1" items={[msg('a', 'u-1'), msg('b', 'u-2'), msg('c', '', ActorKind.AGENT)]} />)
    const [mine, other, agent] = screen.getAllByRole('article')
    expect(mine).toHaveTextContent('You')
    expect(mine.className).toContain('ml-auto')
    expect(other).toHaveTextContent('Another member')
    expect(other).not.toHaveTextContent('You')
    expect(other.className).not.toContain('ml-auto')
    expect(agent).toHaveTextContent('Agent')
  })

  it('names another member from the name on the event', () => {
    render(<Timeline meUserId="u-1" items={[msg('b', 'u-2', ActorKind.USER, 'Sam Example')]} />)
    expect(screen.getByRole('article')).toHaveTextContent('Sam Example')
  })

  it('does not say You before the viewer is known', () => {
    render(<Timeline items={[msg('a', 'u-1')]} />)
    expect(screen.getByRole('article')).not.toHaveTextContent('You')
  })
})

const ext = (key: string, platform: string, platformUserId: string): TimelineItem => ({
  key,
  at: 1000,
  type: 'message',
  actor: ActorKind.EXTERNAL,
  actorUserId: '',
  actorName: '',
  external: { platform, platformUserId },
  text: `text ${key}`,
})

describe('Timeline messages from a person without a Koinon account (ADR 0130)', () => {
  it('names the platform and the platform user ID, says there is no account, and never says You', () => {
    render(<Timeline meUserId="u-1" items={[ext('x', 'slack', 'U0TEST')]} />)
    const article = screen.getByRole('article')
    expect(article).toHaveTextContent('Slack user U0TEST')
    expect(article).toHaveTextContent('No Koinon account')
    expect(article).not.toHaveTextContent('You')
    expect(article.className).not.toContain('ml-auto')
  })

  it('says Teams for a Teams person', () => {
    render(<Timeline items={[ext('t', 'teams', '29:abc')]} />)
    expect(screen.getByRole('article')).toHaveTextContent('Teams user 29:abc')
  })
})

describe('Timeline agent text and tool lines', () => {
  it('renders an agent reply as Markdown and a user message as plain text', () => {
    const agent: TimelineItem = { key: 'a', at: 1000, type: 'agent-text', runId: 'r-1', thought: false, text: 'It is **done**.\n\n- one\n- two' }
    const user: TimelineItem = { key: 'u', at: 1000, type: 'message', actor: ActorKind.USER, actorUserId: 'u-1', actorName: '', text: 'keep **this** as typed' }
    render(<Timeline meUserId="u-1" items={[agent, user]} />)
    expect(screen.getByText('done').tagName).toBe('STRONG')
    expect(screen.getAllByRole('listitem')).toHaveLength(4)
    expect(screen.getByText('keep **this** as typed')).toBeInTheDocument()
  })

  it('shows a long tool call on one line that opens in full', () => {
    const title = `git clone https://git.example.test/${'x'.repeat(120)}`
    render(<Timeline items={[{ key: 't', at: 1000, type: 'tool', title, status: 'completed' } as TimelineItem]} />)
    expect(screen.getByText(/^Tool: git clone/)).toHaveTextContent('…')
    expect(screen.getByText(title)).toBeInTheDocument()
  })
})
