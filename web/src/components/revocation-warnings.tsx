// SPDX-License-Identifier: Apache-2.0

import { createConnectQueryKey, useMutation, useQuery } from '@connectrpc/connect-query'
import { useQueryClient } from '@tanstack/react-query'
import { Alert, AlertDescription, AlertTitle } from '@/components/ui/alert'
import { Button } from '@/components/ui/button'
import { QueryError } from '@/components/ui/inline-error'
import { McpServerService } from '@/gen/koinon/mcpserver/v1alpha1/mcpserver_pb'

/**
 * RevocationWarnings shows each sign-in that Koinon deleted while its authorization server did not confirm the
 * revocation of its tokens (ADR 0096 A4.3). A warning stays until an admin revokes Koinon's access at the provider by
 * hand and dismisses it.
 */
export function RevocationWarnings({ orgId }: { orgId: string }) {
  const queryClient = useQueryClient()
  const list = useQuery(McpServerService.method.listSignIns, { orgId })
  const dismiss = useMutation(McpServerService.method.dismissRevocationWarning, {
    onSuccess: () => queryClient.invalidateQueries({ queryKey: createConnectQueryKey({ schema: McpServerService.method.listSignIns, cardinality: undefined }) }),
  })
  const warnings = list.data?.revocationWarnings ?? []
  if (list.error) return <QueryError error={list.error} />
  if (warnings.length === 0) return null
  return (
    <>
      {warnings.map((w) => (
        // role "status": a warning stays until it is dismissed, so it is not read out at once on each page load.
        <Alert key={w.id} variant="destructive" role="status">
          <AlertTitle>
            The sign-in of {w.serverName} was removed, but {w.issuerHost} did not confirm the revocation
          </AlertTitle>
          <AlertDescription>
            <p>{w.text}</p>
            <Button
              size="sm"
              variant="outline"
              className="mt-2"
              disabled={dismiss.isPending}
              onClick={() => dismiss.mutate({ orgId, warningId: w.id })}
            >
              {/* The visible text is the whole name, so a person who reads the button can say it (WCAG 2.5.3). */}
              Dismiss the warning for {w.serverName}: I revoked Koinon's access at {w.issuerHost}
            </Button>
          </AlertDescription>
        </Alert>
      ))}
      <QueryError error={dismiss.error ?? undefined} />
    </>
  )
}
