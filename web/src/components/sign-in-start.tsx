// SPDX-License-Identifier: Apache-2.0

import { useMutation } from '@connectrpc/connect-query'
import { useEffect, useRef } from 'react'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { InlineError } from '@/components/ui/inline-error'
import { McpServerService, type Server, type SignIn } from '@/gen/koinon/mcpserver/v1alpha1/mcpserver_pb'
import { describeError } from '@/lib/api-error'
import { needsSignIn } from '@/lib/mcp-sign-in'

/**
 * SignInStart starts the org's sign-in to a server (ADR 0096 A2; issue #1805). It asks koinon-api for the
 * authorization URL, names the authorization server ("You are signing in at {host}"), and lets the person continue
 * there. The browser comes back to /oauth/callback, which sends it on to the Servers page with the result.
 */
export function SignInStart({ orgId, server, again }: { orgId: string; server: Server; again: boolean }) {
  const start = useMutation(McpServerService.method.startSignIn)
  // The focus goes to the link once, when the start answers; a later render does not take it back.
  const link = useRef<HTMLAnchorElement>(null)
  useEffect(() => {
    if (start.data) link.current?.focus()
  }, [start.data])
  // The visible text is the whole name of the button (WCAG 2.5.3).
  const label = again ? `Sign in to ${server.name} again` : `Sign in to ${server.name}`
  return (
    <div className="grid gap-2">
      {/* A live region: the name of the authorization server is read out when the start answers. The focus goes to
          the link, as the button it replaces is gone. */}
      <p className="text-sm" aria-live="polite">
        {start.data && (
          <>
            You are signing in at {start.data.issuerHost}.{' '}
            <a ref={link} href={start.data.authorizationUrl} className="font-medium underline">
              Continue to {start.data.issuerHost}
            </a>
          </>
        )}
      </p>
      {!start.data && (
        <div>
          <Button size="sm" disabled={start.isPending} onClick={() => start.mutate({ orgId, serverId: server.id })}>
            {label}
          </Button>
        </div>
      )}
      <InlineError message={start.error ? describeError(start.error).message : undefined} />
    </div>
  )
}

/** NeedsSignInBadge flags a server that waits for a sign-in in the servers table (issue #1805). */
export function NeedsSignInBadge({ server, signIn }: { server: Server; signIn: SignIn | undefined }) {
  if (!needsSignIn(server, signIn)) return null
  return (
    <Badge variant="outline" title={`An org admin signs in to ${server.name} on its page; agents cannot use it until then`}>
      Needs sign-in
    </Badge>
  )
}
