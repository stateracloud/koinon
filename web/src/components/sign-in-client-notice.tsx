// SPDX-License-Identifier: Apache-2.0

import { useQuery } from '@connectrpc/connect-query'
import { Link } from '@tanstack/react-router'
import { McpOAuthClientService, SignInClientIdentity } from '@/gen/koinon/mcpserver/v1alpha1/oauth_client_pb'
import { useOrg } from '@/lib/org-context'

/**
 * SignInClientNotice says whether an admin must enter an OAuth client before Koinon can sign in to the server at
 * url (#1827): when its authorization server supports neither a client ID metadata document nor dynamic client
 * registration. It links to the form, with the issuer filled in. It shows nothing for the other cases.
 */
export function SignInClientNotice({ url }: { url: string }) {
  const { org } = useOrg()
  const found = useQuery(McpOAuthClientService.method.discoverOAuthClient, { orgId: org.orgId, serverUrl: url }, { enabled: !!url, staleTime: 60_000 })
  const d = found.data
  if (!d) return null
  if (d.identity === SignInClientIdentity.NEEDS_CLIENT) {
    return (
      <div role="status" className="grid gap-1 rounded-md border p-3 text-sm">
        <p>
          The authorization server of this server, <span className="font-mono break-all">{d.issuer}</span>, supports neither a client ID metadata document nor dynamic client registration. An admin must enter an
          OAuth client for it.
        </p>
        <p>
          <Link to="/mcp-servers/oauth-clients" search={{ issuer: d.issuer }} className="underline">
            Enter an OAuth client for {d.issuer}
          </Link>
        </p>
      </div>
    )
  }
  if (d.identity === SignInClientIdentity.ENTERED) {
    return (
      <p role="status" className="text-sm">
        Koinon signs in at <span className="font-mono break-all">{d.issuer}</span> with the client that an admin entered.{' '}
        <Link to="/mcp-servers/oauth-clients" className="underline">
          OAuth clients
        </Link>
      </p>
    )
  }
  return null
}
