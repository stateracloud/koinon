// SPDX-License-Identifier: Apache-2.0

import { create } from '@bufbuild/protobuf'
import { createRouterTransport } from '@connectrpc/connect'
import { screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { describe, expect, it } from 'vitest'
import { AgentService, AgentStatus, AgentSummarySchema } from '@/gen/koinon/agent/v1alpha1/agent_pb'
import { ApprovalService } from '@/gen/koinon/approval/v1alpha1/approval_pb'
import { AuthService, OrgRole } from '@/gen/koinon/auth/v1alpha1/auth_pb'
import { TaskService, TaskState, type CreateTaskRequest } from '@/gen/koinon/task/v1alpha1/task_pb'
import { agent, renderApp, task, whoAmI } from '@/test-utils'

// The global "New task" action of the rc.35 UI pass (#1594): on the Overview, on the Board and on each active card.
function setup(role = OrgRole.MEMBER) {
  const creates: CreateTaskRequest[] = []
  const transport = createRouterTransport(({ service }) => {
    service(AuthService, { whoAmI: () => whoAmI({ role }) })
    service(AgentService, {
      listAgents: () => ({ agents: [agent('a-1', 'Repo helper'), agent('a-2', 'Docs helper')] }),
      listAgentSummaries: () => ({
        agents: [create(AgentSummarySchema, { agentId: 'a-2', displayName: 'Docs helper', status: AgentStatus.ACTIVE, model: 'm', spentTodayUsd: '0' })],
      }),
    })
    service(TaskService, {
      listTasks: () => ({ tasks: [] }),
      getTask: () => ({ task: task('t-9', 'Fix the typo', TaskState.SUBMITTED), events: [], runs: [] }),
      createTask: (req) => {
        creates.push(req)
        return { task: task('t-9', req.title, TaskState.SUBMITTED) }
      },
    })
    service(ApprovalService, { listApprovals: () => ({ approvals: [] }) })
  })
  renderApp(transport, '/')
  return creates
}

describe('NewTaskButton', () => {
  it('creates a task from the Overview and opens it', async () => {
    const creates = setup()
    await userEvent.click(await screen.findByRole('button', { name: 'New task' }))
    const form = await screen.findByRole('form', { name: 'New task' })
    await userEvent.type(within(form).getByLabelText('Title'), 'Fix the typo')
    await userEvent.click(within(form).getByRole('button', { name: 'Create task' }))
    await waitFor(() => expect(creates).toHaveLength(1))
    expect(creates[0]).toMatchObject({ title: 'Fix the typo', agentId: 'a-1' })
    expect(await screen.findByRole('heading', { name: 'Fix the typo' })).toBeInTheDocument()
  })

  it('starts the form of a card on that agent', async () => {
    const creates = setup()
    const card = within(await screen.findByRole('article', { name: 'Docs helper' }))
    await userEvent.click(card.getByRole('button', { name: 'New task for Docs helper' }))
    const form = await screen.findByRole('form', { name: 'New task' })
    await userEvent.type(within(form).getByLabelText('Title'), 'Read the docs')
    await userEvent.click(within(form).getByRole('button', { name: 'Create task' }))
    await waitFor(() => expect(creates).toHaveLength(1))
    expect(creates[0].agentId).toBe('a-2')
  })

  it('gives focus back to the card button when the shared dialog closes', async () => {
    setup()
    const card = within(await screen.findByRole('article', { name: 'Docs helper' }))
    const button = card.getByRole('button', { name: 'New task for Docs helper' })
    await userEvent.click(button)
    await screen.findByRole('form', { name: 'New task' })
    await userEvent.keyboard('{Escape}')
    await waitFor(() => expect(screen.queryByRole('form', { name: 'New task' })).not.toBeInTheDocument())
    expect(button).toHaveFocus()
  })

  it('does not show for a viewer', async () => {
    setup(OrgRole.VIEWER)
    await screen.findByRole('heading', { name: 'Overview' })
    expect(screen.queryByRole('button', { name: 'New task' })).not.toBeInTheDocument()
  })
})
