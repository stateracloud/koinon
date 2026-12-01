// SPDX-License-Identifier: Apache-2.0

import '@testing-library/jest-dom/vitest'
import { cleanup, configure } from '@testing-library/react'
import { afterEach } from 'vitest'
import { resetToasts } from '@/lib/toast'

// findBy and waitFor give up after 1 s by default. A busy runner that runs many test files in parallel needs longer.
configure({ asyncUtilTimeout: 5000 })

afterEach(() => {
  cleanup()
  localStorage.clear()
  // The toast store is a module: without isolation (local runs) a toast of one test file shows up in the next file.
  resetToasts()
})

// Radix Select needs pointer capture and scrolling, which jsdom lacks.
if (!Element.prototype.hasPointerCapture) {
  Element.prototype.hasPointerCapture = () => false
  Element.prototype.releasePointerCapture = () => {}
  Element.prototype.setPointerCapture = () => {}
}
if (!Element.prototype.scrollIntoView) Element.prototype.scrollIntoView = () => {}
// TanStack Router restores scroll on navigation.
window.scrollTo = () => {}
