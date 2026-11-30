// SPDX-License-Identifier: Apache-2.0

import { useQuery } from '@connectrpc/connect-query'
import { useMemo, useState } from 'react'
import { describeError } from '@/lib/api-error'
import { closeOnly } from '@/lib/editing'
import { AmountForm } from '@/components/amount-form'
import { ConfirmAction } from '@/components/confirm-action'
import { OrgUsage } from '@/components/org-usage'
import { RequireAdmin } from '@/components/require-admin'
import { Alert, AlertDescription } from '@/components/ui/alert'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { BudgetService, type AgentBudget, type OrgBudget } from '@/gen/koinon/budget/v1alpha1/budget_pb'
import { useBudgetActions } from '@/hooks/use-spend-actions'
import { formatDate, isAgentUnhealthy, nextMonthStart, noticeText, overridden } from '@/lib/budgets'
import { formatUSD, formatUSDExact } from '@/lib/cost'
import { Meter } from '@/components/ui/meter'
import { percent, remaining } from '@/lib/money'
import { useOrg } from '@/lib/org-context'
import { Link } from '@tanstack/react-router'
import { settingsWidth } from '@/lib/layout'

/** BudgetsPage shows the org’s monthly cap, the agents’ daily limits and the notices about them (ADR 0056, plan item BG1). */
export function BudgetsPage() {
  return (
    <div className={settingsWidth}>
      <RequireAdmin what="budgets">
        <BudgetsContent />
      </RequireAdmin>
    </div>
  )
}

function BudgetsContent() {
  const { org } = useOrg()
  const orgId = org.orgId
  const actions = useBudgetActions(orgId)
  const budget = useQuery(BudgetService.method.getOrgBudget, { orgId })
  const agents = useQuery(BudgetService.method.listAgentBudgets, { orgId })
  const failed = budget.error ?? agents.error
  return (
    <>
      <h1 className="text-xl font-semibold">Budgets</h1>
      <p className="text-muted-foreground text-sm">
        Budgets stop spending, not just report it. The first limit an agent reaches stops its run: its own daily limit (UTC day), the org’s monthly cap (calendar month, UTC) or the platform ceiling. The amounts count
        what the models cost, using the <Link to="/settings/prices" className="underline">prices</Link> you see.
      </p>
      {failed && (
        <Alert variant="destructive" role="alert">
          <AlertDescription>{describeError(failed).message}</AlertDescription>
        </Alert>
      )}
      {budget.isPending ? <p role="status">Loading the budget…</p> : budget.data?.budget && <OrgCap budget={budget.data.budget} actions={actions} />}
      <OrgUsage orgId={orgId} />
      <AgentLimits loading={agents.isPending} list={agents.data?.budgets ?? []} actions={actions} />
      <Notices orgId={orgId} actions={actions} agents={agents.data?.budgets ?? []} />
    </>
  )
}

type Actions = ReturnType<typeof useBudgetActions>

function OrgCap({ budget: b, actions }: { budget: OrgBudget; actions: Actions }) {
  const [refused, setRefused] = useState<string>()
  const [editing, setEditing] = useState(false)
  const used = b.monthlyCapUsd ? percent(b.spentThisMonthUsd, b.monthlyCapUsd) : undefined
  const left = b.monthlyCapUsd ? remaining(b.monthlyCapUsd, b.spentThisMonthUsd) : undefined
  const estShare = percent(b.estimatedThisMonthUsd, b.spentThisMonthUsd)
  const [now] = useState(() => new Date())
  const resets = nextMonthStart(now)
  const checks = Number(b.systemChecksThisMonthUsd) > 0
  return (
    <section aria-labelledby="org-cap" className="bg-card grid gap-4 rounded-md border p-4">
      <div className="flex flex-wrap items-baseline justify-between gap-2">
        <h2 id="org-cap" className="text-lg font-semibold">
          Monthly cap
        </h2>
        <p className="text-muted-foreground text-sm">Calendar month, UTC. Resets {resets.toISOString().slice(0, 10)}.</p>
      </div>
      <dl className="grid grid-cols-1 gap-4 sm:grid-cols-3">
        <Figure label="Spent this month" usd={b.spentThisMonthUsd} />
        <Figure label="Monthly cap" usd={b.monthlyCapUsd} none="No cap" />
        {left !== undefined && <Figure label="Left" usd={left} />}
      </dl>
      {used !== undefined && (
        <div className="grid gap-1">
          <Meter label="Share of the monthly cap spent" value={used} max={100} warnAt={80} valueText={`${used}% used`} className="[&_[role=meter]]:h-4" />
          <p className="text-muted-foreground text-xs">You are told at 80% and at 100%. At 100%, every open run of the org stops.</p>
        </div>
      )}
      <ul className="text-muted-foreground grid gap-1 text-sm" aria-label="About this month">
        <li title="Estimated when a provider reports no usage. It counts toward the cap.">{estShare === undefined ? 'Nothing spent yet.' : `${estShare}% of the spend is estimated (${formatUSD(b.estimatedThisMonthUsd)}).`}</li>
        {checks && (
          <li title="Small requests Koinon makes to test providers and connections. They count toward the cap and belong to no agent.">
            System checks <span className="text-foreground">{formatUSD(b.systemChecksThisMonthUsd)}</span>
          </li>
        )}
        <li>{b.platformCeilingUsd ? `Platform ceiling ${formatUSD(b.platformCeilingUsd)}. Platform admins set it; your cap cannot be higher.` : 'No platform ceiling. Platform admins can set one.'}</li>
      </ul>
      {refused && (
        <Alert variant="destructive" role="alert">
          <AlertDescription>{refused}</AlertDescription>
        </Alert>
      )}
      {editing ? (
        <AmountForm id="cap" label="Monthly cap in US dollars" submitLabel="Save cap" initial={b.monthlyCapUsd} help="When the month’s spend reaches it, every open run of the org stops. You are told at 80% and at 100%." onSave={actions.setMonthlyCap} onSaved={() => setEditing(false)} />
      ) : (
        <div className="flex flex-wrap gap-2">
          <Button variant="outline" size="sm" onClick={() => setEditing(true)}>
            {b.monthlyCapUsd ? 'Change cap' : 'Set a cap'}
          </Button>
          {b.monthlyCapUsd && (
            <ConfirmAction
              label="Remove"
              subject="the monthly cap"
              consequence="Remove the monthly cap? Agents keep their daily limits."
              confirmLabel="Remove cap"
              onConfirm={() => actions.setMonthlyCap('')}
              onError={setRefused}
            />
          )}
        </div>
      )}
    </section>
  )
}

function AgentLimits({ loading, list, actions }: { loading: boolean; list: AgentBudget[]; actions: Actions }) {
  const [editing, setEditing] = useState<string>()
  const suffix = useMemo(() => uniqueNameSuffix(list), [list])
  return (
    <section aria-labelledby="agent-limits" className="grid gap-3">
      <h2 id="agent-limits" className="text-lg font-semibold">
        Agent daily limits
      </h2>
      <p className="text-muted-foreground text-sm">Each agent starts with the limit of its template. A change here leaves the template as it is. Days are UTC.</p>
      {loading ? (
        <p role="status">Loading the limits…</p>
      ) : list.length === 0 ? (
        <p className="text-muted-foreground text-sm">No agents yet.</p>
      ) : (
        <div className="bg-card relative overflow-x-auto rounded-md border">
          <table aria-label="Agent daily limits" className="w-full min-w-[640px] text-sm tabular-nums">
            <thead>
              <tr className="text-muted-foreground text-left text-xs">
                <th scope="col" className="px-4 py-2 font-medium">Agent</th>
                <th scope="col" className="px-4 py-2 text-right font-medium">Today</th>
                <th scope="col" className="px-4 py-2 text-right font-medium">Left today</th>
                <th scope="col" className="px-4 py-2 text-right font-medium">Daily limit</th>
              </tr>
            </thead>
            <tbody>
              {list.map((a) => {
                const left = remaining(a.dailyLimitUsd, a.spentTodayUsd)
                const name = a.agentName || a.agentId.slice(0, 8)
                return (
                  <tr key={a.agentId} className="border-t align-top">
                    <th scope="row" className="px-4 py-2 text-left font-medium">
                      {name}
                      {suffix.get(a.agentId) && <span className="text-muted-foreground font-normal"> ({suffix.get(a.agentId)})</span>}
                    </th>
                    <td className="px-4 py-2 text-right" title={formatUSDExact(a.spentTodayUsd)}>{formatUSD(a.spentTodayUsd)}</td>
                    <td className="px-4 py-2 text-right">{left !== undefined ? formatUSD(left) : '-'}</td>
                    <td className="px-4 py-2 text-right">
                      {editing === a.agentId ? (
                        <AmountForm
                          id={`limit-${a.agentId}`}
                          label={`Daily limit for ${a.agentName || 'the agent'}, in US dollars`}
                          submitLabel={`Save limit for ${a.agentName || 'the agent'}`}
                          initial={a.dailyLimitUsd}
                          onSave={(usd) => actions.setAgentLimit(a.agentId, usd)}
                          onSaved={closeOnly(setEditing, a.agentId)}
                        />
                      ) : (
                        <div className="flex flex-wrap items-center justify-end gap-2">
                          <span title={overridden(a.dailyLimitUsd, a.templateDefaultUsd) ? `Changed from the template default ${formatUSD(a.templateDefaultUsd)}` : 'The template default'}>
                            {formatUSD(a.dailyLimitUsd)}
                            {overridden(a.dailyLimitUsd, a.templateDefaultUsd) && <span className="text-muted-foreground"> (changed)</span>}
                          </span>
                          <Button variant="outline" size="xs" aria-label={`Change limit of ${a.agentName || 'the agent'}`} onClick={() => setEditing(a.agentId)}>
                            Change
                          </Button>
                        </div>
                      )}
                    </td>
                  </tr>
                )
              })}
            </tbody>
          </table>
        </div>
      )}
    </section>
  )
}

function Notices({ orgId, actions, agents }: { orgId: string; actions: Actions; agents: AgentBudget[] }) {
  const list = useQuery(BudgetService.method.listNotifications, { orgId })
  const names = useMemo(() => new Map(agents.map((a) => [a.agentId, a.agentName])), [agents])
  const items = list.data?.notifications ?? []
  return (
    <section aria-labelledby="notices" className="grid gap-3">
      <h2 id="notices" className="text-lg font-semibold">
        Notifications
      </h2>
      {list.error && (
        <Alert variant="destructive" role="alert">
          <AlertDescription>{describeError(list.error).message}</AlertDescription>
        </Alert>
      )}
      {list.isPending ? (
        <p role="status">Loading notifications…</p>
      ) : items.length === 0 ? (
        <p className="text-muted-foreground text-sm">Nothing yet. You are told when a limit reaches 80% and 100%.</p>
      ) : (
        <ul className="grid gap-2" aria-label="Notifications">
          {items.map((n) => (
            <li key={n.id} className="bg-card flex flex-wrap items-center gap-2 rounded-md border p-3 text-sm">
              <span className="min-w-0 flex-1">
                {!n.readAt && <Badge className="mr-2">New</Badge>}
                {noticeText(n, names)} <span className="text-muted-foreground">{formatDate(n.createdAt)}</span>
                {isAgentUnhealthy(n) && n.agentId && (
                  <>
                    {' '}
                    <Link to="/agents/$agentId" params={{ agentId: n.agentId }} className="underline">
                      Open the agent
                    </Link>
                  </>
                )}
              </span>
              {!n.readAt && (
                <Button variant="outline" size="sm" aria-label={`Mark as read: ${noticeText(n, names)}`} onClick={() => void actions.markRead(n.id)}>
                  Mark as read
                </Button>
              )}
            </li>
          ))}
        </ul>
      )}
    </section>
  )
}

/** Figure is one number of the month summary: the rounded amount, the exact value in the tooltip. */
function Figure({ label, usd, none }: { label: string; usd: string; none?: string }) {
  return (
    <div className="grid gap-0.5">
      <dt className="text-muted-foreground text-sm">{label}</dt>
      <dd className="text-2xl font-semibold tabular-nums" title={usd ? formatUSDExact(usd) : undefined}>
        {usd ? formatUSD(usd) : none}
      </dd>
    </div>
  )
}

/** uniqueNameSuffix gives two agents with one name a number each ("2", "3"), so their rows differ. The first keeps the plain name. */
function uniqueNameSuffix(list: AgentBudget[]): Map<string, string> {
  const seen = new Map<string, number>()
  const out = new Map<string, string>()
  for (const a of list) {
    const n = (seen.get(a.agentName) ?? 0) + 1
    seen.set(a.agentName, n)
    if (n > 1) out.set(a.agentId, String(n))
  }
  return out
}
