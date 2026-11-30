// SPDX-License-Identifier: Apache-2.0

import type { ReactNode } from 'react'
import { PageHeader } from '@/components/ui/page-header'
import { Badge } from '@/components/ui/badge'

/**
 * ComingSoon is a page of the rc.35 mockups whose API does not exist yet (#1594): it keeps the place in the navigation
 * and says what the page will do, so a person is not sent to a dead link. It builds no backend.
 */
export function ComingSoon({ title, description, children }: { title: string; description: string; children?: ReactNode }) {
  return (
    <div className="grid gap-4">
      <PageHeader title={title} description={description} actions={<Badge variant="secondary">Coming soon</Badge>} />
      {children}
    </div>
  )
}
