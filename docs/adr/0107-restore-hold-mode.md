---
status: accepted
date: 2026-11-10
area: install-operations
tags: [backup-restore, helm-chart, upgrade]
relates: ["0023", "0085", "0100"]
---
# 0107. Restore-hold mode: a restored install starts held

- Status: Accepted
- Date: 2026-11-10
- Area: install-operations
- Tags: backup-restore, helm-chart, upgrade
- Amended by: [0110](0110-held-copy-isolation.md) (decided, not built yet; #516: what a held install writes and how a release works),
  [0116](0116-rpc-facts-and-request-entry.md) (which layer holds a request; decided, not built yet), [0132](0132-remove-previous-gateway-driver.md) (decision 7: the clauses that named the previous gateway driver)
- Relates to: [0085](0085-upgrade-compatibility-and-recovery-policy.md) (the patch-line rule; recovery policy),
  [0100](0100-install-audit-chain.md) (`restore-hold` is a recorded setting), [0023](0023-observability-and-audit.md) (fixed metric label sets)
- Issues: closes #462; refs #275 (the restore drill)

## Context

The restore drill (#275) showed a gap. A dump holds a backlog: schedules that are due, runs that
held a lease when the dump was taken, sandboxes the reconciler would converge, and a code-host scope
the API would read. The moment a restored install starts, it acts on that backlog: schedules fire, runs
are claimed or taken over, sandboxes are created, and outward calls (model providers, code hosts)
leave the cluster. The operator needs to check three things first: the sealed keys open (the KEK came
back with the dump), the org run limits fit the backlog, and the audit chain is whole. Today they
can check only after the install already acted.

A hold must work for a dump taken before any hold existed, and it must work when the database is
not yet trusted.

## Decision

1. **A process-start flag in all three binaries.** `--restore-hold` (env `KOINON_RESTORE_HOLD`) is read at start by
   `koinon-api`, `koinon-agentd` and `koinon-reconciler` (package `internal/restorehold`). The chart value `restoreHold`
   (boolean, default false; a non-boolean fails the render) sets it on all three Deployments.
2. **What a held process does.** It starts, serves its health and metrics listeners, logs `restore-hold` and
   exports `koinon_restore_hold 1`. It does no automatic work and starts no outward call:
   - `koinon-api` runs no DBOS runtime (so no schedule fires, no pending workflow is recovered, no queue drains), no
     sweepers, no price refresh and no code-host scope refresh. It still serves the API and reads, and the CLI
     commands (`keys verify`, `org-limits show|set`) the operator uses to check and tighten. A call that would reach outward is
     refused with `FailedPrecondition` on the Connect API and `409` on the admin REST API ("install is held for
     restore; release the hold first"). The guard is at the service layer: one shared `restorehold.Guard`
     sits in each service that calls out (the provider echo check, the MCP server preflight, run-trace
     destinations, approvals, the code-host scope read), which returns `restorehold.ErrHeld`, so the hold holds
     for every caller and both API surfaces, and a new caller of a guarded service is held without any check of its
     own. _(Amended by [0116](0116-rpc-facts-and-request-entry.md), decided but not built yet: a request is held by the request entry, through the `held: refuse|allow` field of its RPC facts row. This service guard stays for the callers that are not requests: approvals Execute, the importer, the sweepers, the A2A edge and remote agents. The A2A edge now uses `refuseWhileHeld` of `hold.go`; its check moves to the service guard before `hold.go` is deleted.)_ What is refused: the provider echo check; adding an MCP server or changing its address (the add-time
     preflight); saving or testing a run-trace destination; approving a request (**Approve**; the approved call
     would run at once, and Deny stays open), an approved call's execution (including trusted-preset calls) and an
     approval's diff; creating, re-keying, testing and listing a code-host connection and the scope read they
     queue; the code-host check of an agent's repository bindings; and **Run now** of a schedule trigger.
     No new work is queued while held: **Run now**, `CreateTask`, a task follow-up message (it
     stores the message and queues a run in one transaction, so the whole call is refused), and direct
     messages are refused with the same guard, at the service layer; `CreateTriggeredTask` is the one choke point
     of every trigger fire. The declarative importer skips an
     `mcp-server` Secret whose apply would dial out (a new server or a changed URL): it logs
     `held: MCP server <name> not applied until release` once per pass, records no Invalid Event, and carries on
     with the other Secrets and the removal pass; the Secret is imported after the release. _(Amended by
     [0110](0110-held-copy-isolation.md), decided but not built yet (#516): the importer logs `held: would <action> <kind> <name>`
     once per change and records one Event per Secret, reason `HeldNotApplied`. The code still does what this paragraph says.)_ The
     connection and binding handlers call the code host themselves, with no service in between, so they keep a
     check of their own (`Server.refuseWhileHeld`).
   - `koinon-agentd` claims and takes over no run and touches no sandbox. It still serves `checkpoints resync`, which
     the runbook runs before the release.
   - `koinon-reconciler` converges no sandbox, applies no provider key and runs no spend settler or cost
     reconciliation.
3. **Release is a rollout.** Set `restoreHold=false` and upgrade; the pods restart without the flag. There is no live
   toggle. `koinon_restore_hold` is 0 on all three after it.
4. **Alert.** The chart's `KoinonRestoreHoldOn` rule fires when `max(koinon_restore_hold) == 1` for 30 minutes
   (severity warning, no extra labels). A held install does no work, so a forgotten hold is an outage.
5. **Settings record.** `restore-hold` is in `recordedSettings`, so the audit chain shows when an install
   started held and when it was released (ADR 0100).
6. **Runbook.** The backup and restore guide starts the restored install held, runs the checks (`keys verify`,
   `org-limits`, `checkpoints resync`), then releases. `test/e2e/backup-restore.sh` runs that order.
   The KEK Secret is guarded (ADR 0056 amendment, issue #604), so its restore is `koinon-api keys import --yes` through
   `kubectl exec` when the Secret exists, not `kubectl apply`. The import merges: it adds the backup's KEKs to the
   install's key set, makes the backup's active KEK active and never drops a key. It refuses a KEK that the audit
   chain records as retired (`keys retire`) unless `--allow-retired` is given, and then adds it inactive: a retired KEK
   never becomes active. The rule trusts the explicit `keys.retire` event: a retire whose audit event was lost
   (`ErrNotAudited`) is not seen, and a database restored from a backup taken before the retire has no event either
   (acceptable: that database may still hold values sealed under that KEK). Without `--database-url` it warns that retired IDs cannot be checked.

## Amendment 2026-11-11: a held gateway is ready but deny-all (issue #530)

A held reconciler converges nothing, so it never wrote the gateway's config ConfigMap, and the standalone
gateway pod stayed `ContainerCreating`. `helm install --wait` timed out and Argo CD / Flux saw a degraded release for
as long as the hold lasted. Decided by procoduck, 2026-11-11: **ready but deny-all**.

- While `restoreHold` is true and `gateway.mode=standalone`, the chart renders a second ConfigMap,
  `<release>-gateway-config-held`, with a fixed config, and the gateway Deployment mounts it instead of the
  reconciler's `<release>-gateway-config`. The config has no model and no valid key, and its authorization rule
  admits nothing, so every request is refused (401 or 403) while the readiness listener answers.
- The held ConfigMap has its own name on purpose. The reconciler's ConfigMap stays unrendered by the chart (a
  render cannot read the live object), and an in-place restore keeps its live config untouched. The release is the
  rollout this ADR already requires: the Deployment mounts the reconciler's ConfigMap again and the chart stops
  rendering the held one. Nothing in the chart reads the cluster, so the render stays deterministic.
- `helm install --wait` and `upgrade --wait` now work for a held install; the drill (#514) uses `--wait` held and
  unheld. Checks: `hack/chart-check.d/99-restore-hold.sh` (the render),
  `internal/gateway/standalone/chart_test.go` (agentgateway accepts the config, is ready and refuses a model request)
  and the drill (the held gateway refuses a request).
- `gateway.mode=kubernetes` is unchanged: its data plane is the existing controller, not a pod that waits for a
  ConfigMap.
- The `set env` runbook of the restore guide does not use the chart value, so it does not touch the gateway.
- An install held with `restoreHold=true` must be released by upgrading with `restoreHold=false`
  (`helm upgrade <release> <chart> --reuse-values --set restoreHold=false --wait`), because `set env` leaves the
  gateway on the deny-all config. The drill does this after the guide's release block.

## Amendment 2026-11-26: koinon-gateway takes the hold flag (issue #1358)

The default MCP driver is `koinon` (#1239). koinon-gateway is not ready before it applies a first State revision, and
the held reconciler is the only writer of revisions and publishes none, so `helm install --wait` of a held install
timed out on the mcp-gateway Deployment (the restore drill was red on rc.30). The same holds for the model gateway
with `gateway.model.driver=koinon`.

- While `restoreHold` is true, the chart passes `--restore-hold` to both koinon-gateway Deployments. With the flag,
  `/readyz` answers 200 before the first revision, and the MCP and model paths refuse every request (503 with the
  hold message), whatever config the pod holds. The held reconciler still publishes nothing.
- The egress listener of a held koinon-gateway refuses every request too (issue #1390): 503, reason `held` in the
  `Koinon-Egress-Refusal` header, before the actor token check and the route match, whatever routes the pod holds
  (also the platform routes of `--egress-routes-file`). The log line holds no body, path or host.
- The release is the same rollout: the chart stops rendering the flag. Checks: `hack/chart-check.d/99-restore-hold.sh`,
  the chart smoke test (a held gateway is ready) and the `koinongateway` restore-hold spec.

## Alternatives considered

- **A database-backed hold row** (a setting an admin flips live). Releasable without a rollout. But a dump taken
  before the row existed has no row, so the restore of such a dump would run unheld; and the components must read the
  database before they know whether to hold, so a component that cannot reach the database, or reads an
  untrusted one, cannot hold. The hold has to exist outside the data it protects.
- **A gateway-level block** (agentgateway or a NetworkPolicy refuses the outward calls). It does not stop the
  internal effects: schedules still fire, runs are still claimed and lose their lease, sandboxes are still
  converged. It also leaves the install in a state the operator cannot tell from a working one.

## Prior art

Postgres `recovery_target_action = pause`: the restored server reaches the target and stops before it opens for
writes, so the operator checks the data and then promotes. Our hold is the same shape: the install is up and
readable, nothing acts, and an explicit step ends it. We differ in that the hold is a start flag, not
a state in the data, for the reasons above.

## Consequences

- Positive: a restore can be checked before it acts; the hold covers dumps taken before this ADR; it needs no database read.
- Negative: release is a rollout (a minute), not a toggle.
- The hold is not complete silence. The purger, the audit anchor and the importer still write while held (they keep
  the retention rules and the audit chain current); the operator should expect those writes.
- The hold does not stop sandboxes that are already running. An in-place restore with live sandboxes leaves them
  running; their model calls go through agentgateway, not koinon-api. Stop them first. (The branch check in the
  GitHub tool server is reachable only from such a sandbox.)
- A forgotten hold is an outage; the alert is the guard.
- ADR 0085: the flag changes no schema and adds no migration, so it is allowed within a shipped patch line.

## Amendment 2026-11-29: the release block follows the hold's source (issue #1559)

The guide's `release` block only ran `set env KOINON_RESTORE_HOLD-`. That clears a hold set with `set env` (the `hold`
block). It does not release a hold that the chart set with `restoreHold=true`: the chart still renders the variable,
the deny-all gateway config and `--restore-hold`. The block now reads the release's computed values. When
`restoreHold` is true it runs `helm upgrade --reuse-values --set restoreHold=false --wait` with the chart in `CHART`
(and fails with a message when `CHART` is unset). Otherwise it unsets the variable. The chart value stays the single
source of truth for a chart-held install, and the guide needs no second release path.
