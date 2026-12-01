// SPDX-License-Identifier: Apache-2.0

import { Link, useNavigate, useSearch } from '@tanstack/react-router'
import { BotIcon } from 'lucide-react'
import { memo, useCallback, useDeferredValue, useEffect, useMemo, useState } from 'react'
import { AgentCard } from '@/components/agent-card'
import { NewTaskButton, NewTaskDialog } from '@/components/new-task-button'
import { AgentChart } from '@/components/agent-chart'
import { WaitingStrip } from '@/components/waiting-strip'
import { Button } from '@/components/ui/button'
import { EmptyState } from '@/components/ui/empty-state'
import { QueryError } from '@/components/ui/inline-error'
import { PageHeader } from '@/components/ui/page-header'
import { SkeletonRows } from '@/components/ui/skeleton'
import { Tabs, TabsContent, TabsList, TabsTrigger } from '@/components/ui/tabs'
import { OrgRole } from '@/gen/koinon/auth/v1alpha1/auth_pb'
import { useAgentSummaries } from '@/hooks/use-agent-summaries'
import { useInbox } from '@/hooks/use-inbox'
import { formatUSD } from '@/lib/cost'
import { type AgentFilter, agentFilterLabels, agentFilterOrder, filterCounts, matchesFilter } from '@/lib/agent-filter'
import { cn } from '@/lib/utils'
import { orgName, useOrg } from '@/lib/org-context'
import { groupByTeam, parseOverviewTab } from '@/lib/overview'
import { BoardView } from '@/pages/board-view'
import { workspaceWidth } from '@/lib/layout'

/**
 * OverviewPage is the org home at "/" (ADR 0126 section 4): the "Waiting on you" strip, then the Agents tab (cards by
 * team, the default), the Chart tab (reports-to trees) and the Board tab (the task board). The Agents tab is also the
 * agent list: /agents redirects here.
 */
export function OverviewPage() {
  // A tab switch with 1k agents must not be one long main-thread task (#1594; the org-home spec keeps each under
  // 200 ms). Three parts: the switch renders after the click, as a deferred update, so the input event stays short;
  // the Agents tab, once shown, stays mounted when another tab opens, as unmounting 1k cards took about 100 ms on a
  // slow CPU; and it is kept with content-visibility (tab-kept-hidden), as display: none tore down the layout of 1k
  // cards in one go. AgentsTab is memoised, so a switch does not render the cards again.
  const urlTab = parseOverviewTab(useSearch({ strict: false }).tab) ?? 'agents'
  const tab = useDeferredValue(urlTab)
  const { org } = useOrg()
  const navigate = useNavigate()
  const { items } = useInbox()
  const [keepAgents, setKeepAgents] = useState(tab === 'agents')
  if (tab === 'agents' && !keepAgents) setKeepAgents(true)
  const agentsKeptHidden = keepAgents && tab !== 'agents'
  return (
    <div className={workspaceWidth}>
      <PageHeader title="Overview" description={orgName(org)} actions={
          <>
            <NewTaskButton variant="outline" />
            <NewAgentButton />
          </>
        } />
      <WaitingStrip items={items} />
      <Tabs
        value={tab}
        onValueChange={(v) => {
          const next = parseOverviewTab(v)
          if (next) void navigate({ to: '/', search: next === 'agents' ? {} : { tab: next }, replace: true })
        }}
      >
        <TabsList aria-label="Overview">
          <TabsTrigger value="agents">Agents</TabsTrigger>
          <TabsTrigger value="chart">Chart</TabsTrigger>
          <TabsTrigger value="board">Board</TabsTrigger>
        </TabsList>
        <TabsContent
          value="agents"
          forceMount={keepAgents || undefined}
          {...(agentsKeptHidden && { 'aria-hidden': true, inert: true, tabIndex: -1, className: 'tab-kept-hidden' })}
        >
          <AgentsTab />
        </TabsContent>
        <TabsContent value="chart">
          <ChartTab />
        </TabsContent>
        <TabsContent value="board">
          <BoardView />
        </TabsContent>
      </Tabs>
    </div>
  )
}

/** NewAgentButton opens the new agent flow; it does not show for a role that cannot create an agent. */
export function NewAgentButton() {
  const { org } = useOrg()
  if (org.role < OrgRole.MEMBER) return null
  return (
    <Button asChild size="sm">
      <Link to="/agents/new">New agent</Link>
    </Button>
  )
}

function NoAgents() {
  const { org } = useOrg()
  const canCreate = org.role >= OrgRole.MEMBER
  return <EmptyState icon={BotIcon} title="No agents yet." description={canCreate ? 'Create an agent to give it work.' : 'An org admin creates the agents of this org.'} />
}

/** useNow is the clock of the relative times on the cards, one tick a minute. */
function useNow() {
  const [now, setNow] = useState(() => Date.now())
  useEffect(() => {
    const id = setInterval(() => setNow(Date.now()), 60_000)
    return () => clearInterval(id)
  }, [])
  return now
}

/** spentTodayText adds up today's spend of the loaded agents; the total is partial while more pages remain. */
export function spentTodayTotal(agents: readonly { spentTodayUsd: string }[]): string {
  const cents = agents.reduce((n, a) => n + Number(a.spentTodayUsd || '0'), 0)
  return formatUSD(cents.toFixed(4))
}

/** AgentFilterChips filters the cards by status. The chip of a status nobody has is left out; All always shows. */
function AgentFilterChips({ counts, value, onChange }: { counts: Record<AgentFilter, number>; value: AgentFilter; onChange: (f: AgentFilter) => void }) {
  return (
    <div role="group" aria-label="Filter by status" className="flex flex-wrap gap-2">
      {agentFilterOrder
        .filter((f) => f === 'all' || counts[f] > 0 || f === value)
        .map((f) => (
          <button
            key={f}
            type="button"
            aria-pressed={value === f}
            onClick={() => onChange(f)}
            className={cn(
              'focus-visible:ring-ring inline-flex h-8 items-center gap-1.5 rounded-full border px-3 text-sm font-medium focus-visible:ring-2 focus-visible:outline-none',
              value === f ? 'border-primary bg-state-working-bg text-foreground' : 'text-muted-foreground hover:text-foreground',
            )}
          >
            {agentFilterLabels[f]} <span className="tabular-nums">{counts[f]}</span>
          </button>
        ))}
    </div>
  )
}

/** AgentsTab is the agent cards grouped by team, one server page at a time ("Show more agents"), under the status chips. */
const AgentsTab = memo(function AgentsTab() {
  const { org } = useOrg()
  const list = useAgentSummaries(org.orgId)
  const now = useNow()
  const [filter, setFilter] = useState<AgentFilter>('all')
  const counts = useMemo(() => filterCounts(list.agents ?? [], now), [list.agents, now])
  const shown = useMemo(() => (list.agents ?? []).filter((a) => matchesFilter(a, filter, now)), [list.agents, filter, now])
  const teams = useMemo(() => groupByTeam(shown), [shown])
  // One task dialog for all cards: a card has a plain "New task" button, not a dialog of its own. The callback is
  // stable, so opening the dialog does not render the memoised cards again.
  const [newTask, setNewTask] = useState<{ open: boolean; agentId?: string; opener?: HTMLElement }>({ open: false })
  const openNewTask = useCallback((agentId: string, opener: HTMLElement) => setNewTask({ open: true, agentId, opener }), [])
  const onNewTask = org.role >= OrgRole.MEMBER ? openNewTask : undefined
  return (
    <div className="grid gap-6">
      {onNewTask && <NewTaskDialog agentId={newTask.agentId} open={newTask.open} returnFocus={newTask.opener} onOpenChange={(open) => setNewTask((s) => ({ ...s, open }))} />}
      <QueryError error={list.isError ? list.error : undefined} />
      {list.isPending ? (
        <SkeletonRows label="Loading agents…" />
      ) : list.isError && !list.agents ? null : (list.agents ?? []).length === 0 ? (
        <NoAgents />
      ) : (
        <>
          <p className="text-muted-foreground text-sm" data-testid="overview-summary">
            {(list.agents?.length ?? 0) === 1 ? '1 agent' : `${list.agents?.length} agents`}{list.hasMore ? ' so far' : ''} · {counts['waiting-you']} need you · {spentTodayTotal(list.agents ?? [])} spent today
          </p>
          <AgentFilterChips counts={counts} value={filter} onChange={setFilter} />
          {teams.length === 0 && <p className="text-muted-foreground text-sm">No agent has this status.</p>}
          {teams.map((t, i) => (
            <section key={t.team} aria-labelledby={`team-${t.team === '' ? 'none' : encodeURIComponent(t.team)}`} className="grid gap-3">
              <h2 id={`team-${t.team === '' ? 'none' : encodeURIComponent(t.team)}`} className="text-sm font-semibold">
                {t.label} <span className="text-muted-foreground font-normal">· {teamCount(t.agents.length, list.hasMore && filter === 'all' && i === teams.length - 1)}</span>
              </h2>
              <div className="grid gap-3 sm:grid-cols-2 xl:grid-cols-3">
                {t.agents.map((a) => (
                  <AgentCard key={a.agentId} agent={a} now={now} onNewTask={onNewTask} />
                ))}
              </div>
            </section>
          ))}
        </>
      )}
      {list.hasMore && !list.isError && (
        <Button variant="outline" size="sm" className="w-fit" disabled={list.isFetchingMore} onClick={list.loadMore}>
          {list.isFetchingMore ? 'Loading more agents…' : 'Show more agents'}
        </Button>
      )}
      {list.isError && list.agents && <p className="text-muted-foreground text-sm">This list may be incomplete.</p>}
    </div>
  )
})

/**
 * teamCount is the size of a team heading. The server orders by team with "No team" last, so while pages remain only
 * the last group can be partial: it says "so far".
 */
function teamCount(n: number, partial: boolean) {
  return `${n === 1 ? '1 agent' : `${n} agents`}${partial ? ' so far' : ''}`
}

/** ChartTab is the reports-to trees. It loads every page first: a tree with a missing page would put agents in the wrong place. */
function ChartTab() {
  const { org } = useOrg()
  const list = useAgentSummaries(org.orgId, { all: true })
  const teams = useMemo(() => groupByTeam(list.agents ?? []), [list.agents])
  // Wait for every page only on the first load. A later poll can find one more page (an agent added earlier in the
  // order); the chart then stays, with its open branches and its focus, while that page loads.
  const [loaded, setLoaded] = useState(false)
  const complete = !list.isPending && !list.hasMore
  if (complete && !loaded) setLoaded(true)
  return (
    <div className="grid gap-4">
      <QueryError error={list.isError ? list.error : undefined} />
      {!loaded && !list.isError ? (
        <SkeletonRows label="Loading agents…" />
      ) : list.isError && !list.agents ? null : teams.length === 0 ? (
        <NoAgents />
      ) : (
        <>
          <p className="text-muted-foreground text-sm">
            Each team is a tree of who reports to whom. Use the arrow keys to move and to open or close a branch, and Enter to open an agent.
          </p>
          <AgentChart teams={teams} />
        </>
      )}
      {list.isError && list.agents && <p className="text-muted-foreground text-sm">This chart may be incomplete.</p>}
    </div>
  )
}
