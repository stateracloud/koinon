// SPDX-License-Identifier: Apache-2.0

import { useCallback, useEffect, useRef, useState } from 'react'

/** How far from the bottom of the page still counts as "at the bottom", in pixels. */
const nearBottomPx = 80

const atBottom = () => document.documentElement.scrollHeight - (window.scrollY + window.innerHeight) <= nearBottomPx

/**
 * useFollowBottom keeps a growing history in view the way a chat window does (the rc.35 UI pass, #1594): the page opens
 * at the newest event, a new event scrolls into view only while the reader is at the bottom, and otherwise `unseen`
 * counts the new events so the page can show a "New messages" pill. `jump` scrolls to the bottom and clears the count.
 * `count` is the number of events; `ready` is false while the first page is still loading.
 */
export function useFollowBottom(count: number, ready: boolean) {
  const [unseen, setUnseen] = useState(0)
  const seen = useRef<number | undefined>(undefined)
  const wasAtBottom = useRef(true)

  useEffect(() => {
    const onScroll = () => {
      wasAtBottom.current = atBottom()
      if (wasAtBottom.current) setUnseen(0)
    }
    window.addEventListener('scroll', onScroll, { passive: true })
    return () => window.removeEventListener('scroll', onScroll)
  }, [])

  useEffect(() => {
    if (!ready) return
    const before = seen.current
    seen.current = count
    if (before === undefined) {
      // The first load: open at the newest event.
      window.scrollTo({ top: document.documentElement.scrollHeight })
      return
    }
    if (count <= before) return
    if (wasAtBottom.current) window.scrollTo({ top: document.documentElement.scrollHeight, behavior: 'smooth' })
    else setUnseen((n) => n + (count - before))
  }, [count, ready])

  const jump = useCallback(() => {
    window.scrollTo({ top: document.documentElement.scrollHeight, behavior: 'smooth' })
    setUnseen(0)
  }, [])
  return { unseen, jump }
}
