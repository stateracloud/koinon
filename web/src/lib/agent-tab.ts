// SPDX-License-Identifier: Apache-2.0

export type AgentTab = 'activity' | 'instructions' | 'settings' | 'access'

/** parseAgentTab reads the ?tab= of the agent page. */
export function parseAgentTab(v: unknown): AgentTab | undefined {
  return v === 'activity' || v === 'instructions' || v === 'settings' || v === 'access' ? v : undefined
}
