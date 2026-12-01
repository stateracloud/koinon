// SPDX-License-Identifier: Apache-2.0

// The catalog of "Add connection" (the rc.35 UI pass, #1594). To add a service to the list, add one entry here:
// name, category, how it connects and, when Koinon can connect it today, the route that does it. An entry with no
// route shows "Coming soon" (no backend exists for it yet).

export type ConnectionCategory = 'Code' | 'Chat and alerts' | 'Project tracking' | 'Docs and knowledge' | 'Design' | 'Data' | 'Custom'

export const connectionCategories: readonly ConnectionCategory[] = ['Code', 'Chat and alerts', 'Project tracking', 'Docs and knowledge', 'Design', 'Data', 'Custom']

/** How a service connects: built in, an app install, the service's own MCP server, a webhook or an API key. */
export type ConnectVia = 'Built in' | 'App' | 'MCP' | 'Webhook' | 'API key'

export type CatalogEntry = {
  id: string
  name: string
  category: ConnectionCategory
  description: string
  via: ConnectVia
  /** The route that connects it today; absent when it is not available yet. */
  to?: '/connections/new/github' | '/connections/new/gitea' | '/mcp-servers/new'
}

export const connectionCatalog: readonly CatalogEntry[] = [
  { id: 'github', name: 'GitHub', category: 'Code', description: 'Repos, issues and pull requests', via: 'Built in', to: '/connections/new/github' },
  { id: 'gitea', name: 'Gitea', category: 'Code', description: 'Self-hosted code host', via: 'Built in', to: '/connections/new/gitea' },
  { id: 'gitlab', name: 'GitLab', category: 'Code', description: 'Repos and merge requests', via: 'Built in' },
  { id: 'bitbucket', name: 'Bitbucket', category: 'Code', description: 'Repos and pull requests', via: 'MCP' },
  { id: 'slack', name: 'Slack', category: 'Chat and alerts', description: 'Talk to agents in channels', via: 'App' },
  { id: 'teams', name: 'Microsoft Teams', category: 'Chat and alerts', description: 'Talk to agents in Teams', via: 'App' },
  { id: 'discord', name: 'Discord', category: 'Chat and alerts', description: 'Updates in a server channel', via: 'Webhook' },
  { id: 'email', name: 'Email', category: 'Chat and alerts', description: 'Send results by email', via: 'Built in' },
  { id: 'jira', name: 'Jira', category: 'Project tracking', description: 'Issues and sprints', via: 'MCP' },
  { id: 'linear', name: 'Linear', category: 'Project tracking', description: 'Issues and projects', via: 'MCP' },
  { id: 'asana', name: 'Asana', category: 'Project tracking', description: 'Tasks and projects', via: 'MCP' },
  { id: 'notion', name: 'Notion', category: 'Docs and knowledge', description: 'Pages and databases', via: 'MCP' },
  { id: 'confluence', name: 'Confluence', category: 'Docs and knowledge', description: 'Team wiki pages', via: 'MCP' },
  { id: 'gdrive', name: 'Google Drive', category: 'Docs and knowledge', description: 'Docs, sheets and files', via: 'MCP' },
  { id: 'figma', name: 'Figma', category: 'Design', description: 'Read designs and comments', via: 'MCP' },
  { id: 'canva', name: 'Canva', category: 'Design', description: 'Designs and brand assets', via: 'MCP' },
  { id: 'postgres', name: 'PostgreSQL', category: 'Data', description: 'Read-only SQL queries', via: 'MCP' },
  { id: 'bigquery', name: 'BigQuery', category: 'Data', description: 'Query data sets', via: 'MCP' },
  { id: 'sentry', name: 'Sentry', category: 'Data', description: 'Errors and releases', via: 'MCP' },
  { id: 'mcp', name: 'MCP server', category: 'Custom', description: 'Any remote tool server by URL', via: 'MCP', to: '/mcp-servers/new' },
  { id: 'webhook', name: 'Webhook', category: 'Custom', description: 'Send task events to any URL, signed', via: 'Webhook' },
  { id: 'http-api', name: 'HTTP API', category: 'Custom', description: 'Any API with a key that Koinon keeps', via: 'API key' },
]

/** searchCatalog keeps the entries of one category (or all) whose name, description or category has the text. */
export function searchCatalog(entries: readonly CatalogEntry[], opts: { text: string; category: ConnectionCategory | 'all' }): CatalogEntry[] {
  const q = opts.text.trim().toLowerCase()
  return entries.filter(
    (e) => (opts.category === 'all' || e.category === opts.category) && (q === '' || `${e.name} ${e.description} ${e.category} ${e.via}`.toLowerCase().includes(q)),
  )
}

/** Entries Koinon can connect today come first within a category. */
export function isAvailable(e: CatalogEntry): boolean {
  return e.to !== undefined
}
