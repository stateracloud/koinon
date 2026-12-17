---
status: accepted
date: 2026-12-01
area: models-spend
tags: [mcp, models, spend-ledger, leak-guard]
amends: ["0003", "0008", "0013", "0014", "0023", "0024", "0025", "0027", "0036", "0040", "0041", "0042", "0044", "0048", "0049", "0050", "0052", "0054", "0056", "0057", "0058", "0061", "0067", "0069", "0070", "0071", "0073", "0074", "0075", "0079", "0081", "0084", "0092", "0093", "0096", "0097", "0107", "0120"]
relates: ["0119", "0120"]
---
# 0132. Remove the previous gateway driver in v0.1

- Status: Accepted (procoduck, 2026-12-09; issue #1334; the maintainer decided on 2026-12-01 to remove the
  previous gateway driver in v0.1); amendment of 2026-12-14 accepted (procoduck, 2026-12-14, #1837, below: two
  koinon-api replicas, the retry of a failed `Report` and the dial timeout of the State client); amendment of
  2026-12-14 accepted (procoduck, 2026-12-15, #1918, below: a per-agent tool surface, `full` or `progressive`); note
  of 2026-12-14 (#1838, below: koinon-gateway exports its own traces when an operator turns it on)
- Amended by: [0139](0139-package-access-at-normal-addresses-substrate-ends-tls-koinon.md)
- Date: 2026-12-01
- Area: models-spend
- Tags: mcp, models, spend-ledger, leak-guard
- Amends: [0097](0097-koinon-owned-gateway.md) (step 3 happens in v0.1: the previous gateway driver and
  Kubernetes mode are deleted, not frozen; sections 1 to 7, 9 and 10 restated, the fallback of section 5 and
  section 16 retired),
  [0040](0040-agentgateway-model-and-mcp-gateway.md) (its gateway is no longer the model or the MCP gateway;
  decisions 1 to 6 restated, the Agent Router release check of 2026-11-12 retired),
  [0058](0058-gateway-modes.md) (`gateway.mode` is gone: there is one mode; decision 2 and the amendments of
  2026-10-28 and 2026-10-30 restated; decision 3 and the amendments of 2026-10-25 and 2026-10-26 retired),
  [0003](0003-postgres-source-of-truth.md) (the GitOps scope), [0014](0014-mcp-and-tools.md) (the MCP gateway of
  the amendment by 0040), [0036](0036-v01-demo.md) (the gateway in the v0.1 components),
  [0041](0041-koinon-spend-ledger-and-budget-stops.md) (decisions 2, 4 and 5; the cut response and the spend
  report of the RT1 amendment and budgets without a window, amendments of 2026-10-28),
  [0048](0048-openshell-spike-results.md) (decisions 7 and 8, the ledger source and tool visibility; decision 6
  retired),
  [0049](0049-v01-scope-decisions.md) (the small call on ledger ingestion),
  [0050](0050-spend-ledger-ingestion-and-net-limits.md) (decisions 1, 2, 4, 6 and 7 and the budget amounts of
  the amendment of 2026-10-29 restated; its refused-reload items retired), [0057](0057-mcp-servers.md)
  (decision 6, discovery), [0069](0069-native-model-formats.md) (decision 3, the rendering of a model; the cost
  of thinking and the thinking split), and the clauses of
  [0008](0008-approvals-and-risk-tiers.md), [0013](0013-model-access.md),
  [0023](0023-observability-and-audit.md), [0024](0024-roadmap.md), [0025](0025-testing-strategy.md),
  [0027](0027-repo-and-versioning.md), [0042](0042-ask-tier-park-and-execute.md),
  [0044](0044-in-sandbox-credential-exception.md), [0052](0052-opencode-v2-flavor.md),
  [0054](0054-unkillable-sandbox-process.md), [0056](0056-model-providers-pricing-and-budgets-per-org.md),
  [0061](0061-image-pull-secrets-and-registry-mirrors.md), [0067](0067-concierge.md),
  [0070](0070-model-metadata.md), [0071](0071-skill-library.md), [0073](0073-agent-passport.md),
  [0074](0074-run-traces-trace-router.md), [0075](0075-isolation-tiers.md), [0079](0079-dependency-cooldown.md),
  [0081](0081-run-limits.md), [0084](0084-leak-guard.md), [0092](0092-leak-guard-judge-model.md),
  [0093](0093-koinon-core-opencode-plugin.md), [0096](0096-mcp-oauth-sign-in.md),
  [0107](0107-restore-hold-mode.md), [0120](0120-execution-hardening-defaults.md) that decision 7 lists; decision
  7 has each rule
- Relates to: [0119](0119-agent-substrate-execution-layer.md), [0120](0120-execution-hardening-defaults.md)
- Issue: [#1334](https://github.com/stateracloud/koinon/issues/1334)

## Context

Since ADR 0097, koinon-gateway serves the model path and the MCP path. The previous gateway driver, a
third-party proxy (ADR 0040), stayed as a driver for installs that do not use Substrate. Two facts end that.

- Substrate needs koinon-gateway on both paths (the actor token, issue #1489). The previous driver has no user
  that v0.1 supports.
- The measured median from task create to the first model request is 145 s. The reconciler waits about 140 s for
  the previous driver to reload its ConfigMap before it starts a sandbox.

## Decision

1. The previous gateway driver is removed end to end: the reconcile pass, the chart, the installer, the tests
   and the docs. There is no driver switch, no `gateway.mode`, no `gateway.standalone` and no
   `gateway.model.driver` or `gateway.mcp.driver` value. The values schema refuses them.
2. Everything the previous driver still served moves to koinon-gateway: the OTLP usage wire (package
   `usagewire`, formerly under the package of the previous driver), the provider keys, the MCP keys and the leak
   guard. The usage record carries no cost of the gateway: the ledger prices each record with Koinon's prices.
3. A key reaches koinon-gateway through the State stream. The reconciler publishes a revision and never waits for
   it. koinon-gateway acks the revision per half (model, MCP) in its `Report` call. A sandbox, a forge credential or an MCP probe that
   needs a key waits until every live copy has acked the revision that holds the key (`keyGate`). The wait is on
   that unit of work only: a reconcile pass always ends at once.
4. An ack sends `pg_notify` on `koinon_reconcile`. The reconciler wakes and starts the waiting work in the pass
   after the ack, not at the next resync.
5. The reconciler Role no longer has rules for Deployments, ConfigMaps or Gateway API objects: it reads and writes
   Secrets only.
6. The live set, readiness and the lag bound (#1610). A copy calls the unary `Report` RPC of the State service every
   2 s (`staterev.ReportInterval`). In one transaction koinon-api stores the acks of the copy, touches its live row
   and reads the newest revision, and it answers with that revision. A copy counts as live for 16 s after its last
   `Report` (`staterev.LiveCopyMaxAge`). This age is `S + ReadinessProbeWindow + EndpointMargin + ClockMargin` (the
   terms of the timing order below): a copy leaves the live set only when Kubernetes can no longer send traffic to
   it, so the ack gate cannot pass while a copy that did not ack still gets requests. The State stream stays, only
   to push a revision fast: it has no meaning for the live set or for readiness.

   **A copy that stops cleanly leaves the live set at once.** When the run context of a copy ends (a rollout or a
   scale-down), the copy makes one last `Report` with `leaving = true`, bounded by 1 s
   (`stateclient.DefaultLeaveTimeout`). koinon-api deletes the live row of the copy (`staterev.LeaveCopy`) and
   stores no ack. Without this, a gated start (`key_acked`, `forge_served`, the MCP probe) can wait up to 16 s for an
   ack that never comes. If the last `Report` fails, shutdown is at most 1 s longer, and the copy leaves the live set
   16 s after its last `Report`, as a crashed copy does.

   **The upgrade window.** Before v0.1 there is no rolling-upgrade promise, so koinon-api has no compatibility path
   for copies of the previous build. The chart rolls koinon-api and the gateway Deployments at the same time, in no
   fixed order. A copy of the old build against a new koinon-api does not call `Report`: it drops from the live set
   `LiveCopyMaxAge` after its last renewal, so the ack gates no longer wait for it, until the rollout replaces it.
   A copy of the new build against an old koinon-api gets no answer to `Report`: it stays unready, and the gateway
   rollout (`maxUnavailable: 0`) waits, until koinon-api is updated.

   **Readiness of a copy: a freshness lease.** "Current" is a comparison of versions, and time only measures the age
   of the last proof. When a `Report` answers a revision that the copy has applied for every half that it serves,
   the copy sets `confirmedAt` to the time that it SENT that request (its own monotonic clock). `/readyz` is ready
   if and only if `now - confirmedAt < S`, with `S = staterev.CopyFreshFor` (10 s, `stateclient.DefaultFreshFor`).
   Nothing else decides. A copy that has no confirmation is not ready, so every unknown gap (a slow delivery, a silent
   stream, a hung apply, a hung egress apply, a lost ack, a forgotten outage) makes the copy unready and never ready.
   A copy in restore hold (ADR 0107) refuses every call and is always ready. The design follows the node leases of
   Kubernetes (the replica renews, the age of the renewal decides) and the durations of client-go leader election
   (each side measures with its own clock).
   - This replaces the rule of ADR 0097 "A copy that cannot apply a State revision turns unready, and the prober
     keeps its interval" (`stateclient.Client.Stale`, `DefaultStaleAfter`, 2 minutes); both are deleted. **The new
     cost: a revision that every copy fails to apply removes all endpoints after `S` (10 s), not after 2 minutes.**
     The reason is the same as in ADR 0097: the other choice is to serve revoked keys while the config stays bad.
     The failure shows in the log and in `koinon_gateway_state_revisions_applied_total{result="failed"}`.
   - A `Report` that fails or times out (2 s) renews nothing. A healthy copy rides out three failed `Report` calls.
     _(Changed by the [amendment of 2026-12-14](#amendment-2026-12-14-issue-1837-two-koinon-api-replicas-and-a-failed-report-is-tried-again-soon): a failed call is tried again soon, with a backoff and jitter.)_
   - A stored ack is not a condition. If only the ack write fails, the answer says `acks_stored = false` and the copy
     stays ready; the next `Report` sends the ack again.
   - If two `Report` calls in a row see a revision that the stream never delivered, the copy restarts the stream
     (a silent stream). The reconnect backoff is capped at 5 s.
   - A failed apply ends the stream session, as before, and the copy does not report that half as applied.
   - **A koinon-api outage, or an outage of its database, longer than `S` makes every copy unready.** The maintainer
     accepted this on 2026-12-02: a copy that cannot read the newest revision cannot prove that it is current, and
     the reconciler may still publish and drop it. Raise `S` and `LagBound` together if a failover must not stop
     model traffic (for example `S` 30 s and `LagBound` 40 s); the cost is that a stuck copy holds back work longer.
     _(The chart runs two koinon-api replicas since the [amendment of 2026-12-14](#amendment-2026-12-14-issue-1837-two-koinon-api-replicas-and-a-failed-report-is-tried-again-soon), so the loss of one pod is not such an outage.)_

   **The lag bound of the reconciler.** Only the reconciler uses the stored ack. A live copy is lagging when a
   revision that it has not acked was stored `staterev.LagBound` (20 s) ago or more (the database clock; `created_at`
   is stamped with `clock_timestamp()` after the publish lock). An ack covers every earlier revision of its half.
   The bound runs from the oldest revision that the copy has not acked: a newer revision does not start a new bound.
   The check is per half: for the MCP half the copy must have acked the MCP half (a copy whose MCP apply keeps failing
   lags although its model half acks); for the model half the copy must have acked the model half (slice 1c,
   below). "Served" means every live
   copy that is not lagging acked. The reconciler drops a lagging copy from the served set (`staterev.ServedCopies`),
   logs it once when it starts to lag and once when it is served again (a new copy with no ack is not logged as
   lagging, see below), and counts it again after it acks. An ack of
   the newest revision always readmits it. If every live copy lags, the served set is empty and the rule of "no
   live copy" holds: nothing is served and the work waits.

   **Timing order.** Kubernetes must stop sending traffic to a lagging copy no later than the reconciler drops it.
   The order is ONE inequality (`internal/gateway/staterev/store.go`, checked by a test and by a timeline test with a
   fake clock):

   `S + ReadinessProbeWindow + EndpointMargin + ClockMargin <= LagBound`, that is `10 + 3 + 2 + 1 = 16 s <= 20 s`.

   - `S` (`CopyFreshFor`): a copy that has not applied revision R was last confirmed by a `Report` that read the table
     before R committed, so its lease ends at most `S` after the commit. The lease counts from the send, so a delayed
     answer only shortens it.
   - `ReadinessProbeWindow` (3 s): the probe of the chart runs every 2 s, waits 1 s and fails at the first failure
     (`periodSeconds: 2`, `timeoutSeconds: 1`, `failureThreshold: 1`). The trade-off: one slow answer of `/readyz`
     (it only reads memory) takes a copy out of the Service for one period; the cost of a longer window is a longer
     `LagBound`.
     _(Changed 2026-12-14: #1885. One slow answer of `/readyz` took a busy pod out of the Service. The probe now runs
     every 1 s, waits 1 s and takes the pod out after two failures in a row (`periodSeconds: 1`, `timeoutSeconds: 1`,
     `failureThreshold: 2`), so the window stays 2 × 1 s + 1 s = 3 s and no other constant changes. The Go constants
     `ReadinessProbePeriod`, `ReadinessProbeTimeout` and `ReadinessProbeFailures` give the window, and
     `hack/chart-check.d/62-gateway-probes.sh` keeps the chart equal to them. The liveness probe runs every 10 s, waits
     5 s and restarts the container after six failures in a row.)_
   - `EndpointMargin` (2 s): the pod leaves the EndpointSlices and the clients of the Service see it. Kubernetes gives
     no bound for that; it is usually well under a second, so 2 s is a margin, not a guarantee.
   - `ClockMargin` (1 s): the time from the stamp of `created_at` to the commit, and the drift of the two clocks
     over `S`.

   Delivery of a revision, the poll interval, the length of an outage, reconnects and backoff are not in the
   inequality: they only delay the confirmation, and a later confirmation makes the copy unready sooner. A stuck copy
   holds back work that waits for an ack for up to 20 s.

   **Slice 1c: the protocol.** These parts are in, as add-only fields of `state.proto`:
   - **A fault for each credential.** The `Report` of a copy carries, for each half, the full list of the credentials
     that the copy cannot use (`HalfFaults`, `CredentialFault`): the credential ID, its hash and one fixed reason.
     The transient reasons are `fetch_unavailable`, `not_found` and `unknown_key`; the permanent reasons are
     `hash_mismatch`, `open_failed` and `format`. A reason never carries text from an envelope or a credential.
     The copy serves every other credential, and a transient fault keeps only the route of its credential "not
     served". The State names a credential by `credential_id` and `hash` (`EgressCredential`; the same fields
     exist for MCP targets and provider keys and stay empty until their slices). The prior art is the
     `error_detail` of an xDS NACK (a check for each resource) and the proxy sync status of Istio.
   - **A new acknowledgement when the list changes.** The copy gives each change of a list a new `generation` and
     sends the whole list with every `Report`, so a lost call costs nothing. A change also wakes the report loop
     (`Client.FaultsChanged`), so the acknowledgement does not wait for the next 2 s tick. koinon-api keeps the
     newest list for each copy and half (`gateway_state_faults`), takes a list only when its generation is higher
     than the stored one (a late `Report` from another koinon-api replica never overwrites a newer list), wakes the
     reconciler when the list changes, and deletes the list when the copy leaves or its live row ages out.
     A fault does not touch the lease: a copy that lists a fault stays ready, because it serves every other credential.
     A list that koinon-api cannot take (a reason that this build does not know, as a newer gateway may send during
     a rolling upgrade, or more than 256 entries) is dropped with a log line: the acks and the lease of the same
     `Report` are stored, and the stored list of that half stays. The copy cuts its own list at 256 entries.
   - **What 1c left to 1d.** The gateway copy had no fault source and sent no list, and the reconciler did not act
     on a list. Slice 1d (below) closes both.

   **Slice 1d: the credential delivery.** The State names a forge credential by `(org ID, ID, hash)` and a gateway
   copy fetches the envelope from koinon-api. The files `forgev2-...` and `settleForge` are gone; the Secret
   `gateway-mcp-keys` and its mount stay, because MCP credentials still use them.
   - **The RPC.** `GatewayCredentialService.FetchCredentials` (`credential.proto`, add-only) takes at most 64
     `SealedRef` (org ID, ID, hash) and the `copy_id`, and answers for each ref `OK` with the envelope, or
     `NOT_FOUND`. It is mounted on the internal listener of the State stream and takes the same pod token. It calls
     `podauth.BindCopy` before it reads a row, so a token of pod A cannot fetch as a copy of pod B. The prior art is
     Envoy SDS and Istio: the proxy asks for a secret by name and version and acks after it loaded it. The
     differences are the Postgres tables, the HPKE v2 envelope (only the gateway key opens it) and the hash in the
     name, so a new seal is a new name and an envelope never changes.
   - **Server checks.** A copy gets an envelope only when a stored revision names it (the table
     `gateway_state_revision_envelopes`), or named it until less than 600 s ago (see Retention), and the half that
     the copy serves (its last `Report`, `serves_mcp`) serves the kind of the envelope (`forge` belongs to the MCP
     half). The half check is defence in depth, not authorisation: the copy reports `serves_mcp` itself, and all
     gateway pods share one ServiceAccount and one key. The envelope is ciphertext that only the gateway key opens. The refs must be well formed (a UUID, an ID of at
     most 128 characters of `a-z0-9-`, `sha256:` and 64 hex digits). Every refusal has one answer, `NOT_FOUND`, so a
     copy learns nothing about the envelopes of other orgs. A copy that has not reported yet gets
     `FailedPrecondition` and asks again. The metrics have fixed label sets.
   - **The tables** (migration `00129`). `gateway_sealed_envelopes` has one row for each seal, keyed by
     `(org_id, id, hash)`. The envelope, its hash, its kind and its key never change (a trigger refuses the change; a
     new seal is a new row); only `unnamed_at` moves, because retention needs a clock for the grace. A trigger
     refuses an insert for a key that is not active or retiring. `gateway_state_revision_envelopes` says which
     revision names which envelope, and its rows go with the revision. The publisher writes the envelopes and the
     links in the transaction of the revision (`PublishWith`), and refuses a State that names an envelope that is
     not stored (`ErrEnvelopeMissing`), so no stored revision names a missing envelope.
   - **Retention.** An envelope stays while one of the kept revisions (100) names it and for 10 minutes after the
     last one is gone: retention sets `unnamed_at` when no revision names the row, clears it when one does again,
     and deletes the row when it was unnamed for 600 s. The envelope retention takes the publish lock, so it
     never deletes an envelope that a publish links again at the same time. In that time koinon-api still gives the envelope to a
     copy, so a copy that read a revision just before its retention can fetch what it names. Every row was named
     when it was stored, so the grace never opens an envelope that no revision named. `gateway_recipient_key_in_use()` counts the table, so the
     key-admin Job never retires a key that a stored envelope still names.
   - **The gateway copy** (`internal/gateway/credfetch`). Before it applies a revision, the copy fetches each named
     envelope that it does not hold, checks the hash, and opens it with its key (`egress.OpenEnvelope`: format,
     binding to the org ID and the agent ID, a value that can go in a header). It acks the revision after that. A
     failure is a fault with a fixed reason in the `Report` of the MCP half (forge credentials ride on that half;
     the egress apply is not a half). The copy serves every other credential. A transient fault is fetched again
     every 2 s until it clears; a permanent fault is not fetched again, because the same bytes fail again. A
     credential with a fault is never served: its routes answer 503 `credential_unavailable`. The reasons are fixed
     and no text of an envelope or a value is ever logged. The copy keeps the envelopes of the revision that it
     applied while it fetches the next one, so a rotation does not break the routes that are still active. The
     fault list of a `Report` describes the revision that the same `Report` acks: the copy switches the list when it
     records the MCP half of the next revision as applied, and only then drops the envelopes that no revision names.
   - **The reconciler** (rule 1). `forgeFaults` reads the fault lists of the serving copies for the current seal of
     each agent. A transient fault keeps the credential "not served". A permanent fault seals the token again once
     (a new hash, so a new envelope and a new revision), and the run waits for the first revision that names it. If
     the fault returns for that seal, the reconciler records it and the run fails at once with the reason
     (`gateway_agent_forge.failure`), and it seals no third time. A new token or a new key starts over. A credential
     that was already served stays served when a later transient fault arrives: the run has started, and the fault
     shows in the metrics and the log of the copy. A later permanent fault seals the token again, as above. The new
     seal is a new credential, so the row waits for the first revision that names it and is not served until the
     copies ack that revision; new runs wait for it. A run that already started is not stopped.
     The reconciler reads the acks before the fault lists: a copy stores its fault list and its ack in one `Report`
     transaction, so a fault read after an ack always includes the list of the `Report` that stored that ack.
   - **Not done in 1d.** MCP credentials and provider keys still use files in `gateway-mcp-keys` and
     `gateway-providers`; they move in their own slices with the same RPC (a new `kind`).

   **A new copy with no ack yet.** A live copy that has acked nothing of a half is out of the served set of that
   half as soon as one revision is stored, without the 20 s bound (`ServedCopies`, the lagging query). This
   replaces the `first_seen` idea that this ADR first named. The reason: a copy becomes ready only after a `Report`
   that has stored its ack (the ack and the touch are one transaction, and the copy is ready after the answer), so
   a copy with no ack gets no traffic and nothing needs to wait for it. A rollout in which every copy is new
   leaves the served set empty for a short time, and "no served copy" holds: the work waits. `ServedCopies`
   returns a new copy apart from the lagging copies, and the reconciler logs it at debug level, not as a warning.

   **The model half is its own acknowledgement.** A copy that serves both halves acks each apart. The live row has
   `serves_model` (the `no_model` field of `ReportRequest` clears it; a client from before the field serves the
   model half by default and, if it never acks it, is treated as a new copy). The model-half served set counts
   only the copies that serve the model half, and only a model ack counts. A copy whose model apply fails but whose
   MCP apply succeeds is lagging for the model half; the wait of a run for an actor (`actorAckedRev`) needs the ack
   of each half that a copy serves.

7. **The rules of older ADRs that named the previous gateway driver.** This ADR replaces each rule below. Each
   item gives the whole rule that holds now, so a reader does not have to go back to the older ADR. Each rule is
   checked against the code on main of 2026-12-08. The older text stays as it was written.
   - **ADR 0003, the GitOps scope.** GitOps is used only for the platform layer: Koinon itself (its chart, with
     koinon-gateway), the execution layer (Agent Substrate, ADR 0119) and their configuration. It is not used for
     tenant objects.
   - **ADR 0008, where the ask tier lives (decision, and its diagram).** The ask tier lives in the MCP path of
     koinon-gateway: its call check runs after the grant check and before any upstream message, and it can park
     the call for a person (ADR 0042). Ask-tier scopes still reach the agent only as MCP tools.
   - **ADR 0013 decisions 2, 3 and 4, and its diagram.** koinon-gateway is the model gateway (the item for ADR
     0040 decision 1). LiteLLM is not used. Koinon pushes each key's limit to koinon-gateway, whose budget
     counter is the in-path stop; the ledger is the record. A gateway-held credential, such as a Copilot token,
     is a provider credential of koinon-gateway (ADR 0114).
   - **ADR 0014, the MCP gateway (its amendment by ADR 0040), and ADR 0040 decision 2.** koinon-gateway is
     Koinon's MCP gateway (`internal/mcpgateway`). It serves the one progressive endpoint of each agent _(Changed
     by the [amendment of 2026-12-14, issue #1918](#amendment-2026-12-14-issue-1918-a-per-agent-tool-surface-full-or-progressive):
     the endpoint of each agent is `full` by default, or `progressive` by a per-agent setting.)_ A
     Substrate guest holds only a placeholder: the execution layer adds the actor identity token outside the
     guest, and koinon-gateway checks it (ADR 0119). koinon-gateway also takes a gateway key. It lists and calls
     only the tools that the grants of the agent allow, from tool lists pinned to the approved hash (ADR 0097
     section 13). Every MCP message passes the leak guard (ADR 0084). The ask tier (ADR 0042) is part of the
     call check of the gateway, with the request-side leak check: the call check runs after the grant check and
     before any upstream message, and it can park the call for a person. There is no CEL authorization and no
     ExtMCP callout. The ToolHive evaluation stays narrowed to deploying and running MCP servers.
   - **ADR 0023, cost data in the ledger.** The ledger's cost data comes from the usage records that
     koinon-gateway exports (`usagewire`), priced with Koinon's prices, not from optional telemetry. Turning
     telemetry off never breaks budgets.
   - **ADR 0023, gateway metrics (amendments of 2026-10-26 and 2026-10-30).** `metrics.serviceMonitor.enabled`
     renders a `ServiceMonitor` on the `stats` port (15020) of the model-gateway Service and of the mcp-gateway
     Service, which serve koinon-gateway's `/metrics` (`charts/koinon/templates/metrics.yaml`). There is no
     `PodMonitor`. The series carry fixed label sets only, with no org, agent or run ID.
     `networkPolicy.metricsFrom` decides who may reach the stats ports.
   - **ADR 0023, the route of run traces (amendment of 2026-10-28), and ADR 0074 decision 1, model-call spans.**
     agentd emits the run's spans. koinon-gateway exports no spans: the trace router in koinon-api makes the
     model-call spans from the ledger (ADR 0074, amendment of 2026-10-30, item 3). The gateway never exports to a
     third party. The spike on the old driver's tracing policy (ADR 0074 decision 11, the delivery plan) is
     retired, and the gateway of the ADR 0074 diagram is koinon-gateway.
     _(Changed: when an operator turns it on, koinon-gateway exports its own sampled spans to the operator's own
     receiver in the cluster, and still never to a third party; see the note of 2026-12-14 below.)_
   - **ADR 0024, the v0.1 row of the roadmap.** v0.1 uses koinon-gateway for models and for the GitHub MCP tool.
   - **ADR 0025, the fake model server in the e2e.** The fake model server (`test/fakemodel`) is a provider
     upstream of koinon-gateway in the e2e, so the model path in CI matches production.
   - **ADR 0027, the private mirror (amendment of 2026-11-12).** Retired: the mirror package of the old driver
     image was deleted on 2026-12-02 (ADR 0138), and no CI job pulls it.
   - **ADR 0036, the gateway in the v0.1 components (and the same v0.1 need in the consequences of ADR
     0008 and ADR 0042).** v0.1 needs koinon-gateway as the model gateway and the
     MCP gateway, with a GitHub MCP tool set split by risk tier, an approval service that parks the run and
     executes the approved call, and a minimal spend ledger.
   - **ADR 0040 decision 1.** koinon-gateway, Koinon's own Go code (ADR 0097), is Koinon's model gateway.
     LiteLLM is not part of the architecture.
   - **ADR 0040 decision 3, the model path.** The harness's base URL points at the model listener of
     koinon-gateway. A Substrate guest holds only a placeholder: the execution layer adds the actor identity
     token outside the guest, and koinon-gateway checks it (ADR 0119). The gateway of the ADR 0040 diagram is
     koinon-gateway.
   - **ADR 0040 decision 4.** Provider keys live in the secret store and koinon-gateway loads them. Until their
     own slice moves them to the credential fetch (decision 6, slice 1d), the reconciler writes them to the
     Secret `koinon-gateway-providers` that the gateway mounts. They never reach the sandbox.
   - **ADR 0040 decisions 5 and 6, cost data and the interface (and the amendment of 2026-11-12).**
     koinon-gateway exports a usage record for each request, with tokens and attribution (`usagewire`), and sends no cost of its own. The ledger prices each
     record with Koinon's prices (ADR 0056). Koinon talks to its gateway through the seam of the item for ADR
     0097 section 1, and koinon-gateway applies each half on its own from the State stream
     (`MCPGateway.ApplyMCP`, `ModelPathGateway.ApplyModel`; the amendment of 2026-11-12).
   - **ADR 0040, the release check of Agent Router (amendment of 2026-11-12).** Retired. Its exit condition was
     the removal of the previous gateway driver, and this ADR removes it. No release step checks Agent
     Router. A change of the gateway still needs a new ADR.
   - **ADR 0041 decisions 2, 4 and 5, the feed and the stop.** The ledger is fed from the usage records of
     koinon-gateway, idempotent on the gateway's request ID. Koinon pushes each key's limit (the minimum of the
     remaining budgets of every level) to koinon-gateway in the State. At 100% Koinon parks the run and pushes
     the exhausted limit, so koinon-gateway refuses the key's further requests with 429 `budget_exceeded`.
   - **ADR 0041, the cut response and the spend report (amendment of 2026-10-28, RT1, items 2 and 4).** A
     response that a cancel cuts short is charged the usage that koinon-gateway recorded before the cut, and
     the provider's own figure replaces it when the provider can report one (the item for the RT1 amendment
     of ADR 0056). The spend report (`GET /admin/v1/spend`) shows per model the estimated output tokens and
     the flagged requests. It shows no gateway cost, because koinon-gateway sends none (the item for ADR 0056
     decision 5): the fields `gatewayRequests`, `gatewayUsd` and `gatewayComparedUsd` are deprecated and
     never returned (issue #1668).
   - **ADR 0041, budgets without a window (amendment of 2026-10-28).** The ledger pushes only the 24-hour window
     (`ledger.Window`, `budget.DayWindow`). The budget counter of koinon-gateway also takes a limit with no
     window (only a new generation resets it), but the ledger does not push one. At midnight a windowed counter
     resets before the reconciler pushes the generation of the new day, so the gateway can grant the previous
     net amount again until the next pass, at most 30 seconds.
   - **ADR 0042 decision 1 and its diagram.** Ask-tier scopes reach the agent only as MCP tools through
     koinon-gateway (the item for ADR 0008).
   - **ADR 0042, a leak becomes an approval (amendment of 2026-10-31).** koinon-gateway runs the leak guard
     (`internal/mcpguard`) in its own process on every MCP tool call, auto tier included, and fails closed. A
     call that the guard holds becomes an approval request for that exact call, which koinon-gateway parks
     through koinon-api (#1301). A call that does not match adds no approval.
   - **ADR 0044 decision 1, a gateway-held credential.** A gateway-held credential is a provider credential of
     koinon-gateway and never enters the sandbox (ADR 0114).
   - **ADR 0048 decision 6, standalone mode and its budget store.** Retired: there is no standalone mode and no
     budget database. Each copy of koinon-gateway counts spend against the pushed limits itself (the items for
     ADR 0050).
   - **ADR 0048 decision 7, the ledger source.** The ledger (ADR 0041) reads the usage record of each request
     (key, agent, request, tokens) that koinon-gateway exports (`usagewire`). It prices the record with Koinon's
     prices (ADR 0056) and keeps its own totals. It reads no gateway access log and no gateway counter.
   - **ADR 0048 decision 8, tool visibility and argument rules.** koinon-gateway lists and calls only the tools
     that the grants of the agent allow. The argument rule of a grant (for example the repository that a GitHub
     grant binds) runs in Koinon's tool server (`internal/githubtools`). A denial reaches the agent as an
     ordinary tool error. There is no CEL `mcpAuthorization`, no ExtMCP processor and no OpenShell MCP endpoint
     allowlist.
   - **ADR 0049, the small call on ledger ingestion.** koinon-gateway exports its usage records as OTLP logs to
     the `/v1/logs` receiver of koinon-api. Each copy sends the token of its own pod (the amendment of
     2026-12-02 of this ADR, below).
   - **ADR 0049, the two gateway modes and the limit push (decision, and the amendments of 2026-10-25 and
     2026-10-28).** Retired with the modes (the item for ADR 0058): one koinon-gateway, configured by the State
     stream. The per-agent limit is pushed to koinon-gateway. The pin of the old driver is gone.
   - **ADR 0050 decision 1, transport.** koinon-gateway exports its usage records over OTLP/HTTP (protobuf) to
     `/v1/logs` on koinon-api's internal OTLP listener (`--otlp-addr`, default `:4318`). The NetworkPolicy admits
     only the gateway pods, and each pod sends its own token (the amendment of 2026-12-02 below).
   - **ADR 0050 decision 2, attribution.** The usage record of koinon-gateway carries `koinon.key`,
     `koinon.agent` and `koinon.request` (`usagewire`). The ledger maps each record to the agent and to its
     latest overlapping run, or to none.
   - **ADR 0050 decisions 4, 6 and 7, unpriced models and the day window.** koinon-gateway serves only priced
     models (it skips a model without a price when it applies a config, `internal/modelgateway/gateway.go`)
     and answers 404 `model_not_found` for any other. The usage record carries no cost of the gateway, so no
     gateway cost stands in for a missing Koinon price: the ledger records such a request unpriced, at no
     cost (issue #1668). The window is the UTC day (`budget.DayWindow`). When
     an entry brings an agent to its limit, the ledger cancels the run with reason `spend_limit`;
     koinon-gateway has already refused the key's next request with 429 `budget_exceeded`.
   - **ADR 0050, gateway budget amounts (amendment of 2026-10-29, items 1 and 2).** A budget limit is an exact
     USD decimal, rounded down to 9 fraction digits (`gateway.USDLimit`, `gateway.BudgetFractionDigits`), so
     Koinon never hands out more than the remainder. The reconciler publishes no key and no limit for an agent
     whose limit is not valid (`State.WithoutInvalidLimits`), so only that agent fails, and it fails closed.
     Each copy of koinon-gateway counts the spend of each agent against its limit. As a backstop, koinon-gateway
     refuses a model config with a limit that is not valid and keeps the config that it had.
     _(Changed: each copy counts against its share of the limit, the limit divided by the number of copies
     (`--model-copies`), so all copies together stay within the limit; see the [ADR 0097, amendment of 2026-12-11](0097-koinon-owned-gateway.md#amendment-2026-12-11-the-budget-share-of-each-model-path-copy-1778).)_
   - **ADR 0050, a refused gateway reload (amendment of 2026-10-29, items 3 to 6).** Retired: there is no config
     file and no reload. A copy that cannot apply a State revision does not ack it, and the failure shows in its
     log and in `koinon_gateway_state_revisions_applied_total{result="failed"}` (decision 6).
   - **ADR 0050, the OTLP bearer token (amendment of 2026-10-30).** Retired by the amendment of 2026-12-02 below:
     the shared token is gone, and each gateway pod sends the token of its own pod.
   - **ADR 0052 decision 4, readiness.** Koinon's MCP server publishes the prompt `koinon-ready`, and
     koinon-gateway serves it for every key (`readyPromptSpec` in `internal/gateway/gatewaytest`).
   - **ADR 0054, the tools listener (amendment of 2026-10-24).** The tools listener trusts the agent header that
     koinon-gateway sets after its key check (`gateway.AgentHeader`). The chart's NetworkPolicy admits only the
     mcp-gateway pods to the tools port and agentd to the upload port.
   - **ADR 0056, provider keys and prices (amendments of 2026-10-23, item 3, and 2026-10-24, PV2 and BG1).**
     Provider keys reach koinon-gateway as files of the Secret `koinon-gateway-providers` (the item for ADR 0040
     decision 4). There is no rendered gateway config and no gateway price catalog: the prices are Koinon's, and
     the ledger applies them. Budget amounts follow the items for ADR 0050, and only a new generation resets a
     gateway counter.
   - **ADR 0056 decision 5 of the amendment of 2026-10-24, PV2 and BG1 (cost truth), and the flagged reasons
     of item 3 of the amendment of 2026-10-24, W4.** Koinon's price is the only cost of a request. koinon-gateway sends no
     cost of its own, so the ledger has nothing to compare with: the 1% comparison with the gateway's cost,
     the flag reason `gateway_diff` and the gateway cost that stood in for a missing or unusable Koinon price
     are removed (issue #1668). A price that cannot be used is recorded unpriced, at no cost, and stays
     flagged `price_error`. A request for a model with no Koinon price is charged the price of its time
     (flag `price_at_request`) or the fallback price for unpriced models (flag `unpriced_fallback`):
     [ADR 0056, amendment of 2026-12-10](0056-model-providers-pricing-and-budgets-per-org.md#amendment-2026-12-10-a-request-without-a-koinon-price-is-charged-and-flagged-1755)
     (#1755). Migration `00131` drops
     `spend_entries.gateway_cost_usd`, with the values that the previous gateway driver wrote. It removes
     the `gateway_diff` reason from the stored entries and unflags an entry that had no other reason. The flagged
     endpoint keeps the reasons `usage_missing`, `max_output_capped` and `price_error`, and adds
     `price_at_request` and `unpriced_fallback` (#1755). `FlaggedPrice` fields
     6 (`gateway_cost_usd`) and 7 (`gateway_diff`) and the admin API's `gatewayCostUsd` are deprecated and
     never set: `api/proto/AGENTS.md` adds proto fields only and never deletes one. The 1% check of a
     provider's billed cost (amendment of 2026-11-06) stays.
   - **ADR 0056 decision 4 of the amendment of 2026-10-23, org-scoped model names.** Agents ask for the plain
     model name. koinon-gateway resolves it in the org of the key and serves it only when the key's agent may use
     it (`resolve` in `internal/modelgateway`, `State.AllowedModels`). A client cannot choose another org.
   - **ADR 0056, a response cut short (amendment of 2026-10-28, RT1).** koinon-gateway writes the usage
     record of a request when the response ends, also when it is cut, with the usage that it read up to then.
     It marks the record `Upstream` when the upstream cut the stream or ended it with an error event, and
     `Canceled` when the client left (`internal/modelgateway/tap.go`; the amendment of 2026-11-30). The ledger
     charges a cut response that usage, never `max_tokens`, estimates what is missing (the input from the
     request bytes, the output by the amendment of 2026-11-12) and flags the entry. A streamed
     Anthropic-format record is cut when it has an error or when the run that it is attributed to was
     canceled at or before its time (`internal/ledger/ingest.go`). The provider's response ID comes from the
     `x-generation-id` response header (`generationHeader` in `internal/modelgateway`), and the gateway
     records no body. koinon-gateway sends no cost of its own, so only the provider's figure (the OpenRouter
     settlement of item 3) replaces the recorded usage. Item 4 holds: the gateway records a request only when
     it ends, so the reserve covers the only time in which a cost is not final.
   - **ADR 0056, who answered (amendment of 2026-10-29, item 1).** koinon-gateway writes no usage record for a
     request that it refuses itself (a bad or revoked key, a model that the key may not use, its own budget
     429). It sets `koinon.upstream` (`usagewire.LogFieldUpstream`) on every record that it writes, false only
     when it could not reach the provider (`transportError` in `internal/modelgateway`). The rules of items 2
     and 3 hold as written. Note (2026-12-10, issue #1828): "could not reach the provider" is not exact.
     `transportError` sets `koinon.upstream` false in two cases only: the gateway could not connect to the
     provider (a dial error), or the provider answered with a redirect that the gateway does not follow. In
     both cases the provider did no work for the request, and the ledger does not charge it. Any other
     transport error (for example, a connection that fails after the request was sent) leaves the field
     true. The behaviour does not change; only this text does.
   - **ADR 0056, the output estimate of a cut response (amendment of 2026-11-12, item 1).** koinon-gateway
     records the size of each response that it reads (`ResponseBytes`), so a cut response is estimated from
     its measured size. The rule for an unknown size holds for a record without one: koinon-gateway sends
     none when the upstream never answered.
   - **ADR 0056, the documented limit of the amendment of 2026-11-30.** Retired: the previous gateway driver is
     gone, and so are its expected failures in the gateway behaviour suite. Every case of the suite must pass
     on koinon-gateway, which reads `output_tokens_details.thinking_tokens` and records a mid-stream error or
     a cancel as a failure.
   - **ADR 0057 decision 6, discovery.** Discovery no longer depends on a gateway mode: there is one gateway.
     Koinon discovers the tools of a server with MCP `tools/list`. A platform admin offers discovered servers
     to orgs (v0.2).
   - **ADR 0057, the amendment of 2026-10-24, items 2 and 7.** Item 2 holds: v0.1 has no per-user OAuth (the
     sign-in of ADR 0096 comes later). Item 7 holds: the ask-tier tools of a server that Koinon does not run are
     offered on a second target, `<org slug>-<server>-ask`, that points at koinon-api's approval-gated tool proxy
     (`internal/mcpask`).
   - **ADR 0057, tool text (amendments of 2026-10-30 and 2026-11-12).** The limit is gone: koinon-gateway serves
     a tool only from the text that an admin approved, pinned to its hash (ADR 0097 section 13).
   - **ADR 0057, the live check (amendment of 2026-11-01).** The check holds: before the harness starts, agentd
     asks koinon-gateway what it lists to the agent now, because the health record can be one probe interval old.
   - **ADR 0057, TLS per server (amendment of 2026-11-18).** koinon-gateway trusts only a server's own CA bundle
     when it has one (`caTransport`), and sets `InsecureSkipVerify` on a cloned transport for a server that turns
     verification off.
   - **ADR 0058, the gateway modes.** There is one setup: the chart installs koinon-gateway. There is no
     `gateway.mode`, standalone mode, Kubernetes mode or shared mode, and the values schema refuses the keys
     (decision 1). A gateway that a platform already runs is a provider upstream (ADR 0058 decision 2) or sits
     behind koinon-gateway (ADR 0097 section 10).
   - **ADR 0058 decision 2, no vended-keys mode.** The rule holds without the modes: a platform gateway that
     issues model keys is a provider upstream of koinon-gateway, with its key stored as a provider key.
   - **ADR 0058 decision 3 (shared mode) and its amendments of 2026-10-25 (the budgets of Kubernetes mode) and
     2026-10-26 (the standalone config ConfigMap).** Retired: these modes are gone (decision 1). Shared mode was
     never built. koinon-gateway enforces budgets itself, and the reconciler writes no gateway ConfigMap
     (decision 5).
   - **ADR 0058, MCP isolation (amendment of 2026-10-28).** koinon-gateway lets an agent reach an org's MCP
     target only when the agent belongs to that org. A platform target serves every org (`visible` in
     `internal/mcpgateway`). A grant that names the target of another org does nothing. The `koinon.placeholder`
     target is retired.
   - **ADR 0058, the header allowlist (amendment of 2026-10-30).** On the model path, koinon-gateway forwards
     only the client headers in `gateway.ForwardedHeaders` (`accept`, `content-length`, `content-type`,
     `user-agent`) and sets every other upstream header itself. The MCP path forwards no client header: it makes
     its own upstream calls. On both paths, a gateway key in the URL or in a header other than `Authorization`
     is refused with 403.
   - **ADR 0061 decisions 2, 3 and 5, images and pull secrets.** The registry rewrite (`koinon.imageRef`) and
     `global.imagePullSecrets` cover the koinon-gateway pods like every other pod that the chart renders. No
     gateway controller is a pre-installed component.
   - **ADR 0067 decision 1, the concierge's model calls (not built).** The concierge's model calls go through
     koinon-gateway, so they count in the ledger and budgets.
   - **ADR 0069 decision 3, the rendering of a model.** koinon-gateway serves one route for each org and model,
     in the format of the model. One rendering table (`gateway.RenderingOf`, `internal/gateway/formats.go`)
     gives, for each format, the request headers that the gateway sets and the body fields that it rewrites.
   - **ADR 0069 decision 6 of the amendment of 2026-10-29, the cost of thinking.** Thinking tokens are billed
     as output. koinon-gateway takes the reasoning part out of the output when the provider reports it
     (`output_tokens_details.thinking_tokens` in Messages, `completion_tokens_details.reasoning_tokens` in chat
     completions; `counts.merge` in `internal/modelgateway/tap.go`), and the ledger prices the disjoint
     buckets: the reasoning part at the reasoning rate when the price names one, else at the output rate
     (`pricing.Price`).
   - **ADR 0069, the thinking split (amendment of 2026-10-31, decision 4, and the consequences of the
     amendment of 2026-11-06).** koinon-gateway reads the thinking split of a Messages response (#1464), so
     the ledger records the split of a Claude model, with `reasoning_known`, whenever Anthropic reports it. A
     response that reports no split is recorded with the split unknown, and the trace exporter leaves
     `gen_ai.usage.reasoning.output_tokens` out of its span.
   - **ADR 0070, 1-hour cache writes (amendment of 2026-10-28).** There is no gateway price catalog to render a
     rate into. A 1-hour write rate, when it lands, is a Koinon price that the ledger applies.
   - **ADR 0071, the skill scan's judge (not built).** The scan Job's NetworkPolicy admits koinon-gateway's model
     listener when the judge runs, and the judge calls the org's model through koinon-gateway, metered to the
     org's budget.
   - **ADR 0073, the delivery spike and the fallback.** Retired: the passport is delivered by koinon-gateway's
     MCP path (ADR 0097 section 8, #40), so no spike is needed. There is no fallback gateway, so no path sends
     the unsigned agent header to a server that an org registered.
   - **ADR 0074 decision 5, the gateway's own cost.** koinon-gateway sends no cost of its own, and the usage
     record has no cost attribute (`usagewire`). So a model-call span carries the ledger's cost
     (`gen_ai.usage.cost`, `koinon.cost_usd`) only. The attribute `koinon.gateway_cost_usd` is gone from
     `internal/tracing/semconv` and the trace router (issue #1668).
   - **ADR 0075, the egress rule.** Egress leaves only through the egress path of the execution layer
     (atenet-egress, ADR 0119) and koinon-gateway. _(Changed by [0139](0139-package-access-at-normal-addresses-substrate-ends-tls-koinon.md): atenet-egress also connects to a host that koinon-gateway permitted.)_
   - **ADR 0079, the platform pins.** The platform pins that cooldown covers are such as OpenShell, Agent Sandbox
     and CNPG; the old driver is no longer one.
   - **ADR 0081 decision 3, the run's spend limit at the gateway.** While a run with a spend limit is active, the
     key's pushed limit is the minimum of the remaining budgets, and koinon-gateway refuses the key's next
     request once it is spent; the overshoot is at most one in-flight response per concurrent call
     (`ledger.AgentLimit`). There are no gateway modes. The request limit is not a key level: the ledger counts requests exactly.
     _(Changed: the bound holds for all copies of koinon-gateway together, because each copy enforces only its share
     of the limit; see the [ADR 0097, amendment of 2026-12-11](0097-koinon-owned-gateway.md#amendment-2026-12-11-the-budget-share-of-each-model-path-copy-1778).)_
   - **ADR 0084 decisions 1 and 10, and the timeout (amendment of 2026-11-03).** The guard runs in
     koinon-gateway's process (`internal/mcpguard`, with its own database login) and sees every MCP message. When
     the guard cannot decide (not loaded, an error, the 5 s backstop), koinon-gateway refuses the MCP call and
     the agent gets a clear error. There is no ExtMcp processor and no processor timeout.
   - **ADR 0092, the judge's money (not built).** Each judge call goes through koinon-gateway and is charged to
     the run's USD ledger as its own line.
   - **ADR 0093 decisions 2 and 3.4 and the plugin boundaries (decision 3.4 not built).** Budgets and request
     caps are in koinon-gateway and agentd; Koinon tools that hold state stay on MCP, behind koinon-gateway;
     token and cost telemetry comes from koinon-gateway's usage records. koinon-gateway is the reader of
     `x-koinon-request-kind` when decision 3.4 is built.
   - **ADR 0096 decision 2.5 and its checks.** Sign-in tokens reach MCP servers only through koinon-gateway's MCP
     path. No delivery through another gateway is built.
   - **ADR 0097 section 1, Koinon owns its gateway.** The gateway is Koinon code: koinon-gateway serves the
     model path and the MCP path. The seam stays (`internal/gateway`: `ModelGateway`, `ModelPathGateway`,
     `MCPGateway`), and koinon-gateway is its only driver. Step 2 (section 5) ships in v0.1, with no fallback
     driver, and so does the deletion of step 3. The improvements of step 3 come later (the item for section 6).
   - **ADR 0097 section 2, items 1, 3 and 5.** No driver renders files or CRDs: koinon-gateway follows the State
     stream. The leak guard is a Go call inside koinon-gateway; there is no ExtMcp gRPC. The old driver's names
     are gone outside the ADRs (#1334).
   - **ADR 0097 section 3, the usage record.** koinon-gateway writes usage records directly. No driver maps a
     gateway log to them.
   - **ADR 0097 section 4, the fence.** The gateway behaviour suite (`internal/gateway/gatewaytest`) runs against
     koinon-gateway (`internal/mcpgateway`, `internal/modelgateway`). The leak guard sees every MCP message.
     The fail-closed rule stays: when the reply of a `tools/call` whose declared result would set a leg never
     reaches the guard (an error reply or a cut stream), the call sets both session legs.
   - **ADR 0097 section 5, the fallback.** Retired: there is no fallback driver (decision 1), so no path
     sends the agent header to a server that an org registered, and the e2e checks that such a server sees
     none (`test/e2e/mcp_test.go`). The gates on the
     driver in sections 12 (item 0) and 14 hold for the one gateway: every MCP path is koinon-gateway.
   - **ADR 0097 section 5, the live check of an agent's tools.** koinon-api checks an agent's live MCP tools
     through `--gateway-mcp-check-url`, which the chart sets to koinon-gateway's MCP URL, the URL that the
     agents use (`KOINON_GATEWAY_MCP_CHECK_URL`).
   - **ADR 0097 section 5, the key gate (record of 2026-11-25).** The reconciler stores the State revision on
     its own path; a failed store is retried in the pass and is then a pass error. The sandbox work of an
     active agent whose key koinon-gateway is to serve waits until every served copy acked the first revision
     that held the key (`keyGate`, `internal/reconciler/mcpprobe.go`). The pass does not wait: it holds the
     agent with a message, and the ack wakes the next pass (decisions 3 and 4). An agent that is not active,
     an agent with no key and a key that the copies already acked never wait. When the list of live copies
     cannot be read, a key issued since the start waits. With no live copy every such key waits (the note of
     2026-12-02 in that record). After a restart only the keys that the reconciler issued since the start
     wait.
   - **ADR 0097 section 6, step 3.** The improvements stay planned for v0.3, on koinon-gateway: the call
     reservation of the worst-case cost before each model call against every budget level, the budget totals
     table, the circuit breaker and Koinon-only prices, with unpriced models refused by default. The design and
     the exit criteria of section 6 apply. The deletion of the previous gateway driver is done in v0.1 (decision 1).
     _(Changed 2026-12-13: the circuit breaker ships in v0.2, per org and provider entry, with no retry and no
     fallback; see [0097, amendment of 2026-12-13 (#1780)](0097-koinon-owned-gateway.md#amendment-2026-12-13-a-circuit-breaker-per-org-and-provider-entry-no-retry-no-fallback-1780).)_
   - **ADR 0097 section 7, what retires.** The drivers of the previous gateway and their config rendering, the
     ExtMcp hooks, Kubernetes mode, the image of the previous driver and its chart values are deleted in
     v0.1. Shared mode is
     never built. The provider key settle (`--provider-key-settle`) stays until the provider keys move to the
     credential fetch.
   - **ADR 0097 section 9, no response bodies recorded.** koinon-gateway parses usage from the stream as it
     passes and records no body.
   - **ADR 0097 section 10, gateways a platform already runs.** The rule holds as written. A product named there
     is one that a platform may run, behind koinon-gateway, not a driver of Koinon.
   - **ADR 0097 section 16, Kubernetes mode with Substrate.** Retired: `gateway.mode` and the drivers of the
     previous gateway are gone (decision 1), so no install has a gateway that does not check the actor token.
   - **ADR 0107, the held gateway (amendment of 2026-11-11) and the running sandboxes.** The held render is
     checked by `hack/chart-check.d/99-restore-hold.sh` and the drill. The model calls of sandboxes that still
     run go through koinon-gateway, not koinon-api, so stop them first.
   - **ADR 0120, the actor JWT (amendment of 2026-11-27).** Model calls on Substrate go to koinon-gateway, the
     only gateway. There is no other policy for an OpenShell driver.

## Consequences

- The wait for a new agent key is the ack of the live copies, not a ConfigMap reload. The target is about 15 s from task
  create to the first model request. The kind e2e phase table below is the measure: it does not reach the target yet.
- One gateway to run, patch and monitor. The image of the previous driver, its proxy chart and its test image
  mirror leave the supply chain.
- With no live koinon-gateway copy, nothing is served. Work that needs a key (sandbox work, forge credentials, MCP
  probes) waits until a copy is live and acks (#1610). The status of a provider shows "saved" until a copy acks.
- Installs that used `gateway.mode=kubernetes` or the drivers of the previous gateway must move to the
  defaults. The values
  schema names the removed key.
- Sealing MCP credentials to the gateway recipient key (envelope v2) is the only behaviour: `KOINON_GATEWAY_MCP_SEAL_V2`
  and `gateway.mcpSealed` are removed. koinon-api writes no v1, and the format gate is deleted with `--compat-expect`
  ([ADR 0097](0097-koinon-owned-gateway.md), amendment 2026-12-08, #1151 slice 5).

### Phase log (#1610)

Each start phase logs one line when it ends: `msg="agent start phase" phase=<name> ms=<duration>`, with
`since_create_ms` (from the create of the agent or run) when the phase belongs to one agent. The phases, in the
order of a start:

| Phase | Logged by | What it measures |
| --- | --- | --- |
| `wake_pass` | koinon-reconciler | from a NOTIFY that wakes the loop to the start of the pass that answers it |
| `key_issued` | koinon-reconciler | from the create of the agent to its gateway key issued (a point: `ms` equals `since_create_ms`) |
| `key_acked` | koinon-reconciler | the sandbox work of the agent held for the ack of its key; has `revision` (the State revision that holds the key) |
| `sandbox_ready` | koinon-reconciler | from the create of the sandbox to the first record of it as Ready |
| `model_served` | koinon-reconciler | a State revision from its store to the ack of every served copy (models, provider key files); a newer revision drops the open phase of an older one, with no line |
| `forge_served` | koinon-reconciler | the forge credential of an agent, from the first pass that waits for it to the ack; has `revision` |
| `forge_wait` | koinon-agentd | the poll of `internal/agentd/forgewait.go`, from the start of the wait to the served row; has `run` |

The first model request is logged by koinon-gateway as a request, not as a phase. A copy that lags after an ack is
logged as a warning once for each half when it starts to lag and once when it is served again in that half. A new
copy that has not acked a half yet is not a lagging copy: it is logged at debug level only, because a new copy
comes with every rollout.

The table has 7 of the 16 places that #1610 asks for, from task create to the first model request. These are
not logged yet: the agentd spans of a start (from the claim of the run to the start of the harness and to its
first model request), the time from task create to the create of its run, the receipt, apply and ack of a State
revision in each koinon-gateway copy, and the settle of a new key file as a phase apart from `model_served` and
`forge_served`. A later slice of #1610 adds them, and until then the phase table does not attribute all of the time.

### Phase table (kind e2e, 2026-12-01)

The quickstart e2e on kind (gVisor class), read from the database after the run. Times are from task create.
Before: the lab median from task create to the first model request was 145 s, of which about 140 s was the
ConfigMap reload of the previous driver.

| Phase | First agent, fresh install (step 4) | New agent, warm install (step 6d) |
| --- | --- | --- |
| Agent key in a revision, acked by every copy | 0.5 s (ack 4 ms after the revision) | 0.4 s (ack 4 ms after the revision) |
| Sandbox ready | 6.4 s | 1.8 s |
| Model served (new provider key file, 90 s settle) | 73.8 s | none: the provider is served |
| Forge credential served (new file, 90 s settle) | 116.7 s | 100.7 s |
| First model request | 117.1 s | 101.1 s |

Later runs of an agent with a running sandbox reach the first model request in 7 to 10 s. The ack wait of this ADR
is no longer a phase. In this run the largest phases were the settles of a new key file (`--provider-key-settle`,
default 90 s, `gatewayplan.settleForge` and `settleProviders`). Slice 1d of #1610 removes the forge files and
`settleForge`: the reconciler seals the forge credential into the State, and each gateway copy fetches the sealed
envelope from koinon-api, opens it and acks the revision. The provider keys are still files that kubelet copies
from a Secret, so `settleProviders` stays. The table above is from before slice 1d; the forge phase is not
measured again yet. The 15 s target needs the provider settle to go too. That is follow-up work.

## Amendment (2026-12-02, issue #1623): each gateway copy is bound to its pod

**Problem.** All gateway copies shared one bearer token (the OTLP token Secret) for the State service and the other
gateway paths of koinon-api. A holder of it could `Report` or acknowledge under any `copy_id`, and so make a credential
look "served" on a copy that does not hold it. After #1610 the acknowledgement decides when an agent starts.

**Decision.**

1. Each koinon-gateway pod sends the projected ServiceAccount token of its own pod. The chart projects it with the
   audience `api.gatewayTokenAudience` (default `koinon-api`) and `expirationSeconds: 3600`, the value of the
   provisioner's token. The kubelet refreshes the file in place and the gateway reads it on every request.
2. koinon-api checks the token with TokenReview, with the verifier that the Substrate provisioner uses
   (`internal/tokenreview`, moved out of `internal/substrateauthz`; there is one verifier). It accepts only the two
   gateway ServiceAccounts (`--gateway-service-accounts`) and refuses a token that has no pod binding: TokenReview
   returns the pod UID in the user extra field `authentication.kubernetes.io/pod-uid` only for a token bound to a pod.
   The refusal is the `401` of the listener, before any RPC runs.
3. **`copy_id` is derived from the pod UID, not stored.** A copy id is `<pod UID>-<16 hex characters>`: the pod UID
   and the boot nonce that a process incarnation already had (`stateclient.NewCopyID`). Every RPC of the State service
   (`StreamState`, `AckRevision`, `Report`, and so the leave call) refuses a `copy_id` that does not have that form for
   the pod UID of the token (`PermissionDenied`). The credential fetch of slice 1d of #1610 calls the same check
   (`podauth.BindCopy`) before it reads a key. The chart passes the pod UID with the downward API (`POD_UID`).
4. The shared token is removed: the Secret `koinon-otlp-token`, `api.otlpToken`, `--otlp-token-dir` and the gateway
   mounts are gone. The usage, approval and environment routes on the same listener take the pod token too, so no
   gateway path keeps a shared secret. `/v1/traces` keeps the token that only koinon-agentd holds; a gateway token is
   refused there and the agentd token is refused on the gateway paths.
5. koinon-api's ServiceAccount gets `create` on `tokenreviews` (a ClusterRole, as the provisioner has). A namespace-scoped
   install (`external-minimal-values.yaml`) now renders that one more cluster-scoped object.
6. The platform settings that koinon-api records ([ADR 0100](0100-install-audit-chain.md), section 3) change:
   `otlp-auth-dir` (the summary key of `--otlp-token-dir`) is gone, and `gateway-audience` (the summary key of
   `--gateway-token-audience`) and `gateway-service-accounts` are added. The first start after the upgrade records
   one `platform.settings.observed` event with these changed keys.

**Why derived and not stored.** The alternative is a table `copy_id -> pod_uid` that is written on first contact and
checked afterwards. It needs a migration, a race rule for the first contact, and a clean-up rule for dead pods. The
derived form needs none: a token for pod A can only name copy ids that start with A's UID, so it cannot name one of pod
B, and the nonce keeps a restarted container from reusing an id. The cost is that the copy id format is now part of the
contract, and that the binding is not visible in a table. A pod can still make many copy ids of its own; they all
expire from the live set as before.

**Cost.** About one TokenReview for each token every 45 s (the cache below), not one for each call: a copy calls
`Report` about every 2 s and sends usage records, and all of these calls use the same token. The listener and each service wrap the same check, and the inner wrap passes a request that already carries the pod identity, so the cost is one review and not two. koinon-api caches a successful review, keyed by the SHA-256 of the token, for 45 s and never past the exp of the token. A deleted pod therefore loses access within 45 s, not at once. Only a successful review is cached.

A review that fails without a verdict (a timeout, a network error, an error of the kube-apiserver) is not a refused token. koinon-api answers 503 and counts it under the reason `review_error`, apart from `invalid`. The gateway client then retries and does not treat the failure as an auth refusal: the State stream reconnects with its backoff, `Report` tries again at its next interval _(Changed by the [amendment of 2026-12-14](#amendment-2026-12-14-issue-1837-two-koinon-api-replicas-and-a-failed-report-is-tried-again-soon): a failed `Report` is tried again after 500 ms, and after an error status of koinon-api, such as this 503, the wait doubles up to the interval.)_, and the usage exporter keeps the batch and retries it with its backoff (a unit test of `internal/gateway/stateclient` checks the State client). Without the cache and the 503, an outage of the kube-apiserver longer than the freshness lease would make every gateway copy unready, and the shared static token never had that dependency. With them, a copy whose token was reviewed in the last 45 s keeps working, and the others recover when the API server returns.

## Amendment (2026-12-14, issue #1837): two koinon-api replicas, and a failed `Report` is tried again soon

- Status: Accepted (procoduck, 2026-12-14, #1837). It changes decision 6 ("A `Report` that fails or times out (2 s) renews
  nothing. A healthy copy rides out three failed `Report` calls.") and the accepted cost of an outage of koinon-api.

**Problem.** Every gateway copy is ready only while koinon-api confirmed it less than `S` (10 s) ago. The chart ran one
koinon-api replica with no PodDisruptionBudget, so a normal node drain, an eviction or an OOM kill of that one pod was an
outage longer than `S`, and every copy of every path turned unready.

**Decision.**

1. **koinon-api runs two replicas by default.** `api.replicas` is 2. The pods spread over nodes (a
   `topologySpreadConstraints` entry on `kubernetes.io/hostname`, `ScheduleAnyway`, as the gateway Deployments have), and
   a PodDisruptionBudget with `maxUnavailable: 1` (`api.podDisruptionBudget.maxUnavailable`) is rendered when
   `api.replicas` is more than 1, as for koinon-agentd. A node drain then evicts one koinon-api pod at a time, and the
   other pod answers the copies.
2. **Any replica serves any copy.** The State service keeps no state of a copy in a replica: `Report` is one
   transaction on the shared database (`staterev.Report`), the live row, the acks and the fault lists are rows, an
   ack is an insert that ignores a duplicate, and a fault list is taken only when its generation is higher (so a late
   `Report` that another replica answers changes nothing). Each replica reads the newest revision from the table for
   its streams. A copy needs no affinity to a replica; it reaches the Service of koinon-api, and the Service picks a
   replica for each new connection.
3. **A failed `Report` is tried again soon, with a backoff and jitter** (`stateclient.DefaultReportRetry`, 500 ms).
   The client that the State client builds (the gateway passes none) uses HTTP/1.1 only, so the stream and each
   `Report` have connections of their own. A client that the caller gives keeps its own dial timeout and idle
   connections. The call after a
   failed one goes on a new connection, so the Service can send it to the other replica. A call that
   times out or loses its connection closes that connection (Go's HTTP client closes the connection of a cancelled
   request). A replica that answers with an error status keeps the connection open, so before the next call the State
   client closes the idle connections of the client that it built (the gateway passes none). The connection of the
   State stream is in use, not idle, so it stays open. The wait after a failed call depends on the failure:
   - The call got no whole answer (the dial or the connection failed, or the call timed out, also after the head of
     the response) and the lease is live: 500 ms.
     Such a call got no answer, and the copy needs a new connection before its lease ends.
   - koinon-api sent a whole response with an error status (for example 503 `review_error`, or 401), or the lease
     ended: 500 ms,
     then 1 s, then the interval (2 s) for each further failure in a row. Each such call costs koinon-api a request
     and a TokenReview, and a fast retry no longer saves a lease.
   - Each wait after a failure has a jitter of ±20%, so the copies that one fault hits do not call in step. No wait
     is longer than the interval: at the interval the jitter only shortens the wait. A success starts again from
     500 ms. The copy logs one warning for each run of failed calls.
   With the interval alone, a copy whose connection was on a pod that went silent sent its next call 4 s after the
   start of the failed one, and had one new connection before the lease ended. With the retry it has several. The
   cost: while koinon-api answers every call with an error, each copy calls `Report` about once in 2 s after the first
   three failures; while no replica takes a connection and the lease is live, it calls about twice a second for at most
   `S`, and these calls reach no replica.
4. **The dial of a new connection stops after 1 s** (`stateclient.DefaultDialTimeout`), in the client that the
   State client builds when it is given none (the gateway passes none). Go's HTTP Transport does not stop a dial when
   its request ends, and a SYN to a pod on a lost node gets no answer, so without the bound each such dial holds a
   `Report` until its 2 s timeout. With it, a copy whose connection was on the lost pod and whose next two new
   connections also go to the lost pod renews its lease about 7.5 s after the last confirmation, not about 9.5 s.
5. **The age of the lease is measured, and an alert fires near the limit.** Each copy exports
   `koinon_gateway_state_lease_age_seconds` (the age now; before the first confirmation, the time since the start)
   and the histogram `koinon_gateway_state_lease_renewal_age_seconds` (the age of the lease when a `Report` renewed
   it), with no label. The PrometheusRule of the chart (`metrics.prometheusRule.enabled`) adds
   `KoinonGatewayStateLeaseNearLimit`: it fires when the age is 6 s or more now, or was at a renewal in the last 10
   minutes, except in restore hold. When the calls are fast, 6 s is two failed calls in a row, and leaves at least one
   more retry before the copy turns unready at 10 s. Because the age counts from the start until the first
   confirmation, the alert can fire for a short time at an install or an upgrade when the gateway copies start before
   koinon-api is ready. This is intended: a copy that never gets a confirmation must keep the alert on.

**What stays.** `S` (10 s), `LagBound` (20 s), the report interval (2 s), the report timeout (2 s) and the timing order.
The inequality of decision 6 has no term for the cadence of `Report`: the retry and the dial timeout only move a
confirmation earlier. A healthy copy still calls `Report` every 2 s with no jitter, so its lease is at most about 2 s old
at each renewal.
An outage of every koinon-api replica, or of the database, longer than `S` still makes every copy unready, as the
maintainer accepted on 2026-12-02.

**Limit: a lost node.** When the node of a koinon-api pod is lost, Kubernetes keeps the pod in the Service until the
node controller marks the node unhealthy (`--node-monitor-grace-period` of kube-controller-manager, 50 s by default).
Until then a new connection can reach the lost pod; its dial gets no answer and stops after 1 s. A copy whose
connection was on the lost pod turns unready only if about four new connections in a row reach the lost pod: about 1 in
16 with two replicas and a random pick. The other copies do not notice. A drain, an eviction, a rollout and an OOM
kill do not have this limit: the pod leaves the Service, or its connections are refused at once.

**Prior art.** Argo CD runs its API server as two replicas with anti-affinity in its HA manifests; cert-manager runs one active controller by leader election and documents that a
PodDisruptionBudget blocks a drain of the node of the last pod; controller-runtime renews a leader lease every 2 s
(`RetryPeriod`) within a 10 s renew deadline and a 15 s lease, the same proportions as the `Report` cadence and `S`.
Kubernetes documents that a budget protects only voluntary evictions, and that a drain is blocked while an eviction
would go below the budget. gRPC backs off a failed connection from 1 s by a factor of 1.6 with a jitter of 0.2, and
client-go leader election adds a jitter factor of 1.2 to its retry period. Go's `net.Dialer.Timeout` bounds a dial,
the DNS lookup included. The links and commits are in the pull request of #1837.

## Amendment (2026-12-14, issue #1918): a per-agent tool surface, full or progressive

- Status: Accepted (procoduck, 2026-12-15; issue #1918; parent #1917). It changes the item for ADR 0014, ADR 0040
  decision 2 and ADR 0048 decision 8 in decision 7 ("It serves the one progressive endpoint of each agent.").

**Problem.** koinon-gateway gives each agent the full `tools/list` of all its granted targets. A target can have up
to 256 tools. With many targets, the list fills the model's context, and the model chooses tools less well. Decision
7 says that the gateway serves a progressive endpoint for each agent (tool search and call). The gateway does not
have it, and an agent with few tools does not need it.

**Decision.**

1. **Each agent has the setting `toolSurface`: `full` or `progressive`. The default is `full`.** `full` is the
   surface as it is now: `tools/list` gives every tool that the agent may call, and `tools/call` calls one by its
   real name (`<target>_<tool>`). The setting is per agent, not per org or per target.
2. **A progressive agent gets two fixed tools in `tools/list`, and only these: `search_tools` and `call_tool`.**
3. **`search_tools` finds tools.** It takes `query` (text, at most 500 characters) and `limit` (1 to 20, default
   5). It gives the best matches, best first. Each match has the real name, the description and the full input
   schema of the tool, so the agent can call it with no other step.
   - The gateway ranks with BM25 over an index in its own process. The index has the tool name, the description,
     and the name and description of each argument.
   - The index of an agent holds only the tools that the agent may call: the tools that `tools/list` of a `full`
     agent gives (granted, own org, vetted against the pinned list, not left out; ADR 0097 section 13, ADR 0125).
     A tool that the agent may not call is never in a result. The index follows the vetted lists: when a list
     changes, the next search uses the new list.
   - The query stays in the gateway: it goes to no target. It is in no log line and no audit row. The audit row of
     a `search_tools` call names the tool `search_tools` and the number of matches. _(#1920: the row has no target,
     and the number is in `mcp_call_log.matches`, which is NULL for every other call.)_
4. **`call_tool` calls a tool by its real name.** It takes `name` (the real name) and `arguments`. It runs the
   chain of a direct `tools/call` with no change: the grant check, the pin recheck, the refusal of a left-out tool,
   the ask tier and the leak call check (ADR 0042, ADR 0084), the cap on calls in flight, and the audit row with
   the real tool name. For the same tool and arguments, `call_tool` and `tools/call` give the same result, the
   same refusal and the same audit row.
5. **A progressive agent can also call a tool directly with `tools/call` and its real name.** The checks are the
   same as for a `full` agent. A model that knows a name from an earlier turn needs no search.
6. **The two fixed names win on a progressive surface.** A real tool can have the name `search_tools` or
   `call_tool` (a target `search` with a tool `tools`, or a target `call` with a tool `tool`). On a progressive
   surface, `tools/call` with such a name calls the fixed tool; `call_tool` with that name calls the real tool. A
   `full` surface has no fixed tools.
7. **What does not change.** The grants, the pinned lists, the ask tier, the leak guard, the call caps and the
   audit. The model path. The tools of a local MCP server in the sandbox.

**Cost.** A progressive agent needs one more model turn to find a tool before it calls it. The search is a lexical
match: a query in other words than the tool's description can miss the tool. Embedding search is not part of this
amendment; a later decision can add it from the numbers of an evaluation.

_(#1921: the recall eval measures BM25 over 445 tools: the tool lists of four public MCP servers and the built-in
tools, with a fixed set of 104 queries. Recall@5 is 0.875 and recall@1 is 0.615; for the 79 paraphrase queries,
recall@5 is 0.848. Of the 13 misses, 9 are vocabulary gaps (the query uses other words than the tool) and 4 are
ranking misses (the tool has the words, but the tool name weighs no more than argument text). Decision: BM25 alone,
the lexical ranker, unless later numbers say otherwise; an embedding ranker needs a model in or beside the gateway.
A harness spec runs OpenCode with a progressive agent through `search_tools` and `call_tool`. How often a real
model needs a second search is an open measurement for a later run with a grant. The numbers and the method are
in `docs/dev/tool-search-eval.md`; `make eval-tool-search` runs the eval.)_

**Prior art.**
- The ToolHive vMCP optimizer replaces the full tool list with `find_tool` and `call_tool`. It returns up to 8
  matches by default. Its first tier searches keywords only; the other tiers add embeddings.
- Anthropic's tool search tool has a BM25 variant and a regex variant. Both search the tool names, the
  descriptions, and the argument names and descriptions. The default limit is 5 matches.
- Claude Code, GitHub Copilot CLI and Kiro search MCP tools and load a definition when the model needs it. Each
  has a setting to load all tools.
- The MCP client best practices advise progressive discovery when the tool definitions fill a large part of the
  context.

The links are in the pull request of #1918.

## Note (2026-12-14, issue #1838): koinon-gateway exports its own traces when an operator turns it on

This note replaces the sentence "koinon-gateway exports no spans" of decision 7 (the item on ADR 0023 and ADR 0074
decision 1). The maintainer chose option 1 of #1838 on 2026-12-14: an opt-in OTLP trace export.

1. **Off by default.** Without `--trace-endpoint` the gateway makes no span. It sets no tracer provider. The chart
   value `gateway.tracing.enabled` is `false`.
2. **One destination: the operator's own receiver in the cluster.** With `--trace-endpoint` the gateway sends its
   spans over OTLP/HTTP to `<endpoint>/v1/traces`. The exporter takes the endpoint from the flag only. The only
   permitted target is the operator's own trace receiver inside the cluster. That receiver is not a third party. A
   public or SaaS receiver is not permitted: the gateway still never exports to a third party. The gateway never sends
   a span to the destination of an org.
   - The binary and the chart both enforce this. The binary refuses an endpoint that is not plain `http` or whose
     host is not a Service name (`<service>.<namespace>.svc`, or the same name followed by the cluster domain of
     `--trace-cluster-domain`, which the chart sets from `clusterDomain`). The chart
     also requires the Service to be in `gateway.tracing.receiver.namespace`, and the
     endpoint's port to be `gateway.tracing.receiver.port`, the one port of the egress rule.
   - The endpoint is plain `http`. The gateway has no CA option, so it does not send to `https`: the in-cluster
     receiver takes plain http, as the OTLP exporter of Kubernetes components does.
   - This receiver is not the "platform destination" of ADR 0074 decision 8. A platform admin sets that destination,
     and ADR 0100 audits the change. The operator sets this receiver with a flag (a chart value) at install time. No
     audit row records it.
3. **Sampled.** A parent-based ratio sampler keeps `--trace-sample-rate` of the calls. The default is 0.1. The value
   must be above 0 and at most 1.
4. **Two spans.** One span for each model call: `chat {model}`, kind `CLIENT` (the `gen_ai.client.inference` span).
   One span for each MCP tool call: `tools/call {tool}`, kind `SERVER` (the MCP server span). The names and the
   attributes follow the conventions at the commit that `internal/tracing/semconv` pins (`semconv.Commit`).
5. **IDs and no names.** A span names the agent (`gen_ai.agent.id`), the run (`koinon.run`) and the request of a model
   call (`koinon.request`) by ID. It carries the model name and the tool name. It never carries the org slug, the
   name of an MCP server or the name of a provider entry. The provider is its type (`gen_ai.provider.name`). The
   resource has `service.name` `koinon-gateway` and `service.version` only.
6. **The scrub.** Every span passes the credential scrub of the process (`CredentialScrub.Tracer`).
7. **No propagator.** The gateway sets no propagator. It reads no trace context from an agent's request and writes
   none to a provider or an MCP server. Passing `traceparent` through the gateway is a separate decision.
8. **Export never holds a call.** A batch span processor drops spans when its queue is full. At shutdown the gateway
   sends the queued spans for at most 5 seconds, after the usage records.
9. **The chart.** `gateway.tracing` sets both flags on both gateway Deployments, and adds one egress rule to both
   gateway NetworkPolicies: to the receiver's pods (`gateway.tracing.receiver`) on its port, in its namespace only.
   With export on, the chart needs the receiver's namespace, and the endpoint must name a Service in that namespace
   (`<service>.<namespace>.svc`) on the receiver's port. The schema and the templates refuse other values.
10. **The tool name comes from the gateway's vetted list, never from the caller.** The MCP span gets its tool name
    (`tools/call {tool}` and `gen_ai.tool.name`) only when the gateway knows the tool: for a grant that names the
    tool, after the tool-list checks; for a grant of all the target's tools, after the tool is in the target's vetted
    tool list (the list the gateway checked for that target and agent within the tool-list check period). The
    target's answer to the call never names a span: a lenient target or a proxy accepts any name. Otherwise the span
    is the plain `tools/call`, with no tool name. The audit row does not change.

The run traces of an org do not change. agentd emits them, and the trace router makes the model-call spans from the
ledger (ADR 0074). The gateway's spans are for the platform operator.

## Prior art

Envoy's xDS has the same shape: the control plane sends a versioned resource, the proxy answers with an ACK or a
NACK for that version and nonce, and the control plane does not block on it
([xDS protocol, ACK/NACK](https://www.envoyproxy.io/docs/envoy/latest/api-docs/xds_protocol#ack-nack-and-resource-type-instance-version)).
Gateway API reports whether a controller accepted a resource in status conditions, set later by the controller
([GEP-1364, status and conditions](https://gateway-api.sigs.k8s.io/geps/gep-1364/)). Both let the writer go on and
the reader confirm. This ADR uses the ack as the signal for work that needs the key. It was a check of about 15
minutes. A full research pass on ack semantics (a copy that dies after it acked; a slow copy that holds up a new
agent) is still needed.

The pod binding of the gateway token uses Kubernetes bound ServiceAccount tokens and TokenReview, as the provisioner
does (ADR 0128); the TokenReview answer carries the pod name and UID of a pod-bound token
([KEP-4193, bound service account token improvements](https://github.com/kubernetes/enhancements/tree/master/keps/sig-auth/4193-bound-service-account-token-improvements)).
A full research pass is not done; the decision follows the existing mechanism.

## Links

- [0097](0097-koinon-owned-gateway.md), [0040](0040-agentgateway-model-and-mcp-gateway.md),
  [0058](0058-gateway-modes.md)
