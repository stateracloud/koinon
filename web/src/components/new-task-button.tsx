// SPDX-License-Identifier: Apache-2.0

import { createConnectQueryKey, useMutation, useTransport } from '@connectrpc/connect-query'
import { useQueryClient } from '@tanstack/react-query'
import { useNavigate } from '@tanstack/react-router'
import { useState } from 'react'
import { CreateTaskForm } from '@/components/create-task-form'
import { Button } from '@/components/ui/button'
import { Dialog, DialogContent, DialogDescription, DialogHeader, DialogTitle, DialogTrigger } from '@/components/ui/dialog'
import { OrgRole } from '@/gen/koinon/auth/v1alpha1/auth_pb'
import { TaskService } from '@/gen/koinon/task/v1alpha1/task_pb'
import { useAllAgents } from '@/hooks/use-all-agents'
import { describeError } from '@/lib/api-error'
import { useOrg } from '@/lib/org-context'

/**
 * NewTaskButton is the global "New task" action of the rc.35 UI pass (#1594): it opens the task form in a dialog and,
 * when the task exists, opens that task. `agentId` starts the form on one agent (the button of an agent card). It does
 * not show for a role that cannot create a task. The form, with its queries, mounts only while the dialog is open, so a
 * page of many cards does not pay for it.
 */
export function NewTaskButton({ agentId, variant = 'default', size = 'sm' }: { agentId?: string; variant?: 'default' | 'outline'; size?: 'sm' | 'default' | 'xs' }) {
  const { org } = useOrg()
  const [open, setOpen] = useState(false)
  if (org.role < OrgRole.MEMBER) return null
  return (
    <Dialog open={open} onOpenChange={setOpen}>
      <DialogTrigger asChild>
        <Button variant={variant} size={size}>
          New task
        </Button>
      </DialogTrigger>
      <NewTaskContent agentId={agentId} onCreated={() => setOpen(false)} />
    </Dialog>
  )
}

/**
 * NewTaskDialog is the task form in a dialog that its caller opens: one dialog for a page of many agent cards, so a
 * card has a plain button and not a dialog of its own (1k cards on the Overview, #1594). `returnFocus` is the button
 * that opened it; focus goes back to it when the dialog closes, as with a dialog trigger.
 */
export function NewTaskDialog({ agentId, open, onOpenChange, returnFocus }: { agentId?: string; open: boolean; onOpenChange: (open: boolean) => void; returnFocus?: HTMLElement | null }) {
  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <NewTaskContent
        key={agentId}
        agentId={agentId}
        onCreated={() => onOpenChange(false)}
        onCloseAutoFocus={(e) => {
          if (!returnFocus?.isConnected) return
          e.preventDefault()
          returnFocus.focus()
        }}
      />
    </Dialog>
  )
}

function NewTaskContent({ agentId, onCreated, onCloseAutoFocus }: { agentId?: string; onCreated: () => void; onCloseAutoFocus?: (e: Event) => void }) {
  return (
    <DialogContent onCloseAutoFocus={onCloseAutoFocus}>
      <DialogHeader>
        <DialogTitle>New task</DialogTitle>
        <DialogDescription>Hand work to an agent. The task opens when it is created.</DialogDescription>
      </DialogHeader>
      <NewTaskBody agentId={agentId} onCreated={onCreated} />
    </DialogContent>
  )
}

function NewTaskBody({ agentId, onCreated }: { agentId?: string; onCreated: () => void }) {
  const { org } = useOrg()
  const navigate = useNavigate()
  const transport = useTransport()
  const queryClient = useQueryClient()
  const agents = useAllAgents(org.orgId)
  const create = useMutation(TaskService.method.createTask, {
    onSuccess: async (res) => {
      await queryClient.invalidateQueries({ queryKey: createConnectQueryKey({ schema: TaskService.method.listTasks, transport, cardinality: undefined }) })
      onCreated()
      if (res.task) await navigate({ to: '/tasks/$taskId', params: { taskId: res.task.id } })
    },
  })
  return (
    <CreateTaskForm
      agents={agents.data?.agents ?? []}
      defaultAgentId={agentId}
      pending={create.isPending}
      error={create.error ? describeError(create.error).message : undefined}
      onCreate={(t) => create.mutateAsync({ orgId: org.orgId, agentId: t.agentId, title: t.title, message: t.message })}
    />
  )
}
