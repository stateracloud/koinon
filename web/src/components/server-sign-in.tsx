// SPDX-License-Identifier: Apache-2.0

import { createConnectQueryKey, useMutation, useQuery } from '@connectrpc/connect-query'
import { useQueryClient } from '@tanstack/react-query'
import { useState } from 'react'
import { ConfirmAction } from '@/components/confirm-action'
import { Alert, AlertDescription } from '@/components/ui/alert'
import { Badge } from '@/components/ui/badge'
import { InlineError, QueryError } from '@/components/ui/inline-error'
import { SignInStart } from '@/components/sign-in-start'
import { McpServerService, type Server, type SignIn } from '@/gen/koinon/mcpserver/v1alpha1/mcpserver_pb'
import { signInStatusText, signInText } from '@/lib/mcp-sign-in'
import { toast } from '@/lib/toast'

/**
 * ServerSignIn is the org's sign-in to one server (ADR 0096 A2, A4): whose account the agents use, its state, a flag
 * when the person who signed in left the org, and Revoke. Revoke deletes Koinon's copy in every case; when the
 * authorization server does not confirm the revocation, the page says so with the provider to revoke at by hand.
 */
export function ServerSignIn({ orgId, server }: { orgId: string; server: Server }) {
  const queryClient = useQueryClient()
  const list = useQuery(McpServerService.method.listSignIns, { orgId })
  const revoke = useMutation(McpServerService.method.revokeSignIn, {
    // The list loads again in the background: the answer of the revoke (its warning) shows at once.
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: createConnectQueryKey({ schema: McpServerService.method.listSignIns, cardinality: undefined }) })
    },
  })
  const [warning, setWarning] = useState<string>()
  const signIn = list.data?.signIns.find((s) => s.serverId === server.id)
  // The warning of a failed revocation shows on its own: the list of sign-ins can still hold the revoked sign-in
  // while it loads again, or fail to load.
  return (
    <>
      {warning && (
        <Alert variant="destructive">
          <AlertDescription>{warning}</AlertDescription>
        </Alert>
      )}
      {list.error ? (
        <QueryError error={list.error} />
      ) : signIn ? (
        <SignInSection
          orgId={orgId}
          server={server}
          signIn={signIn}
          onRevoke={async () => {
            const res = await revoke.mutateAsync({ orgId, signInId: signIn.id })
            setWarning(res.revocationWarning?.text)
            if (!res.revocationWarning) toast(`Revoked the sign-in of ${server.name}.`)
          }}
        />
      ) : (
        list.data &&
        server.signInRequired && (
          <section aria-label="Sign-in" className="bg-card grid gap-2 rounded-md border p-4">
            <h2 className="text-base font-semibold">Sign-in</h2>
            <p className="text-sm">{server.name} asks each user to sign in. Nobody has signed in for the org yet: agents cannot use it.</p>
            <SignInStart orgId={orgId} server={server} again={false} />
          </section>
        )
      )}
    </>
  )
}

/** SignInSection is the sign-in of one server with its Revoke button. */
function SignInSection({ orgId, server, signIn, onRevoke }: { orgId: string; server: Server; signIn: SignIn; onRevoke: () => Promise<void> }) {
  const [error, setError] = useState<string>()
  const t = signInText(signIn, server.name)
  return (
    <section aria-label="Sign-in" className="bg-card grid gap-2 rounded-md border p-4">
      <h2 className="text-base font-semibold">Sign-in</h2>
      <p className="text-sm">{t.account}</p>
      <p className="text-muted-foreground text-sm">
        {t.when} {signInStatusText(signIn.status)}
      </p>
      {signIn.signerLeft && (
        <Alert variant="destructive">
          <AlertDescription>
            {signIn.signerName || 'The person who signed in'} is no longer a member of this org. Agents still call {server.name} with that account. Revoke the
            sign-in, and ask a member to sign in again.
          </AlertDescription>
        </Alert>
      )}
      {t.park && <p className="text-muted-foreground text-sm">{t.park}</p>}
      {signIn.status !== 'active' && <SignInStart orgId={orgId} server={server} again />}
      <div>
        <ConfirmAction
          label="Revoke"
          subject={`the sign-in of ${server.name}`}
          consequence={`Revoke the sign-in of ${server.name} at ${signIn.issuerHost}? Koinon deletes its copy. Agents cannot call ${server.name} until a person signs in again.`}
          confirmLabel="Revoke sign-in"
          onConfirm={async () => {
            setError(undefined)
            await onRevoke()
          }}
          onError={setError}
        />
      </div>
      <InlineError message={error} />
    </section>
  )
}

/**
 * SignerLeftBadge flags a server whose sign-in was made by a person who left the org (ADR 0096 section 4). The page
 * reads the list of sign-ins once and gives each row its sign-in.
 */
export function SignerLeftBadge({ signIn }: { signIn: SignIn | undefined }) {
  if (!signIn?.signerLeft) return null
  return (
    <Badge variant="destructive" title={`${signIn.signerName || 'The person who signed in'} left the org; agents still use that account`}>
      Signer left the org
    </Badge>
  )
}
