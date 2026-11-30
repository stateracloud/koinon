// SPDX-License-Identifier: Apache-2.0

import type { EnvironmentEntry } from '@/gen/koinon/agent/v1alpha1/agent_pb'

/** Level is the agent's network access level (ADR 0129, ADR 0113 decision 4). */
export type Level = 'off' | 'default' | 'custom' | 'unrestricted'

export const levelLabels: Record<Level, string> = {
  off: 'Off: no network',
  default: 'Default: package registries on request',
  custom: 'Custom: the hosts listed below',
  unrestricted: 'Unrestricted: every host',
}

export interface Variable {
  name: string
  value: string
}

/** checkPattern returns a message when p is not an exact host, a *.suffix glob or *, and '' when it is. */
export function checkPattern(p: string, unrestrictedEnabled: boolean): string {
  if (p === '*') return unrestrictedEnabled ? '' : 'The pattern * needs the unrestricted setting, which the platform administrator has not turned on.'
  if (p !== p.toLowerCase()) return 'Use lower case.'
  if (/[/:@\s]/.test(p)) return 'A pattern is a host name only: no scheme, port, path or spaces.'
  const host = p.startsWith('*.') ? p.slice(2) : p
  if (host.includes('*')) return 'A star is allowed only at the start, as *.example.org, or alone.'
  if (!/^([a-z0-9]([-a-z0-9]*[a-z0-9])?\.)+[a-z]([-a-z0-9]*[a-z0-9])?$/.test(host)) return 'This is not a host name. An IP address is not allowed.'
  return ''
}

const nameRe = /^[A-Za-z_][A-Za-z0-9_]*$/

/** checkVariable returns a message when the variable cannot be saved, and '' when it can. A secret goes into a connection, not here. */
export function checkVariable(v: Variable): string {
  if (v.name === '' && v.value === '') return ''
  if (!nameRe.test(v.name)) return 'A name has letters, digits and underscores, and does not start with a digit.'
  return ''
}

/** entryText is one line that says what an entry is, without a value that could be secret in a denied row. */
export function entryText(e: EnvironmentEntry): string {
  switch (e.kind) {
    case 'network':
      return e.host
    case 'tool':
      return e.value ? `${e.name}@${e.value}` : e.name
    case 'env_var':
      return `${e.name}=${e.value}`
    case 'setup_step':
      return e.command
    default:
      return e.kind
  }
}

/** maxScript is the longest setup script the platform stores, in bytes. */
export const maxScript = 4096

