// SPDX-License-Identifier: Apache-2.0

import { ComingSoon } from '@/components/coming-soon'
import { workspaceWidth } from '@/lib/layout'

/** SkillsPage is the place of Skills in the navigation. No skills API exists yet (#1594). */
export function SkillsPage() {
  return (
    <div className={workspaceWidth}>
      <ComingSoon title="Skills" description="Reusable instructions and tools that you give to agents.">
        <p className="text-muted-foreground text-sm">Koinon has no skills API yet, so this page has nothing to list.</p>
      </ComingSoon>
    </div>
  )
}
