// SPDX-License-Identifier: Apache-2.0

import type { CheckResult } from '@/gen/koinon/connection/v1alpha1/connection_pb'

/** checkVerdict is the word for a check result: a warning passed, but its message names a probable problem (#1787). */
export function checkVerdict(r: CheckResult): 'Passed' | 'Warning' | 'Failed' {
  if (!r.ok) return 'Failed'
  return r.warning ? 'Warning' : 'Passed'
}

/** checksStatus is the one-line status after a test: every check passed, a check warns, or a check failed. */
export function checksStatus(results: readonly CheckResult[], prefix = ''): string {
  if (!results.every((r) => r.ok)) return `${prefix}Some checks failed; see the steps below.`
  if (results.some((r) => r.warning)) return `${prefix}All checks passed, with a warning; see below.`
  return `${prefix}All checks passed.`
}
