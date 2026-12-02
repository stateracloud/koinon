---
status: proposed
date: 2026-12-01
area: models-spend
tags: [mcp, models, spend-ledger, leak-guard]
amends: ["0040", "0058", "0097"]
relates: ["0119", "0120"]
---
# 0132. Remove agentgateway in v0.1

- Status: Proposed (issue #1334; the maintainer decided on 2026-12-01 to remove agentgateway in v0.1)
- Date: 2026-12-01
- Area: models-spend
- Tags: mcp, models, spend-ledger, leak-guard
- Amends: [0097](0097-koinon-owned-gateway.md) (step 3 happens in v0.1: the agentgateway driver and
  Kubernetes mode are deleted, not frozen), [0040](0040-agentgateway-model-and-mcp-gateway.md) (agentgateway is
  no longer the model or the MCP gateway), [0058](0058-gateway-modes.md) (`gateway.mode` is gone: there is one
  mode)
- Relates to: [0119](0119-agent-substrate-execution-layer.md), [0120](0120-execution-hardening-defaults.md)
- Issue: [#1334](https://github.com/stateracloud/koinon/issues/1334)

## Context

Since ADR 0097, koinon-gateway serves the model path and the MCP path. agentgateway stayed as a driver for
installs that do not use Substrate. Two facts end that.

- Substrate needs koinon-gateway on both paths (the actor token, issue #1489). The agentgateway driver has no user
  that v0.1 supports.
- The measured median from task create to the first model request is 145 s. The reconciler waits about 140 s for
  agentgateway to reload its ConfigMap before it starts a sandbox.

## Decision

1. agentgateway is removed end to end: the reconcile pass, the chart, the installer, the tests and the docs. There is
   no driver switch, no `gateway.mode`, no `gateway.standalone` and no `gateway.model.driver` or
   `gateway.mcp.driver` value. The values schema refuses them.
2. Everything agentgateway still served moves to koinon-gateway: the OTLP usage wire (package `usagewire`, formerly
   under the agentgateway package name), the provider keys, the MCP keys and the leak guard.
3. A key reaches koinon-gateway through the State stream. The reconciler publishes a revision and never waits for
   it. koinon-gateway acks the revision per half (model, MCP). A sandbox, a forge credential or an MCP probe that
   needs a key waits until every live copy has acked the revision that holds the key (`keyGate`). The wait is on
   that unit of work only: a reconcile pass always ends at once.
4. An ack sends `pg_notify` on `koinon_reconcile`. The reconciler wakes and starts the waiting work in the pass
   after the ack, not at the next resync.
5. The reconciler Role no longer has rules for Deployments, ConfigMaps or Gateway API objects: it reads and writes
   Secrets only.
6. The live set, readiness and the lag bound (#1610). A copy touches its row at the State stream every 2 s
   (`staterev.CopyTouchInterval`) and counts as live for 10 s after its last touch (`staterev.LiveCopyMaxAge`).

   **Readiness of a copy.** The `/readyz` of a koinon-gateway copy follows two conditions, each with the bound
   `staterev.CopyStaleAfter` (10 s, `stateclient.DefaultStaleAfter`):
   - the copy has applied the newest revision that it received. The clock of a half starts when the half receives a
     revision that it has not applied, and only a successful apply stops it. A newer revision does not restart it.
   - the copy is connected to the State stream. A session counts from its first revision to its end. The clock
     starts at the end of the last session, or at the start of the client before the first session.

   A stored ack does not affect readiness. A copy that applied the newest revision but cannot store the ack serves
   that revision correctly; it stays ready, and its reconnect retries the ack. Thus a database or koinon-api outage
   does not make every copy unready together at the 10 s mark, unless the stream itself is down for 10 s. A copy
   in restore hold (ADR 0107) refuses every call and is never stale.

   **The lag bound of the reconciler.** Only the reconciler uses the stored ack. A live copy is lagging when a
   revision that it has not acked was stored `staterev.LagBound` (20 s) ago or more (the database clock). An ack
   covers every earlier revision of its half. The bound runs from the oldest revision that the copy has not acked:
   a newer revision does not start a new bound. The check is per half: for the MCP half the copy must have acked
   the MCP half (a copy whose MCP apply keeps failing lags although its model half acks); for the model half an ack
   of either half counts. "Served" means every live copy that is not lagging acked. The reconciler drops a lagging
   copy from the served set (`staterev.ServedCopies`), logs it once when it starts to lag and once when it is served
   again, and counts it again after it acks. An ack of the newest revision always readmits it. If every live copy
   lags, the served set is empty and the rule of "no live copy" holds: nothing is served and the work waits.

   **Timing order.** Kubernetes must stop sending traffic to a lagging copy no later than the reconciler drops it.
   The numbers, all from the store of the revision (`internal/gateway/staterev/store.go`):

   | Step | Bound | Constant |
   | --- | --- | --- |
   | The copy receives the revision: at once by NOTIFY, or at the next poll when a NOTIFY is lost | 5 s | `staterev.RevisionPollInterval` (`stateserver.DefaultPollInterval`) |
   | The copy fails `/readyz` when it did not apply the revision | 10 s after receipt | `staterev.CopyStaleAfter` |
   | The kubelet marks the pod not ready: the probe runs every 2 s, waits 1 s, fails at the first failure | 3 s | `staterev.ReadinessProbeWindow` (chart `readinessProbe`) |
   | The pod leaves the EndpointSlices and the clients of the Service see it | margin of 2 s | `staterev.EndpointMargin` |
   | The reconciler drops the copy | 20 s after the store | `staterev.LagBound` = 5 + 10 + 3 + 2 s |

   The first three steps are bounds. The last is not: Kubernetes gives no bound for endpoint propagation. It is
   usually well under a second, so 2 s is a margin, not a guarantee. In the common case (the NOTIFY arrives) the
   copy is unready about 13 s after the store and the reconciler drops it at 20 s. The cost of the order is that a
   stuck copy holds back work that waits for an ack for up to 20 s, not 10 s.

   **Moved to slice 1c.** Two gaps stay open:
   - A new copy with no ack yet lags at once when the newest revision is older than `LagBound`: the bound runs from
     the store of a revision that the copy never saw. The fix is a `first_seen` column for the copy, so that the
     bound starts no earlier than the first touch of the copy.
   - On a copy that serves both halves, an MCP ack counts for the model half. A copy whose model apply fails but
     whose MCP apply succeeds is served for the model half. The fix is a serves-model flag for the copy, or a
     model-half ack that is counted alone.

## Consequences

- The wait for a new agent key is the ack of the live copies, not a ConfigMap reload. The target is about 15 s from task
  create to the first model request. The kind e2e phase table below is the measure: it does not reach the target yet.
- One gateway to run, patch and monitor. The agentgateway image, its proxy chart and its test image mirror leave
  the supply chain.
- With no live koinon-gateway copy, nothing is served. Work that needs a key (sandbox work, forge credentials, MCP
  probes) waits until a copy is live and acks (#1610). The status of a provider shows "saved" until a copy acks.
- Installs that used `gateway.mode=kubernetes` or the agentgateway drivers must move to the defaults. The values
  schema names the removed key.
- Sealing MCP credentials to the gateway key (envelope v2) is the only behaviour: `KOINON_GATEWAY_MCP_SEAL_V2` and
  `gateway.mcpSealed` are removed; only the format gate (`--compat-expect`) holds v1 during a rolling upgrade.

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

The first model request is logged by koinon-gateway as a request, not as a phase. A copy that lags is logged
once for each half when it starts to lag and once when it is served again in that half.

The table has 7 of the 16 places that #1610 asks for, from task create to the first model request. These are
not logged yet: the agentd spans of a start (from the claim of the run to the start of the harness and to its
first model request), the time from task create to the create of its run, the receipt, apply and ack of a State
revision in each koinon-gateway copy, and the settle of a new key file as a phase apart from `model_served` and
`forge_served`. A later slice of #1610 adds them, and until then the phase table does not attribute all of the time.

### Phase table (kind e2e, 2026-12-01)

The quickstart e2e on kind (gVisor class), read from the database after the run. Times are from task create.
Before: the lab median from task create to the first model request was 145 s, of which about 140 s was the
agentgateway ConfigMap reload.

| Phase | First agent, fresh install (step 4) | New agent, warm install (step 6d) |
| --- | --- | --- |
| Agent key in a revision, acked by every copy | 0.5 s (ack 4 ms after the revision) | 0.4 s (ack 4 ms after the revision) |
| Sandbox ready | 6.4 s | 1.8 s |
| Model served (new provider key file, 90 s settle) | 73.8 s | none: the provider is served |
| Forge credential served (new file, 90 s settle) | 116.7 s | 100.7 s |
| First model request | 117.1 s | 101.1 s |

Later runs of an agent with a running sandbox reach the first model request in 7 to 10 s. The ack wait of this ADR
is no longer a phase. The largest phase now is the settle of a new key file (`--provider-key-settle`, default
90 s, `gatewayplan.settleForge` and `settleProviders`): koinon-gateway still reads the provider keys and the forge
credentials from files that kubelet copies from a Secret. The 15 s target needs that settle to go. That is
follow-up work.

## Prior art

Envoy's xDS has the same shape: the control plane sends a versioned resource, the proxy answers with an ACK or a
NACK for that version and nonce, and the control plane does not block on it
([xDS protocol, ACK/NACK](https://www.envoyproxy.io/docs/envoy/latest/api-docs/xds_protocol#ack-nack-and-resource-type-instance-version)).
Gateway API reports whether a controller accepted a resource in status conditions, set later by the controller
([GEP-1364, status and conditions](https://gateway-api.sigs.k8s.io/geps/gep-1364/)). Both let the writer go on and
the reader confirm. This ADR uses the ack as the signal for work that needs the key. It was a check of about 15
minutes. A full research pass on ack semantics (a copy that dies after it acked; a slow copy that holds up a new
agent) is still needed.

## Links

- [0097](0097-koinon-owned-gateway.md), [0040](0040-agentgateway-model-and-mcp-gateway.md),
  [0058](0058-gateway-modes.md)
