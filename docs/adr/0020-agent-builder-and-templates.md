---
status: accepted
date: 2026-10-21
area: tenancy-identity
tags: [approvals, identity, ui]
decides: design.md#20
---
# 0020. Agent builder proposes, admins activate

- Status: Accepted
- Date: 2026-10-21
- Area: tenancy-identity
- Tags: approvals, identity, ui
- Decision: [design.md#20](../design.md)

## Context

Creating a useful agent means choosing a flavor, instructions, memory, connectors, scopes, risk
presets and a budget. Forms with all of that are hard to fill in correctly, while an agent that sets
itself up would be granting itself access. Koinon's security model is that access is designed per
agent and granted by humans who own it (ADR [0005](0005-agent-identity.md),
[0007](0007-connector-model.md), [0008](0008-approvals-and-risk-tiers.md)).

## Decision

- The main way to create an agent is the agent builder: a platform-provided agent that interviews
  the user and produces an agent definition.
- Templates are building blocks the builder (or a user) starts from: flavor, instructions, suggested
  grants and presets. Templates are data in `templates/` (ADR [0027](0027-repo-and-versioning.md)).
- The result is always a draft. The builder proposes grants; it never grants them.
- Only an org admin or owner activates a draft and approves its grants.
- Users can also create an agent directly from a template without the builder; the result is still
  a draft.

```mermaid
stateDiagram-v2
  [*] --> Draft: builder or template
  Draft --> Draft: edit
  Draft --> Active: org admin/owner activates and grants
  Active --> Draft: grant change proposed
  Active --> Archived
```

## Alternatives considered

- Form-only agent editor _(reconstructed)_. Kept as the editor for drafts, but not the main path:
  too many coupled choices for a first-time user.
- Builder that can activate agents it creates for the requesting admin _(reconstructed)_. Rejected:
  makes the builder a privileged actor; a prompt-injected builder could grant access.
- Agents defined only as YAML/CRDs in Git _(reconstructed)_. Rejected for orgs (ADR
  [0003](0003-postgres-source-of-truth.md)); GitOps stays for the platform layer.

## Consequences

- Positive: the builder can be helpful without being trusted; the human activation step is the
  control point and is audited.
- Positive: templates double as the v0.1 path (agent from template) before the builder ships.
- Negative: an extra activation step for org admins; personal org owners activate their own drafts
  _(inferred)_.
- Negative: the builder is itself an agent with grants (read connector types, write drafts) that
  must be designed and tested _(inferred)_.
- Follow-ups: template format and the v0.1 demo template (ADR [0036](0036-v01-demo.md)); builder in
  v0.3 (ADR [0024](0024-roadmap.md)).

## Open questions

- Template schema and versioning (how an active agent tracks template updates).
- What the v0.1 demo template agent does (listed as still open in BOOTSTRAP.md).
- Whether changing grants on an active agent returns it to draft or creates a pending change.

## Amendment 2026-10-27 (TR1)

- `ActivateAgent` also moves an active agent to its newer proposed version ([0066](0066-triggers-and-scheduling.md)); re-activating the version it already runs is refused, so a concurrent duplicate activation gets `Aborted`.

## Amendment 2026-11-24 (blank agent and UpdateAgent, #1266)

- `CreateAgent` makes an agent without a template ([0126](0126-web-ui-v2.md) section 5). Its definition goes through the checks of a template: the schema bounds, the connector catalog, grant binding, trigger rules and the served-model check. It starts as a draft with the lowest daily spend limit of the shipped templates. The same admin-only `ActivateAgent` puts it in effect.
- `UpdateAgent` writes a new proposed version (field mask, `base_version`). On an active agent, the running version does not change until an admin or owner activates the new one. A member can change only a draft that they created and that was never activated. A new display name takes effect at once and adds no version. A harness change is allowed only before the first activation, and it adds a version, so an admin cannot activate a version number that they reviewed before the change.

## Amendment 2026-11-30 (who writes what an agent shows, and "waiting for a free worker", #1544)

Context. The issue asked for "waiting for a free worker" in the agent status, and noted that more than one function touches the status. An audit of the writers found three different things under that word:

- **Lifecycle status** (`agents.status`: draft, active, archived). Only the API writes it, through `ActivateAgent`, `DraftAgent` and `ArchiveAgent` in `internal/db/queries/agents.sql`. No reconciler, provisioner or agentd code writes it.
- **Agent health** (`agents.unhealthy_at`, `unhealthy_reason`). agentd sets it after the loop guard; the reconciler also sets it (`MarkAgentUnhealthy`) in `Reconciler.repair` after repeated sandbox failures, after the revert cap of a crashed sandbox, and when a home backup fails before a recreation or archive (`markBlocked`); the API clears it in `ResumeAgent` ([0054](0054-unkillable-sandbox-process.md)). None of these writes touches `agents.status`.
- **Sandbox condition** (`agent_sandboxes.state`, `phase`, `message`, `reason`). Only the reconciler writes it, through `record` and `RecordAgentSandbox` (and the reset of `RehomeAgentSandbox`). agentd and the API read it.

Decision.

1. **One owner for each field, and no mixing.** The lifecycle status stays the API's, and nothing else writes it. A wait for capacity is a condition of the sandbox, not a lifecycle state, so it never goes into `agents.status` and never adds an enum value. This is the model of a Kubernetes pod: `phase` stays `Pending` and the `PodScheduled=False` condition with reason `Unschedulable` says why, written by the scheduler alone.
2. **The reconciler owns the wait condition.** When Substrate refuses `ResumeActor` with `ResourceExhausted` ("no worker has room", after the driver's own retries), in any resume the reconciler asks for (the start of a stopped sandbox, the resume after a repoint, the first-boot resume of a create, and the start for a home backup), the reconciler records `agent_sandboxes.reason = NoWorkerRoom` (the reason is the contract; the message can vary, and the backup-wake path keeps the gate note) and the message "waiting for a free worker", ends the pass without an error, and keeps the run queued. The next pass tries again. The next record of the sandbox after a successful start, or an idle pass that starts nothing, writes an empty reason: the condition clears. `ClassifySandboxWait` maps the reason to the existing cause `no_nodes`, so the run's sandbox wait cap reports the real cause. The refusal matches `execution.ErrUnavailable` in every resume except the one after a repoint: `RepointSandbox` returns it wrapped in `execution.ErrRepointResume`, which does not match `ErrUnavailable`. The reconciler identifies that case with `errors.Is(err, execution.ErrRepointResume)`, and `execution.NoCapacity` tells a capacity refusal apart in both.
3. **The API only reads it.** `Agent.sandbox_wait_cause` (new field 32, add-only) holds the cause (`no_nodes`) while the row's reason says so, and is empty otherwise and for an archived agent. `GetAgent` and `ListAgents` fill it from the row they already read. `status` is not changed.
4. **The web agent page** shows the badge "Waiting for a free worker" next to the lifecycle badge, and reads the agent again every 5 seconds while the cause is set, so the badge clears when the agent is placed.
5. **Metrics.** `koinon_reconciler_sandbox_worker_room_held_total` has no labels (ADR 0023). No agent, org or run ID is a label.

Rule for later work. A new reason an agent should show (an image that cannot be pulled, a crash loop) is a new case of `execution.RowWaitCause` and a new label in `web/src/lib/labels.ts`. It is never a new writer of `agents.status`.

## Upstream verification

None needed. Checked 2026-10-21.

## Links

- [design.md](../design.md), decision 20
- ADR [0007](0007-connector-model.md), [0021](0021-connector-setup-guides.md),
  [0036](0036-v01-demo.md)
