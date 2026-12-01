// SPDX-License-Identifier: Apache-2.0

import { act, renderHook } from '@testing-library/react'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { useFollowBottom } from '@/hooks/use-follow-bottom'

// The page is 2000 px tall in a 800 px window.
function page(scrollY: number) {
  Object.defineProperty(document.documentElement, 'scrollHeight', { configurable: true, value: 2000 })
  Object.defineProperty(window, 'innerHeight', { configurable: true, value: 800 })
  Object.defineProperty(window, 'scrollY', { configurable: true, value: scrollY })
  act(() => {
    window.dispatchEvent(new Event('scroll'))
  })
}

describe('useFollowBottom', () => {
  const scrollTo = vi.fn()
  beforeEach(() => {
    scrollTo.mockClear()
    window.scrollTo = scrollTo as unknown as typeof window.scrollTo
  })
  afterEach(() => page(0))

  it('opens at the newest event and follows new events while the reader is at the bottom', () => {
    const { result, rerender } = renderHook(({ n, ready }) => useFollowBottom(n, ready), { initialProps: { n: 0, ready: false } })
    rerender({ n: 5, ready: true })
    expect(scrollTo).toHaveBeenCalledTimes(1)
    page(1200)
    rerender({ n: 6, ready: true })
    expect(scrollTo).toHaveBeenCalledTimes(2)
    expect(result.current.unseen).toBe(0)
  })

  it('counts new events for a pill while the reader is above the bottom, and jumps on request', () => {
    const { result, rerender } = renderHook(({ n }) => useFollowBottom(n, true), { initialProps: { n: 5 } })
    page(100)
    rerender({ n: 8 })
    expect(result.current.unseen).toBe(3)
    expect(scrollTo).toHaveBeenCalledTimes(1)
    act(() => result.current.jump())
    expect(result.current.unseen).toBe(0)
    expect(scrollTo).toHaveBeenCalledTimes(2)
  })

  it('clears the pill when the reader scrolls to the bottom', () => {
    const { result, rerender } = renderHook(({ n }) => useFollowBottom(n, true), { initialProps: { n: 5 } })
    page(100)
    rerender({ n: 6 })
    expect(result.current.unseen).toBe(1)
    page(1200)
    expect(result.current.unseen).toBe(0)
  })
})
