// SPDX-License-Identifier: Apache-2.0

import { createClient } from '@connectrpc/connect'
import { createConnectQueryKey, useTransport } from '@connectrpc/connect-query'
import { useQueryClient } from '@tanstack/react-query'
import { useMemo } from 'react'
import type { MessageInitShape } from '@bufbuild/protobuf'
import { RegistryConnectionService, type RegistryConnectionInputSchema } from '@/gen/koinon/registry/v1alpha1/registry_pb'

// Plain client calls rather than useMutation, like useOAuthClientActions: TanStack Query would keep the request,
// with its login, in its mutation cache.

export type RegistryInput = MessageInitShape<typeof RegistryConnectionInputSchema>

/** useRegistryConnectionActions returns the write calls of RegistryConnectionService for one org; each refreshes the list. */
export function useRegistryConnectionActions(orgId: string) {
  const transport = useTransport()
  const queryClient = useQueryClient()
  return useMemo(() => {
    const client = createClient(RegistryConnectionService, transport)
    const refresh = () => queryClient.invalidateQueries({ queryKey: createConnectQueryKey({ schema: RegistryConnectionService, cardinality: undefined }) })
    const done = async <T>(p: Promise<T>) => {
      try {
        return await p
      } finally {
        await refresh()
      }
    }
    return {
      create: (input: RegistryInput) => done(client.createRegistryConnection({ orgId, connection: input })),
      update: (id: string, input: RegistryInput) => done(client.updateRegistryConnection({ orgId, id, connection: input })),
      remove: (id: string) => done(client.deleteRegistryConnection({ orgId, id })),
      grant: (id: string, agentId: string) => done(client.grantRegistryConnection({ orgId, id, agentId })),
      revoke: (id: string, agentId: string) => done(client.revokeRegistryConnection({ orgId, id, agentId })),
    }
  }, [transport, queryClient, orgId])
}

export type RegistryConnectionActions = ReturnType<typeof useRegistryConnectionActions>
