// SPDX-License-Identifier: Apache-2.0

import { createClient } from '@connectrpc/connect'
import { createConnectQueryKey, useTransport } from '@connectrpc/connect-query'
import { useQueryClient } from '@tanstack/react-query'
import { useMemo } from 'react'
import { McpOAuthClientService, type AssertionAudience, type AssertionKey, type ClientAuthMethod } from '@/gen/koinon/mcpserver/v1alpha1/oauth_client_pb'

// Plain client calls rather than useMutation, like useMcpActions: TanStack Query would keep the request, with
// its client secret, in its mutation cache.

/**
 * OAuthClientInput is what an admin enters for a client. clientSecret is empty for none and private_key_jwt, or to
 * keep the stored one. assertionAudience and assertionKey are for private_key_jwt.
 */
export type OAuthClientInput = {
  clientId: string
  auth: ClientAuthMethod
  clientSecret: string
  assertionAudience?: AssertionAudience
  assertionKey?: AssertionKey
}

/** useOAuthClientActions returns the write calls of McpOAuthClientService for one org; each refreshes the list. */
export function useOAuthClientActions(orgId: string) {
  const transport = useTransport()
  const queryClient = useQueryClient()
  return useMemo(() => {
    const client = createClient(McpOAuthClientService, transport)
    const refresh = () => queryClient.invalidateQueries({ queryKey: createConnectQueryKey({ schema: McpOAuthClientService, cardinality: undefined }) })
    const done = async <T>(p: Promise<T>) => {
      try {
        return await p
      } finally {
        await refresh()
      }
    }
    return {
      createClient: (issuer: string, i: OAuthClientInput) => done(client.createOAuthClient({ orgId, issuer, ...i })),
      replaceClient: (id: string, i: OAuthClientInput) => done(client.replaceOAuthClient({ orgId, id, ...i })),
      deleteClient: (id: string) => done(client.deleteOAuthClient({ orgId, id })),
    }
  }, [transport, queryClient, orgId])
}

export type OAuthClientActions = ReturnType<typeof useOAuthClientActions>
