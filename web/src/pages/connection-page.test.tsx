// SPDX-License-Identifier: Apache-2.0

import { create } from '@bufbuild/protobuf'
import { createRouterTransport } from '@connectrpc/connect'
import { screen } from '@testing-library/react'
import { describe, expect, it } from 'vitest'
import { AuthService } from '@/gen/koinon/auth/v1alpha1/auth_pb'
import { CheckResultSchema, ConnectionSchema, ConnectionService, ConnectionStatus, GitHubConnectionSchema } from '@/gen/koinon/connection/v1alpha1/connection_pb'
import { githubConnectorType } from '@/test-fixtures'
import { orgId, renderApp, whoAmI } from '@/test-utils'

function setup(ciDirs: string[], lastTest: ReturnType<typeof create<typeof CheckResultSchema>>[] = []) {
  const conn = create(ConnectionSchema, {
    lastTest,
    id: 'c-1',
    orgId,
    connector: 'github',
    displayName: 'Acme GitHub',
    status: ConnectionStatus.FAILING,
    settings: { case: 'github', value: create(GitHubConnectionSchema, { appId: 12n, installationId: 34n, ciDirs }) },
  })
  const transport = createRouterTransport(({ service }) => {
    service(AuthService, { whoAmI: () => whoAmI() })
    service(ConnectionService, {
      listConnectorTypes: () => ({ connectorTypes: [githubConnectorType()] }),
      getConnection: () => ({ connection: conn }),
    })
  })
  renderApp(transport, '/connections/c-1')
}

describe('ConnectionPage CI directories', () => {
  it('lists the connection CI directories', async () => {
    setup(['ci/pipelines', 'build/ci'])
    expect(await screen.findByText('ci/pipelines, build/ci')).toBeInTheDocument()
    expect(screen.getByText('CI directories')).toBeInTheDocument()
  })

  it('says none besides the connectors when empty', async () => {
    setup([])
    expect(await screen.findByText("none besides the connector's")).toBeInTheDocument()
  })
})

describe('ConnectionPage gateway check (#1787)', () => {
  it('shows the gateway warning of the last test as a warning, with its message', async () => {
    setup(
      [],
      [
        create(CheckResultSchema, { check: 'github.app', step: 'generate-key', ok: true, message: 'authenticated' }),
        create(CheckResultSchema, {
          check: 'gateway',
          ok: true,
          warning: true,
          message: 'Koinon could not test github.com through koinon-gateway, as agents reach it (koinon-gateway did not answer).',
        }),
      ],
    )
    const others = await screen.findByRole('list', { name: 'Other checks' })
    expect(others).toHaveTextContent('Warning: Koinon could not test github.com through koinon-gateway')
    expect(others).toHaveTextContent('(gateway)')
    expect(others).not.toHaveTextContent('Passed')
  })
})
