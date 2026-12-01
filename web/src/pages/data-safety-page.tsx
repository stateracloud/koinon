// SPDX-License-Identifier: Apache-2.0

import { LeakGuardSettings } from '@/components/leak-guard-settings'
import { RequireAdmin } from '@/components/require-admin'
import { PageHeader } from '@/components/ui/page-header'
import { settingsWidth } from '@/lib/layout'
import { useOrg } from '@/lib/org-context'

/**
 * DataSafetyPage is the "Data safety" item of the Settings group (the rc.35 UI pass, #1594). It holds the settings that
 * decide what an agent may send out of the org: the leak guard's match threshold, the fetch-trusted hosts and the
 * code-host scope. They were at the end of the MCP servers list; they are not about one server. Admins and owners only.
 */
export function DataSafetyPage() {
  const { org } = useOrg()
  return (
    <div className={settingsWidth}>
      <PageHeader title="Data safety" description="What an agent may send out of this org. These settings apply to every agent and every MCP server." />
      <RequireAdmin what="the data safety settings">
        <LeakGuardSettings orgId={org.orgId} />
      </RequireAdmin>
    </div>
  )
}
