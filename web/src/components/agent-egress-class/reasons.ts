// SPDX-License-Identifier: Apache-2.0

import type { EgressClassReason } from '@/gen/koinon/agent/v1alpha1/egress_class_pb'

/** sourceLabels names each kind of private data source (ADR 0139 decision 6). */
export const sourceLabels: Record<string, string> = {
  code_host: 'Code host grant',
  registry_connection: 'Registry connection',
  mcp_server: 'Org MCP server',
  connector: 'Connector',
  shared_memory: 'Shared memory',
  remote_agent: 'Remote agent',
  listed_agent: 'Listed agent',
  unidentified_sender: 'Direct messages',
}

/** reasonText is the sentence for one reason of the class. */
export function reasonText(r: EgressClassReason): string {
  switch (r.code) {
    case 'source':
      if (r.sourceKind === 'unidentified_sender') return 'It accepts work from a sender that Koinon cannot identify.'
      return `${sourceLabels[r.sourceKind] ?? r.sourceKind}${r.sourceName ? ` ${r.sourceName}` : ''} gives it private data.`
    case 'sources_unknown':
      return 'Koinon cannot read the sources of the agent, so it counts as listed.'
    case 'home_held':
      return 'Its present home held private data. It stays listed until it has a new, empty home.'
    case 'home_unknown':
      return 'Koinon does not know what its present home held, so it counts as listed.'
    case 'admin_stricter':
      return 'An org admin made this agent stricter.'
    case 'admin_opened':
      return 'The network level is unrestricted, so the agent is open although it has private data.'
    case 'no_private_data':
      return 'It has no source of private data, and its home held none.'
    default:
      return r.code
  }
}

export const kindLabels: Record<string, string> = { registry: 'Registry', toolchain: 'Toolchain', code_host: 'Code host', documentation: 'Documentation' }

/** kindLabel names the kind of a known host. A host that the platform admin added has no kind. */
export function kindLabel(kind: string): string {
  if (kind === '') return 'Added by the platform admin'
  return kindLabels[kind] ?? kind
}
