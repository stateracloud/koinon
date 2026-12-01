// SPDX-License-Identifier: Apache-2.0

// One container width for each kind of page, so a person who moves between pages does not see the column jump
// (the rc.35 UI pass). Settings pages are forms and short lists; workspace pages hold cards, tables and chat.

/** settingsWidth is the container of every settings page (Org settings, Providers, Observability, API tokens, Budgets, Connections). */
export const settingsWidth = 'mx-auto grid max-w-4xl grid-cols-[minmax(0,1fr)] gap-4'

/** workspaceWidth is the container of the workspace pages (Overview, agent, task, Prices). */
export const workspaceWidth = 'mx-auto grid max-w-6xl grid-cols-[minmax(0,1fr)] gap-4'
