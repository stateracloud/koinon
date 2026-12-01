// SPDX-License-Identifier: Apache-2.0

import { ComingSoon } from '@/components/coming-soon'
import { Tabs, TabsContent, TabsList, TabsTrigger } from '@/components/ui/tabs'
import { workspaceWidth } from '@/lib/layout'

/**
 * TeamsPage holds Teams and the Org chart. No API exists for either yet, so both say "Coming soon". The rule of a team
 * (#1594): anyone in the org can answer for it, and the team may name one steward.
 */
export function TeamsPage() {
  return (
    <div className={workspaceWidth}>
      <Tabs defaultValue="teams">
        <TabsList aria-label="Teams">
          <TabsTrigger value="teams">Teams</TabsTrigger>
          <TabsTrigger value="chart">Org chart</TabsTrigger>
        </TabsList>
        <TabsContent value="teams">
          <ComingSoon title="Teams" description="Group agents and people. Anyone in the org can answer for a team; a team may name one steward.">
            <p className="text-muted-foreground text-sm">Koinon has no teams API yet, so you cannot create a team here.</p>
          </ComingSoon>
        </TabsContent>
        <TabsContent value="chart">
          <ComingSoon title="Org chart" description="Who works with whom: the teams, their stewards and the agents in each.">
            <p className="text-muted-foreground text-sm">The chart needs teams. It shows after teams exist.</p>
          </ComingSoon>
        </TabsContent>
      </Tabs>
    </div>
  )
}
