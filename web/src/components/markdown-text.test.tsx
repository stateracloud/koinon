// SPDX-License-Identifier: Apache-2.0

import { render, screen, within } from '@testing-library/react'
import { describe, expect, it } from 'vitest'
import { MarkdownText } from '@/components/markdown-text'

describe('MarkdownText', () => {
  it('renders bold, code, a list and a link as elements, not as raw marks', () => {
    render(<MarkdownText text={'It is **ready** for `review`.\n\n- one\n- two with [a link](https://example.test/x)\n\n1. first\n2. second'} />)
    const root = screen.getByTestId('markdown')
    expect(within(root).getByText('ready').tagName).toBe('STRONG')
    expect(within(root).getByText('review').tagName).toBe('CODE')
    expect(within(root).getAllByRole('listitem')).toHaveLength(4)
    expect(within(root).getByRole('link', { name: 'a link' })).toHaveAttribute('href', 'https://example.test/x')
    expect(root).not.toHaveTextContent('**')
  })

  it('shows a fenced block verbatim and a heading as a heading', () => {
    render(<MarkdownText text={'## Plan\n```\n**not bold**\n```'} />)
    expect(screen.getByRole('heading', { name: 'Plan' })).toBeInTheDocument()
    expect(screen.getByText('**not bold**').tagName).toBe('PRE')
  })

  it('never makes markup or a script link from the text', () => {
    const { container } = render(<MarkdownText text={'<img src=x onerror=alert(1)> [x](javascript:alert(1))'} />)
    expect(container.querySelector('img')).toBeNull()
    expect(container.querySelector('a')).toBeNull()
  })
})
