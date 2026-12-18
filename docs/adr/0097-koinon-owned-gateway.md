---
status: accepted
date: 2026-11-06
area: models-spend
tags: [gateway, mcp, models, spend-ledger, leak-guard]
amends: ["0006", "0013", "0030", "0040", "0041", "0049", "0050", "0056", "0057", "0058", "0073", "0084", "0091"]
relates: ["0023", "0045", "0068", "0069", "0074", "0075", "0085", "0096", "0129"]
---
# 0097. A Koinon-owned gateway, in three steps

- Status: Accepted (2026-11-06); amended 2026-12-08, 2026-12-09, 2026-12-10, 2026-12-11, 2026-12-13 and 2026-12-14 (thirteen
  amendments, below; one of 2026-12-10 for #1746)
- Amended by: [0056](0056-model-providers-pricing-and-budgets-per-org.md) (amendment of 2026-12-10: the ledger's fallback price for unpriced models); [0132](0132-remove-previous-gateway-driver.md) (step 3 in v0.1: the previous gateway driver deleted; decision 6 replaces
  the 2-minute stale rule of the State client with a 10 s freshness lease); [0119](0119-agent-substrate-execution-layer.md) (Agent Substrate execution layer); [0120](0120-execution-hardening-defaults.md) (execution hardening defaults); [0096](0096-mcp-oauth-sign-in.md) (amendment 2026-12-09:
  decision 12 covers MCP sign-in tokens, which the gateway redeems and seals to its own key in their own table;
  the gateway role gets a narrow UPDATE grant on that table for refresh and one store function);
  [0139](0139-package-access-at-normal-addresses-substrate-ends-tls-koinon.md)
- Date: 2026-11-06
- Area: models-spend
- Tags: gateway, mcp, models, spend-ledger, leak-guard
- Amends: [0040](0040-agentgateway-model-and-mcp-gateway.md) (supersedes in part decisions 1, 2 and 6 and
  the "Our own Go proxy" rejection: agentgateway becomes the first driver, not the destination),
  [0013](0013-model-access.md) (the "Our own Go proxy" alternative), [0041](0041-koinon-spend-ledger-and-budget-stops.md)
  (decisions 4 to 6 in step 3: the budget stop moves in front of the call),
  [0050](0050-spend-ledger-ingestion-and-net-limits.md) (the ledger reads a usage record, not access-log
  fields), [0056](0056-model-providers-pricing-and-budgets-per-org.md) (decision 5 in step 3: the
  gateway's own cost and catalog fall away; amendment of 2026-12-13: the breaker's 503 carries no do-not-retry
  marker), [0030](0030-run-state-machine.md) (amendment of 2026-12-13: an open provider breaker is `throttled`),
  [0057](0057-mcp-servers.md) (items 4, 5 and 7 in step 2:
  MCP targets, credential injection and the ask target move into Koinon's MCP path),
  [0058](0058-gateway-modes.md) (supersedes in part: shared mode is not built, Kubernetes mode is frozen,
  not ported, and deleted in step 3), [0049](0049-v01-scope-decisions.md) (Kubernetes-mode support ends
  with step 3), [0006](0006-identity-layers.md) (its open trust-domain question, answered in decision 11),
  [0073](0073-agent-passport.md) (decision 6 delivery and the decision 12 delivery spike, in step 2;
  0073 decision 1 subject and 0073 decision 13, #1235),
  [0084](0084-leak-guard.md) (decision 1, in step 2: the guard is called from Koinon's MCP path, not
  through ExtMcp), [0091](0091-leak-guard-by-destination.md) (decision 4, in step 1: a reply the guard
  never saw sets both legs, for a call whose declared result would set a leg)
- Relates to: [0068](0068-prompt-caching-always-on.md) (caching stays on through every driver),
  [0069](0069-native-model-formats.md) (native formats, so no format translation),
  [0074](0074-run-traces-trace-router.md) (gateway spans), [0085](0085-upgrade-compatibility-and-recovery-policy.md)
  (patch-line rules for each step), [0045](0045-openshell-hardening-defaults.md) and [0075](0075-isolation-tiers.md)
  (untouched), [0023](0023-observability-and-audit.md) (fixed metric labels),
  [0129](0129-agent-environment-requests.md) (host pattern routes get no detailed upstream reason, amendment of
  2026-12-09); ADR 0096, MCP sign-in
  ([PR #248](https://github.com/stateracloud/koinon/pull/248), not yet merged; its section 3 delivery and
  its gateway spike are affected in step 2)
- Issue: [#258](https://github.com/stateracloud/koinon/issues/258)
- Decision by: the maintainer, 2026-11-06 (the three steps, and at the 2026-11-06 review: gateway
  placement, unpriced models, MCP server-initiated requests, MCP replicas, runaway calls; at the second
  2026-11-06 review: the new step order, platform gateways, dropping Kubernetes mode, SPIRE); the other
  details below are drafted for review

## Context

### How agentgateway got every job

Koinon's first design (ADR 0013) put LiteLLM behind OpenShell's `inference.local`. On 2026-10-21 both
fell away in one day of research: OpenShell 0.1.0 removed `inference.local`, and LiteLLM's tenancy
features turned out to be Enterprise-only (ADR 0040, Context). agentgateway was the only open-source
build with per-key USD budgets, an MCP gateway and an in-path MCP hook, with no enterprise tier. ADR
0040 made it the model gateway and the MCP gateway.

ADR 0040 also priced "our own Go proxy": viable, about 3-5k lines and 4-8 engineer-weeks without
format translation, rejected because it rebuilds what agentgateway provides and adds per-provider
streaming usage parsing. That estimate covered the **model path only**. Nobody priced a Koinon-owned
**MCP path**, and no later decision looked at the question again.

Since then, later ADRs put more on agentgateway because it was already in the path:

| Job | Decision | agentgateway's part | Koinon's part |
| --- | --- | --- | --- |
| Model routing, provider keys, retries, failover | 0040 decisions 1, 3, 4 | routes per org header, attaches provider keys, retries | renders the config (`internal/gateway`) |
| Agent key check | 0040 decision 3 | checks the `kgw_` key hash | mints and hashes keys; the **OpenShell supervisor** swaps the sandbox's placeholder for the key |
| USD budgets | 0041, 0050, 0056 | in-path stop on pushed per-key limits; charges after the response | ledger, budget levels, cost truth from its own price list |
| Usage for the ledger | 0041, 0050 | parses streaming usage, logs `koinon.*` attributes over OTLP | decodes the log (`internal/ledger/otlp.go`) |
| MCP proxying and tool rules | 0014, 0040 decision 2, 0057 | MCP targets, CEL tool allowlist, `<org>-<server>` prefixing, credential files | renders targets and rules; serves the ask target (0057 item 7) |
| Leak guard | 0084 decision 1, 0091 decision 4 | calls the guard through ExtMcp `mcpGuardrails`, failClosed; its response hook sets the session legs | every decision (`internal/mcpguard`); with both legs it also bounds `external-low` by destination and by count ([0091 amendment of 2026-12-13](0091-leak-guard-by-destination.md#amendment-2026-12-13-1779-both-legs-bound-external-low-by-destination-and-by-count)) |
| Header allowlist, `kgw_` refusal | 0058 amendment 2026-10-30 | CEL `filterKeys` in standalone; Kubernetes mode cannot, interim 403 guard | the allowlist (`internal/gateway/headers.go`) |
| Model-call spans | 0074 | sends spans to the trace router | the trace router |

So Koinon already owns the decisions. agentgateway is the data plane: it is on every request, and
Koinon depends on how it behaves there, not only on its config format. The `ModelGateway` interface
(ADR 0040 decision 6) fences the config only.

### What that dependency costs

From the dependency review of 2026-11-06 (Links):

- **Security behaviour Koinon cannot patch.** agentgateway v1.7.0 sends only successful MCP replies to
  the guard's response hook; error replies, notifications and server-initiated requests skip it
  (`handler.rs:2183-2208`, upstream #4245), and ADR 0091 sets an MCP tool's session legs only from that
  hook ([#254](https://github.com/stateracloud/koinon/issues/254)). Kubernetes mode cannot strip `kgw_`
  keys from other headers ([#54](https://github.com/stateracloud/koinon/issues/54)). Key-stage refusals
  carry no do-not-retry marker ([#112](https://github.com/stateracloud/koinon/issues/112)).
- **Usage Koinon cannot see.** v1.7.0 drops the Anthropic thinking-token split
  ([#1464](https://github.com/stateracloud/koinon/issues/1464)), and the log rule that no expression reads a
  response body means Koinon cannot read it itself.
- **MCP sign-in and the passport sit on open upstream bugs.** Per-target outbound auth (#3583) and the
  500-instead-of-401 on token exchange (#3907) are open upstream, and both ADR 0073 and ADR 0096 need a
  spike before anything is built on agentgateway.
- **Speed.** A minor every 4-7 weeks, each moving behaviour that Koinon pins only in code comments.
- **Not agentgateway's fault, but on its path.** Config and key pickup waits on the kubelet tick and a
  fixed 90 s key settle ([#250](https://github.com/stateracloud/koinon/issues/250),
  [#249](https://github.com/stateracloud/koinon/issues/249)); tests pull the image from an upstream
  registry that went down ([#238](https://github.com/stateracloud/koinon/issues/238)).

### What comparable products do

The hosted products (Claude Code on the web, Codex cloud, Amp, Devin) run a proxy they wrote between
the VM and the outside world. Of the self-hosted peers, Coder wrote its own Go gateway (AI Bridge);
Agent Substrate writes its own control plane and uses Envoy or agentgateway only for egress and
credential injection, with no budgets and no tool-call guard. No product researched puts USD budgets
and an MCP tool-call guard on a third-party data plane.

## Decision

_(Changed by [0119](0119-agent-substrate-execution-layer.md): actor token identity; forge and registry L7 routes join the gateway (D1, D11); phase 1.)_

_(Changed by [0120](0120-execution-hardening-defaults.md): the gateway is the only L7 enforcement point, and it has no audit-only mode.)_

### 1. Koinon owns its gateway

The **gateway** (GLOSSARY) becomes Koinon code: a Go data plane for the MCP path and the model path,
behind one Koinon seam. agentgateway is the first **gateway driver** behind that seam, not the
destination. The move happens in three steps, one per minor release. Each step ends only when its exit
criteria hold.

**Order** (maintainer decision 2026-11-06, second review; removal research, Links):

- **v0.1**, unchanged: the fence and the gateway behaviour suite (decision 4).
- **v0.2**: one `koinon-gateway` Deployment serves the MCP path **and** a model path at parity with what
  agentgateway does today (reverse proxy, streaming usage parsing, header allowlist, charge after the
  call, the config stream with revision confirm). Both paths are Koinon's by default. agentgateway stays
  selectable as a fallback for that one minor (decision 5).
- **v0.3**: the improvements (call reservations, the budget totals table, the circuit breaker,
  Koinon-only prices), then agentgateway is deleted (decision 6). _(Changed: the circuit breaker is per org and provider entry, ships in v0.2 with the model path, and comes with no retry and no fallback; see the [amendment of 2026-12-13 (#1780)](#amendment-2026-12-13-a-circuit-breaker-per-org-and-provider-entry-no-retry-no-fallback-1780) below.)_

Removal needs parity, not the reservation: agentgateway also charges after the call, so a Koinon model
path that does the same removes it. The model path does not depend on ADR 0073 or ADR 0096, so it can
be built beside the MCP path in v0.2, with the suite as the shared specification.

Who owns each job:

| Job | Today | Step 1 (v0.1) | Step 2 (v0.2) | Step 3 (v0.3) |
| --- | --- | --- | --- | --- |
| Placeholder swap in the sandbox | OpenShell supervisor | unchanged | unchanged | unchanged |
| Agent key check, MCP path | agentgateway | agentgateway | **Koinon** | Koinon |
| Agent key check, model path | agentgateway | agentgateway | **Koinon** | Koinon |
| MCP targets, tool allowlist, prefixing | agentgateway (rendered by Koinon) | agentgateway | **Koinon** | Koinon |
| MCP credentials: static, sign-in (0096), passport (0073) | static only, agentgateway | static only, agentgateway | **Koinon**, all three | Koinon |
| Leak guard: decisions | Koinon | Koinon | Koinon | Koinon |
| Leak guard: which messages it sees | agentgateway's hook (successful replies) | hook, and Koinon fails closed on a reply it never saw | **every message**, in Koinon's MCP path | Koinon |
| Header allowlist, `kgw_` refusal | agentgateway (standalone), interim guard (Kubernetes) | unchanged, in the suite | **Koinon** (both paths) | Koinon |
| Agent header for Koinon's own tool servers | agentgateway | agentgateway | **Koinon** | Koinon |
| Model routing, provider keys, retries | agentgateway | agentgateway | **Koinon**, at parity | Koinon |
| Streaming usage parsing | agentgateway | agentgateway, mapped to the usage record | **Koinon** | Koinon |
| Config delivery | files or CRDs, kubelet tick, 90 s settle | unchanged | **Koinon** State stream with revision confirm | Koinon |
| Cost truth and price list | Koinon (0056 decision 5), agentgateway's catalog as cross-check and fallback | unchanged | Koinon, catalog as today | **Koinon only** |
| Budget stop in the path | agentgateway, charge after the response | unchanged | **Koinon, charge after the response** | **Koinon, call reservation before the call** |
| Model-call spans | agentgateway | agentgateway | **Koinon** | Koinon |
| Egress of the gateway pod | chart NetworkPolicy | unchanged | Koinon's gateway: plain NetworkPolicy | unchanged |
| agentgateway itself | the gateway | the gateway | fallback driver, one minor | **deleted** |

Nine more jobs, each with its gap and how it is filled (own-gateway design research, Links):

| Job | Gap, and how it is filled | Today | Step 1 | Step 2 | Step 3 |
| --- | --- | --- | --- | --- | --- |
| Runaway calls | No per-key request rate limit; a circuit breaker per provider plus the run caps bound a runaway loop (step 3, maintainer decision 2026-11-06). _(Changed: the circuit breaker is per org and provider entry, ships in v0.2 (step 2), and comes with no retry and no fallback; see the [amendment of 2026-12-13 (#1780)](#amendment-2026-12-13-a-circuit-breaker-per-org-and-provider-entry-no-retry-no-fallback-1780) below.)_ | none found | none | none | **Koinon**: circuit breaker |
| Config delivery | Files, kubelet tick, 90 s settle, probe key; a revisioned State stream the gateway acks (decision 2.1) | files or CRDs | unchanged | **Koinon** (both halves) | Koinon |
| Unknown MCP message kinds | A new method passes unguarded; refuse every method not on an allowlist | agentgateway forwards | unchanged | **Koinon refuses** | Koinon |
| Guard argument order (#256) | Arguments are joined in call order, so a secret split across reordered keys passes; scan a canonical form | Koinon | **Koinon fix** | Koinon | Koinon |
| MCP-call spans | Only implied today; a span per tool call (target, tool, verdict, duration), no arguments or results | agentgateway | agentgateway | **Koinon** | Koinon |
| Audit of tool calls and credential use | The new path must write it; one row per call and per credential use, no token values (ADR 0096) | approvals only | unchanged | **Koinon** | Koinon |
| Availability, timeouts, stream drain, outbound proxy | Koinon owns a hot path; 2+ replicas, a PodDisruptionBudget, drain of open streams, per-stage timeouts, `HTTPS_PROXY` honoured upstream | agentgateway | agentgateway | **Koinon** (both paths) | Koinon |
| The behaviour suite | `gatewaytest` checks rendering only; request-path cases (decision 4) | none | **Koinon** | both drivers | Koinon's gateway (and any third-party driver, decision 10) |
| Gateway pod egress scope | Plain NetworkPolicy cannot filter by name, so egress is broad; the step 2 design states the hosts and ports, no CNI features | chart | unchanged | **stated** | unchanged |

### 2. The seam

The seam is the set of Koinon interfaces every gateway driver sits behind. It is defined by
behaviour, not by config: the gateway behaviour suite (decision 4) is its specification.

1. **Desired state.** `gateway.State` stays the one description of what a gateway serves (keys, limits,
   providers, models, MCP targets, tool grants). In step 2 it splits into a model half and an MCP half,
   and the deferred `MCPGateway` interface of ADR 0040's 2026-10-26 amendment is created, so the two
   paths are built and tested apart and a third-party driver may serve the model half only
   (decision 10). Drivers converge to the state; how is the driver's
   business. agentgateway's drivers keep rendering files or CRDs. Koinon's gateway subscribes to a
   revisioned State stream from koinon-api over Koinon RPC and acks each revision it serves, so for it
   there are no files, no kubelet tick, no key settle and no probe key.
2. **Usage.** Every driver yields **usage records** (decision 3). Nothing outside a driver reads
   gateway log attributes.
3. **Koinon hooks.** The calls a gateway makes into Koinon are Koinon interfaces, with the transport a
   driver detail: the leak guard (`internal/mcpguard`; ExtMcp gRPC for agentgateway, a Go library call
   inside Koinon's gateway, step 2), the token service (ADR 0073, ADR 0096), and in step 3 the call
   reservation.
4. **The sandbox does not know which driver serves it.** The in-cluster host, ports and paths the
   sandbox calls stay fixed across drivers, so OpenShell provider records and policies do not change
   when the driver does. _(inferred)_
5. **No agentgateway names outside the drivers.** The knowledge that leaks today into the reconciler
   (the `koinon-agentgateway-` profile prefix, key-file reload rules), agentd, the ledger, preflight,
   the chart, `web/src/lib/providers.ts` and the `agentgateway.db` path moves behind the driver or to
   neutral names in step 1.

### 3. The usage record

The spend ledger reads a Koinon-defined **usage record**, one per gateway request, and never a
gateway's own fields. It extends today's `gateway.UsageRecord` with what `ledger.Entry` already
decodes from the access log:

- request ID (idempotency key), key ID, agent, run (once ADR 0073's per-run keys land), time;
- model, API format (ADR 0069), streamed or not, HTTP status, whether the upstream answered, the
  gateway's error reason (a cut stream);
- input, output, cache read, cache write and reasoning tokens, each with a "known" flag, in disjoint
  buckets (input excludes cache reads and writes, output excludes reasoning). The driver maps its
  gateway's totals to them (agentgateway's `koinon.*` fields are totals); the ledger prices the
  buckets as they stand and stores the provider's totals in `spend_entries` (#302);
- request `max_tokens` and request bytes (for estimates and reserves, ADR 0056), response ID;
- the gateway's own cost, optional, only while a driver has one.

The agentgateway driver maps its OTLP access log to usage records; that mapping (today
`internal/ledger/otlp.go` and the `LogField*` constants) moves into the driver package in step 1.
Koinon's gateway writes usage records directly. The ledger's pricing, estimates and idempotency do not
change.

### 4. Step 1 (v0.1): keep agentgateway, fence it by contract

Scope:

- **The gateway behaviour suite** (#272). Extend `internal/gateway/gatewaytest` from "what the driver renders"
  to "what the running gateway does", run against the pinned agentgateway image with the fake model
  server and fake MCP servers (no paid model, `testenv.Require` for Docker). Cases:
  - key refusals: missing, unknown, revoked and over-budget keys, each with its status and the marker
    agentd reads (#112);
  - header handling: the allowlist forwards only allowed headers, and a `kgw_` key in any other header
    is refused or stripped (#54);
  - usage per API format and provider dialect Koinon routes (OpenAI chat completions and Anthropic
    Messages; streaming and not; cache read and write; reasoning; a stream cut mid-way): the usage
    record the driver yields matches the fixture (#78, #47);
  - guard coverage per MCP message kind: `tools/call` request and result, a JSON-RPC error reply,
    notifications, server-initiated requests (sampling, elicitation), `tools/list`, `resources/read`,
    `prompts/get`; for each, whether the guard saw it (#254);
  - budget stop: a zero limit refuses; concurrent calls near the limit, with the overshoot measured and
    recorded, not asserted away;
  - no body capture: the rendered log and trace config reads no `response.body` or `bodyPrefix`;
  - the revision probe: a delivered config is reported as served.
  Known upstream gaps are written as expected failures that name their issue, so an upgrade that fixes
  one flips it and an upgrade that breaks a passing case fails.
- **A gateway bump is "suite green".** An agentgateway version enters Koinon only when the suite passes
  against it; a changed expected-failure list is reviewed like code.
- **Close #254 on Koinon's side, fail closed.** A call opens in the open-call ledger only when the
  server's declared result would set a leg (ADR 0091 trusts the declaration). When such a call's reply
  never reaches the guard (an error reply, or a cut stream), the call counts as untrusted and sets both
  session legs (untrusted input and private data). A call to a server declared with neither leg opens
  nothing, so an error reply from it sets nothing: this is weaker than "every unseen reply sets both
  legs". A reply of a method other than `tools/call` that the gateway hands the guard does set both legs. The upstream fix (agentgateway#4245) is drafted in the #254 pull
  request for a human to post in their own words (the AGENTS.md upstream rules apply to agentgateway too).
  Built (#254): the open-call ledger in `internal/mcpguard` covers a `tools/call` that ends in an error
  reply or is cut short, when the server's declared result would set a leg (both legs, a person decides); a reply of any other method the gateway might
  hand the guard (`CheckResponse`, `Guard.CheckUnseen`) takes both legs on the session. What the guard
  is never handed at all (tools/list descriptions, log notifications and server-initiated requests on a
  call's stream) is not visible to any Koinon-side rule on this gateway; it stays the expected failure
  `#254` in `AgentgatewayV170Gaps` until the step 2 gateway, which sees every message.
  *Prior art* (read 2026-11-09; the Docker MCP Gateway's interceptor docs and source were not
  retrievable here, only its README, which describes interceptors as per-call hooks; so the comparison
  below is from the go-sdk source and the MCP specification as vendored in the go-sdk docs):
  the go-sdk `LoggingTransport` wraps a `Connection` and sees every `Read` and `Write` of every message
  kind, errors and notifications included, because it sits below the method dispatch; Koinon borrows
  that placement for step 2 (the guard belongs on the connection, not on a per-method hook) and cannot
  use it now, because agentgateway's hook is per method and per successful result. The spec makes
  sampling, elicitation (form and URL mode) and roots server-to-client requests that a client may
  decline by not declaring the capability; Koinon relies on that for the interim pin, not on a filter.
  Scanners such as Invariant's mcp-scan inspect tool descriptions and results after the fact; Koinon
  differs in deciding before the agent reads and failing closed (both legs) when it cannot.
- **The interim fix has its issue: #269** (exit condition: "the step 2 gateway refuses these itself").
- **Interim pin for server-initiated requests** (maintainer decision 2026-11-06). A #254 spec runs a
  fake MCP server that sends sampling, elicitation (form and URL) and `roots/list` during a
  `tools/call`, and checks that sampling is refused, elicitation never reaches the model, and roots
  shows only the sandbox folder. This holds only because of OpenCode's defaults (it declares no
  sampling, and in ACP mode it cancels MCP elicitations), not because of Koinon, so it is an interim
  fix with its own issue (#269), exit condition: "the step 2 gateway refuses these itself"
  (decision 5). Exit met (#1239): koinon-gateway, the default MCP driver, refuses sampling and
  elicitation (form and URL mode) itself and answers `roots/list` with its one fixed folder. The #254
  spec (`test/harnesses/servermessages_test.go`) now runs against it, and `internal/mcpgateway` has a
  spec for each refusal. Behind the agentgateway fallback, the client still decides.
- **The usage record** (decision 3; #273) and the leakage cleanup (decision 2.5).
- **The guard scans arguments in a canonical form** (#256): keys sorted, each value scanned on its own.
- **Fix the `gateway.Limit` comment** (`internal/gateway/gateway.go:300-302`): a limit can be overshot
  by one in-flight response per concurrent call, not by one response.
  _(Changed: the bound holds for all copies of the model path together, because each copy enforces only its share
  of the limit; see the [amendment of 2026-12-11 (#1778)](#amendment-2026-12-11-the-budget-share-of-each-model-path-copy-1778) below.)_
- **Supply chain (#238).** One mirrored, digest-pinned agentgateway image for the chart, the Go tests
  and kind; no test pulls from `cr.agentgateway.dev`.
- **Kubernetes mode is frozen, then dropped, not ported** (#274; maintainer decision 2026-11-06,
  second review). It keeps passing the suite in v0.1 (except with the Substrate driver: section 16) and gets no new features; Koinon's gateway never gets a
  Kubernetes mode, and it is deleted with agentgateway in step 3. A platform that runs its own
  Kubernetes gateway puts it behind Koinon's (decision 10). Shared mode (ADR 0058) is not built: an
  existing gateway an org already runs is reached as a provider upstream, as ADR 0058 decision 2
  already allows.

Exit criteria:

1. The suite runs in the required Go tests against the mirrored image, every case passes or is an
   expected failure with an open issue.
2. The #254 fail-closed rule is merged with a test against the real image (an error reply carrying a
   canary sets both legs).
3. The ledger reads only usage records; `internal/ledger` imports no agentgateway attribute names.
4. No Go test or CI job pulls agentgateway from an upstream registry.

### 5. Step 2 (v0.2): Koinon's gateway, MCP path and model path at parity

Scope: one `koinon-gateway` Deployment serves both paths and is the default. The MCP path is written in
Go on the official MCP Go SDK (`github.com/modelcontextprotocol/go-sdk`), designed together with MCP
sign-in (#237, ADR 0096) and the agent passport (#40, ADR 0073). The model path does what agentgateway
does today, no more (model path at parity, below).

**The MCP path** (#278).

- The MCP path is an aggregating go-sdk server with one go-sdk client per upstream target. The guard
  **wraps each upstream client's `Connection`**, the pattern of the SDK's `LoggingTransport`, so every
  raw JSON-RPC message (result, error, notification, server-initiated request) passes the guard before
  the SDK dispatches it. Method middleware handles grants, the ask tier and request-side checks. The
  guard runs inside the gateway process (placement, below).
- The step 1 drift rule ("a non-`tools/call` reply sets both legs") is not carried over as is. Once
  Koinon's gateway sees every message, it taints only what it cannot read, and it scans the kinds it
  reads (`initialize` instructions, `resources/read`) by content and declared legs. An unknown kind
  still sets both legs. A `tools/list` is not session data: it is reviewed configuration, pinned to the
  hash an admin approved (decision 13, amendment 2026-11-23, #1132). Tool text is never
  fingerprinted. Approved text sets no leg. Unreviewed text sets only the untrusted-input leg, and only on a server that
  declares it. A list the guard cannot read keeps both legs.
- Only methods on an allowlist are forwarded; any other method is refused.
- **Placement** (maintainer decision 2026-11-06). The gateway is a separate `koinon-gateway`
  Deployment from the same image, with its own ServiceAccount, 2+ replicas, a PodDisruptionBudget and
  drain of open streams on shutdown.
  - Only the gateway can decrypt stored credentials (provider keys, MCP credentials, sign-in tokens).
    koinon-api may encrypt (seal) new ones, for example after an OAuth callback lands on the public
    API, but never decrypts them. How the gateway gets its decrypt key, and what that means for each
    KEK backend, is decision 12 (it replaces the earlier text "comes from OpenBao").
    _(Changed by 0096: for MCP sign-in tokens the gateway itself redeems the code and seals the tokens, so
    koinon-api never holds one; see the ADR 0096 amendment of 2026-12-09, A6.)_
  - The leak guard and the passport check run inside the gateway as a library from the same image, so
    there is no network hop per call. koinon-api keeps writing policy to Postgres.
  - Today's facts this changes: koinon-api mounts the KEK (`charts/koinon/templates/deployments.yaml:123`)
    and can `get`, `list` and `watch` every Secret in the namespace (`charts/koinon/templates/rbac.yaml:4-11`).
    A Kubernetes Secret in the same namespace therefore cannot hold the gateway-only key.
  - Open question 1 is answered in decision 12: a key wrapped by a separate KMS key, not a
    Kubernetes Secret and not a second store.
- **Server-initiated requests** (maintainer decision 2026-11-06). Koinon's gateway owns the client
  side of every upstream session. At initialize it advertises neither `sampling` nor `elicitation` to
  upstream servers, and it answers `roots/list` itself with one fixed folder. A sampling or elicitation
  request that arrives anyway is refused with a JSON-RPC error, logged as a run event, and taints the
  run (a server that ignores the capabilities it was given is not trusted). An `input_required` reply
  (MCP 2026-07-28 multi round-trip requests) is refused the same way. If a connector ever needs human
  input, the question goes to the Koinon inbox for a person to answer, never to the model. Until step
  2 ships, the interim #254 spec of step 1 pins today's behaviour.
- **MCP replicas: stateless** (maintainer decision 2026-11-06). Koinon's MCP path runs the go-sdk
  v1.8.0 in Stateless mode (`StreamableHTTPOptions.Stateless`, `mcp/streamable.go:129-146`). There is
  no session affinity, and a replica restart drops nothing. It gives up server-initiated requests
  (refused anyway) and the standing notification stream, so a changed tool list is seen on the next
  call.
- Each tool call writes one span and one audit row (target, tool, guard verdict, credential used), with
  no arguments, results or token values.
- **Retention of `mcp_call_log`** (#278). The table follows the rule of the audit tables (ADR 0100):
  Koinon deletes no row in v1, and audit retention is its own policy (#29). A row has a fixed small
  size: bounded text columns and no argument, result or token value. One policy for all audit tables is
  better than a rule for this table alone. The gateway role has INSERT on the table and nothing else,
  so it cannot delete rows.
- **Custody in the chart** (#278, step 2). `koinon-gateway` has its own database login
  (`koinon_mcpgateway`, in the group role `koinon_gateway` only, never in `koinon_app`) and mounts its
  own credentials Secret (`gateway.mcpKeysSecret`), not the provider keys. The reconciler writes the
  `mcp-*` and `mcpca-*` files to that Secret. koinon-api checks an agent's live MCP tools through
  `gateway-mcp-check-url`, which stays on the agentgateway URL until agents move to this path.
- Per-target credentials are attached by Koinon's MCP path: the static credential (ADR 0057 item 5),
  the MCP sign-in token (ADR 0096) and the passport (ADR 0073). Each exists only between the gateway and
  the MCP server. This replaces ADR 0073's delivery through ext_authz and `backendAuth`, its delivery
  spike, and ADR 0096's gateway spike; the token service in koinon-api stays.
  _(Changed 2026-12-10: the token service in koinon-api checks a mint and builds the claims, and the gateway checks
  and signs them with a passport key that only it makes and opens; see the [amendment of 2026-12-10](#amendment-2026-12-10-the-passport-signing-keys-1746) below
  and the [ADR 0073 amendment of 2026-12-10](0073-agent-passport.md#amendment-2026-12-10-the-issuer-the-signing-keys-and-the-token-service-1746), P1 and P2.)_
- **The agent header for Koinon's own tool servers** (#281). The GitHub tools MCP server trusts agentgateway's
  agent header today (`charts/koinon/templates/deployments.yaml:265`; removal research A14). Koinon's
  MCP path sets an equivalent, Koinon-named header after the key check, and NetworkPolicy keeps the tool
  servers reachable only from the gateway. Without it the tools break when the default driver changes.
- **An org's MCP server gets no agent header** (maintainer decision 2026-11-24, #1235). Koinon's MCP path
  sets the agent header only on Koinon's own services: a platform target (Koinon's own tool servers, `Org ""`)
  and an ask target (Koinon's approval proxy for the ask-tier tools of an org's server, `internal/mcpask`;
  #1315). The gateway plan alone marks an ask target (`MCPTarget.Ask`); it keeps the org, for org scoping and
  tool pins, and carries no credential (`gateway.MCPTarget.TrustsAgentHeader`,
  `internal/mcpgateway/credential.go`). It never sends it to a server an org registered, and there is no
  opt-in for it. An org's server trusts nothing of Koinon's, and the agent ID is internal data. A plain
  header can be forged: server owners would build access checks on it, and a signed credential later
  would then need two identity paths or break those servers. An org's server learns the caller only from
  a signed credential made for that one server: the passport (ADR 0073 decision 13) or the server's own
  sign-in token (ADR 0096, #237), when those are built. When the gateway speaks an MCP revision with
  client information on each request, it sends its own client information, never the agent's, and trace
  baggage that goes to an org's server carries no agent ID.
  - **The fallback gateway still sends the agent header to an org's server** (maintainer decision
    2026-11-24, #1235). agentgateway sends the agent header to every MCP target that it calls, until step 3
    deletes that path. The render does not change. The driver selects which calls go through
    agentgateway. With driver `agentgateway` (the default until #1239, and the fallback after it), all MCP
    calls go through it. With driver `koinon`, every call through koinon-gateway gets no agent header on an
    org's server. Since #1239, an agent's own MCP calls, koinon-api's live check of an agent's tools and
    the reconciler's probe go through koinon-gateway with driver `koinon`, so an org's server sees no agent
    header with the default driver. Before #1239, those calls went through agentgateway with both drivers,
    and driver `koinon` removed the header only from the calls that a human approved.
  - The reason that the render does not change: in Kubernetes mode, a `transformation` on the one MCP
    route sets the header before agentgateway selects the target, so it cannot leave out one target. A
    `transformation` on the Backend runs after agentgateway injects the target's credential; the one that
    Koinon tried stripped the credential ([research](https://github.com/stateracloud/koinon/blob/ea7527a51270683841fbd91815920bf73568c7e1/docs/research/agentgateway-k8s-crds.md)). A Backend for
    each org would change the Kubernetes-mode shape that section 4 of this ADR freezes. In standalone mode,
    a policy on each target (`requestHeaderModifier` or `transformations` of `LocalMcpTarget`;
    [research](https://github.com/stateracloud/koinon/blob/ea7527a51270683841fbd91815920bf73568c7e1/docs/research/mcp-discovery-agentgateway.md)) can probably remove the header from an org's
    target. Koinon does not do this: step 3 deletes the path, and no test proves that such a policy keeps
    the target's credential on agentgateway v1.7.0. The operator text of `gateway.mcp.driver` in
    `charts/koinon/values.yaml` tells an operator about this disclosure.
  - The e2e assertions (`test/e2e/mcp_test.go`, `test/e2e/quickstart_test.go`) follow the path that each
    call uses: an agent's call, a call a human approved, and a call from a client outside the cluster. An
    org's fake server sees the agent (or Koinon's executor) on the agentgateway path, and no agent header
    on Koinon's MCP path. The e2e install runs the Koinon case when koinon-gateway becomes its default
    (#1239).
- The ask tier can park a call in the path, so the second `<org>-<server>-ask` target of ADR 0057 item
  7 may fold into the main target (decided in the step 2 design). _(inferred)_
- The same code runs in every cluster as a plain Deployment and Service, so the standalone/Kubernetes
  split ends.

**The model path at parity** (#279; maintainer decision 2026-11-06, second review). Each model family speaks
its native format (ADR 0069), so the gateway forwards bodies and does no format translation.

- **A thin pass-through proxy Koinon writes**: `httputil.ReverseProxy` with `Rewrite`, building each
  outbound request from the header allowlist, and an SSE usage tap per routed format that reads events
  as they pass, keeps no body and writes usage records. It retries or fails over only before the first
  response byte, for what Koinon configures in agentgateway today; do-not-retry markers are Koinon's
  (#112). _(Changed: Koinon's model path never retries and never fails over; it has a circuit breaker per org
  and provider entry; see the [amendment of 2026-12-13 (#1780)](#amendment-2026-12-13-a-circuit-breaker-per-org-and-provider-entry-no-retry-no-fallback-1780) below.)_
- **Budget stop: charge after the call**, against the ledger, as agentgateway does today. The call
  reservation comes in step 3.
  _(Changed: each copy of the model path enforces its share of each limit, the limit divided by the number of
  copies, so all copies together stay within the limit. The cost is an early, retryable refusal when an agent's
  calls go more to one copy; see the [amendment of 2026-12-11 (#1778)](#amendment-2026-12-11-the-budget-share-of-each-model-path-copy-1778) below.)_
- **Prices and catalog as today** (ADR 0056 decision 5) until step 3.
- Model-call spans go from the gateway to the trace router (ADR 0074).

**Config delivery.** Both halves come from the revisioned State stream (decision 2.1); the gateway
confirms each revision it serves. The kubelet tick, the 90 s key settle and agentd's reload waits do
not apply to Koinon's gateway.

Record (2026-11-12, #279 slice 2; the choices below are decided): the stream is backed by two
install-wide tables (migration 00082), `gateway_state_revisions` (one revision sequence for the whole
State, a full secret-free snapshot per revision with a digest) and `gateway_state_acks` (gateway copy,
revision, half). The reconciler applies the state, then stores a revision only when the snapshot
differs from the latest one, so the stored revision records what was applied. Each new revision sends
`pg_notify` on `koinon_gateway_state`. Retention keeps the newest 100 revisions and drops any older
than 30 days, never the newest; snapshots hold org names and URLs, so the age bound also limits how
long a deleted org's data stays. An ack of a revision covers every earlier one for that half. The
`copy_id` of an ack is unique per process incarnation (for example pod UID plus a boot nonce) and a
copy never reuses it after a restart. S3 note: LISTEN does not work behind transaction-mode
PgBouncer, so the stream client also polls the table as a fallback.

Record (2026-11-25, #1239; the choices below are decided): with koinon-gateway as the default MCP driver,
the stored revision is the State that koinon-gateway serves, not a record of the agentgateway Apply. The
reconciler stores it on its own path, before the Apply and whatever the Apply does, so an agentgateway
outage or a refused config does not freeze key revokes and grants on koinon-gateway. A failed store is
retried in the pass and is then a pass error. The sandbox work of an agent with a key waits until every
live koinon-gateway copy acked the first revision that held that key (the bounded wait of #1260); after
the wait the agent is held with a message, and the next pass looks again. An agent that is not active (a draft
keeps its key), an agent with no key (archived) and an agent whose key the copies already acked never
wait, so stops and teardowns go on and a change for other agents holds nobody. When the list of live
copies cannot be read, the gate fails closed. With no live copy (the agentgateway driver) nothing waits. After
a restart the reconciler does not know which revision first held an old key, so only the keys it issued
since the start wait; the keys of the first stored revision count as served.

Amendment (2026-12-02): the rule "with no live copy nothing waits" no longer holds. With no live koinon-gateway
copy the key gate fails closed: nothing is served, and work that needs a key waits until a copy is live and acks.
See [ADR 0132](0132-remove-previous-gateway-driver.md) and #1610.

Record (2026-11-12, #279 slice 3; the choices below are decided): the stream is served and consumed,
with no cut-over. `internal/gateway/stateserver` serves `GatewayStateService` on the internal listener
that already carries the gateway's bearer token (`internal/otlpauth`, the token the OTLP receiver
checks): no new port, Secret or flag, and agentd's trace token never admits it. The server refuses to
start without an authentication wrapper. One loop reads the newest revision every 5 s and on each
`pg_notify`, so a missed notification (transaction-mode PgBouncer) costs latency and nothing else; every
stream reads that one cached snapshot, and a new stream reads the table once at connect. A stream sends a
revision whenever its number differs from the last one sent, so a restored database that holds a lower
number is followed. `internal/gateway/stateclient` is the copy's side: it applies the model half
(`ModelPathGateway.ApplyModel`) and the MCP half (`MCPGateway.ApplyMCP`) of each revision, acks each half
after that half applied, never acks a half that failed, and reconnects with jittered backoff. A lost ack
(three tries) ends the stream, so the reconnect replays the newest revision and acks it again without
applying it twice. Acks are recorded and gate nothing; the reconciler still pushes state with Apply. Slice
4 moves the gate and must first settle the stale-leader term fence (issue 635, still open for it; the heartbeat bound and prune fence are done). Prior art: Envoy's xDS (versioned
full snapshots, ACK per resource type); here one revision number covers both halves, there is no NACK
(a failed half is simply not acked) and the copy id stands in for the nonce.

Record (2026-11-19, #1086 slice 1; the choices below are decided): the forge and registry routes and the
actor identity token are two small packages with no cut-over yet. `internal/gateway/actortoken` mints and
checks the token: a JWS signed with Ed25519, audience `koinon-gateway`, lifetime 300 to 3600 seconds
(ADR 0120 section 1.2), claims `iss`, `sub`, `aud`, `iat`, `nbf`, `exp`, `jti`, `org`, `agent` and `run`. The
minter holds the private key outside the guest and outside the gateway; the gateway holds public keys only
and accepts no other algorithm. `internal/gateway/route` is the route model: a route names class (forge or
registry), org, one exact host and port, methods, path prefixes, query keys and a credential name, never a
value. The gate refuses by default, has no audit-only mode, refuses the whole set when one route fails to
load, refuses non-canonical paths instead of rewriting them, and refuses one credential on two route
classes, and one credential on two orgs. It serves `https` only, and a platform route (no org) carries no credential. Among matching routes an org route wins, then the longest path prefix. The guest sends the token in the `Koinon-Actor-Token` header, and the gateway removes it before
it forwards. Slice 2 puts the route set into the State stream and serves the routes in the gateway
binary; slice 3 reads the credential from the secret store and drops the OpenShell transition profile.

Record (2026-11-24, #1086 part A; the choices below are decided): the transport of the forge and registry
routes is a path-addressed reverse proxy, `<gateway>/egress/<host>[:port]/<path>`, in the package
`internal/gateway/egress`. There is no CONNECT, no TLS interception and no gateway CA in the guest. _(Changed by [0139](0139-package-access-at-normal-addresses-substrate-ends-tls-koinon.md): Agent Substrate ends TLS; Koinon holds no CA key.)_ The guest
reaches the gateway by name (ADR 0119 P-B), and git `insteadOf` and the npm, pip and Go registry settings
point at that prefix. The upstream leg is `https` only. The upstream is the matched route's host and port,
not the guest's text. It dials through `catalog.URLPolicy.GatewayDialContext`: the dialer resolves each host
once as an absolute name, so the gateway pod's search domains never expand it. It refuses a single label,
localhost and a name in Koinon's namespace by name, and loopback, link-local, metadata and private
addresses by address unless the platform allows them. The namespace rule holds for every cluster DNS
domain. An allowed CIDR (`--egress-allowed-hosts`) admits every route host that resolves into it, an org's
route host included: part B must state this where org admins write routes. The handler runs on a listener of its own (`--egress-addr`, off by default) and never under a
ServeMux, so the gate sees the path the guest sent. The gateway removes the actor token, `Authorization`,
`Cookie` and the proxy and forwarding headers before it forwards, and rewrites an `https` redirect to the
egress prefix; it drops any other redirect target. Logs and the metric
`koinon_gateway_egress_requests_total{class,reason}` carry no token, path, query or ID, and each request
counts one result. The guest sees `no_route` when another org owns the route (`org_mismatch` stays in the
log and the metric), so a guest cannot learn the hosts of other orgs. The gateway removes a refusal
header that the upstream sends. A route that names
a credential is refused (`credential_unavailable`) until part C attaches it. Platform routes (no org, no
credential) load from a JSON file; one bad route refuses the file. The parts: part A serves the routes in
the binary; part B puts the org and agent routes into the State stream, from the forge grants and the
registry levels of ADR 0113; part C attaches the credential from the secret store through the scrubbed
source type, mints the actor token outside the guest for both drivers and drops the OpenShell transition
profile. Prior art: Fly.io's Tokenizer (a proxy that adds the credential, the client holds none), git
`url.<base>.insteadOf`, and npm and pip registry mirrors that take a path prefix.

_(Changed: an upstream failure has a fixed reason, and only an exact route sends it to the guest; see the
amendment of 2026-12-09 below.)_

Record (2026-11-24, #1086 part B; the choices below are decided): the org routes come from the sources
that exist today, the code-host grant of each active agent and its npm plugin-install rule. The registry
levels of ADR 0113 come later, in an issue of their own. The reconciler translates the same enforced
endpoints that it renders into the OpenShell policy, and the OpenShell rules stay in force as a second
layer. The State update gets an add-only egress half (`EgressState`, field 5), which the gateway applies on
each revision with no ack of its own: nothing waits for it. The gateway merges the org routes with the
platform routes file (`egress.Merge`). An org route names its org and has a `/` in its name, and a platform
route has no `/`, so the two sets never share a name. One bad org route refuses all org routes, and the
gateway then serves the platform routes alone. The agent deny routes go with them, so a platform file
must not rely on them: today no platform file names a forge host. The reconciler compiles each agent's routes first, so one
agent's fault takes away only that agent's routes. To translate the connector rules without loss, the route
model gets: an agent scope (empty means every agent of the org; an agent route wins over an org route, and
an org route over a platform route), segment patterns (`*` is one non-empty segment, `**` is zero or more,
other segments match the decoded segment exactly and with case), exact query values, an explicit
any-query flag, and deny routes. A deny route is checked before every allow, without case, and has no
credential. It takes path patterns only, never a prefix, and ignores a trailing slash. A rule that the model cannot express exactly (a query glob, an access preset, an endpoint path,
a protocol other than REST) gives the agent no route. The gateway agent name is the agent ID, as in
`gateway.AgentRef`: the actor token that part C mints must carry the same value in its `agent` claim. A
forge route names the credential `org/<org>/agent/<agent>/codehost`, a name and never a value, so it
returns 503 `credential_unavailable` until part C attaches it. The host of a forge route comes from the
connection's base URL, which an org admin sets: an allowed CIDR (`--egress-allowed-hosts`) admits that host
too when it resolves into the CIDR. Known limit: the route model refuses an encoded slash in every path,
also the npm CLI's spelling of a scoped package (`/@scope%2fname`); that needs a change of its own before
npm traffic goes through the gateway.
_(Changed: the route model accepts the escaped slash of a scoped npm package on `registry.npmjs.org` only;
see the amendment of 2026-12-17 below.)_

Record (2026-12-03): the file delivery of this record is replaced. The State names the envelope by org ID, credential ID and hash, and the gateway fetches it from koinon-api (ADR 0132, slice 1d of #1610); the seal, the binding and the scope rules below still hold, but no `forgev2-` file exists and no key settle time applies.

_(Changed: no key settle time applies to a forge credential. When an agent's code-host binding changes during a run, each gateway copy serves the old credential until it holds the new one; see the amendment of 2026-12-09 below.)_

Record (2026-11-24, #1086 part C1): the gateway attaches the forge credential. The reconciler mints the
agent's code-host token (read-only, as for the OpenShell provider record) and seals it at once to the
gateway's recipient key (envelope v2, decision 12). The binding is the org ID, the table `agents`, the agent
ID and the column `forge_token`; no column stores the token. The file is `forgev2-<org ID>-<agent ID>-<8 hex
of the scope>-<8 hex of the envelope>` (`internal/forgecredfile`) in the MCP key Secret, which only
koinon-gateway mounts, never in the provider keys. The scope is the connection, the repositories, the
permissions and the forge hosts of the routes that send the token. The reconciler keeps the envelope in
memory while the scope, the token revision and the key ID stay the same, so an unchanged token keeps its
file. A new file waits for the key settle time; in that time the credential keeps its last applied file,
else (after a restart) a file that the Secret still holds, in both cases only a file of the same agent and
scope, else it is left out. So a token is never sent to a host or a connection it was not minted for. The State gets an add-only list `EgressState.credentials`: name,
org, agent, file, scheme and user, never a value. The gateway refuses the whole org half when a credential is
named twice or when a route names a credential of another org or agent. It opens the file on each request
of a credentialed route and checks that the agent ID in the file name is the route's agent. It sends the
value only to the matched route's upstream, as `Authorization: Basic` with the user `x-access-token` (GitHub
and Gitea take a token this way). It asks for an identity body (`Accept-Encoding` removed) and refuses a
response with another encoding (502). It masks the value and its Basic pair in the response headers,
trailers, body (also across reads) and upstream error text, and it adds both to the log scrubber. Every
failure fails closed with 503 `credential_unavailable`, with a fixed reason in the log and the
`koinon_gateway_credential_open_failures_total` metric. The reconciler seals only when koinon-gateway
serves the MCP path (`gateway.mcp.driver=koinon`): a gateway that does not read the list refuses the route
with 503, so no format gate is needed. Part C2 (the actor token outside the guest for both drivers, the git
prefix in the guest, the egress listener in the chart and a kind e2e) and part C3 (drop the OpenShell
transition profile) follow. Prior art: Fly.io's Tokenizer, the MCP credential path of decision 12
(`mcpgateway.StaticCredentials`, the credential scrubber).

Record (2026-11-25, #1086 part C2): the actor token and the egress listener. `gateway.mcp.koinon.egress`
turns on koinon-gateway's egress listener (its own port, default 8081, never the MCP port; it needs
`gateway.mcp.driver=koinon`). The ensure-secrets Job makes one Ed25519 key; koinon-agentd mounts only its
seed and koinon-gateway only its public key, as `<key ID>.pub`. koinon-agentd mints the actor token outside
the guest for both drivers: a compact JWS with the org slug, the agent ID and the run ID, 15 minutes
long, written again every 5 minutes. It writes the token and the git prefix
(`url.<gateway>/egress/<host>/.insteadOf`, with the token in `http.extraHeader` as `Koinon-Actor-Token`)
into the sandbox through the driver's exec, to `/tmp/.koinon-egress`: outside the home, so no checkpoint
holds it, and it removes the file when the run ends. The token is never logged. No forge credential is in
the guest. The reconciler adds an enforced L7 sandbox rule (`koinon_egress`) for the listener: it mirrors
each allow and deny rule of the forge read grant under `/egress/<host[:port]>`, so the guest reaches the
same paths through the gateway as it did directly. `--egress-ca-file` (`gateway.mcp.koinon.egress.caBundle`) adds private
roots for the upstreams of the listener only. The network policies let sandboxes reach the egress port
only. A run of an agent whose grant gives no read access gets 503 `credential_unavailable` from the
gateway: it fails closed. The kind e2e clones from a fake Gitea over HTTPS through the listener.
Prior art: SPIFFE JWT-SVIDs (a short-lived identity, not a credential), git's
`insteadOf` and `http.extraHeader`.

_(Changed: `--egress-ca-file` holds the platform-wide roots. A forge route also carries the CA bundle of its
connection, and the gateway verifies the route with both; see the
[amendment of 2026-12-09 (#1786)](#amendment-2026-12-09-the-ca-bundle-of-a-connection-on-the-egress-routes-1786) below.)_

_(Changed: koinon-gateway also tests the upstream leg of a code host for the connection test of koinon-api, on
its main listener, with the platform probe key; see the
[amendment of 2026-12-09 (#1787)](#amendment-2026-12-09-the-connection-test-on-the-egress-upstream-leg-1787) below.)_

**The fallback.** agentgateway stays selectable for v0.2 only, for an install that hits a Koinon
gateway bug. It is the v0.1 setup (agentgateway on both paths), so MCP sign-in and the passport need
Koinon's gateway. _(inferred: the maintainer named the fallback, not its scope)_
- **Design notes for the step 2 design** (per-replica limits, with Envoy's timeout, stream-limit and
  drain defaults as the checklist):
  - a cap on open streams per replica that answers 503 with `Retry-After` before anything is reserved;
    _(Changed: each copy caps the model calls in flight and the bytes that they hold; see the
    [amendment of 2026-12-14 (#1836)](#amendment-2026-12-14-a-cap-on-the-model-calls-and-bytes-in-flight-1836) below.)_
  - scaling on an open-streams gauge (fixed labels), not on CPU, since idle streams use no CPU;
  - the upstream connection pool sized up from Go's default of 2 idle connections per host;
  - per-stage timeouts;
  - a shutdown grace period as long as the longest allowed stream, and a PodDisruptionBudget.
    _(Changed: the longest allowed stream is 600 s, and the drain of the model path is at least that long; see the
    [amendment of 2026-12-14 (#1835)](#amendment-2026-12-14-the-maximum-stream-length-of-the-model-path-1835) below.)_

Exit criteria:

1. The MCP half of the suite passes against Koinon's gateway with **no** expected failures: the guard
   sees every server message kind, key refusals carry their markers, headers are handled.
2. A different credential per target on a fan-out `tools/list` and `tools/call`, with the static
   server receiving none (the question ADR 0073 and ADR 0096 wanted a spike for).
3. ADR 0096's stage A e2e (fake AS and fake OAuth MCP server on kind) is green.
4. The escape suite finds no sign-in token, passport or MCP credential in the sandbox (ADR 0025).
5. Streamable HTTP and the MCP spec version Koinon pins work with the go-sdk.
6. The model half of the suite passes against Koinon's gateway, including usage for every routed
   format and dialect against recorded fixtures; the budget cases pass as charge-after.
7. The GitHub tools server works behind Koinon's MCP path with the Koinon-named agent header, and a
   server an org registered gets no agent header on that path (#1235).
8. Every catalog model with a `cache_read` price runs with caching on through Koinon's gateway (ADR
   0068's test).
9. The quickstart e2e is green with Koinon's gateway as the default driver.
10. The build stays within twice its estimate (section Risks); past that, it goes back to the
    maintainer before it continues.

Then Koinon's gateway is the default, and agentgateway is the fallback for v0.2 only.

### 6. Step 3 (v0.3): the improvements, then agentgateway is deleted

Scope: on Koinon's gateway, the call reservation, the budget totals table, the circuit breaker and
Koinon-only prices. Then agentgateway, its drivers and Kubernetes mode are deleted (decision 7).
_(Changed: the circuit breaker is per org and provider entry, ships in v0.2 (step 2), not in step 3, and comes with no retry and no fallback; see the [amendment of 2026-12-13 (#1780)](#amendment-2026-12-13-a-circuit-breaker-per-org-and-provider-entry-no-retry-no-fallback-1780) below.)_

- **Call reservation.** Before forwarding a model call, the gateway reserves its worst-case cost
  (input estimated from the request, output at the request's `max_tokens`, with a gateway default
  ceiling when the request sets none) against every budget level the ledger keeps (ADR 0041 decision 5,
  ADR 0081). The ledger is the only writer: `Reserve`, `Settle` and `Release` (on timeout) are ledger
  calls, and `Reserve` is one conditional update per budget level in one Postgres transaction. The
  gateway holds no counters, in memory or in Redis. A call whose reservation does not fit is refused
  with the budget marker. When the call ends, the reservation settles to the usage record's cost and
  the rest is released. While the ledger is reachable, concurrent calls can no longer overshoot
  together, which agentgateway's read-then-charge check allows; ADR 0041's "at most one response per
  agent" bound and the pushed per-key limits fall away. The input estimator and the default ceiling
  are set in the step 3 design.
- **Budgets at scale: Postgres only, batched** (decided by the maintainer, 2026-11-06).
  - The ledger keeps at most one reservation write in flight per org. Reservations that arrive
    meanwhile are folded into the next batch: one conditional `UPDATE` that adds their sum when it
    fits, split and retried per call when it does not. Settles and releases only free budget, so they
    may be delayed and batched freely.
  - Step 3 adds a **budget totals table** (spent and reserved per scope and window). Today every check
    sums a month of spend entries (`internal/db/queries/spend.sql:121, 263-274`). The migration is
    expand-only (ADR 0085), and the summing path keeps working beside it until step 3 retires it.
  - Step 3 adds an **expiring reservations table** and a cleanup job that releases money held by a
    gateway that died. A settle that arrives after expiry still records its spend.
  - No Redis or Valkey (Alternatives). No leases now: they are a later option, only if load tests show
    the org row above about 30% of its measured limit with batching. They would live inside the ledger
    client, so the gateway's `Reserve` interface does not change, and they follow the expiry rules of
    Envoy's RLQS and Google's Doorman.
- **Runaway calls: no per-key request rate limit** (maintainer decision 2026-11-06). A circuit breaker
  per provider pauses calls to that provider, for every agent, when its errors pile up. That breaker
  and the existing run caps (requests, USD, wall clock; decided 2026-10-31, ADR 0081) bound a runaway
  loop. Errors are logged and counted with fixed metric labels (ADR 0023). _(Changed: the breaker is per org and provider entry, so one org's errors do not pause another org; it ships in v0.2 and comes with no retry and no fallback; see the [amendment of 2026-12-13 (#1780)](#amendment-2026-12-13-a-circuit-breaker-per-org-and-provider-entry-no-retry-no-fallback-1780) below.)_
- **Ledger unreachable at reserve time: allow the call, charge it afterwards** (decided by the
  maintainer, 2026-11-06). The gateway forwards the call without a reservation and charges it from its
  usage record once the ledger is back, for every call it allowed, idempotent on the request ID. The
  consequence, stated plainly: **during a ledger outage, budgets can be overspent by whatever runs in
  that window.** The run caps (requests, USD, wall clock; ADR 0081) still apply. The gateway counts
  calls allowed without a reservation and alerts on them, with fixed metric labels (ADR 0023).
- **Entry work for step 3: three measurements**, recorded in this ADR before step 3 commits to numbers.
  They run at the start of v0.2 (maintainer decision 2026-11-06; #280), since memory per open stream
  matters as soon as the model path exists.
  Docker-gated tests, no cluster:
  1. single-row writes per second on Postgres 18, plain per-call versus batched;
  2. gateway memory per open stream at 1k, 5k and 10k streams per replica, against the fake model
     server;
  3. the MCP `Connection` wrapper on Streamable HTTP.
- Cut streams keep following ADR 0056 decision 6 (the usage tap itself is step 2).
- Cost comes only from Koinon's prices; agentgateway's catalog, the `gateway_cost_usd` cross-check and
  the "served when the gateway can price it" fallback of ADR 0056 decision 5 end.
- **Unpriced models: refuse by default** (maintainer decision 2026-11-06). A call for a model with no
  Koinon price is refused with an error that names the model and says how to price it (ADR 0098), not
  the bare 404 of ADR 0056 decision 2. A platform admin may set an optional fallback price (ADR 0041
  decision 7). It is never zero and must include `max_output`, so a call reservation is possible; a
  zero or missing rate is rejected when saved. Every call charged at the fallback is flagged on its
  ledger row and shown on the spend page. Charging $0, as LiteLLM and Portkey do, is rejected: a $0
  call does not count against any budget. _(The ledger part is built: a usage record with no price is
  charged the fallback, which koinon-api's `--unpriced-fallback-price` sets and which defaults to the
  highest rates of the default list, and flagged `unpriced_fallback`; see
  [0056](0056-model-providers-pricing-and-budgets-per-org.md#amendment-2026-12-10-a-request-without-a-koinon-price-is-charged-and-flagged-1755),
  amendment of 2026-12-10. The gateway still refuses unpriced models.)_
- To fill the default price list, a reviewed import tool may propose entries from LiteLLM's MIT price
  JSON for a person to approve; nothing is downloaded at runtime (ADR 0098,
  [0098-price-catalogue-updates-from-public-sources.md](0098-price-catalogue-updates-from-public-sources.md)).

Exit criteria:

1. The whole suite passes against Koinon's gateway with no expected failures.
2. A concurrency test holds the budget: with the ledger reachable, N parallel calls near a limit
   never record spend above it. A ledger-outage test shows every allowed call charged once afterwards.
3. A call for an unpriced model is refused with the pricing error.
4. The quickstart e2e stays green.

**Then agentgateway is deleted** (maintainer decision 2026-11-06, second review): its drivers, the
vendored proto, the chart pieces, the spikes and Kubernetes mode (decision 7). No separate removal ADR
is needed.

### 7. What retires

Unused from step 2 on by default (Koinon's gateway), kept only for the v0.2 fallback, deleted in step 3:

| What | Where today | Retires |
| --- | --- | --- |
| The fixed 90 s key settle | `internal/cmd/koinonreconciler/commands.go:132` (`--provider-key-settle`) | step 3; not used by Koinon's gateway from step 2; #250 is closed, not planned (decision 8) |
| ExtMcp hook definitions | `third_party/agentgateway` (vendored proto), `buf.gen.agentgateway.yaml`, `Makefile` target, `internal/mcpguard/grpc.go`, `internal/gateway/guard.go` | step 3 |
| MCP config rendering | MCP targets, `ToolRules` CEL, prefixing, MCP credential files and their settle (`gatewayplan/plan.go`) | step 3 |
| Kubernetes mode | `internal/gateway/kubernetes`, the upstream controller and its CRDs, the #54 interim guard, `.github/workflows/g2-kind.yml` | step 3, not ported |
| Model config rendering | `internal/gateway/standalone` (render, reload, reload log, revision probe) | step 3 |
| The access-log contract | `LogField*` constants and the OTLP decode, as a ledger input | step 1 (moves into the driver); step 3 |
| agentgateway's agent header, trusted by the GitHub tools server | `charts/koinon/templates/deployments.yaml:265` | step 2 (Koinon's MCP path sets a Koinon-named header); step 3 |
| The agentgateway image, chart values, RBAC for its CRDs, metrics port, spikes | chart, `hack/spike/agentgateway*`, `hack/chart-check.d` | step 3 |

Note (maintainer decision 2026-11-08, #374): the agentgateway config helpers duplicated in `internal/gateway/standalone/render.go` and `internal/gateway/kubernetes/render.go`, and the Kubernetes driver importing the standalone package's types, are accepted until step 3 deletes that code. Do not propose refactoring them in a review.

### 8. Effect on open issues

- **#254** (guard misses MCP errors and server messages): step 1, closed on Koinon's side by the
  fail-closed rule; fully closed in step 2, where the guard sees every message.
- **#249** (wake on credential arrival): lands in v0.1.
- **#250** (config pickup ADR): closed as not planned (the maintainer, 2026-11-06). Neither the single
  projected volume nor the pod-annotation touch with its `patch pods` grant is built. The gateway's
  config and key pickup keeps waiting on the kubelet tick, and the 90 s key settle stays, until step 2
  makes Koinon's State stream the default; both are deleted with agentgateway in step 3. The pickup
  research (Links) stays as the evidence for that choice.
- **#54** (Kubernetes-mode header allowlist): stays on the interim 403 guard in v0.1; Koinon's gateway
  has no Kubernetes mode (step 2), and the guard is deleted with Kubernetes mode in step 3. Moves to
  v0.2.
- **#112** (do-not-retry markers): the suite records today's markers in step 1; both paths' markers are
  Koinon's in step 2. Moves to v0.2.
- **#78, now #1464** (thinking-token split): an expected failure in the suite from step 1; fixed by an upstream
  release that passes the case, or in step 2 by Koinon's parser. Moves to v0.2 unless upstream fixes it
  first. Built (#1464): Koinon's model path records the split in the ledger; the agentgateway driver keeps
  the gap.
- **#238** (upstream registry outage): step 1, as above; unchanged by the later steps while the
  agentgateway driver lives.
- **#40** (passport delivery spike on agentgateway): re-scoped in step 2 to passport delivery in
  Koinon's MCP path; the agentgateway spike is not needed.
- **#237** (MCP sign-in): built in step 2, as ADR 0096 plans; its delivery is Koinon's MCP path.

### 9. Rules that hold in every step

- **No secrets in sandboxes.** Provider keys, MCP credentials, sign-in tokens and passports exist only
  in the gateway and koinon-api (from step 2, koinon-api only seals them and the gateway alone decrypts
  them); the sandbox holds only its placeholder, swapped by the OpenShell supervisor. ADR 0044 stays the only, gated exception.
- **Never Kyverno.** Any admission fence a step needs is a native ValidatingAdmissionPolicy.
- **No CNI-specific features.** The gateway is isolated with standard NetworkPolicy, as today.
- **Fixed metric labels.** Gateway metrics carry no org, agent, user, ticket or run ID (ADR 0023).
- **Prompt caching always on.** Every driver forwards the harness's cache markers unchanged, and
  usage records carry cache reads and writes (ADR 0068).
- **OpenShell defaults untouched.** `enforcement: enforce` in every tier (ADR 0045) and the isolation
  tiers (ADR 0075) do not change; the sandbox-facing gateway endpoint stays the same (decision 2.4).
- **No response bodies recorded.** agentgateway's config never reads `response.body`; Koinon's gateway
  parses usage from the stream as it passes and keeps no body.
- **Never delegated** (maintainer decision 2026-11-06, second review). The MCP path, the leak guard, the
  passport, the run caps and the ledger are always Koinon's, whatever gateway a platform runs
  (decision 10).

### 10. Gateways a platform already runs

Maintainer decision 2026-11-06, second review (removal research, section B, Links).

Some platforms already run a gateway: Gateway API with the Inference Extension, a platform-run kgateway
or agentgateway, Agent Router (formerly Envoy AI Gateway), WSO2, Kong, Azure API Management or Apigee.

- **Koinon's gateway is always in front.** Theirs sits behind it, as a provider base URL (its key is a
  Koinon provider credential, and Koinon's prices still apply) or as an MCP target with its own
  credential or sign-in. No product-specific code. This also replaces Kubernetes mode for platforms
  that run agentgateway or kgateway themselves.
- **Why not theirs in front.** None of these products documents a budget reservation before the call:
  each limits spend from the response after it, and Azure documents that concurrent calls overspend.
  None offers a hook that shows every MCP message, errors and server requests included, to an outside
  checker. So the leak guard and the budget stop cannot move into any of them.
  _(Note 2026-12-11, #1782: the first sentence no longer holds for all products. LiteLLM 1.115.0 reserves the
  estimated cost of a call before the call, in spend counters that its copies share in Redis. agentgateway
  (its main branch after 1.8.1) takes the input tokens of a call from a token bucket before the call, but that is a rate limit for each
  copy, not a budget. The conclusion holds: none shows every MCP message to an outside checker, and LiteLLM's
  reservation needs a shared Redis store, which Koinon does not run (Alternatives). See the note on decision 10 in the [amendment of 2026-12-11 (#1778)](#amendment-2026-12-11-the-budget-share-of-each-model-path-copy-1778) below.)_
- **A third-party gateway may only replace the model path**, as a driver that passes the behaviour
  suite. The driver contract:
  1. it checks the Koinon agent key (hash from State) and reports the key ID;
  2. it builds outbound headers from Koinon's allowlist and refuses `kgw_` keys in other headers;
  3. it yields one usage record per call (decision 3);
  4. it asks the ledger before the call (`Reserve`, then `Settle` or `Release`), or runs in a flagged
     charge-after mode that the ledger marks and the spend page shows as weaker;
  5. it passes prompt-cache markers unchanged (ADR 0068) and records no response bodies;
  6. it follows Koinon's config revisions and confirms each one;
  7. its metrics carry fixed labels (ADR 0023).
- **No vendor driver is built until someone asks.** The contract and the suite are published; a
  driver is written against them when a platform needs its gateway to be the model data plane.

### 11. SPIRE, when a platform runs it

Maintainer decision 2026-11-06, second review (removal research, section C, Links).

1. **Koinon's own processes.** When the SPIRE Workload API socket is present
   (`SPIFFE_ENDPOINT_SOCKET`), koinon-api, koinon-gateway, agentd and the reconciler take X.509-SVIDs
   through go-spiffe (`github.com/spiffe/go-spiffe/v2`) and use mTLS between them, authorizing the peer's
   SPIFFE ID on each listener. The gateway authenticates to the token service (ADR 0073) with its
   JWT-SVID as the OAuth client assertion (IETF draft-ietf-oauth-spiffe-client-auth). The token
   exchange subject stays the agent; the gateway is the actor. Koinon installs no SPIRE.
2. **Never in a sandbox.** The SPIRE socket is never mounted into a sandbox: an agent with the socket
   could fetch a usable identity, which breaks "no secrets in sandboxes". A ValidatingAdmissionPolicy
   refuses SPIFFE CSI volumes and the socket's hostPath in sandbox pods (#282), and an
   escape-suite test checks that no SPIFFE socket is reachable from a sandbox (#282).
3. **Agents are not SPIRE workloads.** One agent spans many sandboxes over its life, and SPIRE attests
   pods and processes. Minting agent IDs in the platform's SPIRE would need an admin identity that can
   mint any ID in the platform's trust domain. Instead, Koinon's own issuer (ADR 0043) runs an
   **agents trust domain** (for example `spiffe://agents.<install-domain>/org/<org>/agent/<agent>`)
   and publishes a SPIFFE bundle that the platform's SPIRE can federate with. Koinon needs no SPIRE
   admin identity. This answers ADR 0006's open trust-domain question.
4. **Without SPIRE nothing changes.** Audience-bound ServiceAccount tokens and the chart's TLS stay the
   default; SPIRE is an optional input, never required.

Unverified: whether the Kata `vm` tier (ADR 0075) can see a host socket at all; no source was found.
The rule in item 2 holds either way.

### 12. MCP credentials sealed to a gateway key (amendment 2026-11-19, #1151)

_(Changed 2026-12-10: the gateway makes the private passport signing keys of ADR 0073 and seals them to the gateway
key, and only the gateway opens them – see the [amendment of 2026-12-10](#amendment-2026-12-10-the-passport-signing-keys-1746) below.)_

_(Changed: decision 12 is done for the static MCP credentials (#1151 slice 5); koinon-api writes no v1, the format gate and `--to-v1` are removed, and the upgrade preflight is on by default – see the amendment below.)_

Maintainer decision 2026-11-19. Part of step 2 (decision 5, placement). This decision is design only:
the code comes in the slices below. ADR 0091 needs no change: the leak guard does not touch stored
credentials.

**Problem.** Two processes can open a stored MCP credential today, and the gateway is not one of them.
The reconciler holds the KEK and calls `mcpservers.OpenCredential` (`internal/reconciler/mcp.go`). It writes the plaintext into the Secret that also holds the provider keys, so the plaintext is also in etcd. koinon-api mounts
the KEK, and its Role can `get`, `list` and `watch` every Secret in the namespace
(`charts/koinon/templates/rbac.yaml`). Decision 5 says only the gateway may decrypt. This decision makes that true for the static MCP credentials only. Provider keys stay plaintext in that Secret until slice 6.

**Scope.** The static credential of an MCP server (`mcp_servers.credential`). Provider keys and MCP
sign-in tokens (decision 5 names them) use the same mechanism later, in their own issue (slice 6). Their
envelopes stay at v1 until then.
_(Changed by 0096: MCP sign-in tokens are sealed to the gateway key from their first write and are never v1;
they are built in the slices of the ADR 0096 amendment of 2026-12-09, not in slice 6. Provider keys stay in
slice 6.)_

#### 12.1 The scheme: HPKE, from the Go standard library

- **Choice.** HPKE (RFC 9180), base mode, from `crypto/hpke`. The module's Go is 1.27.4 (`go.mod`), and
  the toolchain's standard library has `crypto/hpke` (checked in its source: `NewSender`,
  `NewRecipient`, `Sender.Seal(aad, plaintext)`, `NewKEM`). No new dependency, so ADR 0079 has nothing
  to check.
- **Why not a sealed box.** A NaCl sealed box is not in the standard library. It would use
  `golang.org/x/crypto/nacl/box` (`golang.org/x/crypto` is already in `go.mod`, v0.59.0). It has no
  `info` or `aad` input, so the binding to the row (org, table, row, column) could not be authenticated
  by the box and would need a second layer. It names no algorithm, so changing the KEM later would be
  a new format. HPKE has both: `info` and `aad`, and a KEM ID.
- **Suite.** KEM DHKEM(X25519, HKDF-SHA256) (`0x0020`), KDF HKDF-SHA256, AEAD AES-256-GCM. The
  envelope names the suite, so a later key can use DHKEM(P-256) (FIPS) or a hybrid post-quantum KEM
  (`MLKEM768-X25519`, `0x647a`, in the same package) with no format change. Checked in slice 1 (go1.27.4):
  Go's FIPS 140-only mode refuses X25519 ("use of X25519 is not allowed in FIPS 140-only mode"). The code
  has a second accepted suite, DHKEM(P-256, HKDF-SHA256) (`hpke-0010-0001-0002`), and
  `DefaultRecipientSuite` returns it in that mode. The suite of a key does not change.
- **One DEK per value, as today.** The payload is sealed with AES-256-GCM under a fresh random 32-byte
  DEK, exactly as in v1. The DEK is the HPKE plaintext. The payload code does not change.

#### 12.2 Envelope v2

The stored form is JSON in the same column. `fmt` tells the formats apart. A v1 reader refuses `fmt: 2`
(`ErrUnsupportedFormat`), so an old binary fails closed on a new value. Fail closed is not enough for a rollout: 12.5 gives the order that keeps every component able to read what is written.

```json
{
  "fmt": 2,
  "alg": "AES-256-GCM",
  "recipient": "hpke-0020-0001-0002",
  "recipient_key_id": "gk-1f3a9c2e5b7d4e60",
  "enc": "<base64: HPKE encapsulated key>",
  "sealed_dek": "<base64: HPKE ciphertext of the DEK>",
  "nonce": "<base64: payload nonce>",
  "ciphertext": "<base64: payload under the DEK>"
}
```

- `recipient` is the suite as KEM, KDF and AEAD IDs (hex, RFC 9180 registry). The code has a fixed table
  of suites it accepts, and refuses any other.
- `recipient_key_id` names the recipient's key pair. It is `gk-` and 16 hex characters of the SHA-256 of
  the public key. It matches the pattern of `ValidKEKID`, and a loader refuses a key whose ID is not the
  hash of its public key.
- **Binding.** The payload AAD is the length-prefixed list of purpose, `recipient_key_id`, org, table,
  row and column, with the tag `koinon/secretstore/v2` (the shape of `Binding.aad` in v1). The HPKE
  `info` and the HPKE `aad` are the same list with purpose `dek`. A copy of an envelope into another row,
  column or org, or under another key ID, fails to open.
- **Seal side.** `Seal(recipientPublicKey, binding, plaintext)` needs the public key only. koinon-api
  holds nothing else.
- **No KEK ID.** A v2 envelope names no KEK, so `keys rewrap`, `keys retire` and the "values still use
  KEK" count skip v2 values (slice 3 updates the registry handling of v2 values and its test; ADR 0131).

#### 12.3 Where the gateway key lives

**What RBAC can do.** A narrower Secret Role for koinon-api is not possible in the release namespace.
RBAC has no deny rule and no label selector. koinon-api must `list` and `watch` Secrets whose names it
cannot know (the labelled declarative Secrets), so it can read any Secret in its namespace. The reconciler has `get` on Secrets by name, so it can read a Secret with a fixed name. A Secret there cannot hide a key from it (the same finding as decision 5, now with the
RBAC text).

**Decision.** The custody boundary is the KMS key that wraps the gateway private key.

- The gateway's private key (32 bytes for X25519) is wrapped by the existing `secretstore.Wrapper`
  (`local`, `openbao`, `awskms`). It is stored in the same form as a wrapped KEK (`StoredKEK`: backend,
  key ID, wrapped bytes, install ID). Install binding and `Probe` are reused. Slice 1 adds a separate AAD with its own purpose tag (`recipientKeyAAD`). `kekAAD` and `kekInstallAAD` do not change (wrapped KEKs are stored). So a wrapped gateway key can never be read as a KEK. The gateway builds its own `Wrappers` value with its own wrapping key, because one `Wrappers` has one primary key. The install binding needs `install_identity` and `kek_bound_only`: the gateway role and the re-seal role get SELECT on both (slice 2).
- The wrapping key is a **separate** KMS key: an OpenBao transit key (default `koinon-gateway`) or an AWS
  KMS key, not the KEK's key. Its policy lets only the gateway's identity decrypt: the gateway's
  Kubernetes auth role in OpenBao, the gateway's IAM role in the AWS key policy. koinon-api and the
  reconciler get no right on it. This is the existing wrapper with its own key ID and its own policy.
  It is not a change to the KEK's key.
- Only a new, separate "gateway key-admin" identity may encrypt with it (create the key pair, rotate).
  This follows the key-admin Job of ADR 0085 decision 12: one identity may encrypt, the users may only
  decrypt.
- The wrapped private key sits in a Secret of the release namespace (`<release>-gateway-recipient-key`),
  mounted into the gateway pods only. koinon-api can read the Secret, and it is ciphertext under a key koinon-api cannot use (on a KMS backend; see the table). The chart's `kek-guard` policy gets a third rule: only the gateway key-admin identity may CREATE, UPDATE or DELETE this Secret. CREATE is named, because koinon-api and the reconciler have `create` on Secrets. If the Secret exists when the Job runs and no `gateway_recipient_keys` row names it, the Job stops and reports it. It never adopts a key it did not make.
- **The public keys** are not secret. They are rows of a new table `gateway_recipient_keys` (key ID,
  KEM, public key, state `active`, `retiring` or `retired`, times). koinon-api has SELECT only. The
  gateway key-admin role has INSERT and the state update. Triggers refuse any other UPDATE and any
  DELETE (the pattern of `kek_bound_only`, migration 00049). The migration must revoke INSERT, UPDATE and DELETE on the table from the shared application role (`koinon_app` gets table rights by default privileges in cnpg mode). Triggers stop mistakes, not the table owner. With separate roles, an attacker with koinon-api's database login cannot make koinon-api seal to a key the attacker knows. With external mode and one shared role (`values.yaml` allows it), this protection does not hold. The chart documents that limit, and the docs recommend separate roles. At load, the gateway derives the public
  key from its private key and refuses a key whose row differs (fail closed, a run event, a metric).
- **Pods and identity.** The gateway keeps no Kubernetes API access (rbac.yaml says so today) and reads the Secret as a mounted file. To sign in to the KMS it needs an identity token: a projected ServiceAccount token with its own audience, which the OpenBao role binds, or the IRSA webhook mount for AWS. It is mounted as a projected volume, not as an API token. Slice 2 adds it. The gateway key-admin Job needs the Kubernetes API to write the Secret, as the key-admin Job does today.

**What each backend gives.**

| KEK backend | koinon-api can open a stored MCP credential? | Why |
| --- | --- | --- |
| `openbao`, `awskms` | No | The wrapped key is useless without the gateway's decrypt right on the separate KMS key. |
| `local` | Yes, and so can the reconciler, if the Secret is in the release namespace | `Local` wraps with the identity function: the "wrapped" key is the key. No KMS holds the boundary. |

On `local`, the Secret has a fixed name, so koinon-api (list) and the reconciler (get) can read the raw key. For `local`, v2 still removes the plaintext from the reconciler, from the MCP credentials Secret and
from etcd. It does not give custody. The chart and the install status say so: the NOTES text and the metric
`koinon_gateway_recipient_key_custody{custody="kms|none"}` (fixed labels, ADR 0023) show it, and the
docs say "use a KMS backend for the gateway-only property". This is one code path in every backend; only
the strength of the boundary differs, and the chart reports it.

**Decided (maintainer, 2026-11-19, #1151).** There is one code path on every backend. The `local` backend
still accepts MCP credentials, with no second namespace. Koinon reports the custody level of each install
instead of hiding it: on `local` the report says "koinon-api can read the wrapping key"; on AWS KMS and
OpenBao it says "gateway-only unwrap". The report is in the install status and in the docs. No text
claims "koinon-api cannot decrypt" on the `local` backend.

#### 12.4 Key ID, rotation and re-seal

- A key pair is made by the gateway key-admin identity. It is a Job, like the key-admin Job of ADR 0085 decision 12. That Job renders only with a KMS, so the gateway key Job is a new template that renders on every backend, `local` included. On `local` it writes the key unwrapped (`Local` wraps with the identity function): it generates the pair, wraps the private key, stores the Secret, inserts the public row as
  `active`. It refuses to replace a key that rows still use. It runs once at install, before any v2
  value exists.
- koinon-api reads the newest `active` public key at start and on a poll loop (the KEK loop is `Keyring.WatchDir`; this one reads the table). With no `active` row it seals v1, as today. A database check backs the loop: a trigger refuses a v2 credential whose `recipient_key_id` is not `active` or `retiring`, so a stale koinon-api pod can never write a value nobody can open. The rolling-upgrade order is in 12.5.
- **Rotation.** (1) The key-admin identity adds a new pair as `pending`. The gateway pods load the key (the kubelet needs up to about a minute to update the mounted Secret) and report it loaded. Only then the key becomes `active` and the old one `retiring`. This is the settle step the reconciler already has for credential files, and it stops a 503 window. (2) koinon-api seals new values to the new key. (3) A re-seal Job runs as the gateway
  identity (it needs the private key), with its own database login whose role has UPDATE on the
  `credential` column only (a column grant). The gateway's normal role has SELECT and no UPDATE. For each v2 value under a `retiring` key, it opens
  the value, seals it to the active key, and writes it with a compare-and-swap on the old bytes, so a
  write by koinon-api in between is not lost. (4) When no row names the old key (`keys verify`), the old key becomes `retired`, after a wait longer than the reload interval of koinon-api, and the key-admin identity deletes its wrapped private key. The trigger above is the last guard. _(Changed by #1829: a key whose private key is lost is `retired` while rows name it, by the `forget` action of the key-admin Job; see the [amendment of 2026-12-17](#amendment-2026-12-17-a-lost-gateway-key-1829).)_ Rotation
  re-seals; it never rewraps a DEK, because a DEK can be read only with the private key.
  _(Changed by 0096: the re-seal role also gets SELECT and UPDATE of the token columns of the sign-in table and of
  the client secret and registration access token columns of the client registration table; each of those tables
  gets its own key-check trigger of the same kind as the one above, and `gateway_recipient_key_in_use` counts
  their envelopes; the gateway's normal role gets SELECT on the sign-in table and UPDATE of its refresh columns,
  EXECUTE on its store function, SELECT on the non-secret columns of the pending flow table, and SELECT on the
  client registration table with INSERT and UPDATE of the DCR registrations it makes there; see the ADR 0096
  amendment of 2026-12-09, A1 and A6.)_
- The gateway holds every `active` and `retiring` private key, and picks the key by `recipient_key_id`.
  An unknown key ID fails closed (12.6).
- **KEK rotation and gateway key rotation are independent.** A KEK rotation does not touch v2 values.
  A gateway key rotation does not touch v1 values.

#### 12.5 The one-time move of stored credentials to v2

The gateway cannot open v1: it has no KEK, by design. A job that holds the KEK does the
move, once.

0. **Gate on the driver.** The MCP data plane is chosen by `gateway.mcp.driver`. Since #1239 the default is `koinon`; before it, the default was agentgateway. agentgateway stays the fallback, and it reads the credential file as plaintext (standalone `backendKey`, and the Secret reference in the frozen Kubernetes mode). So koinon-api seals v2, and the move runs, only when every MCP path of the install is `koinon-gateway`. A chart value derives the gate, and `keys seal-mcp` refuses to run otherwise. Until then v1 and the reconciler's plaintext files serve agentgateway, and the old open path stays. Slice 5 waits for the gate too.
1. **Expand (slice 2 and 3).** Release N adds `gateway_recipient_keys`, the key-admin Job, the writers
   that seal v2 (only when an `active` row exists), the reconciler's copy path for v2, and the gateway's v2 reader. **Release N reads v2 and never writes it.** Writing starts in release N+1, or when an explicit gate says every component is at N or later. The key-admin Job runs while old pods still run, so the active row alone is not that gate. The v1 `keyset` usage query scans `kek_id` of every envelope into a string, and a v2 row gives NULL. Slice 3 fixes that query, so `keys status` and the key-admin add path work in release N before any v2 value exists. After the first v2 write, a rollback to N-1 leaves v2 credentials unservable. The rollback rule needs the reverse move `keys seal-mcp --to-v1`, which needs the private gateway key. Slice 4 builds the engine only: no command runs it yet (see 12.8 item 2), so a rollback to N-1 after the first v2 write is not supported until a gateway-side command exists. Track it in a follow-up issue. The reconciler still opens v1 and still writes plaintext files for v1 values, and the gateway
   still reads those files (marked by the file name: `mcp-…` plaintext, `mcpv2-…` ciphertext). Nothing
   stored changes yet.

   Known limits of slice 3, recorded so a later slice can close them:
   - The write gate is generic and lives in `internal/formatgate`. Each component reports the formats it reads
     to `component_reports` (migration 00102; koinon-api, the reconciler and koinon-gateway, each pod once
     per interval). koinon-api seals a v2 credential only when `Gate.Ready` finds a fresh report from every
     pod the chart expects (`KOINON_COMPAT_EXPECT`, built from the replica counts) and no fresh report
     that lacks the format. It fails closed: a missing report, a pod at N-1 and an unknown component all
     give `ErrNotReady`, and the credential is then written as v1. A later format change registers by one
     `Format` value in `formatgate.Formats` with its reader components, and its writer calls `Gate.Ready`.
     `KOINON_GATEWAY_MCP_SEAL_V2` stays as an operator override. It can only close the gate. The gate does not
     move sealing to N+1. A pod from before the reporter writes no row, so only the replica count shows it:
     the gate stays closed until the expected number of pods report. In a surge rollout the new pods can
     report before the last old pod has stopped, so koinon-api also requires the gate to stay open for two
     minutes without a break (`formatgate.DefaultHold`, longer than a pod's drain and a report's TTL) before
     it seals. A rollback leaves fresh N rows for up to the TTL; the same hold covers it.
   - Before #1239, agentgateway still served the agents' MCP path while the driver was koinon, and it cannot open
     a sealed credential. The standalone renderer leaves such a target out of agentgateway's config, so no
     envelope goes upstream. #1239 moves the agents' MCP calls (koinon-agentd's `KOINON_AGENT_MCP_URL`, and the
     sandbox profile's `/mcp` rules on a second endpoint, koinon-gateway's Service) and koinon-api's live tool
     check (`KOINON_GATEWAY_MCP_CHECK_URL`) to koinon-gateway. It also moves the reconciler's MCP prober
     (`internal/reconciler/mcpprobe.go`, the `gateway.mcpUrl` setting): through agentgateway, which has no target
     for a server with a sealed credential, the probe would find no tools, mark the server unhealthy, and the
     plan would then give no agent a grant to it. With the agentgateway driver the prober stays on agentgateway.
   - The reconciler serves a sealed credential only when its `gateway.mcpSealed` setting is on (the chart sets
     it with the koinon driver). Without it the server is left out and the log says why, so a move back to
     agentgateway never sends an envelope upstream. `keys seal-mcp --to-v1` (slice 4) is the way back.
   - The trace router no longer scrubs v2 MCP credential values: it cannot read v2 and the reconciler holds no key.
     koinon-gateway holds the plaintext, so it scrubs the values it opened (#1174). `mcpgateway.CredentialScrub`
     records each value when the gateway opens it, and removes it by exact value (and its encoded forms, and the
     token after the auth scheme) from every log line, span and audit row the gateway writes and from every tool
     list and tool result it gives to an agent. Built-in targets open their credentials through the same scrub.
     _(Changed: the same pass also masks the key formats of known vendors in a tool result; see the
     [amendment of 2026-12-13 of ADR 0091](0091-leak-guard-by-destination.md#amendment-2026-12-13-vendor-credential-shapes-on-the-mcp-path-1779).)_
     - **Scope.** An org chooses its own credential bytes. So each text that belongs to one org uses only that org's
       values: the tool lists and tool results an agent gets, and the log lines, spans and audit rows of an agent's
       request (the org travels in the request context). One org's credential cannot change or hide the text of
       another org. A log line or span with no org is process telemetry: it uses the values of all orgs, in its
       values and free text only, never in its keys or group names, which are code constants.
     - **Where.** A tool list and a tool result are scrubbed as they enter the gateway, so the tool-list check, the
       pin hash and the agent see one text, and again as they leave. The guard's inspection of the wire still sees
       the raw message: it must, to judge it.
     - **Limits.** A value stays 24 hours after its last open. One org holds at most 256 values and the process
       8192; over a cap the oldest go first. A value that is already known costs no lock. A value shorter than 8
       bytes is not matched (it would remove ordinary words). So koinon-api refuses to save a credential value, or
       the token after an auth scheme word in it, shorter than 8 bytes (#1221): Connect gives the ErrorInfo reason
       `CREDENTIAL_TOO_SHORT`, REST gives 400 `invalid_request`. A value saved before that check can still be
       opened: the gateway counts it (`koinon_gateway_credential_too_short_total`) and logs the target once. A
       declared Secret that holds such a value is refused on each sync, and its server keeps the old value; its
       `disabled: true` still applies when the short value is its only fault (#1221). During a restore hold, the
       plan reports such a Secret as refused only; the disable applies at the release.
       `koinon_gateway_credential_redactions_total` counts the texts it changed, by path (`agent` or `telemetry`). The open that goes over a cap never loses its
       own values to that cap; an open at the same time can (see Batching).
       A value that a cap removes before 24 hours is no longer scrubbed: `koinon_gateway_credential_evictions_total`
       counts these, so an operator sees a cap that is too low for the credentials in use.
     - **Threat scope.** The scrub is a backstop for a target that echoes its credential by accident. It does not
       stop a target that hides the value on purpose (hex, a hash, a split over two fields): that target already
       holds the credential. One residual stays in one org: an agent can save a credential equal to a guessed text and see if
       its org's audit row of a call changes. Only a reader of that org's audit can see this. Each call of a built-in
       target gets the gateway's recording source as an argument of `Builtin.Call`. Its type is `ScrubbedSource`,
       which only `CredentialScrub.Source` can make (its field is not exported). The outbound clients
       (`NewTargetHTTPClient` and the A2A client, also for the card read in koinon-api) take this type and no
       other, so code that sends a credential the scrub did not record through them does not compile; a test builds such code and
       expects each error. The zero value has no source: a read fails, and the outbound clients refuse it. The type
       proves that a scrub recorded the value, not which scrub. Two gaps stay, so each built-in kind keeps a test
       that the gateway records the value it opens, and a built-in that uses another source fails it (#1221). A
       built-in can make a scrub of its own (`NewCredentialScrub`) and send through it, and it can read a source of
       its own and quote the value or send it with an HTTP client of its own. The card read in koinon-api has no gateway scrub: it uses a scrub
       for that read only. That value is the one the admin saves, and the read does not log it.
     - **Kinds** (maintainer decision 2026-11-25, #1221). The scrub covers every credential kind the gateway sends
       upstream, the per-agent kinds too. `internal/gateway/credkind` is the one list: each kind is a value of
       type `credkind.Kind` with one rule. `Kind` is a struct with an unexported field, so only that package can
       make a kind. Each opener gives its values to `CredentialScrub.Record` with its kind:
       the MCP path through `ScrubbedSource` (`Credential.Kind`), the egress path (ADR 0120) and the model path
       (provider keys). The rules:
       - **By value**: MCP static, MCP sign-in (ADR 0096), egress bearer and Basic, provider key. The value goes to
         the value set of its org, as above. A sign-in token keeps the fixed 24 hours after its last open, not its
         expiry: a longer life only over-scrubs, and one value per server and refresh stays well under the caps.
       - **By shape**: the passport (ADR 0073). One passport for each run, audience and scope, with a life of
         minutes, would fill the caps and push out the values of the org. So the scrub does not store it. From the
         first passport it opens, the gateway removes every JWT with the typ `koinon-passport+jwt` from every
         text, in every org, also a passport that a tool returns on purpose. A JWT of another typ stays. A passport
         in a form the shape does not match (base64 of the whole token, a split) is not removed: the threat scope
         above applies.
       - **No value**: `none` and `error` carry no value.
       A kind that is not in the list, or no kind, is scrubbed by value, and a value given with a by-shape kind
       that does not have the shape, or with a no-value kind, goes to the value set too: a new kind is covered by
       default. A spec reads the kinds from the source of the package and fails when one has no rule.
       The scrub covers the texts it sees: MCP results, errors, log lines and spans, and the egress responses (ADR
       0120). The model path records provider keys for its logs and spans, but it does not scrub the response body
       that goes back to the agent. An upstream that echoes the key in an error body reaches the agent unchanged.
       Section 15 makes this an accepted limit of v0.2 and adds a detection and an alert.
     - **Batching.** A removal (cap or age) does not rebuild the matcher of all orgs at once. A removed value stays
       in it until the next rebuild. That rebuild runs at the next change at least one second later, and with traffic
       at most one minute later. Until then the value can only over-scrub a process record. A removal marks a value
       as removed with a compare-and-swap on the last-open time that it read. An open that moves that time forward
       before the swap keeps the value. An open whose time is not later than the stored time (the same clock tick,
       or a clock that is late) does not change the time, so a cap that read that time can still remove the value.
       This is the normal race at a cap: `koinon_gateway_credential_evictions_total` counts it, and the next open of
       the value records it again (#1221).
     The router path logs and stores no opened v2 value (a spec checks it). The router still scrubs v1 MCP values,
     which it can open.
   - `koinon_gateway_credential_open_failures_total` counts failed opens. One refused call can open a
     credential more than once, so the counter is not a count of refused calls.
2. **Move (slice 4, built in #1151).** `koinon-api keys seal-mcp` opens each v1 value with the KEK and seals it
   to the `active` public key. Plaintext exists only in that process; it is never written, logged or sent.
   The write is a compare-and-swap on the stored value: a row that changed meanwhile is skipped, and the
   next run takes it. The command is idempotent (it skips v2 values), resumable, and takes `--org` and
   `--dry-run`. A dry run opens each value and writes nothing. The command follows the write gate of
   12.5 step 1: it refuses, and changes nothing, while any expected pod cannot read v2. One code path serves
   every backend, because koinon-api holds only the public key. It writes one audit row per run with
   counts and key IDs, and no value. The report names an org and a row ID for a failure, never a value.
   `keys verify` and `keys status` print the number of v1 and v2 MCP credentials (v2 per key ID). The
   upgrade preflight (the migration Job, `--require-mcp-v2`) refuses while a v1 credential remains, and
   says which command to run. The release that has no v1 reader switches it on by default (slice 5).
   - **`--to-v1`.** The reverse move needs the private gateway key, so only a process that holds the
     keyring can run it. The `koinon-api` CLI has none, so there `--to-v1` fails closed and says so.
     This is a change from the first text of this decision, which put it under the KEK identity: the KEK
     cannot open v2. The engine takes the keyring as an injected hook. A gateway-side command can use it.
   - **Custody.** On the `local` backend koinon-api can read the wrapping key, so nothing may claim it
     cannot decrypt. Only on OpenBao or AWS KMS can only the gateway unwrap.
   - **Rotation and re-seal.** A new key is `pending`, then `active`. A credential sealed to the old key
     stays readable. `koinon-gateway keys reseal` (the chart's re-seal Job, spec 6) opens each v2 value that
     names an older key with that key and seals it to the active key, with the same compare-and-swap
     write. It runs as the gateway identity, with the `koinon_gateway_reseal` login, and makes no load
     report. The old key retires only when no v2 credential names it.
3. **Contract (slice 5).** Delete `OpenCredential` from the reconciler's path, the plaintext files and
   the gateway's legacy reader, and the reconciler's code that opens MCP credentials. The reconciler
   keeps its KEK for the other stored secrets (not in this scope).

**Patch-line rules** (ADR 0085 decisions 5 to 8, ADR 0099; `hack/migrate-patch-line`). The marker is
`none` until v0.3.0 ships, so no minor line is promised yet. Slices 2 to 5 must ship before the marker
names v0.3. If slice 5 slips past that, then within v0.3 the release stays expand-only: the v1 reader, the
plaintext files and the legacy gateway reader stay until v0.4, and the preflight rule above (v1 count
must be zero to leave a release that has the reader) stays too. Old backups hold v1 values that the KEK still opens. After the move, operators should rotate the upstream MCP credentials to get the full property. The new table and `mcp_call_log.recipient_key_id` are add-only migrations,
and `credential` keeps its column and type (both formats fit one `jsonb`), so no migration renames or
drops anything.

#### 12.6 Audit and failure modes

**Audit** (ADR 0100; no value, no plaintext, no ciphertext in any row or log):

- `gateway_key.created`, `gateway_key.rotated`, `gateway_key.retired`: key ID, KEM, backend, the actor.
- `mcp_credential.sealed_v2` batch rows from the move and the re-seal: counts, old and new key ID.
- Each `mcp_call_log` row already records the credential kind (`credential_kind`, migration 00096). Slice 3 adds a `recipient_key_id` column (add-only) for the key of the envelope it opened.
- Metrics with fixed labels (ADR 0023): `koinon_gateway_recipient_key_loaded{state}`,
  `koinon_gateway_credential_open_failures_total{reason}` (`unknown_key`, `open`, `format`, `kms`), and the custody gauge above.
  `open` covers a wrong key, a changed byte and another row's binding: the AEAD cannot tell them apart, and a
  split would suggest it can (slice 3 chose these names).

**Failure modes.** The rule everywhere is fail closed.

| Case | Result |
| --- | --- |
| Envelope names a key ID the gateway does not hold | The target is not served: the call fails with a tool error (`credential_kind` `error`, outcome `upstream_error`, and the key ID in `recipient_key_id`), no request is sent upstream, never a call without its credential. Other targets keep working. |
| Wrong key, changed bytes, or another row's binding | The same (`ErrOpen`). No retry with another key. |
| Unknown `fmt`, suite or KEM | The same (`ErrUnsupportedFormat`). |
| KMS unreachable at start | The pod is not ready (MCP path on), so a rollout stops. The wrapper errors wrap `ErrUnreachable`, so an outage is not shown as a wrong key. |
| KMS unreachable later | Loaded keys stay in memory. `Probe` runs on each reload, as for the KEK (`internal/kekhealth`). |
| Public row differs from the key the gateway holds | The key is not loaded as `active`. A run event and a metric. |
| koinon-api seals to a stale `retiring` key | Opens, because the gateway holds `retiring` keys until the re-seal is done. |
| Old reconciler or api (v1 only) reads a v2 value | `ErrUnsupportedFormat`: refused, never mis-read. |

**What this does not change.** A compromised gateway reads every MCP credential: it must use them. A
compromised koinon-api can still replace a credential (write) but cannot read one, on a KMS backend.
The gateway still has no KEK.

#### 12.7 Specs the code must have

1. koinon-api cannot decrypt a stored credential: with the keyring and the wrapper koinon-api has (no
   gateway key right), `Open` of a v2 value fails, on the OpenBao and AWS fakes of `secretstoretest`. A `local` test with a split key set is artificial and does not prove the production property: on `local` koinon-api can read the key (12.3). A chart test checks koinon-api and the reconciler
   have no right on the gateway wrapping key (OpenBao policy text, AWS key policy example).
2. The reconciler handles only ciphertext: a spec gives it a keyring with no gateway key and checks that
   the bytes in the MCP credentials Secret equal the database bytes and contain no plaintext (also in the
   Secret's `data` and in its logs). An import test fails if the reconciler package reaches the opener.
3. The gateway decrypts: seal with the public key only, open with the gateway wrapper, and the header it
   builds has the credential.
4. A wrong key fails closed: unknown key ID, another key's pair, a changed `enc`, `sealed_dek`, `nonce` or
   `ciphertext`, a binding of another row, org, table or column, an unknown suite, `fmt: 1` where `fmt: 2`
   is required. Each gives 503 for the target and no upstream request.
5. Golden files: `testdata/envelope_v2.json` opens (the RFC 9180 vectors in the Go source tree (`crypto/hpke/testdata`), reused for the HPKE part); v1 golden files
   still open.
6. Rotation: a value sealed to the old key opens during the re-seal, and after it is under the new key; a
   concurrent write by koinon-api is not lost.
7. The move: v1 becomes v2 once, a second run does nothing; `keys verify` reports zero; the preflight
   refuses an upgrade while the count is above zero.
8. Column grants: the gateway database role cannot read a column it does not need (the column grants of #278 are merged, and this spec keeps them), and cannot UPDATE any column; the re-seal role has SELECT on `org_id`, `id` and `credential` and UPDATE on `credential`, nothing else, which is what the compare-and-swap needs; the
   koinon-api role cannot INSERT or UPDATE `gateway_recipient_keys`.
   _(Changed by 0096: one exception, the sign-in tables. The gateway role may SELECT the sign-in table and UPDATE
   its refresh columns (the token envelopes, expiry, scopes, status, last refresh, last error, refresh version,
   and the refresh lease holder and end time), EXECUTE the function that stores a redeemed sign-in, SELECT the
   non-secret columns of the pending flow table (org, server, issuer, resource, redirect URI, scopes; not the PKCE
   verifier), and SELECT the client registration table and INSERT and UPDATE the DCR registrations it makes;
   nothing else. The re-seal role also has SELECT on `org_id`, `id` and the sealed columns, and UPDATE on the
   sealed columns, of the sign-in table (the two token envelopes) and of the client registration table (the
   client secret and the registration access token); nothing else. See the ADR 0096 amendment of 2026-12-09, A1
   and A6.)_

#### 12.8 Slices

Each slice is one lane and one pull request, in this order. Sizes are guesses (decision 5's rule: past
twice the guess, go back to the maintainer).

1. **`internal/secretstore` v2.** Envelope v2, HPKE seal and open, key ID, the purpose tag for wrapped
   gateway keys, golden file and fuzz. No caller. About 400 lines with tests.
2. **Key lifecycle.** Migration `gateway_recipient_keys` with grants (revoke on the shared role), triggers and the new database logins (gateway key-admin, re-seal) in the chart, cnpg roles and external-mode docs, the `koinon-gateway`
   key commands (init, rotate, retire), the gateway key-admin identity and Job, chart values, the
   Secret, the `kek-guard` rule, OpenBao and AWS policy docs, the KMS identity token mount, the load and probe in the gateway, the `pending` to `active` report, the
   public-key load in koinon-api, metrics. Specs 1 (chart part) and 8.
3. **Seal v2, copy ciphertext, open in the gateway** (done in #1151 slice 3; a v2 file is named `mcpv2-<org ID>-<server ID>-<8 hex>`, because the binding names the org and the gateway has only its slug; the trace router skips v2 values; the chart sets `KOINON_GATEWAY_MCP_SEAL_V2` only with `gateway.mcp.driver=koinon`). `mcpservers` seals v2 when a key is `active`,
   the reconciler copies `mcpv2-` files, the gateway opens them and fails closed (its `keyPath` and the planner accept `mcpv2-` names), the `keyset` usage query and `sealed.Set.Any` (ADR 0131) skip v2, `mcp_call_log.recipient_key_id`, and the driver gate of 12.5 step 0.
   Specs 1 to 5.
4. **The move** (code done in #1151 slice 4; the kind e2e with `local` runs from the main session). `keys seal-mcp` (the `--to-v1` engine, with no runnable command yet), `keys verify` count, the upgrade preflight, the re-seal Job.
   Spec 7. Rotation and re-seal Job (spec 6) land here too, because they share the compare-and-swap code.
5. **Contract.** Remove the reconciler's open path, the plaintext files, the legacy gateway reader; docs
   and the GLOSSARY; mark this decision "done". Before the marker names v0.3.
6. **Follow-up issue, not in #1151:** provider keys and MCP sign-in tokens on the same scheme.
   _(Changed by 0096: MCP sign-in tokens are in the slices of the ADR 0096 amendment of 2026-12-09; this slice
   keeps provider keys.)_

### 13. Tool lists are pinned to the approved hash (amendment 2026-11-19, #1132)

The text of a tool (its name, title, description, annotations and schemas) reaches the model as
instructions. An upstream server can change this text at any time. The gateway therefore serves a tool
list only when it matches what an admin approved.

- `internal/mcptoolpin` defines the text and its hash. `Normalise` cleans each member with the
  sanitiser of ADR 0057, and the hash covers the canonical JSON of the result. The sync and the gateway
  both use it, so they cannot disagree about what a change is.
- The sync (the prober) stores the observed text and its hash on the `mcp_tools` row. An admin decision
  (a tier change or an acknowledgement) stores them again as the approved text and hash. A tool that was
  reviewed before the pin existed is adopted at the next sync.
- A tool whose observed hash differs from the approved hash is a change. The sync sets the review flag
  and demotes an `auto` tool, as for a changed description.
- At each `tools/list` (and each `notifications/tools/list_changed`, which runs the same check) the
  gateway asks the guard (`ToolListChecker`). The guard returns the tools to serve and the names to
  leave out. A tool whose hash equals the approved hash is served from the approved text. A changed tool
  is left out of the list, and a call to it is refused without a call to the target. A tool that no admin
  has approved yet is served as sanitised text, and a server that declares the untrusted-input leg sets
  that leg. A list the guard cannot read is withheld, and both legs are set.
- The gateway cuts a list over 256 tools. The tools past the limit are left out, not passed unchecked.
  No path serves an unchecked list: a guard that is not loaded, that panics or that refuses withholds
  the list.
- The left-out set is kept in memory in each gateway replica. The database review flag that the sync
  sets backs the call refusal. The metric `koinon_gateway_mcp_tools_left_out_total` has the label
  `reason` only (ADR 0023).
- When a list carries text for a tool that is neither the approved text nor the text the sync recorded
  last, the gateway wakes the prober (#1173). It sends a Postgres `NOTIFY` on `koinon_mcp_probe` with
  the org and server IDs only, at most once per server in 10 seconds per replica. The leading reconciler
  listens on that channel and syncs that one server at once, at most once per server in 5 seconds. A
  wake inside that time is held to its end, not dropped. The review flag and the new text therefore reach
  the console in seconds, not at the next probe interval. The wake carries no text: the prober reads the
  text through the gateway itself.
- An admin decision is a compare-and-set (#1173). The console shows every field the hash covers (name,
  title, description, annotations, input and output schema) and the hash, and the tier or
  acknowledgement request carries that hash. The service locks the row and refuses the decision with
  `Aborted` (HTTP 409) when the observed hash changed since the admin read it, and with
  `InvalidArgument` when a tool waits for an approval and the request carries no hash. After a refusal
  the console reads the tools again and shows the new text. So an admin never approves text they did
  not see.

This completes decision 4 of ADR 0091 for tool lists. It does not change the tiers: an approved text is
not an `auto` grant.

### 14. Availability and limits (amendment 2026-11-25, #1347)

A review of koinon-gateway before v0.1.0 found gaps that cut or stop agent tool calls in production. Each rule
below has a test. Slice 1 holds these rules; the other gaps of #1347 follow in later slices of the same issue.

- **A database error does not make the pod unready.** After one good pass, the key loader stays ready on its
  last good keyring when the list of key rows or the load report fails (a Postgres restart, a CNPG
  switchover). The pass still returns the error, and the loader logs it. Before the first good pass, and for a
  missing key or a missing migration, the loader stays not ready. A cause that comes from the keys themselves
  is never transient.
- **`/readyz` needs the guard's database.** The pod is ready only after the guard reached its database once
  (the ping and the grant check of `GatewayGuard.Load`). The guard opens a lazy pool and retries every 2 s, so a
  broken login showed as a ready pod with every org target closed, and a rollout did not stop. A later outage
  is not checked in `/readyz`: the guard refuses on its own then (fail closed, section 2 of ADR 0120), and a
  database blip must not remove every endpoint.
- **The drain covers a call in flight.** A tool call is never retried. One request has two stages, each bounded
  by the call timeout (`mcpgateway.DefaultCallTimeout`, 2 minutes): the guard check, which may wait for a
  person's approval, and the upstream call. The rule is one number: `--drain-timeout` is at least twice the
  call timeout (`mcpgateway.MinDrain`, 4 minutes) when the MCP path is on. The process refuses a smaller value
  at start, and the chart refuses `gateway.mcp.koinon.drainTimeoutSeconds` below 240. The default is 270 s,
  so the pod grace period is 305 s with the default shutdown delay. The grace period is only a ceiling: the
  pod exits as soon as its calls end. A later change may end the approval waits at drain (a refusal that the
  agent retries; nothing went upstream), and then the rule could fall to one call timeout.
  _(Changed: the model path has its own rule, the maximum stream length; see the
  [amendment of 2026-12-14 (#1835)](#amendment-2026-12-14-the-maximum-stream-length-of-the-model-path-1835) below.)_
- **One bound on each upstream reply.** The Go SDK client reads a JSON reply with no limit, and it bounds one
  SSE event only (16 MiB). The pod limit is shared by all orgs, so one org's server could make both copies run
  out of memory. The gateway wraps each upstream client: a reply of type `application/json` may carry at most
  `Options.MaxResponseBytes` (default 4 MiB, `DefaultMaxResponseBytes`) in total, and one SSE event is bounded
  by the same value. A reply over the bound fails its call and logs one warning with the target name and the
  limit. The log line has no argument and no result. The bound is per reply, not per pod; the next rule bounds
  the pod.
- **A cap on tool calls in flight, per org and per pod (amendment 2026-12-08, #1359).** Each koinon-gateway copy
  counts the tool calls that it runs. One org (the org of the calling agent) may run at most
  `Options.MaxCallsPerOrg` calls at the same time (default 8, `DefaultMaxCallsPerOrg`), and all orgs together
  at most `Options.MaxCalls` (default 32, `DefaultMaxCalls`). The flags are `--max-calls-per-org` and
  `--max-calls`, and the chart values are `gateway.mcp.koinon.maxCallsPerOrg` and `maxCalls`. Each value is at
  least 1, and the org cap is not more than the pod cap; the process and the chart refuse other values. A call
  holds its slot while the gateway reads the upstream reply, decodes it, scrubs it and writes it to the agent,
  up to the last byte of the reply (the next rule bounds that write). So the pod cap bounds the replies in the
  gateway at the same time: 32 raw replies are at most 32 × 4 MiB = 128 MiB, and their decoded, scrubbed and
  encoded copies add to that.
  The Go soft memory limit is 80% of the container limit (`internal/memlimit`, from
  `KOINON_MEMORY_LIMIT_BYTES`). Nobody measured the peak heap at the default cap; the gateway load tests
  (#280) measure it. The org cap is a quarter of the pod cap, so at least four orgs at their cap fit, and one
  org at its cap does not block another org.
  - _Why a cap on calls and not a budget of bytes._ The size of a reply is known only while the gateway reads
    it. A byte budget must then either reserve the full reply bound for each call, which is a call cap in
    other units, or fail a call in the middle of its reply. A call that fails after the server ran it can
    lose the result of a write, and a call is never retried. A call cap refuses the call before any message
    goes upstream, so a refused call ran nothing.
  - _Why refuse at once and not wait._ A call over a cap gets a tool error at once (`IsError`), with a reason
    that says which cap is full and that the call did not run. The agent can try again. A wait would hold the
    agent's request, its connection and its memory in the gateway, it would hide the overload, and it would
    use part of the call timeout. Envoy's circuit breakers also refuse an overflow at once (HTTP 503) and do
    not queue past their limit.
  - _Where the slot is taken._ After the grant checks and the guard's call check, and before the upstream call
    or the built-in. `callTool` hands the release to the `tools/call` handler, which hands it on to the
    request's HTTP handler; that handler runs it when the SDK has written the reply. A call that waits for a
    person's approval holds no slot, so approval waits cannot fill a cap. Under overload, an approved call can still
    be refused; the agent sends it again.
  - _Record._ The audit row has the outcome `refused_busy` (migration 00130). The counter
    `koinon_gateway_mcp_calls_refused_busy_total{scope="org"|"pod"}` counts refusals, and the gauge
    `koinon_gateway_mcp_calls_in_flight` shows the calls in flight. No metric has an org label (ADR 0023). The
    caps are per copy: with 2 replicas, an org can run twice its cap in the cluster.
- **A bound on the write of each reply to the agent (amendment 2026-12-08, part of #1334).** _(Changed for a
  streamed reply: a deadline for each write and a total bound; see the amendment of 2026-12-10 below.)_ After the gateway
  scrubs a result, the SDK encodes it and writes it to the agent over HTTP. The gateway bounds that write:
  from the first byte of a reply to its last, at most `Options.ReplyWriteTimeout` (default 30 s,
  `DefaultReplyWriteTimeout`). The flag is `--reply-write-timeout`, and the chart value is
  `gateway.mcp.koinon.replyWriteTimeoutSeconds`. The chart value is at least 1 (seconds); the process refuses
  a value that is not positive. At the bound the gateway closes the connection, and the agent gets a cut reply,
  not a result.
  A `tools/call` keeps its slot of the call caps until its reply is written or the bound cuts it. The counter
  `koinon_gateway_mcp_reply_writes_cut_total` counts the replies that the bound cut. It has no label (ADR 0023).
  - _Why a deadline per reply, and not the listener's `WriteTimeout`._ net/http starts `WriteTimeout` when it
    reads the request. A tool call can take up to `MinDrain` (4 minutes: an approval wait and an upstream
    call) before its reply starts, so a listener bound that is short enough for the write cuts long calls.
    The gateway sets the deadline with `http.ResponseController.SetWriteDeadline` at the first `WriteHeader`,
    `Write` or `Flush` of the reply, in its own HTTP handler around the SDK's handler. With `JSONResponse` the
    SDK writes nothing before the result is ready, so the call is not under the bound. net/http removes the
    deadline when the request ends, so the next request on a kept-alive connection starts without one.
  - _Why a deadline and also a slot held through the write._ The slot keeps the pod cap a bound on every
    reply in the gateway, up to its last byte. The deadline makes sure that each slot frees within the bound.
    The two together give one number for the reply memory (the pod cap) and one for the time that a reply
    holds it (the call timeout, then the write bound).
  - _Default._ A reply is at most about 4 MiB, so 30 s lets a client read at 140 KiB/s; the agents reach the
    gateway inside the cluster. 30 s is also the margin of the default drain (270 s) over `MinDrain`, so a
    call that ends at the last moment of the default drain can still write its reply. The drain rule does not
    change: with a drain of exactly `MinDrain`, the drain can cut such a write.
- _(Changed: a tools/call with a progress token gets an event stream with the progress of its upstream call; see
  the amendment of 2026-12-10 below. A call without a token keeps the rule here.)_
  **v0.1 sends no progress notifications, so a call has one time limit.** The gateway answers each request with
  one JSON reply (`JSONResponse`). It sends nothing while the upstream call runs, and a tool call that runs
  longer than the call timeout (2 minutes) fails. A client that resets its timeout on progress gets no help
  from the gateway. The harness config therefore sets the OpenCode request timeout of the `koinon` MCP server
  (`timeout`, in ms, in `harnesses/opencode/etc/koinon/opencode/opencode.jsonc`) to 270 s, at or above
  `MinDrain` (4 minutes), because one call has two stages (approval wait and upstream call). A client that
  gives up earlier would leave the write running while the agent sees an error. The OpenCode default is 60 s,
  so without this value the client gives up first. A spec in `internal/mcpgateway` reads the config and checks
  the value against `MinDrain`, so the two cannot drift. The later fix
  is to forward upstream progress notifications on an SSE reply. Build it when an org MCP server needs calls
  longer than the call timeout. It changes the reply type and the response bound, so it needs its own slice.
- _Amended by ADR 0132 decision 6 (#1610): `Client.Stale` and `DefaultStaleAfter` are gone. A copy is ready only
  while a `Report` confirmed it current less than `S` (10 s) ago, so a revision that every copy fails to apply
  removes all endpoints after 10 s, not after 2 minutes. The text below is the earlier rule._
  **A copy that cannot apply a State revision turns unready, and the prober keeps its interval.** A copy whose
  `ApplyMCP` keeps failing stays live on its old revision, and it still accepts keys revoked since. The State
  client (`stateclient.Client.Stale`) reports a half that has failed to apply for `DefaultStaleAfter` (2
  minutes), and `/readyz` returns 503 for that time. The copy keeps serving what it has; the rollout and the
  Service stop trusting it. The cost: a revision that every copy refuses makes every copy unready after 2
  minutes, so a bad config can remove all endpoints. This is accepted, because the other choice is to serve
  revoked keys for as long as the config stays bad, and the failure shows in the log and in
  `koinon_gateway_state_revisions_applied_total{half="mcp",result="failed"}`. On the reconciler side, the first probe of a new server
  waits for the acks in its own goroutine, not in the prober loop, so a copy that never acks (bounded by
  `MCPAckWait`, 1 minute) no longer stops the interval probes and the other wakes. An interval probe held back by
  a missing ack logs a warning and counts in `koinon_reconciler_mcp_probes_skipped_total` (no labels).
- **Accepted for v0.1: no `list_changed` and a tool list that can be partial.** The gateway is stateless
  (`JSONResponse`, no session): it holds no stream to send `notifications/tools/list_changed` on. A tool that an
  admin approves during an agent session shows in the next session. This fits v0.1: an agent session starts,
  lists its tools once, and ends; no harness of v0.1 re-lists tools during a session. `tools/list` skips a target
  that fails or that the guard holds, and logs one warning with the target name (`tools/list: target skipped`).
  The agent sees a shorter list, not an error, which is the fail-open choice for a list (a call to a missing
  tool still fails closed). The later fix needs a stream: a stateful mode with SSE, together with the progress
  forwarding above. Build both when an org needs tools that change within one session.

### 15. A provider key echoed in a model response (amendment 2026-11-26, #1332)

An upstream provider can echo its provider key in a response body, most often in an error body ("invalid key:
..."). On the model path, that body goes to the agent. Section 12 lists this limit. The maintainer decided on
2026-11-26: accept the risk for v0.2, detect the echo and alert on it. There is no scrubber in v0.2.

- **Where.** koinon-gateway checks the response on the model path (`gateway.model.driver=koinon`). It checks
  the header values of each upstream answer of status 200 or more (2xx and error) and wraps its body before the
  usage tap. A 1xx answer is not wrapped. The agentgateway driver does not
  check it: its log and tracer fields never read `response.body` or `bodyPrefix`, because that makes the gateway
  buffer every response (section 4). Step 3 deletes that driver.
- **How.** The check streams with the body. It looks for the exact bytes of the provider key that the gateway
  sent upstream for that request. It keeps only the last `len(key) - 1` bytes of the body, so it finds a key that
  is split across two reads, and its memory is bounded by the key length. It never holds back, changes or
  reorders a byte: the agent gets the same bytes, at the same time. A key shorter than 16 bytes is not checked,
  because it would match ordinary text.
- **Signal.** At the first match in a response (a header value or the body), the gateway counts
  `koinon_gateway_model_key_echo_total{answer="success"|"error"}` once (a fixed label set, ADR 0023; `success`
  is a 2xx answer) and logs one warning, `provider key echoed in a model response`, with the provider name, the
  status and where (`header` or `body`). The log line never has the key, the body or a part of them. The chart alert
  `KoinonModelKeyEcho` (severity critical, group `koinon-gateway`, rendered with the koinon model driver) fires
  when the counter rises in one hour, so it stays on for an hour after one echo. The chart's ServiceMonitor
  scrapes the `stats` port of the model-gateway Service for this counter. The operator rotates the provider key.
- **Known limits.** The check finds the exact bytes only. It does not find a key that the upstream encodes
  (JSON `\uXXXX` escapes, base64, URL encoding), cuts, or changes. On an SSE answer, a model that streams the key
  in several text deltas puts JSON between its parts, so the bytes are not contiguous and the check does not find
  it; an error body, the usual case, comes in one piece. The Go transport decodes a gzip body before the check;
  an upstream that sends a `Content-Encoding` without a request for it is not decoded and not checked. An echo
  before the first scrape of a new pod is not seen by `increase`, because the first sample is already 1; the
  log line still shows it. A detection comes after the bytes went to the agent: the alert starts a rotation, it
  does not stop the leak.
- **Later.** A scrubber that removes the key from the stream can reuse the same matcher: it holds back the
  `len(key) - 1` tail bytes in place of only reading them. It needs its own decision, because it changes the
  bytes that a client sees (lengths, SSE event bounds) and the time at which it sees them.

### 16. Kubernetes mode is not supported with the Substrate driver in v0.1.0 (amendment 2026-11-27, #1489)

On Agent Substrate, atenet-egress adds an actor JWT to every model and MCP call from the guest. Only
koinon-gateway checks that JWT. agentgateway (`gateway.mode=kubernetes`) does not check it. A gateway key in the
guest would replace the JWT, but a credential in a sandbox is forbidden (ADR 0120, no secrets in sandboxes). The
maintainer decided on 2026-11-27:

- **Not supported.** `gateway.mode=kubernetes` (agentgateway as the model gateway) is not supported with
  `execution.driver=substrate` in v0.1.0. The line in section 4, "keeps passing the suite in v0.1", does not hold
  for this pair.
- **In the chart.** With `execution.driver=substrate` and no `gateway.model.driver`, the chart uses `koinon`. An
  explicit `gateway.model.driver=agentgateway`, an agentgateway MCP driver or `gateway.mode=kubernetes` with
  Substrate does not render, and the error names the value to set.
- **Later.** The kubernetes mode does not return with Substrate: section 4 freezes it and step 3 deletes it with
  agentgateway. An agentgateway model or MCP driver with Substrate can return only if agentgateway checks the actor
  token. That needs its own decision, and step 3 removes agentgateway.

## Alternatives considered

| Option | Why not |
| --- | --- |
| **Stay on agentgateway for good and fence it** (the dependency review's option A alone) | Cheapest now, and step 1 is exactly this. But each minor can move behaviour the guard and the ledger depend on, security fixes wait for a Rust upstream (#4245 open since 2026-10-30, #3907 since 2026-10-10, neither with a PR), Kubernetes mode keeps a known bypass (#54), and sign-in and the passport get built on open MCP auth bugs. |
| **Own the MCP path only**, agentgateway for models for good | Takes the part where Koinon's security lives, and is step 2. Stopping there keeps the budget stop after the call (concurrent overshoot), usage parsing Koinon cannot fix (#78), the price catalog cross-check, the config rendering and Kubernetes mode for the model path. |
| **Swap to another gateway** (Agent Router, Bifrost, LiteLLM, Portkey, Kong, ContextForge) | The same coupling with a new vendor, and the kubelet and registry costs come along unchanged. None has an open-source fail-closed in-path MCP hook as complete as ExtMcp (review F9). Bifrost's open-source governance plugin does have virtual-key, team and customer budgets and MCP governance, but its check is read-then-charge in memory per replica (`store.go:2248-2283`); user-level limits and cross-replica sync are Enterprise (per Obot's ADR). Agent Router stays the named fallback for the model path (#98). |
| **The earlier order: MCP path in v0.2, model path in v0.3, removal later** | A smaller v0.2, but agentgateway, the kubelet config path, the 90 s key settle and two drivers would stay into v0.4, and every agentgateway minor in that window could still move ledger and guard behaviour. Removal needs parity, not the reservation (decision 1). |
| Model path with the call reservation in v0.2 | Removes the overshoot a minor sooner, but puts a new money path and a migration into the same minor as the MCP rewrite and sign-in; slip risk on all three. |
| Port Kubernetes mode to Koinon's gateway | Keeps writing another project's CRDs; a platform's own Kubernetes gateway works behind Koinon's as an upstream (decision 10). |
| A platform gateway in front, or replacing the MCP path | No product researched reserves budget before the call or shows every MCP message to an outside checker (decision 10). _(Note 2026-12-11, #1782: LiteLLM 1.115.0 now reserves before the call, against counters shared in Redis. The other reason still holds, so the conclusion holds; see decision 10.)_ |
| "Bring your own gateway" that only reads its logs for spend | Loses the budget stop and the leak guard entirely. |
| Agent identities as SPIRE workloads, or minted by an admin SVID in the platform's SPIRE | Puts a usable identity in the sandbox, or asks the platform for a privilege that can mint any ID; agent identity would then depend on the platform's SPIRE and its naming, and backing out means re-issuing every agent identity (decision 11). |
| **Build the whole gateway in v0.1** | Delays v0.1 by ADR 0040's 4-8 weeks plus the MCP path, and builds OAuth plumbing before ADR 0096 settles. The suite would not exist yet to say when the new gateway is good enough. |
| Embed a gateway engine (Bifrost) for the model path, as Obot (MIT) did | Less parsing code, but: a large dependency tree whose internal API is no stable contract (Obot's ADR), format translation Koinon does not want (ADR 0069), budgets that overshoot across replicas, a pricing datasheet whose terms forbid redistribution, and frequent releases against the 3-day rule (ADR 0079). Obot still had to write budgets itself, and Koinon would still write budgets, the guard and usage records. At most a source of ideas for step 3. |
| MCP path with the guard in method middleware only (as Docker's MCP gateway does) | Errors reach middleware as Go `error` values and transport-level messages are out of reach, so the guard would again miss replies: the #254 class in Koinon's own code. |
| Budget counters in the gateway's memory | Overshoot by up to N times with N replicas. _(Note 2026-12-11, #1778: the model path keeps its counters in memory until step 3, but each copy counts against its share of the limit, so the copies together no longer overshoot N times; see the [amendment of 2026-12-11 (#1778)](#amendment-2026-12-11-the-budget-share-of-each-model-path-copy-1778).)_ |
| Redis or Valkey for budget counters | Budgets are money. Redis replication is asynchronous and can lose acknowledged writes on failover, so Postgres would still be the truth and Koinon would run two stores and a reconcile between them, the class of bug LiteLLM keeps fixing. It adds a stateful service to size, persist, fail over and back up in all three DB modes, and a fail-open or fail-closed choice when it is down (and Redis 8's licence means Valkey, one more supply-chain line). The headroom is not needed: one batched Postgres row per org covers the expected load. |
| Envoy AI Gateway (Agent Router) as the data plane | Charges after the response and accepts overshoot, needs Redis for its limits, and brings several components plus the vendor coupling this ADR removes. |
| Envoy in front, with a Koinon `ext_proc` server | Buys connection handling only. Koinon would still write the usage tap, reservation, guard and MCP aggregator, every stream chunk would cross gRPC, and operators would run one more component. Kept as an escape hatch if Go's connection handling ever proves to be the limit. Koinon borrows Envoy's designs instead: RLQS and Doorman lease expiry, and its timeout, stream-limit and drain defaults as a checklist. |
| Seal MCP credentials to a transit key, encrypt-only for koinon-api and decrypt-only for the gateway (decision 12) | Decided against by the maintainer on 2026-11-19. The gateway-key envelope has one code path in every backend, `local` included. |
| Narrower Secret RBAC for koinon-api in the release namespace (decision 12.3) | RBAC has no deny and no label selector, and koinon-api must list Secrets it cannot name. A key in a Secret there stays readable. |
| A second namespace for the gateway key on every backend (decision 12.3) | Gives custody on `local` too, but the gateway needs Kubernetes API access (none today) and the chart gets a second namespace and Role. Not chosen on 2026-11-19: one code path and a custody report are enough (decision 12.3). |
| A NaCl sealed box instead of HPKE (decision 12.1) | Not in the standard library, no `info` or `aad`, no algorithm name in the format. |
| Let the gateway read ciphertext from Postgres and skip the reconciler's copy | The maintainer decided that the reconciler copies the ciphertext. Reading the column would need column grants on the sealed credential column (#278); revisit with slice 3. |
| Move only the proxy out of koinon-api, keep the KEK there | Buys availability and scaling now, but koinon-api could still decrypt every key, so "keys stay out of the internet-facing process" would be false. Fixing it later means re-encrypting every stored credential and changing RBAC on running installs (ADR 0085). |
| Run the gateway inside koinon-api | Every API deploy cuts open model streams, the API needs 2+ replicas for the hot path, and one public-API bug exposes every key. |
| Guard and passport check over a Koinon RPC per call | A network hop and a koinon-api dependency on every message; a library in the gateway process does the same work. |
| Charge unpriced models $0 (LiteLLM, Portkey) | A $0 call counts against no budget: a silent hole in a hard stop for unattended agents. |
| Allow MCP sampling and elicitation and taint the run | Taint covers what flows into the model, but the sampled completion and the elicitation answer flow back to the server, and the guard never checks that as an outgoing write. |
| MCP session affinity (`sessionAffinity: ClientIP`) | Ties sessions to replicas, so a restart drops them; the go-sdk's Stateless mode needs no affinity. |
| Per-key request rate limits | The run caps already bound one runaway agent, and a per-provider circuit breaker covers a failing provider for every agent at once; a third limit adds settings without a case it alone covers. _(Changed: the breaker is per org and provider entry; see the [amendment of 2026-12-13 (#1780)](#amendment-2026-12-13-a-circuit-breaker-per-org-and-provider-entry-no-retry-no-fallback-1780).)_ |
| Download a price list (LiteLLM's) at runtime | A supply-chain path into cost truth; LiteLLM had two compromised releases in 2026. A reviewed import is used instead. |

## Consequences

- Positive: security behaviour (guard coverage, header refusal, credential attachment) is Koinon Go
  that Koinon tests and patches.
- Positive: the suite is useful at once (every agentgateway bump becomes a test run) and is the
  acceptance test for Koinon's gateway, so step 1's work is not thrown away.
- Positive: budgets hold under concurrency from step 3, with Postgres as the only store for money; one
  code path runs in every cluster.
- Negative: during a ledger outage, budgets can be overspent by what runs in that window; only the run
  caps bound it, and the calls are charged afterwards.
- Positive: about 2.9k lines of config rendering for another project's schema, a vendored proto, the
  Kubernetes-mode driver and two upstream registries go away over the three steps. _(inferred)_
- Negative: Koinon owns per-provider streaming usage parsing, MCP spec churn and a high-traffic data
  path, including its availability and performance.
- Negative: two drivers run side by side for v0.2, and the suite must run against both in that minor.
- Negative: v0.2 is larger: both paths, sign-in and the passport land in one minor. The model path has
  no dependency on ADR 0073 or ADR 0096, so it runs as a parallel lane.
- Positive: agentgateway, Kubernetes mode, the kubelet config path and the 90 s key settle are gone in
  v0.3, not v0.4.
- Negative: the MCP sign-in and passport work (ADR 0096, ADR 0073) changes delivery mechanism; their
  agentgateway spikes are dropped. _(inferred)_
- Follow-ups: issues for the step 1 items (suite, usage record, leakage cleanup, mirror, #254 fail
  closed, Kubernetes-mode freeze); a step 2 design issue joined to #237 and #40, with a model-path lane;
  a step 3 issue; the SPIRE work of decision 11 (identity source package, the sandbox admission policy
  and its escape-suite test, the agents trust domain with ADR 0043's issuer); on
  acceptance, "Amended by 0097" lines in the ADRs listed under Amends, the GLOSSARY's **Gateway** entry
  (no longer "agentgateway"), and a `docs/design.md` row; ADR 0096 updated to name Koinon's MCP path as
  its delivery.

### Risks

- **Per-provider streaming usage parsing.** This is ADR 0040's original reason to say no, and the main
  ongoing cost. Koinon routes two API formats (ADR 0069), but each provider has its own dialect
  (OpenRouter, Ollama, OpenAI-compatible servers; `include_usage` chunks, Anthropic's
  `message_start`/`message_delta` counts). Mitigation: fixtures recorded from each provider in the
  suite, cut-stream estimates as today (ADR 0056), and the provider usage cross-check (#47,
  `internal/providerusage`).
- **The price catalog.** Koinon already prices every request itself (ADR 0056 decision 5), so what is
  lost is agentgateway's catalog as a fallback for models without a Koinon price and the 1% cross-check.
  The default price list (14 entries, hand-reviewed) must cover every catalog model before step 3.
- **Unverified size estimates.** About 800-1,500 lines for the MCP path and 3-5.5k lines in all, and
  ADR 0040's 4-8 weeks for the model path, are estimates from reading, not measured. Each step checks
  its size against the estimate (exit criterion "within twice its estimate") and returns to the
  maintainer past it. Net Go "close to flat" after retirement is a guess.

## Open questions

Tracked in #279 (the model path design).

1. **OpenBao and the gateway-only key**: answered in decision 12.3. A separate transit key (or KMS
   key) wraps the gateway key, and only the gateway identity may decrypt with it. It works in all three
   DB modes, because the key lives in the KMS and not in the database. Closed.
2. **`local` backend without custody**: answered by the maintainer on 2026-11-19 (#1151), in decision
   12.3. One code path on every backend, and Koinon reports the custody level per install. Closed.

Decided and moved into the decision sections: gateway placement, MCP server-initiated requests and
MCP replicas (step 2), unpriced models and runaway calls (step 3), all at the maintainer's 2026-11-06
review; the call reservation details (step 3). On 2026-11-06 (acceptance): the step 3 entry
measurements run at the start of v0.2 (decision 6, #280). At the second 2026-11-06 review: the new order (decision
1), when the agentgateway driver is removed (in step 3, decision 6), Kubernetes mode (dropped, not
ported, decision 4), platform gateways (decision 10) and SPIRE (decision 11).

## Upstream verification

Checked 2026-11-06 in the research reports (Links), from source and docs; nothing downloaded was run:

- agentgateway v1.7.0 (`26f5aebe`): `mcp/handler.rs:2183-2208` sends only `Response` messages to the
  guardrail response hook; `http/budget/mod.rs` checks an in-memory counter before the call
  (`:554-559`), pushes settlement after it (`:561-564`) and settles in `settle()` (`:493-519`);
  `messages.rs` never sets `reasoning_tokens`. Upstream issues #4245, #3907, #3583 open.
- `github.com/modelcontextprotocol/go-sdk` v1.8.0 (already in `go.mod`): Streamable HTTP, SSE and
  stdio, client and server, Apache-2.0/MIT. It speaks the 2026-07-28 spec (`latestProtocolVersion`,
  `mcp/shared.go:50-51`), and the Go proxy serves it as a release, not a pre-release. Its transport
  `Connection` sees every raw JSON-RPC message (`LoggingTransport`, `transport.go:356`). It has a
  Stateless mode (`StreamableHTTPOptions.Stateless`, `mcp/streamable.go:129-146`).
- OpenCode 2.2.0 declares no sampling capability and in ACP mode cancels MCP elicitations; agentgateway
  v1.7.0 relays server-initiated requests to legacy clients (MCP server-initiated requests research,
  Links).
- Bifrost: the open-source governance plugin has budgets and MCP governance
  (`plugins/governance/main.go:39-45`); its check is read-then-charge (`store.go:2248-2283`). Obot's
  licence is MIT (GitHub metadata).
- Go 1.27.3 `net/http/httputil.ReverseProxy` flushes `text/event-stream` at once
  (`reverseproxy.go:681-696`).
- SPIRE (removal research, Links): the server's `MintJWTSVID` and `MintX509SVID` mint one-off SVIDs
  only for a local or admin caller; federation works through a bundle endpoint per trust domain.
  Agent Router's MCP docs show no hook for an outside MCP message checker; Azure API Management's
  `llm-token-limit` states that concurrent calls can overshoot.
- Not verified: Kata `vm` tier access to a host socket; the SPIFFE CSI driver's maturity; Coder AI
  Bridge's budget enforcement; hosted products' internal routing (inferred from
  their docs); Agent Substrate's default data plane.

## Amendment 2026-12-08: decision 12 is done, the MCP credential contract (#1151 slice 5)

#1151 slice 5. It changes decision 12 (the marker there points here). The maintainer decided on 2026-12-08 to delete
the format gate (below).

Slice 5 of decision 12 shipped while the patch-line marker is `none` (ADR 0085, ADR 0099), so the expand-only
fallback of the 12.5 patch-line rules does not apply. Decision 12 is done for the static MCP credentials. Slice 6
(provider keys and MCP sign-in tokens) stays a follow-up issue, not in #1151.
_(Changed by 0096: MCP sign-in tokens moved to the slices of the ADR 0096 amendment of 2026-12-09; slice 6 keeps
provider keys.)_

**What is removed.**

- **The reconciler's open path.** `mcpservers.OpenCredential` is deleted. The reconciler reads the envelope
  header of each stored credential and copies a v2 envelope as it is into an `mcpv2-` file. No code path in the
  reconciler opens an MCP credential, and it holds no gateway recipient key, so it cannot open a v2 value (12.7
  spec 2). It still holds the KEK ring for the other stored secrets; that ring could open a v1 MCP binding if code
  asked it to, and no reconciler code does.
- **The plaintext files.** Nothing writes or reads `mcp-<server ID>-<8 hex>`. The reconciler removes such a
  file of an earlier release from the provider keys Secret and from the MCP credentials Secret. It does this
  in each pass after every gateway copy acked the revision, also in a pass that refuses a server. The prune of
  the other stale files waits for a pass with no error, so a file left to that prune could stay in etcd for as
  long as one server is refused.
- **The legacy gateway reader.** koinon-gateway opens only `mcpv2-` files. It refuses a file of any other name
  (reason `format`, nothing goes upstream), and a v1 envelope under an `mcpv2-` name with an error that names
  `koinon-api keys seal-mcp`.
- **The driver gate of 12.5 step 0** went with the previous gateway driver (ADR 0132).

**What changes in 12.4 and 12.5** (this replaces those sentences; the text of decision 12 stays as it was decided):

- **koinon-api writes no v1.** 12.4 says "with no `active` row it seals v1, as today". Since slice 5 no
  component serves v1, so a v1 write would store a credential that nothing can use. With no active key,
  koinon-api refuses a write that carries a credential as unavailable (Connect `Unavailable`, REST 503) and
  stores nothing. A server with no credential needs no key. `gateway.mcp.koinon.recipientKey.enabled=false` stays
  a valid chart value, with no warning and no schema refusal: with it no key is ever active, so no credential can
  be stored, and the error of each such save says why and names the switch.
- **The format gate is deleted.** 12.5 step 1 makes the v2 write wait for the format gate, and the gate kept v1
  while a pod could not read v2. A release that has `gateway_recipient_keys` also has the v2 reader (slice 3),
  so its pods read what this release writes. A release candidate from before the table has no v2 reader: during
  the rollout from it, its pods cannot open a v2 credential and fail closed (they serve no such server) until
  they are replaced. A minor upgrade is stop, migrate, start (ADR 0085 decision 5, ADR 0099). With no v1
  fallback, the 2-minute hold would also refuse every save after each start of koinon-api. The gate had no
  other format, so `internal/formatgate` is deleted with it: `Gate`, `ParseExpect`, `ErrNotReady`,
  `DefaultHold` and the hold, `GatedKey`, the reporters, `--compat-expect` and `KOINON_COMPAT_EXPECT`. The
  components no longer write `component_reports`, and the migration `drop_component_reports` drops the table
  (migration 00102) with its grants (maintainer decision). Nothing reads or writes it, and an upgrade to this
  release is a stop, migrate, start (ADR 0085 decision 5), so no pod of an earlier release writes it while the
  migration runs. A release from before the drop still writes the table, so the migration sets
  `min_reader_version` to its own version (ADR 0085 decision 8): the pods of such a release stay not Ready on
  the new schema. A later format change that needs a gate designs one again; git history keeps this one.
- **No `--to-v1`.** 12.5 step 2 keeps a reverse move for a rollback. No component serves v1, so a value moved
  back could not be served. The flag and its engine are removed. A rollback to a release before slice 3 is
  not supported once a v2 value exists.
- **The preflight is strict, with a required stop.** `koinon-api migrate` refuses while a v1 MCP credential
  remains (`--require-mcp-v2` defaults to true; the chart's migration Job passes no flag, and the chart has no
  value to turn it off). It refuses whether or not a gateway recipient key is active, and whatever the schema
  has, and it applies no migration. The maintainer decided this rule (#1151). The message names the required
  stop:
  - Upgrade to `v0.1.0-rc.41` first. Any release from `v0.1.0-rc.30` to `v0.1.0-rc.41` also works: each still
    reads v1, has `gateway_recipient_keys` and `keys seal-mcp`, prints the v1 count in `keys verify`, and its
    chart activates a gateway recipient key with the default values. (`v0.1.0-rc.28` and `rc.29` have the command,
    but their chart activates no key by default.)
  - With `gateway.mcp.koinon.recipientKey.enabled=true`, wait until a key is active. With the switch off no key is
    ever active, so `keys seal-mcp` cannot run and the upgrade stays blocked while a v1 credential remains.
  - Run `koinon-api keys seal-mcp`, check that `koinon-api keys verify` shows 0 in v1, then upgrade.
  An upgrade from `v0.1.0-rc.27` or earlier straight to this release is not supported: those releases have
  neither `gateway_recipient_keys` nor `keys seal-mcp`. That includes the retry of such a migration that failed
  partway. After the upgrade the operator runs `koinon-api keys verify` again: during the rollout a koinon-api
  pod of the earlier release can still store a v1 credential after the preflight passed. `keys seal-mcp` of this
  release still moves it. `--require-mcp-v2=false`, on a migration run by hand, migrates anyway: each such server
  then stays unserved, and its health reason names `koinon-api keys seal-mcp`.

**What stays.** `keys seal-mcp` keeps exactly the move from v1 to v2 (open with the KEK, seal to the active key,
compare-and-swap). The KEK commands still count and rewrap a v1 MCP credential until it moves. The trace router
still opens a v1 MCP value with the KEK to scrub it; after the move none is left.

**Follow-up.** ADR 0123 (Proposed) gives each remote agent of the built-in `a2a` target a credential file. The
gateway reads no plaintext credential file, so that file must be sealed to the gateway key when it is built.

The Secrets each component can read are in [`docs/dev/secret-read-set.md`](../dev/secret-read-set.md) (#1442).

## Amendment 2026-12-09: a code-host binding that changes during a run (#1404)

It changes the record of #1086 part C1 in decision 5 (the marker there points here). The record of 2026-12-03
replaced the file delivery. This amendment says what that means when an agent's code-host binding changes during a
run: a repository is added, or the binding moves to another connection or host.

The reconciler mints a token for the new scope, seals it, and publishes the new routes and the new credential in one
State revision (`forgeCredential` and `scopeOf` in `internal/reconciler/forgecred.go`). No key settle time applies.
Each gateway copy does these steps on its own for each revision (`stateclient.Client.handle`):

1. It fetches each envelope that the revision names and that it does not hold (`credfetch.Store.Sync`). During the
   fetch it serves the revision that it installed before, and the envelopes of that revision stay readable. When the
   stream session ends during the fetch, the copy applies nothing of the revision; the reconnect delivers the newest
   revision again.
2. It installs the routes and the credentials of the revision in one step (`egress.Gateway.ApplyWithCredentials`),
   and then records the envelopes that these routes name (`credfetch.Store.Serve`).
3. It records the credentials of the revision for its fault list (`credfetch.Store.Activate`): when the MCP half of
   the revision is recorded as applied, or, in a copy with no MCP half, right after the egress apply. Both happen
   before the Report that carries the ack.

An envelope goes only when the newest State, the revision of the fault list and the installed routes no longer
name it. So it goes only after the copy installed a newer set of routes, also when the MCP half of a revision failed.
A request matches its route in one installed set and reads the credential of that set. When the envelope of that
set is already gone, a newer set is installed, and the gateway decides the request again with the newer set, as a
request that comes after the install (`egress.Gateway.serve`). The gateway decides one request at most 3 times,
and then refuses it with `credential_unavailable`.

When each fetch succeeds, a copy serves the routes of the old binding with the old credential until it holds the
new envelope, and then the routes of the new binding with the new credential. In that case no git request through
the gateway gets 503 `credential_unavailable` because of the change, on any copy. A request in flight keeps the
credential that it started with. A repository that only one binding allows gets `no_route` or `path_not_allowed`
from a copy while that copy serves the other binding. The spec `internal/cmd/koinongateway/bindingchange_test.go`
shows this with two copies, one of them slow to fetch the new envelope, and git requests during the whole change.

Limit: these cases still refuse git requests with 503 `credential_unavailable` during a change. Issue #1775 covers
them. _(Changed: a copy fetches again within the apply, a copy reports before its first fetch, and a mint that
fails keeps the previous credential on the routes that both bindings allow; see the [amendment of 2026-12-14
(#1775)](#amendment-2026-12-14-a-fetch-or-a-mint-that-fails-during-a-code-host-binding-change-1775) below.)_

- The fetch of the new envelope fails (koinon-api answers with an error). The copy records a fault, it also
  applies the revision, and the routes that name the new credential are refused until a later fetch succeeds (the
  copy tries again every 2 s). A spec in `bindingchange_test.go` shows this.
- The reconciler cannot mint or seal the token for the new scope. It publishes the new routes with no credential
  (`internal/reconciler/egressroutes.go:189-196`), so every repository of the agent is refused until a later pass
  seals the token.
- A copy that starts again fetches before its first Report. koinon-api answers `FailedPrecondition`
  (`internal/gateway/credentialroute/credentialroute.go:184`), and the copy refuses the routes until the retry 2 s
  later.

The copy does not send the old credential on the new routes, because a token is never sent to a host or a
repository that it was not minted for.

## Amendment 2026-12-09: the reasons of an egress upstream failure (#1785)

#1785, a slice of #1589. It changes the #1086 part A record of the egress routes (the marker there points here).
The maintainer accepted the design of #1589 on 2026-12-09. Its decision D5 says who sees the reason.

**The problem.** Before this amendment, each failure of the upstream leg gave one reason, `upstream_error`. A
refusal of the URL policy, a DNS failure, a connect timeout, a refused connection and a TLS failure looked the
same. An operator could not tell which setting to change.

**The reasons.** The set is fixed. `egress.UpstreamReason` maps the error of the upstream leg to one reason:

| Reason | Cause | How the gateway finds it |
|--------|-------|--------------------------|
| `upstream_policy` | The URL policy refused the host by name, or refused each address that the host resolves to. | `catalog.DialError` with the class `policy` |
| `upstream_dns` | The DNS lookup answered that the name does not exist (NXDOMAIN or no record), or gave no address. | `catalog.DialError` with the class `lookup` |
| `upstream_dns_temporary` | The DNS lookup gave no answer about the name: a timeout, SERVFAIL, another server failure (REFUSED, NOTIMP, FORMERR) or any other lookup error. | `catalog.DialError` with the class `lookup_temporary` |
| `upstream_connect_timeout` | The connection to an allowed address timed out. | a `*net.OpError` of the operation `dial` whose `Timeout()` is true |
| `upstream_refused` | The allowed address refused the connection. | `syscall.ECONNREFUSED` in the error chain |
| `upstream_tls` | The gateway could not verify the certificate of the upstream. | `*tls.CertificateVerificationError` in the error chain |
| `upstream_error` | Any other failure: for example a canceled request (also a cancel during the lookup, class `canceled`), a timeout after the connection, an unreachable host or network, another TLS failure, or a body that the gateway cannot scan. | none of the above |

**The address class.** The dialers of `catalog.URLPolicy` return a `*catalog.DialError`. It gives the class, the
address that the dialer refused or could not connect to, and `Internal`: the address is in a range that the policy
denies unless the platform allows it (private, loopback, link-local and the other special-purpose ranges).
`DialError` wraps the error that the dialer returned before, so its text does not change and `errors.As`,
`errors.Is` and `catalog.IsTemporary` find the wrapped error. `DialError` also passes on `Timeout()` and
`Temporary()` of the `net.Error` in its chain: net/http wraps a dial error in a `*url.Error`, whose `Timeout()`
asks only its direct cause, so a client still sees a dial timeout as a timeout. Two errors change: a lookup that
a cancel stops gives a wrapped `context.Canceled` and no longer a refusal of the name, and the refusal of a name
that does not resolve now wraps the lookup error (`catalog.InvalidError.Err`). A connect timeout to an internal address can come
from the NetworkPolicy of the gateway pod (`networkPolicy.gatewayEgressTo`). A timeout cannot prove this, because
the host can be down too. The connection test of #1787 uses the class to name the setting, with the word "likely".

**Who sees the reason.**

- An exact route (a route with a host) sends the reason in the `Koinon-Egress-Refusal` header of its 502.
- A host pattern route (`*.example.com` or `*`, ADR 0129) sends `upstream_error` for each upstream failure. With
  the detailed reason, an agent with `*` could find which names resolve to internal addresses
  (`upstream_policy`) and which names exist (`upstream_dns`). The header does not hide the time to the
  answer: on a pattern route, an agent can still tell an instant 502 (a refusal or a lookup failure) from a
  slow one (a connect timeout).
- The log line and the metric `koinon_gateway_egress_requests_total{class,reason}` keep the detailed reason for
  both kinds of route. The labels stay the fixed class and reason (ADR 0023): no host, org, agent or run. Each
  new reason has a series from the start.
- The probe of the connection test (#1787) will use `UpstreamReason` too.

**What stays.** The status of an upstream failure stays 502, and the body text of the 502 does not change. A dialer that
is not the URL policy dialer (a test stand-in) still gives `upstream_connect_timeout`, `upstream_refused` and
`upstream_tls` from the errors of the Go standard library, and `upstream_error` for the rest.

**Prior art.** Envoy gives each failed request a fixed response flag in its access log: `UF` (upstream
connection failure), `UH` (no healthy upstream), `URX` (retry limit), `DF` (DNS resolution failed)
([`utility.h`](https://github.com/envoyproxy/envoy/blob/b2239adaf1fd3a69f217006e1a500f26467efb06/source/common/stream_info/utility.h#L80-L104)).
It gives the reason of a TLS failure in the operator `UPSTREAM_TRANSPORT_FAILURE_REASON`. Envoy does not tell a
connect timeout from a refused connection: both are `UF`. Koinon tells them apart, because for an internal
address a timeout points to a NetworkPolicy. Squid has a fixed error type per class: `ERR_ACCESS_DENIED`,
`ERR_CONNECT_FAIL`, `ERR_SECURE_CONNECT_FAIL`, `ERR_DNS_FAIL`
([`forward.h`](https://github.com/squid-cache/squid/blob/76d813169215a82dea60b8a0820d0b100120263e/src/error/forward.h#L18-L35)).
The Go standard library (go1.27.4) has a type or a value for each class that this amendment uses:
`net.DNSError` (`IsNotFound`, `IsTimeout`, `IsTemporary`), `net.OpError.Timeout`, `syscall.ECONNREFUSED` and
`tls.CertificateVerificationError`. Envoy and Squid show the class to the operator. Koinon also shows it to the
guest, but only on an exact route.

## Amendment 2026-12-09: the CA bundle of a connection on the egress routes (#1786)

#1786, a slice of #1589. It changes the #1086 part C2 record of the egress listener (the marker there points
here). The maintainer accepted the design of #1589 on 2026-12-09 (decision D4). The code-host side is in
[ADR 0062, amendment of 2026-12-09](0062-code-host-connectors.md#amendment-2026-12-09-the-ca-bundle-on-the-gateway-egress-path-1786).

**The problem.** The egress listener verified every upstream with one root pool: the system roots and
`--egress-ca-file` (`gateway.mcp.koinon.egress.caBundle`). An org admin cannot set that file. So a forge that a
private CA signs, with the CA in the CA bundle of its connection (ADR 0062 decision 3), failed with 502
`upstream_tls` through the gateway.

**The decision.**

- A route has an optional CA bundle (`route.Route.CABundle`): PEM certificates, public data, not a secret.
  `route.Compile` takes it on an exact-host allow route of an org only. It refuses the bundle on a host pattern
  route (`*.example.com` or `*`), on a platform route, on a deny route and on a block route. So the bundle of one
  connection never widens the roots of a pattern or of another org. `route.Compile` does not parse the bundle.
- The reconciler puts the CA bundle of the connection's site on the forge allow routes of the agent
  (`EgressRoutes`). Registry and deny routes carry none. When the stored bundle does not parse, the reconciler
  does not send it: it keeps the forge routes and puts a value in their place that `codehost.ParseCABundle`
  refuses, so the gateway closes these routes. The routes are not left out, for the same reason as below.
- The State carries each bundle one time (add-only fields): `EgressState.ca_bundles` holds the PEM and its name
  `sha256:<hex>`, and `EgressRoute.ca_bundle_hash` names it. When the message does not hold the bundle of a
  route, or the bundle does not have its hash, `staterev.Decode` keeps the route and puts a value in place of
  the bundle that `codehost.ParseCABundle` refuses. It returns an error that names the route. So the gateway
  closes the route with 503 `ca_bundle_unavailable` (below). The route is not left out: an exact route settles
  its host (ADR 0129 decision 3), so a host pattern route of the same agent, such as `*`, does not serve that
  host in its place. koinon-gateway counts the error as a failed apply of the egress half.
- koinon-gateway verifies a route with a bundle with the system roots, plus `--egress-ca-file`, plus the bundle.
  A route without a bundle uses the platform roots, as before.
- The gateway keeps one transport per bundle hash, and only for the bundles that the installed set names. It
  closes the idle connections of a transport that the new set does not name. A connection in flight on that
  transport ends when its request ends; the transport closes it after its idle timeout.
- The transports are part of the installed set, with the route table and the credentials. The rules of the
  amendment of 2026-12-09 (#1404) apply to the transport as to the credential: in each decision round of
  `egress.Gateway.serve`, the request reads the set one time and takes its route, its credential and its
  transport from that set. When the round decides the request again with a newer set, it takes all three from
  the newer set. So a set never pairs a route with the roots of another set. The gateway decides one request at
  most 3 times. A request that is in flight keeps its transport.
- The gateway checks the bundle with `codehost.ParseCABundle`, the parser that koinon-api and the reconciler
  also use: at most 256 KiB, PEM `CERTIFICATE` blocks only, at least one, and each block parses as an X.509
  certificate. A bundle that fails closes only the routes that name it: the gateway refuses them with 503
  `ca_bundle_unavailable`, as it refuses a route whose credential it does not hold. Other routes and other orgs
  are still served. The gateway reports the fault: the error names the route and a prefix of the bundle hash,
  and koinon-gateway counts it as a failed apply. No log line and no error holds the bundle.
- The apply metric (`koinon_gateway_state_revisions_applied_total`, `half="egress"`) counts the egress half of a
  revision, not each org. So the bundle fault of one org makes the egress apply of the full revision count as
  `result="failed"`, while the routes of other orgs are served. Operators must
  read a failed egress apply with this in mind, and find the org in the error of the log line.

**What stays.** The fixed reasons of the amendment of 2026-12-09 (#1785) do not change: a route whose roots do
not verify the host gives 502 `upstream_tls` on an exact route. The sandbox `http.sslCAInfo` file is kept for
the OpenShell driver only (ADR 0062, amendment of 2026-12-09).

**Prior art.** Each of these sets the trust of an upstream per upstream, not per proxy:

- Envoy sets `trusted_ca` in the `CertificateValidationContext` of the `UpstreamTlsContext` of each cluster
  ([`common.proto`](https://github.com/envoyproxy/envoy/blob/f973f9df2d080ed25932fcbccdf7bdd897af4fb5/api/envoy/extensions/transport_sockets/tls/v3/common.proto#L464-L512),
  [`cluster.proto`](https://github.com/envoyproxy/envoy/blob/f973f9df2d080ed25932fcbccdf7bdd897af4fb5/api/envoy/config/cluster/v3/cluster.proto#L1223-L1228)).
  An inline `trusted_ca` gets a name "generated from a hash of its `trusted_ca` data", as Koinon names a bundle by
  its hash.
- Istio sets `caCertificates` in the `ClientTLSSettings` of a `DestinationRule`, per host
  ([`destination_rule.proto`](https://github.com/istio/api/blob/d3422e9dbb9a57a778f81eab06baa6b5966526c7/networking/v1alpha3/destination_rule.proto#L1073-L1079)).
- Argo CD sets a TLS certificate per repository server: "TLS certificates are configured on a per-server, not on
  a per-repository basis"
  ([private-repositories.md](https://github.com/argoproj/argo-cd/blob/09e82c707728c46aa87191713a6051a0c44ec7b9/docs/user-guide/private-repositories.md#L322-L334)).
- Koinon's MCP gateway sets a CA bundle per MCP target (`internal/mcpgateway/upstream.go`, `caTransport`).

What differs: in Envoy, Istio and the MCP gateway the bundle replaces the system roots. Here it adds to them, as
koinon-api does with the same bundle (`codehost.CertPool`), so a forge behind a public CA keeps working when a
bundle is set.

## Amendment 2026-12-09: the connection test on the egress upstream leg (#1787)

#1787, a slice of #1589. It changes the #1086 part C2 record of the egress listener, in [Decision](#decision)
(the marker there points here). It uses the reasons of the amendment of 2026-12-09 (#1785) and the CA bundle of
the amendment of 2026-12-09 (#1786).

**The problem.** The connection test ran only from koinon-api. The network of koinon-api can differ from the
network of the gateway pod: the gateway has its own NetworkPolicy (`networkPolicy.gatewayEgressTo`) and its own
URL policy (`egress.allowedInternalHosts`). So a test could pass while git failed for every agent.

**The decision.**

- `egress.Gateway.Probe` tests one code host on the upstream leg of the egress routes, as an agent reaches it. It
  uses the transport of an exact route, the same dialer, the same URL policy and the same roots, plus the CA
  bundle of the connection. It sends one `GET /` to the host, with no credential and no guest header. It does
  not follow a redirect. It reads the status line only and never reads the body. The probe takes at most 20 s.
- The probe takes an exact host only. A host pattern, an IP literal, or a host with a port, a path or userinfo
  is refused (400 `bad_request`). A held or a draining gateway refuses the probe (503 `held` or `draining`), as it refuses an
  agent's request.
- The probe returns a fixed reason: `reached` with the HTTP status of the host, or one reason of the amendment of
  2026-12-09 (#1785), or `ca_bundle_unavailable`. It also returns whether the dialer refused or could not reach
  an internal address. The probe returns no host text, no header and no body of the upstream.
- koinon-gateway serves the probe as `POST /internal/egress-probe` on its main listener, only with the egress
  listener. The egress port keeps one caller, atenet-egress (ADR 0120 item 8). The body is JSON (`host`, `port`
  and `caBundle`), at most 260 KiB. The answer is JSON (`reason`, `status` and `internal`).
- The route takes the platform probe key, as `Authorization: Bearer`. The ensure-secrets hook Job makes the key
  (a `hashed-token` Secret): key `token`, and key `token.sha256`, its hash. koinon-api mounts only `token`.
  koinon-gateway mounts only `token.sha256`, so the gateway never holds the key. The gateway compares the hash of
  the presented key in constant time, before it reads the body. The key has no org scope: koinon-api logs the
  org and the connection of each probe.
- The NetworkPolicy does not change. The main listener admits Koinon's own pods, koinon-api among them, and, on
  Substrate, atenet-egress, which sends the agents' MCP calls. The probe key is the fence between them: a request
  from atenet-egress carries an actor JWT, never the probe key, so the route answers it 401. The route checks the
  key before the method and before the body, so a caller without the key learns nothing.
- koinon-api adds a `gateway` check after the provider's checks (`--gateway-egress-probe-url` and
  `--gateway-egress-probe-key-file`). A failure on the gateway path fails the check, so the connection is
  `failing`, as git fails for an agent. Each failure names what to change: a URL policy refusal names
  `egress.allowedInternalHosts`; a connect timeout to an internal address names `networkPolicy.gatewayEgressTo`
  as the likely cause; a refused connection to an internal address says that the host refused it and also names
  `networkPolicy.gatewayEgressTo`; a TLS failure names the CA bundle of the connection.
- When koinon-api has a probe URL, a connection whose base URL names an IP address fails the `gateway` check,
  and koinon-api does not ask the gateway. The egress routes of agents take a host name only, so git fails for
  every agent of that connection that goes through the gateway. The message says to set a host name. Without a
  probe URL the install may have no gateway path, so the check gives the warning below.
- A gateway that does not run the probe (no probe URL, no answer, or a 5xx answer) gives a warning, not a
  failure. When the host resolves, from koinon-api, to an internal address, the warning names both settings. It
  names the class of the address, as the URL policy does, never the address.
  `CheckResult` gets an add-only `warning` field. A warning check has `ok` set, so a warning never makes a
  connection failing.

**What stays.** The agent's egress path, its routes and its reasons do not change. A probe never sends a
credential: the provider's checks still test the credential and the repositories.

**Prior art.** The test runs in the component that does the real transfer:

- Argo CD: the API server does not test a repository itself. It calls `TestRepository` of the repo-server, which
  also fetches for real, with the proxy of the repository
  ([`repository.go`](https://github.com/argoproj/argo-cd/blob/09e82c707728c46aa87191713a6051a0c44ec7b9/server/repository/repository.go#L779-L786)).
- Flux: the source-controller, which fetches, also reports the result (`Ready=False`)
  ([`gitrepositories.md`](https://github.com/fluxcd/source-controller/blob/bfa6875df592772c9033d73d2233cd807ad11e47/docs/spec/v1/gitrepositories.md#L160-L205)).
- Istio: the egress gateway task checks the route with one real request through the egress gateway. A
  NetworkPolicy that blocks the path shows as a connect timeout
  ([egress gateway task](https://github.com/istio/istio.io/blob/449d05a7ba4f933ada6ba2a90a4dae78268adc07/content/en/docs/tasks/traffic-management/egress/egress-gateway/index.md#L845-L870)).

What differs: in Koinon the gateway holds the credential and koinon-api must never get it. So the gateway sends no
credential on the probe and returns a fixed reason only. The Kubernetes documentation does not say whether a
NetworkPolicy drops or refuses a packet, so the check says "likely" for a timeout and names the setting for a
refusal too.

## Amendment 2026-12-10: the passport signing keys (#1746)

- Status: **Accepted** (2026-12-10), with the ADR 0073 amendment of 2026-12-10.
- [The ADR 0073 amendment of 2026-12-10](0073-agent-passport.md#amendment-2026-12-10-the-issuer-the-signing-keys-and-the-token-service-1746)
  (P1 and P2) has the full decision. This note records what
  it changes here. The markers at step 2 (decision 5) and at decision 12 point here.

1. **Decision 12 covers the passport signing keys.** koinon-gateway makes each passport key pair and seals the
   private key to its own gateway key (envelope v2), as it seals the sign-in tokens it redeems (ADR 0096 A6). The
   envelope is in its own table (`passport_signing_keys`), as a `GatewayOnly` column of the sealed-column registry
   (ADR 0131). Only koinon-gateway makes, opens and uses it. The gateway role writes the table only through a store
   function and a rotate function. `koinon_app` has SELECT on the public columns and may only set a key to
   `revoked`; the migration revokes its other rights, as for `gateway_recipient_keys` (12.3). The custody report
   of 12.3 applies to it: gateway-only on `openbao` and `awskms`, none on `local`.
2. **A gateway key rotation rotates the passport key.** The re-seal of 12.4 walks every `GatewayOnly` column of the
   sealed-column registry except the `Install` columns (ADR 0131, amendment of 2026-12-10, item 3). The passport key
   column is an `Install` column, so a passport key is not re-sealed. When the `active` gateway key changes, the gateway makes a new passport key sealed
   to it, and the old passport key retires by the schedule of ADR 0073 (P1.7). `gateway_recipient_key_in_use` counts
   the passport envelopes, so a gateway key cannot retire while a published passport key is sealed to it. After a
   leak of a gateway key, the operator also runs `koinon-api keys passport-rotate --emergency`. The scheduled
   rotation keeps the old passport key signing for up to 24 hours more, and the leaked gateway key opens it.
3. **Step 2: who signs.** The token service stays in koinon-api. It checks a mint, writes the mint row and builds
   the claims. koinon-gateway asks for them on the internal listener of the State stream, with the projected token
   of its pod, checks them and signs them with its `current` key. So the passport never exists in koinon-api, and
   there is no koinon-api call for each message: the gateway keeps a passport for each run, audience and scope, and
   asks again at 75 % of its lifetime. Each gateway copy reads the key table every 10 seconds. When its `current`
   passport key changed (after an emergency rotation, for example), it drops every cached passport. The State
   carries nothing for this.
4. **What stays.** The passport check runs in the gateway as a library (step 2, placement). The scrub by shape of
   12.5 does not change.

**Why.** The passport is a credential for each receiver that trusts it. Decision 5 keeps such credentials out of
the internet-facing koinon-api, and decision 12 already has a key that only the gateway opens. A key under the KEK
would be open to koinon-api and to the reconciler, and a key table that `koinon_app` can write would let
koinon-api, the reconciler or koinon-agentd add a public key of their own. The gain is protection from key theft:
a compromised koinon-api never holds a private passport key, so the forgery stops when the compromise ends.
koinon-api stays trusted for the claims. It builds them, answers the mint calls and serves the discovery document
and the JWK set, so while it is compromised it can make outside receivers accept a forged passport. Koinon's own
verifier reads the key table, so a key that only koinon-api publishes does not fool it. The maintainer decides if
this residual risk is accepted (ADR 0073 P1, residual risks).

## Amendment 2026-12-10: progress notifications of a tool call (#1744)

#1744, part of #1334. It changes two rules of decision 14 (the markers there point here): "v0.1 sends no progress
notifications" and the bound on the write of each reply. The maintainer chose this design on 2026-12-08: an event
stream only for a call that asks for progress.

**The problem.** The gateway answered every request with one JSON reply. It sent no progress notification of a
tool call to the agent. In the load suite's long-stream scenario, 0 of 3840 notifications arrived through
koinon-gateway. An agent that shows the progress of a long call, or that keeps a call alive on progress, got
nothing until the reply.

**The rule.**

- **The reply type, per request.** A `tools/call` whose `_meta` has a `progressToken` gets a `text/event-stream`
  reply. The token is a JSON string or a JSON integer of at most 256 bytes. Every other request gets one JSON reply,
  as before: a call without a token, a call with a token of another form, a batch and every other method. The Go
  SDK sets the reply type for a handler, not for a request (`StreamableHTTPOptions.JSONResponse`). So the gateway
  has two SDK handlers, one of each type, and reads the body first to choose. It reads only the body of a `POST`
  with `Content-Type: application/json`, and decodes it only when it holds the word `progressToken`. The body read
  has the SDK's own limit (4 MiB), and the SDK then reads the same bytes.
- **The gateway's own token upstream.** Upstream sessions are shared by the calls of one agent on one target. Two
  calls of that agent can use the same token, as most clients count their tokens from 1. So the gateway sends its
  own token for each upstream call (`koinon-` and 128 random bits) and maps it back to the agent's token. The
  maintainer chose the gateway's own token only, never the agent's
  ([decision](https://github.com/stateracloud/koinon/issues/1744#issuecomment-7587189247)). The map entry goes when
  the upstream call ends, also when the agent cancels the call or the call times out. A notification counts only on the upstream connection of its call, so a
  target cannot reach the call of another session with a token it learned. The agent's `_meta` does not go
  upstream: the guard does not check it, and it can carry Koinon's own IDs (an approval ID, ADR 0073 decision 13).
- **The leak guard.** The guard judges each progress notification on the wire, as every other upstream message
  (decision 5); a refused one stops there. The gateway first finds the call of the notification and gives the
  guard the tool of that call (`Message.Tool`). The guard then judges the notification as a result of that tool
  (`Guard.CheckProgress`, on the path of `CheckResult`): it sets the legs that a result of the tool sets
  (untrusted input, private data; ADR 0091 decision 4) and records the fingerprints of the message. It does not
  close the call; only the result does, so the call stays open in the ledger of unseen replies until then. A
  notification that goes to no call gets no tool, sets no leg, and reaches no agent. The text of the `message` is
  then scrubbed with the credential values and shapes of the agent's org, as a tool result is (decision 12,
  #1174). The agent gets the progress, the total and the scrubbed message, with its own token. The upstream's
  `_meta` of the notification stays out.
- **The rate limit and the size.** One call forwards a burst of 10 notifications, then 10 a second. The rest is
  dropped. A progress bar does not need more, and a target cannot use progress to flood an agent. The rate limit
  comes before the guard, so a flood costs the guard no more than the rate. The message is cut to 1 KiB, on a
  UTF-8 boundary. The scrub reads only the first 1 KiB plus the longest form of a recorded value, so every value
  that starts in the kept part is matched whole. A value replaced by the mask makes the text shorter and can pull
  a part of a value that this first cut split into the kept part, so the gateway drops that many bytes from the
  end before the last cut. A passport is scrubbed by its shape, and the shape needs the dot after the payload: a
  passport that the first cut split before that dot is not matched. Such a passport ends the scrubbed text, so the
  gateway also drops the text from the point where it may begin. Each call has a queue of 10 notifications; when
  the agent does not take them in time, a new one is dropped. So the progress of one call holds at most about
  10 KiB. The counter `koinon_gateway_mcp_progress_dropped_total{reason}` counts each progress notification that the
  gateway inspects and does not give to the agent: `rate`, `queue`, `no_call` (a late notification, or a token that
  no call on the connection has) and `guard` (the guard refused it). It has no org label (ADR 0023). A notification
  that a full inspection queue drops is counted before its method is read, in
  `koinon_gateway_mcp_notifications_dropped_total`.
- **The order.** A target sends the progress of a call before the call's result. The gateway keeps that order: a
  result waits until the gateway is done with the notifications that the target sent before it, so the guard
  judges them before the result that closes the call. The queue of the call is written to the agent before the
  reply.
- **The write bound of a streamed reply.** A JSON reply keeps the bound of decision 14: from its first byte to its
  last, at most `ReplyWriteTimeout` (30 s). A streamed reply writes while its call runs, so that bound would cut a
  call that streams longer than 30 s. A streamed reply has a deadline of `ReplyWriteTimeout` for each write (each
  event and each keep-alive comment), and in total at most two call timeouts and one write bound from the start of
  the request: the approval wait, the upstream call and the last write. With the defaults that is 4 min 30 s, the
  default drain (270 s). The SDK writes a keep-alive comment after 30 s without an event, so an agent that stops
  reading is cut at the latest about 60 s after its last read. A cut ends the agent's request and the call: the
  gateway cancels the upstream call and frees the call's slot.
- **The caps.** A streamed call holds its slot of the per-org and per-pod caps until its stream ends or the write
  bound cuts it, as a JSON reply does. A call over a cap gets its refusal on the stream.

**What stays.** The gateway stays stateless: there is still no `notifications/tools/list_changed` (decision 14).
Progress of a call is the only server message that reaches the agent; sampling and elicitation stay refused. A
call without a progress token has one time limit, so the OpenCode request timeout stays at 270 s.

**Prior art.**

- Docker MCP Gateway keeps one upstream client for each server and agent session
  ([`clientpool.go`](https://github.com/docker/mcp-gateway/blob/4b5180c5ba8e1b456c53b36b7f90f17964131a16/pkg/gateway/clientpool.go#L22-L25)).
  It passes the agent's whole `_meta` to the upstream call
  ([`handlers.go`](https://github.com/docker/mcp-gateway/blob/4b5180c5ba8e1b456c53b36b7f90f17964131a16/pkg/gateway/handlers.go#L127-L131)),
  and its progress handler sends each notification unchanged to the agent's session
  ([`mcp_client.go`](https://github.com/docker/mcp-gateway/blob/4b5180c5ba8e1b456c53b36b7f90f17964131a16/pkg/mcp/mcp_client.go#L49-L53)).
  Its HTTP handler uses the SDK defaults, so every reply is an event stream
  ([`transport.go`](https://github.com/docker/mcp-gateway/blob/4b5180c5ba8e1b456c53b36b7f90f17964131a16/pkg/gateway/transport.go#L59-L61)).
- agentgateway relays each agent session to its own upstream sessions. It sends the agent's request with its
  `_meta` upstream and gives the upstream messages back as an event stream with keep-alive
  ([`handler.rs`](https://github.com/agentgateway/agentgateway/blob/92f45e310372385c66351db92a1ea3fb5c5076e2/crates/agentgateway/src/mcp/handler.rs#L1551-L1615),
  [`session.rs`](https://github.com/agentgateway/agentgateway/blob/92f45e310372385c66351db92a1ea3fb5c5076e2/crates/agentgateway/src/mcp/session.rs#L1253-L1275)).
- AWS AgentCore Gateway (closed source) makes streaming an option of the gateway. With it on, a request that
  accepts `text/event-stream` gets an event stream; any other request gets one JSON reply and no progress
  ([sample README](https://github.com/awslabs/agentcore-samples/blob/7f87d25364b0efabf0f615bdf39bb796d415a6cd/01-features/07-centralize-and-govern-your-ai-infrastructure/01-gateway/01-attach-targets/mcp/mcp-servers/03-streaming/README.md#L9-L31)).

What differs: Docker and agentgateway do not share an upstream session between agent sessions, so they pass the
agent's token unchanged. Koinon shares one per target and agent, so it maps the token. Koinon does not choose by
`Accept`, as AgentCore does: the Go SDK needs every client to accept both types, so the header does not tell them
apart. None of the three sources sets a write deadline for each event or a rate limit for progress.

## Amendment 2026-12-11: the budget share of each model path copy (#1778)

#1778. It changes the budget stop of step 2 (decision 5) and the bound that decision 4 states (the markers there
point here). It also carries the note of #1782 on decision 10 and on the Alternatives table. The maintainer chose
this design on 2026-12-10: share per copy.

**The problem.** The ledger pushes one net amount for each agent to every copy of the model path. Each copy keeps
its spend counters in memory and counted against the full net amount. Until the ledger read the spend and pushed
a new net amount, N copies together could serve N times the net amount. The stated bound ("one in-flight
response per concurrent call") left out the copy count. The chart runs 2 copies by default.

**The rule.**

1. **Each copy enforces its share.** A copy refuses a key once its counter reaches its share of the key's limit:
   the net amount divided by the number of copies, rounded down to the smallest unit of `money.USD` (10^-12 USD)
   (`gateway.Limit.Share`). The shares of all copies together are never more than the net amount. A zero amount
   still refuses every call. There is no shared store and no extra call on the request path.
2. **A copy is told the number of copies.** koinon-gateway takes it from `--model-copies`, which the model path
   needs. A value below 1 stops the start. The chart sets it from `gateway.model.koinon.replicas`, the value that
   also sets the Deployment's replica count.
3. **The bound.** For all copies together, a limit is overshot by at most one in-flight response per concurrent
   call, on any copy, while the copies that serve are at most the number the copies are told. The restart rule of
   decision 5 is unchanged: a copy that starts counts from zero until the ledger pushes a new net amount. A new
   copy in a rollout is such a start. The call reservation of step 3 removes that overshoot. A change of
   `replicas` itself rolls out with `maxSurge`, so old copies (told the old number) and new copies (told the new
   number) serve side by side for a short time. During that time the copies together can serve more than the
   net amount: when the number goes from 2 to 3, about the net amount times (1 + 2/3).
4. **No autoscaler.** The share uses the configured number, not the copies that run. With fewer copies than the
   number, the copies only refuse early. With more, each still enforces its share, and the copies together can
   serve more than the net amount: up to the real count divided by the configured number, times the net amount.
   So the chart has no autoscaler for the model path, and its values take none. Scale the model path only with
   `gateway.model.koinon.replicas`. Do not scale the Deployment by hand.
5. **A spent share is not a final refusal.** A copy whose share is spent, while its counter has not reached the
   whole net amount, answers 429 `budget_exceeded` without the do-not-retry marker (`x-should-retry: false`). Its
   `Retry-After` is the ledger's push interval: the reconciler's resync interval (`reconciler.resyncInterval`,
   30 s by default), which the chart passes as `--budget-push-interval`, or the time until the window ends if
   that is shorter. The next push gives each copy its share of the new remainder. Only a copy whose counter
   has reached the whole net amount sends the final refusal: the marker, and the wait until the window ends.
   With one copy the share is the whole amount, so every refusal is final, as before. With more copies, the
   final refusal comes when the ledger pushes a net amount of zero (or when the in-flight responses of one copy
   took its counter to the whole amount). The error type and code stay `budget_exceeded`. Only the message
   differs: it says that the share of this copy is spent, and calls it a temporary rate limit.
   koinon-agentd reads a 429 from the gateway as a throttle, and checks the ledger before it stops the run
   on the budget (`internal/agentd/budgetstop.go`). The ledger has not reached the limit, so the run is not
   stopped on the budget: the refusal is retried after its `Retry-After`, which is less than the longest wait
   that koinon-agentd accepts (one minute by default). The OpenCode retry plugin retries a 429 without the
   marker in the same way. When the retries run out before the next push, the run fails as throttled, not as
   stopped on the budget.
   So the push interval must be from 1 s to 1 min. The gateway refuses a wait below 1 s and does not start, and
   koinon-agentd (`MaxRetryAfter`) and the OpenCode plugin (`maxRetryAfterMs`) do not wait longer than 1 min, so a
   longer wait ends the run as throttled at once. With more than one copy, the chart refuses to render with a
   `reconciler.resyncInterval` outside this range. It takes whole seconds (`45s`) or whole minutes (`1m`) only,
   because Helm has no duration parser. An unset value or 0 is the reconciler's default, 30 s, and the chart
   passes that.

**The cost.** A copy refuses a key once its own share is spent, also when another copy still has room. A
Kubernetes Service balances connections, not calls, so the calls of one agent can go mostly to one copy. Such an
agent gets about the net amount divided by the number of copies before each push of the ledger. The refusal is
not final (rule 5): it is a 429 `budget_exceeded` without the do-not-retry marker, with a wait of the push
interval. The next push of the ledger gives each copy its share of the new remainder, so the agent can spend
again after it. The final refusal comes only when the whole net amount is spent.

**Why not the other options.**

- **One shared counter** (Redis, or a row in Postgres on every call). Every call then waits for the store, and the
  store is one more thing that can fail. The Alternatives table already refuses Redis for budget counters. Step 3
  moves the budget into the ledger with the call reservation.
- **Learn the number of copies from the copies that run.** koinon-api knows the copies from their State reports.
  A copy that starts would then change the share of the others, and a copy that has not reported yet would still
  count the full amount. Not done now. The configured number is simple and safe while no autoscaler runs.
- **Leave the overshoot and document it.** The issue asked for a bound that holds. With a share, it holds.

**Prior art** (sources read on 2026-12-11).

- LiteLLM 1.115.0 reserves the estimated cost of a call before the call and settles it after the call
  ([`budget_reservation.py`](https://github.com/BerriAI/litellm/blob/9dd5f047025902bd414d0088869f3ef81dd8d513/litellm/proxy/spend_tracking/budget_reservation.py#L269-L290)).
  The spend counters are in Redis, shared by every worker, with a copy in memory that answers only when Redis
  cannot
  ([`spend_counters/__init__.py`](https://github.com/BerriAI/litellm/blob/9dd5f047025902bd414d0088869f3ef81dd8d513/litellm/redis/stores/spend_counters/__init__.py#L70-L72)).
- Kong 3.10's open-source rate-limiting plugin has the policies `local` (the default, one counter for each node),
  `cluster` (the database) and `redis`
  ([`schema.lua`](https://github.com/Kong/kong/blob/e329db8a35cce33dd88c74ca08dcd9bc8b8ed137/kong/plugins/rate-limiting/schema.lua#L49-L70)).
  The source of Kong's AI rate-limiting plugin is not public, so it was not read.
- agentgateway keeps its local rate limits in buckets "local to one proxy instance"
  ([`localratelimit.rs`](https://github.com/agentgateway/agentgateway/blob/8e37da19b7fbc43d859cb226e1d6ec217b2f4eda/crates/agentgateway/src/http/localratelimit.rs#L50-L54)).
  A token limit takes the request's input tokens before the call and adds the output tokens after it
  ([`localratelimit.rs`](https://github.com/agentgateway/agentgateway/blob/8e37da19b7fbc43d859cb226e1d6ec217b2f4eda/crates/agentgateway/src/http/localratelimit.rs#L232-L253)).
  Its remote rate limit counts tokens only when the request completes
  ([`remoteratelimit.rs`](https://github.com/agentgateway/agentgateway/blob/8e37da19b7fbc43d859cb226e1d6ec217b2f4eda/crates/agentgateway/src/http/remoteratelimit.rs#L83-L87)).
- Envoy's local rate limit is for each process by default. With `local_cluster_rate_limit`, it divides each
  token bucket evenly across the current members of the local cluster
  ([`local_rate_limit_filter.rst`](https://github.com/envoyproxy/envoy/blob/2b376d44895b373f86221f1b1c8943e89deb5f61/docs/root/configuration/http/http_filters/local_rate_limit_filter.rst#L54-L65)).
  Its global rate limit calls a rate limit service for each request, or asks a quota service for a share of the
  limit ([`global_rate_limiting.rst`](https://github.com/envoyproxy/envoy/blob/2b376d44895b373f86221f1b1c8943e89deb5f61/docs/root/intro/arch_overview/other_features/global_rate_limiting.rst#L13-L18)).

What Koinon borrows: Envoy's even division of one limit across the copies. What differs: Envoy reads the members
from its cluster, and Koinon uses the configured number (above). Koinon keeps no shared counter, unlike LiteLLM
and Kong's `cluster` and `redis` policies: the ledger in Postgres stays the one record of spend.

**Note on decision 10 (#1782).** Decision 10 says that none of the platform gateways documents a budget
reservation before the call. That is no longer true for all of them. LiteLLM 1.115.0 reserves before the call
(above). agentgateway takes the input tokens of a call before the call, but in a rate limit for each copy, not in a
budget. The conclusion of decision 10 still holds. None of these products shows every MCP message to an outside
checker, and LiteLLM's reservation needs a Redis store that its copies share, which Koinon does not run.

**What changes.**

- `internal/gateway`: `Limit.Share`; the `Limit` comment states the bound for all copies.
- `internal/modelgateway`: `Options.Copies` and `Options.PushInterval`; each copy counts against its share, and a
  spent share gets a refusal that is not final (`budget.go`, `handler.go`).
- `internal/cmd/koinongateway`: `--model-copies`, needed with `--model-path`, at least 1;
  `--budget-push-interval`, needed with more than one copy, at least 1 s.
- The chart passes `--model-copies` from `gateway.model.koinon.replicas` and `--budget-push-interval` from
  `reconciler.resyncInterval`, and refuses an interval outside 1 s to 1 min (rule 5).
- ADR 0132 and `docs/dev/load-tests.md` state the bound with the copies.

## Amendment 2026-12-13: a circuit breaker per org and provider entry, no retry, no fallback (#1780)

- Status: **Accepted** (2026-12-13). Decisions of the maintainer, 2026-12-10 and 2026-12-13, on #1780.
- It changes four places above, and their markers point here: the order of the steps (decision 1, v0.3), the
  "Runaway calls" row of the table of jobs (decision 1), the pass-through proxy of step 2 (decision 5), and the
  scope and the "Runaway calls" item of step 3 (decision 6). It also changes the "Per-key request rate limits"
  row of the alternatives. It records a change in ADR 0030 and ADR 0056; their markers point here.

1. **No retry and no fallback in koinon-gateway.** The model path never repeats a call, and never sends it to
   another provider or model. ADR 0056 (amendment of 2026-10-31, point 3) stays: one layer retries a model call,
   and that layer is agentd, or the harness on Koinon's policy. The gateway passes the provider's status and
   `Retry-After` through. Only the gateway's own refusals carry the do-not-retry marker. The breaker's answer
   (item 4) is not such a refusal: a retry after its `Retry-After` is useful, so it carries no marker.
2. **One breaker for each provider entry of each org.** The key is the org and the name of the provider entry
   (`gateway.Provider.Org` and `.Name`; the name is unique in the org). Two orgs that use the same provider have
   two breakers: an org's key, quota or account says nothing about another org's. The breaker lives in
   `internal/modelgateway` (`breaker.go`). Each copy of koinon-gateway keeps its breakers in memory, and each
   copy has its own: there is no shared store (the "no Redis" rule of step 3). With N copies, a failing provider
   gets at most 5 failed calls from each copy before that copy opens, and at most one probe from each copy in
   each period. Only an applied config makes breakers: one for each of its provider entries, before the config
   serves a call. A call never makes one. An applied config that removes a provider entry, or changes its base
   URL, drops its breaker, so a fixed entry starts closed.
3. **What counts.** The gateway decides at the response head:
   - A failure: a head with a 5xx status (529 included), or no head at all. Go's `httputil.ReverseProxy` calls
     its error handler only before it writes a response head. Without a cancel of the client, the transport
     then had a connect error (connection refused, DNS), a TLS handshake error, or a connection that was reset
     or closed before the head arrived (`ECONNRESET`, `EOF`, an HTTP/2 stream reset). That is the
     "reset before headers" case.
   - A failure also: no response head within 30 seconds of the call (the head time limit, decision of the
     maintainer, 2026-12-13). The gateway records the failure at 30 seconds and does not cancel the call: the
     request to the provider goes on, and the client gets what the provider sends. A head that comes later
     does not undo the failure, and a later 2xx head does not set the count to zero. A timer for each call
     (`Options.AfterFunc`, on the clock of `Options.Now`) does this. Each response head stops it, a head that
     counts nothing too: a 4xx or a 429 with a body that takes more than 30 seconds is not a failure.
   - A success: a 2xx head within the 30 seconds. It sets the count of failures to zero.
   - Nothing: a 4xx, a 429, a redirect, and a call the client canceled (the request context ended). These do
     not count, and they do not set the count to zero.
   - What happens after the head never counts, and the gateway never repeats or changes it. A stream that
     started and then broke reaches the client as it came, cut. An error event in a stream after a 2xx head,
     for example an in-stream `overloaded_error`, does not count as a failure. It also sets nothing to zero
     beyond what the 2xx head already did. A later issue may make such events count. The usage record and
     the charge of the cut stay as before (decision 5).
   - The head time limit and long calls that are not streamed: a provider sends the head of a streamed call
     at once, but the head of a call that is not streamed only when the whole answer is ready. Such a call
     that takes more than 30 seconds counts as a failure, and 5 of them in a row open the breaker, although
     the provider is healthy. OpenCode, the harness that agentd runs, always streams its model calls (OpenCode
     2.2.6 sets `stream: true` for the chat completions, messages and responses protocols). The one caller in
     Koinon that does not stream is the model check (`internal/modelcheck`, `GatewayChat`): it sends
     `"stream": false` with `max_tokens` 200 on the chat completions and messages routes, and
     `max_output_tokens` 4096 on the responses route for reasoning models, with a time limit of 60 seconds.
     A model check of a slow reasoning model can thus take more than 30 seconds and count as a failure.
     _(Changed 2026-12-13, #1889: the model check now sends `"stream": true` on all three routes and reads the
     reply as a stream, so the gateway sees its head at once. Every Koinon caller of the model path now
     streams, and a slow model check does not count as a failure.)_
4. **Open.** After 5 failures in a row the breaker opens for 30 seconds. While it is open, the gateway answers
   every call to that provider entry itself, and does not call the provider:
   - status 503, `Content-Type: application/json`, and `Retry-After` set to the time left, in whole seconds
     rounded up (at least 1);
   - a body with error type `provider_unavailable`, in the error shape of the route's format, as the
     `budget_exceeded` refusal: `{"type":"error","error":{"type":"provider_unavailable","message":"..."}}` on
     the Anthropic route, `{"error":{"type":"provider_unavailable","code":"provider_unavailable","message":"..."}}`
     on the OpenAI route;
   - no usage record (the provider was not called) and no do-not-retry marker.
5. **Half-open.** When the time is over, the next call is the probe. Exactly one probe is in flight: a lock
   guards the state, and while the probe is in flight every other call gets the 503 of item 4. Its
   `Retry-After` is the time left of the probe's 30 seconds of head time, in whole seconds rounded up, at
   least 1. A probe with a 2xx head within its 30 seconds closes the breaker and sets the open time back to 30
   seconds. A probe that fails, a probe with no head within its 30 seconds included, opens the breaker again
   for two times the last open time, at most 5 minutes (30 s, 60 s, 120 s, 240 s, 300 s, 300 s), and frees its
   place. A probe that counts nothing (item 3: a 4xx, a 429, a client cancel) also frees its place: the next
   call is the probe. An outcome of a call that the breaker let through in an earlier state counts nothing, and
   so does an outcome of a call on a breaker that an apply has dropped since: it never counts on the new
   breaker of the entry.
   The gateway's clock (`Options.Now`, `Options.AfterFunc`) drives the times, so the specs set the time.
6. **A run that meets an open breaker.** agentd classifies the error type `provider_unavailable` as
   `throttled`, before the status rule that makes a 503 `transient` (`internal/agentd/classify.go`). It waits for
   the `Retry-After` within `ModelRetries` and `MaxRetryAfter` (ADR 0056, amendment of 2026-10-31, point 3).
   If the breaker is still open after the last try, the run fails as `throttled` with the reason "The model
   provider is unavailable: koinon-gateway paused calls to it after repeated failures.". A breaker answer with
   a `Retry-After` above `MaxRetryAfter` (1 minute by default) fails the run at once, with no wait and no
   further try. That is the case from the second failed probe on: the open time is then 120 seconds or more.
   A harness that retries model calls itself (OpenCode) waits for the `Retry-After` of any status through
   Koinon's `koinon.retry` plugin, up to the same limit, and agentd classifies the error that reaches it in
   the same way.
7. **Metrics and logs** (fixed labels, ADR 0023): `koinon_gateway_model_breaker_opens_total{after}`, where
   `after` is `failures` (5 in a row) or `probe` (a failed probe); `koinon_gateway_model_breakers_open`, a gauge
   of the breakers of this copy that are open or half-open; and the result `provider_unavailable` of
   `koinon_gateway_model_requests_total`. The labels carry no org or provider, so a log line names them when a
   breaker opens or closes.
8. **What changes above.** The breaker is per org and provider entry, not per provider for every agent. It
   ships in v0.2 with Koinon's model path, not in step 3. There is no retry and no fallback, so the sentence of
   step 2 that the proxy "retries or fails over only before the first response byte" no longer applies. The
   head time limit of 30 seconds (item 3) is the breaker's only time limit: the gateway still sets no time
   limit on a model call.

**Why.** A provider outage reached every run of every org at once, and each run spent its tries and its time on
it. The breaker stops the calls to a failing provider entry early, tells the run why, and lets one call test the
provider again. One layer retries (ADR 0056), so the gateway adds no retry of its own. Each org has its own
provider entry, key and quota, so one org's failures must not pause another org. A breaker in memory for each
copy needs no shared store, and a provider that fails for every copy opens every copy's breaker after a few
calls.

**Prior art** (source read at pinned commits, 2026-12-13):

- Envoy outlier detection ejects a host after 5 consecutive 5xx by default; any other answer resets the count. It
  ejects for `base_ejection_time` (30 s) times the number of ejections, at most `max_ejection_time` (300 s), and
  then returns the host to full service, with no probe
  ([`outlier_detection.proto`](https://github.com/envoyproxy/envoy/blob/aa00c7e463771ca07df22849bca8ffd72f2083be/api/envoy/config/cluster/v3/outlier_detection.proto#L30-L45),
  [`outlier_detection_impl.cc`](https://github.com/envoyproxy/envoy/blob/aa00c7e463771ca07df22849bca8ffd72f2083be/source/common/upstream/outlier_detection_impl.cc#L389-L404)).
  Koinon takes the count of 5, the 30 s and the 5 min, doubles instead of adding, and keeps 4xx neutral.
- LiteLLM cools a deployment down also for a 429, 401, 404 and 408, after more than half of the calls of a minute
  failed, for 5 s by default, and by default not when the model group has only one deployment
  ([`cooldown_handlers.py`](https://github.com/BerriAI/litellm/blob/5ab51b19c9165af0ae7c148504ffd9186635ca50/litellm/router_utils/cooldown_handlers.py#L361-L407),
  [L636-L648](https://github.com/BerriAI/litellm/blob/5ab51b19c9165af0ae7c148504ffd9186635ca50/litellm/router_utils/cooldown_handlers.py#L636-L648)).
  Its cooldown serves its fallback; Koinon has no fallback, and opens to stop runs from spending their tries.
- agentgateway evicts a backend after a number of consecutive unhealthy answers (5xx or a connection failure by
  default), for a base time times (evictions + 1), with no cap, and checks the status of a retry at the head
  ([`health.rs`](https://github.com/agentgateway/agentgateway/blob/4689b2f994e5e3ae3ff8e9ed5e64a6eec0a18ba5/crates/agentgateway/src/http/health.rs#L95-L131),
  [`retry/mod.rs`](https://github.com/agentgateway/agentgateway/blob/4689b2f994e5e3ae3ff8e9ed5e64a6eec0a18ba5/crates/agentgateway/src/http/retry/mod.rs#L147-L160)).
- The Anthropic SDKs retry a 408, 409, 429 and every 5xx, obey `x-should-retry` first, and wait for the
  `Retry-After` when the answer has one
  ([Python `_base_client.py`](https://github.com/anthropics/anthropic-sdk-python/blob/aa42e66e3bee28e1786f4dc652973fd5d3689765/src/anthropic/_base_client.py#L1016-L1049),
  [Go `requestconfig.go`](https://github.com/anthropics/anthropic-sdk-go/blob/42de6854648e70dd91f0e81935bb018f9d6ee21e/internal/requestconfig/requestconfig.go#L269-L291)).
  So a harness on an SDK waits for the breaker's `Retry-After` and is not told to stop.
- sony/gobreaker lets one request through in half-open by default and refuses the others
  ([`gobreaker.go`](https://github.com/sony/gobreaker/blob/fed8e9eb35f9cd3e5c2a67842c924346c3e1fbdd/gobreaker.go#L276-L287)).
  Koinon does the same with its own small type, which also keys by org and doubles the open time.

## Amendment 2026-12-14: a fetch or a mint that fails during a code-host binding change (#1775)

- Status: **Accepted** (2026-12-14).
- It changes the limit of the [amendment of 2026-12-09 (#1404)](#amendment-2026-12-09-a-code-host-binding-that-changes-during-a-run-1404);
  the marker there points here. The rules of that amendment stay: a token is never sent to a host or a repository
  that it was not minted for, and a request in flight keeps the credential that it started with.

1. **A fetch that fails is made again within the apply.** `credfetch.Store.Sync` makes a fetch call again when
   the call fails (koinon-api answers with an error, or does not answer), before it returns. The State client
   installs the routes of the revision only after `Sync` returns (`stateclient.Client.handle`), so a fault of
   one call does not reach the routes. `Sync` makes at most 3 calls for a credential
   (`credfetch.DefaultSyncAttempts`). It waits 100 ms before the second call and 200 ms before the third
   (`DefaultSyncBackoff`, doubled for each call). It starts no wait, and lets no fetch again run, past 2 s from
   the start of the `Sync` (`DefaultSyncRetryWindow`, one tick of the retry of `Store.Run`). So a fault of the
   call adds at most 2 s to the apply of a revision. An answer for a credential (`not_found`) and a check that
   fails are not fetched again within `Sync`; the retry of `Store.Run` takes them every 2 s, as before.
2. **A copy reports before it opens the stream.** `stateclient.Client.Run` opens the State stream only after its
   first `Report` ended: it succeeded, failed, or timed out after `ReportTimeout` (2 s). koinon-api gives an
   envelope only to a copy whose `Report` row says which halves it serves
   (`credentialroute.FetchCredentials`), so the first fetch of a new copy finds its row. When the first `Report`
   fails, the fetch again of item 1 covers a fetch that comes before the row.
3. **A mint or a seal that fails keeps the previous credential on the routes that both bindings allow.** When the
   reconciler cannot mint or seal the token for the binding of an agent, `agentEgress` keeps the previous seal of
   the agent (`keptForge` in `internal/reconciler/forgecred.go`) on each forge allow route that this pass
   publishes and that the previous seal was served on (the same host, port, methods, paths and query; only the
   name of the route can differ). The State then names the previous credential, and koinon-gateway serves those
   routes as before. Every other forge allow route of the agent names a credential that the State does not hold
   (the credential name with `/pending` added), so the gateway refuses it with 503 `credential_unavailable`. The
   route stays, so it still settles its host (ADR 0129 decision 3). The reconciler keeps the previous seal only
   when all of these are true:
   - the binding uses the same connection as the previous seal;
   - the previous token has an expiry, and it is more than 1 minute later (`forgeKeepMargin`);
   - no gateway copy reported a permanent fault for the previous seal;
   - at least one route keeps it.

   Otherwise the routes carry no credential, as before. The cause still goes to the forge row of the agent, so a
   run that starts fails with it (`forgeWant`). The next pass mints again.

Each case has a spec: `internal/gateway/credfetch/credfetch_test.go` and
`internal/gateway/stateclient/client_test.go` (a fetch that fails for a moment),
`internal/gateway/stateclient/order_internal_test.go` (the first `Report` before the stream), and
`internal/reconciler/forgecred_test.go` (a mint that fails at a binding change, another connection, an expired
token).

Limit: a fetch that keeps failing past the 3 calls still applies the revision, and the routes that name the new
credential are refused until a later fetch works (the spec in `internal/cmd/koinongateway/bindingchange_test.go`
shows this). To hold the revision in that case is a change of ADR 0132 decision 6, and this amendment does not
make it.

Prior art:

- The kubelet's token manager keeps a projected service account token whose refresh failed, and serves it until
  it expires. It keys each token by the request it was made for (audience, expiry, bound object), so it never
  serves a token for another request
  ([`token_manager.go`](https://github.com/kubernetes/kubernetes/blob/b63bb470f728d1215ebf2aa9c11c91ca3cdcd210/pkg/kubelet/token/token_manager.go)).
  Item 3 does the same for a scope.
- consul-template, the template engine of Vault Agent, retries a failed read with an exponential backoff (12
  attempts from 250 ms by default) and keeps the file that it rendered before
  ([`config/retry.go`](https://github.com/hashicorp/consul-template/blob/e23dc92225177ba7d9cde6917c0e711e9ad9b10d/config/retry.go)). Item 1 retries
  less, because the retry of `Store.Run` keeps going after `Sync`.
- Envoy keeps a listener or a cluster that needs an SDS secret not active until the secret arrives, and keeps the
  last good config when an update is refused
  ([`secret.rst`](https://github.com/envoyproxy/envoy/blob/7ea89e9a84f46e018389d135c6c246fdc4b7dc5f/docs/root/configuration/security/secret.rst)).
  Item 2 orders the start of a copy in the same way: koinon-api knows the copy before the copy asks for a secret.
- cert-manager renews a certificate before it expires, and the Secret keeps the current certificate until a new
  one is issued ([Certificate resource](https://cert-manager.io/docs/usage/certificate/)).

## Amendment 2026-12-14: the maximum stream length of the model path (#1835)

- Status: **Accepted** (2026-12-14). The maintainer chose the bound of 600 s on #1835.
- It changes two places above, and their markers point here: the design notes of step 2 (the grace period as long
  as the longest allowed stream) and the drain rule of decision 14.

1. **A model call has a maximum stream length.** It is `modelgateway.MaxStream`, 600 s, from the arrival of the
   call to the end of its answer. `--max-stream` can make it shorter or longer. At the bound the gateway ends the
   call itself, with an error of the type `max_stream_length` in the API's own shape. The shape follows the answer
   that the client reads: the upstream's content type once the answer head came, and the request's `stream` before
   it.
   - A stream (`text/event-stream`) ends with one error event (a `data:` line with an `error` object for chat
     completions, an `event: error` for Messages and Responses), then a clean end. The gateway sends only whole
     events, so the error event always starts on an event boundary and a split event never reaches the client.
   - An open event is held up to 32 MiB (`modelgateway.MaxEventSize`), the longest SSE line that the official Go
     SDKs of OpenAI and Anthropic read. A longer event ends the stream in the same way, with one error event of the
     type `max_event_size` on a boundary and no part of the event. Its usage record has the error `MaxEvent`, and
     it is charged as a cut stream.
   - A JSON answer is one document, and an error cannot follow a part of it. So the gateway reads it whole before
     it sends the head, and the bound gives a 504 in the API's error shape. A JSON answer larger than 32 MiB passes
     through as it comes; a bound in its body cuts the connection, so the client sees an error, never a short 200.
   - When no answer head came, a stream call gets a 504 with one SSE error event, and another call a 504 in the
     API's JSON error shape.

   The provider's breaker counts nothing for it: the bound is the gateway's, not a failure of the provider.
2. **The record and the charge.** The usage record of such a call has the error `MaxStream`. It is charged as a
   cut stream: at least the request's output bound (`max_tokens`). The billing rule does not change.
3. **The drain is at least the bound.** With the model path on, `--drain-timeout` is at least `--max-stream`: the
   process refuses a smaller value at start. The chart refuses `gateway.model.koinon.drainTimeoutSeconds` below
   600, and its default is 630, so the pod grace period is 665 s with the default shutdown delay. A call that is in
   flight at SIGTERM ends before the drain does: it finishes, or it ends at the bound with the error above. So a
   rollout never cuts a model call, and the run does not pay for one turn two times.
4. **What is not here.** No idle bound between stream events, and no change in how agentd classifies the error.

**Prior art.** 600 s is the default timeout of the common model clients:

- the OpenAI Python SDK, `DEFAULT_TIMEOUT` 600 s
  ([`_constants.py`](https://github.com/openai/openai-python/blob/main/src/openai/_constants.py));
- the Anthropic Python SDK, `DEFAULT_TIMEOUT` 10 minutes
  ([`_constants.py`](https://github.com/anthropics/anthropic-sdk-python/blob/main/src/anthropic/_constants.py));
- LiteLLM, 600 s for a chat completion without its own timeout
  ([`constants.py`](https://github.com/BerriAI/litellm/blob/main/litellm/constants.py)).

Envoy AI Gateway bounds a request at 60 s by default
([`ai_gateway_route.go`](https://github.com/envoyproxy/ai-gateway/blob/main/api/v1alpha1/ai_gateway_route.go)); that is
too short for a long reasoning turn. The provider APIs end a stream with an error event in the same way
([Anthropic streaming errors](https://docs.anthropic.com/en/api/messages-streaming)).

## Amendment 2026-12-14: a cap on the model calls and bytes in flight (#1836)

- Status: **Accepted** (2026-12-14) by procoduck. Issue #1836 asks for the caps.
- It changes the design notes of step 2 (the cap on open streams per replica), and the marker there points here.

This amendment hardens the model path. Each copy of the model path holds a bounded number of calls and a bounded
number of bytes, so a burst of long-context calls cannot use the memory of the pod.

1. **A cap on the calls in flight.** Each copy serves at most `--model-max-calls` model calls at the same time
   (default 20, `modelgateway.DefaultMaxCalls`; chart value `gateway.model.koinon.maxCalls`). An open stream is a
   call. A call holds its slot from the read of its request body to the end of its answer. The read of the request
   body has a deadline: 120 seconds from the arrival of the call (`modelgateway.BodyReadTimeout`), and never later
   than the maximum stream length, which also counts from the arrival. A body that is not read whole by then gets
   408 with no do-not-retry marker, and the call gives back its slot and its bytes. 120 seconds lets the largest
   body, 32 MiB, arrive at 280 KB/s (about 2.2 Mbit/s). The read thus ends before the maximum stream length, and
   so before the drain of a pod ends.
2. **A byte budget.** Each copy has a budget of `--model-max-mib` MiB (default 96, `modelgateway.DefaultMaxBytes`;
   chart value `gateway.model.koinon.maxInFlightMiB`, from 81 to 1048576). The budget counts each buffer that a call
   holds and that can be large:
   - the request body (at most 32 MiB), from its read to the end of the call;
   - the JSON answer that the gateway reads whole before it sends the head (at most 32 MiB, amendment of
     2026-12-14 for #1835);
   - the open stream event that the gateway holds until it is whole (at most 32 MiB, `modelgateway.MaxEventSize`).

   A buffer reserves its size in the budget before it grows. While it grows, it reserves the old and the new size,
   as both are live during the copy, and then gives back the old size. The last growth of an open event goes from at
   most 16 MiB to 32 MiB and one read, so an event holds at most 48 MiB and two reads. The budget gets the bytes back
   when the call ends, and the bytes of a held event when the event is sent.

   The largest call thus reserves 32 MiB and 1 byte for its request body and at most 48 MiB and 64 KiB for its
   answer while the answer grows: about 80.1 MiB. The budget is at least 81 MiB (`modelgateway.MinMaxBytes`), so one
   call alone fits buffered.
3. **A call over a cap gets 503.** The answer is a 503 with the error type `gateway_busy` in the API's error shape
   and `Retry-After: 1`, with no do-not-retry marker. It comes before the budget check and before the breaker, so
   the provider is not called and nothing is charged. A request body that does not fit in the budget gets the same
   answer: with a `Content-Length` before the read, and without one as soon as the next part does not fit.
   koinon-agentd retries a 503 as a temporary fault.
4. **An answer that does not fit passes through.** When the budget has no room for the next part of a JSON answer or
   of an open event, the gateway does not fail the call. It stops the buffer and sends the answer as it comes, as it
   already does for a JSON answer longer than 32 MiB. The call keeps its result and its usage record. For that answer
   only, the maximum stream length can no longer end the call with a clean error: if the bound comes while a part of
   an event or of the JSON document is sent, the gateway cuts the connection, so the client sees an error and never a
   short clean answer.
5. **Metrics, with fixed labels only (ADR 0023).** `koinon_gateway_model_calls_in_flight` (a gauge),
   `koinon_gateway_model_bytes_in_flight` (a gauge), `koinon_gateway_model_calls_refused_busy_total{cap="calls"|"bytes"}`,
   `koinon_gateway_model_answers_unbuffered_total{answer="json"|"event"}`, and the result `busy` of
   `koinon_gateway_model_requests_total`.
6. **The request body is read once.** The gateway checks the body as parts of the bytes it read, and it sends the body
   upstream as those parts with the members that a rule changes. It does not decode and encode the whole body again.
   One member is kept for each key (the last, as the checks read it), and a key with an escape or a byte outside
   printable ASCII is written again as the checks read it. A body with more than 1024 top-level members gets 400
   (`modelgateway.MaxTopMembers`). A body with a top-level key longer than 64 bytes as written gets 400
   (`modelgateway.MaxKeyBytes`). The gateway checks the length before it decodes the key. A key of the model APIs
   has at most about 25 bytes. A list that the request rules read has at most 65536 items
   (`modelgateway.MaxListItems`); a longer one gets 403. The rules read the items of a list one at a time, and they
   keep no list of them. Of a key that an item has more than once, they keep two members at most: a rule refuses
   such a key. The `tools` filter of the Messages and Responses rows reads its list in the same way, with the same
   cap and the same 403. It reads one tool at a time, with at most 1024 members and keys of at most 64 bytes (a tool
   with more members or a longer key gets 400). It does not read the members of a tool's values, such as the
   properties of an input schema. It writes the kept tools over the list in the request body, so it makes no copy of
   them. A null `tools` value is an empty list: the upstream gets `[]`.
7. **The defaults fit the pod.** The pod limit is 256 MiB, and the soft heap limit is 80% of it, 204.8 MiB
   (`internal/memlimit`). The budget is 96 MiB, and it counts the peaks of the buffers while they grow (item 2). The
   memory of a call outside the budget (the line of the usage tap, 1 MiB, and the copy made while it grows, the copy
   that the JSON scan keeps, the members of the request and of the item or tool that a check reads, the copy buffer
   of the proxy and the HTTP buffers) is at most 3 MiB (`modelgateway.MaxCallFixedBytes`). The key cap of item 6
   bounds the members: with 1024 keys of 64 bytes, the members of one object hold at most about 0.6 MiB, as the
   gateway decodes each key and writes a key with an escape again. So 20 calls use at most 60 MiB outside the budget. The walk also makes short-lived allocations for each item that it reads: a list of
   65536 small items costs about 16 times its bytes, and the call cap and the list cap bound it. With about
   32 MiB for the rest of the process, the sum is 188 MiB, which leaves 16.8 MiB below the soft limit. The 32 MiB for
   the process is an estimate; the load tests (#280) measure the peak heap. Raise the caps only with the memory
   limit.
8. **What is not here.** No cap per org (one org can use every slot of a copy, also with slow request bodies until
   their read deadline), no queue, and no autoscaling on the gauge. The caps are per copy: with 2 copies, the cluster serves twice the caps.

**Prior art.** The Kubernetes API server refuses a request over `--max-requests-inflight` at once with 429 and
`Retry-After: 1`, and does not queue it ([`maxinflight.go`](https://github.com/kubernetes/kubernetes/blob/b63bb470f728d1215ebf2aa9c11c91ca3cdcd210/staging/src/k8s.io/apiserver/pkg/server/filters/maxinflight.go)).
Envoy's overload manager refuses new requests with 503 when memory is high, and it can reset the streams whose
buffers use the most memory ([`overload_manager.rst`](https://github.com/envoyproxy/envoy/blob/7d84c186ac0c35abdee0c4fdd43277546d2e27cd/docs/root/configuration/operations/overload_manager/overload_manager.rst)).
nginx stops reading the upstream and passes the response on as the client reads it when its buffers are full and no
temporary file is allowed ([`ngx_event_pipe.c`](https://github.com/nginx/nginx/blob/5bf4e6c248d29a0bc523eb9e15b256c2c7f1ab17/src/event/ngx_event_pipe.c)).
`golang.org/x/sync/semaphore.Weighted.TryAcquire` takes a weight only when all of it is free
([`semaphore.go`](https://github.com/golang/sync/blob/1f920df1e8fcf601d1aaf0f2ea500e1d2ccce105/semaphore/semaphore.go)).
The MCP path caps its calls in the same way (decision 14).
For the read deadline: Go's `http.Server.ReadTimeout` bounds the read of the entire request, body included
([`server.go`](https://github.com/golang/go/blob/f5502b774a978526436e7e00b1ddcdd37467d183/src/net/http/server.go)). Envoy's `request_timeout` is the
time to receive the entire request, and it is off by default
([`http_connection_manager.proto`](https://github.com/envoyproxy/envoy/blob/7d84c186ac0c35abdee0c4fdd43277546d2e27cd/api/envoy/extensions/filters/network/http_connection_manager/v3/http_connection_manager.proto)).
nginx's `client_body_timeout` is 60 seconds by default, and it bounds the time between two reads of the body, not the
whole read ([`ngx_http_core_module.c`](https://github.com/nginx/nginx/blob/5bf4e6c248d29a0bc523eb9e15b256c2c7f1ab17/src/http/ngx_http_core_module.c)).
The gateway bounds the whole read, as Go and Envoy do, so the time that a call holds its slot for its body has a
fixed bound.

## Amendment 2026-12-14: the cause of a failed or refused gateway request (#1840)

- Status: **Accepted** (2026-12-16).
- It adds to item 7 of the amendment of 2026-12-13 (the metrics of the model path) and to the audit row of the MCP
  path. The labels stay fixed sets (ADR 0023): no org, agent, provider name, key or run.

1. **The result of a model request.** `koinon_gateway_model_requests_total` has the labels `result` and
   `provider_type`. `provider_type` is the type of the provider entry: `anthropic`, `openai`, `openrouter`, `other`
   for any other type, or `none` for a request that the gateway refused before it chose a provider. The results
   that name a failure of the provider are:

   | Result | Cause |
   |--------|-------|
   | `provider_429` | The provider answered 429. |
   | `provider_4xx` | The provider answered another 4xx status. |
   | `provider_5xx` | The provider answered a 5xx status, or a status below 200. |
   | `provider_redirect` | The provider answered a redirect. The gateway never follows it. |
   | `connect_error` | The gateway could not connect to the provider: a refused or timed-out connection, a DNS failure, a refusal of the URL policy, or a failed TLS handshake. |
   | `upstream_error` | The provider failed after the connection and before its answer head: for example a reset or an EOF. |
   | `gateway_error` | A fault of the gateway itself, for example a provider key that it cannot read. The provider was not called. |

   The other results (`ok`, `refused`, `failed`, `canceled`, `budget_exceeded`, `provider_unavailable`) do not
   change. Each failure writes one Warn line `model request failed` with the result, the provider entry, its type,
   the status or the error kind, and the client's try (from `X-Stainless-Retry-Count`, when the client sends it).
   The line never has an error text, a header or a key.

   Two cases follow from these rules. A TLS handshake that times out has the kind `timeout`, not `tls`: the
   connection was open, so the model path counts it as `upstream_error`, not `connect_error`. A redirect answer
   counts `provider_redirect` also when the caller cancelled the request after the answer came.
2. **The reason of a refused model request.** `koinon_gateway_model_refusals_total{reason}` counts each request
   that the gateway refused itself. Each one is also a request with the result `refused`. The reasons are
   `draining`, `no_key`, `key_in_other_header`, `actor_token`, `no_agent_key`, `unknown_key`, `no_route`, `method`,
   `body_too_large`, `not_json`, `model_not_found`, `field_not_allowed`, `request_rule`, `rewrite` and
   `body_timeout` (a request body not read whole before its deadline, amendment of 2026-12-14 for #1836). A call
   over a cap of the copy is no refusal: it keeps its result `busy`, with the provider type `none`. A refusal
   writes an Info line `refused a model request` with the reason and the agent (empty before the key is known). The
   gateway writes at most one such line per reason each minute; the next line gives the count it held back
   (`suppressed`). A draining gateway now counts its 503.
3. **The error kind of a failed MCP call.** The audit row of an MCP call (`mcp_call_log.error_kind`) and the log
   line of a failed call have one error kind from a fixed set (`failkind.Kind`): `connect`, `connect_timeout` (a
   dial that did not end in time), `dns`, `tls`, `policy`, `timeout` (an exchange that did not end in time after
   the connect), `reset` (a connection that the upstream closed or reset before its answer was complete),
   `http_4xx`, `http_5xx`, `too_large`, `jsonrpc`, `canceled`, or `error` for any other failure. The gateway finds
   the kind from typed errors, not from error texts. A row with no failure has an empty kind.

**Prior art.** The egress path already gives a fixed reason for each upstream failure (the amendment of
2026-12-09, #1785). Envoy gives each failed request a fixed response flag, for example `UF` (upstream connection
failure) and `DF` (DNS resolution failed)
([`utility.h`](https://github.com/envoyproxy/envoy/blob/b2239adaf1fd3a69f217006e1a500f26467efb06/source/common/stream_info/utility.h#L80-L104)).
LiteLLM labels its metric of failed proxy requests with the exception status and the exception class
([`types/integrations/prometheus.py`](https://github.com/BerriAI/litellm/blob/main/litellm/types/integrations/prometheus.py)).

## Amendment 2026-12-17: a lost gateway key (#1829)

- Status: **Accepted** (2026-12-17). The maintainer decided it on #1829.
- It adds item 12.9 to decision 12. It changes 12.4 (a key retires only when no row names it) and item 4 of the
  ADR 0096 amendment of 2026-12-10 for #1804 (no command retires a key while a sealed row names it). The markers
  there point here.

**The problem.** The private key of a gateway key can be lost: its entry in the Secret is deleted, or the KMS key that
wraps it is deleted. ADR 0085 decision 13 gives up a lost KEK with `koinon-api keys forget`. This
amendment gives the same command for a gateway key.

1. **Who declares a key lost.** The operator, through the gateway key-admin Job, with the action `forget` and the
   chart value `forgetKeyId`. The value is the key ID, and it is the confirmation (as `--yes` is for `keys
   forget`). One `SECURITY DEFINER` function, `gateway_recipient_key_forget(key_id)`, makes every database change
   in one transaction. Only the key-admin role has EXECUTE on it.
2. **What is lost: an entry that is not in the Secret.** A key whose wrapped private key is still in the Secret is
   not lost, whatever the KMS answers. The Job refuses it and changes nothing. The refusal says what to do: correct
   the access to the KMS; or, when the KMS key is really gone, back up the entry, remove it from the Secret, and run
   the Job again. A `pending` key is refused too: `init` and `rotate` already retire a pending key with no entry.
   This is Koinon's own rule, from ADR 0085 decision 13 and its #255 note ("a KEK still in the key set is not lost";
   "the operator removes the dead KEKs' entries first; `keys forget` then runs as for any lost KEK"). No code
   classifies KMS errors, so an outage of the KMS never counts as a loss.
   - **A read that fails is not a missing entry.** The Job reads the Secret itself. A Secret that it cannot read
     (not found, denied, an error) is not a missing entry: the Job refuses and changes nothing. When the whole
     Secret is really gone, the operator makes the Secret again with the entries that a backup still has (or
     empty) and then runs `forget` for each key that has no entry.
   - **A gateway pod that still holds the key does not help.** A running gateway pod can keep a private key in
     memory after its entry is gone, but no command can use that copy. The re-seal Job is a new process that loads
     its keys from the mounted Secret only, and it stops when an `active` or `retiring` key has no entry. No
     command takes a private key out of a running pod, and this amendment adds none.
3. **The key row.** The function moves the key to `retired` from `active` or `retiring`, also while values name
   it, and sets a new nullable column `lost_at`. Only the function sets `lost_at`; a trigger refuses any other
   write of it. There is no new state, so every guard on `retired` holds as it is: the key-check triggers refuse a
   new v2 value, the sign-in check of the gateway (ADR 0096 #1804 item 4) takes the key as lost, and retention
   knows the state. `koinon-gateway keys status` shows `lost` next to a retired key with `lost_at`. The state
   trigger allows `active` to `retired` only inside the function. Install audit event `gateway_key.lost`: the key
   ID, the state before, the counts by kind and the actor.
4. **MCP credentials.** Each v2 `mcp_servers.credential` under the key is marked lost as a lost KEK marks it:
   credential NULL, `credential_lost_at` set. The page says "credential lost, enter it again". One org audit
   event `gateway_key.forget` per org, with the counts.
5. **Sign-ins.** Each sign-in in status `active` or `needs_sign_in` whose token names the key becomes `lost` in the
   same transaction: both tokens and the refresh lease cleared, the refresh version increased, the last error set
   ("sign in again"). A `revoked` sign-in stays until koinon-api deletes it. The check of the gateway (#1804 item
   4) stays as the guard.
6. **OAuth clients.** A DCR client with a value sealed to the key (client secret or registration access token) is
   deleted. No RFC 7592 delete is possible, because the registration access token is lost. The next sign-in at
   that issuer registers a new client (ADR 0096 amendment of 2026-12-16 for #1856). An admin-entered client keeps
   its row: its secret is cleared and a new column `secret_lost_at` is set, in the form of `credential_lost_at`.
   The page names the cause ("the gateway key that sealed the client secret is lost; enter it again"), and a
   sign-in start refuses that client with the same cause. A replace with a new secret clears `secret_lost_at`.
   This changes item 5 of the #1804 amendment: after a forget, the store writes the admin client.
7. **Passport signing keys.** Each passport key sealed to the key becomes `revoked`, as the emergency rotation
   does (ADR 0073 P1.9). koinon-gateway makes a new key at its next check, sealed to the active gateway key.
   _(Changed by #2005: each registry login (`registry_connections.login`, ADR 0139 decision 9) under the key is
   cleared and marked lost, as an admin-entered client secret is: login NULL, `login_lost_at` set. The page names
   the cause, and an org admin enters the login again. The counts and the audit events name `registry_logins`.)_
8. **State envelopes.** The rows of `gateway_sealed_envelopes` stay as they are: the table is append-only (ADR
   0132 decision 6, migration 00129). The mechanism that exists already makes the new revision:
   - koinon-reconciler reseals a credential whose cached seal names a key that is not the active key, or whose
     gateway copy reported a fault (`internal/reconciler/forgecred.go`). Its resync runs every 30 s, and a
     NOTIFY on the reconcile channel starts a pass at once.
   - The function sends that NOTIFY (`pg_notify` on the reconcile channel) at commit, as a hint. The resync is the
     guarantee.
   - When koinon-reconciler is down while the Job runs, its seal cache is in memory and empty when it starts, so
     its first pass seals each credential to the active key and publishes a new revision. The revision comes
     later, but it comes.
   - When the lost key was `retiring`, the active key did not change, and the latest revision already names it.
   A gateway copy never opens the old rows (fail closed, 12.6), and retention deletes them (100 revisions and 10
   minutes).
9. **One Job run, in this order.** A new key cannot be activated in the transaction of the forget. Activation
   waits until each gateway pod reports the pending key loaded (12.4, the settle step: the kubelet needs up to
   about a minute to update the mounted Secret). So the Job does:
   1. the forget transaction (items 3 to 8); the gateway pods become ready again, because no live row names the
      lost key;
   2. when no key is `active`: add a `pending` key (Secret entry, then row), as `init` does;
   3. wait for the load reports;
   4. activate it.
   A crash after step 1 leaves no active key: a sign-in start refuses with "no gateway key", and koinon-api seals
   no v2 value. A crash after step 2 leaves a pending key. In both cases a second run with the same `forgetKeyId`
   finds nothing to forget and continues with steps 2 to 4.
10. **A value that stays set.** The forget is idempotent. A second run, or any later upgrade with the same
    `forgetKeyId` still set, finds the key `retired` with `lost_at`, changes nothing and writes no event. The Job
    logs that the key is already forgotten. An ID that names no key is refused.
11. **The counts before the change.** `koinon-gateway keys status` already prints the counts per key and kind
    (`gateway_recipient_key_usage`, #1804 item 6): MCP credentials, State envelopes, sign-ins, revoked sign-ins,
    OAuth clients, passport keys and (#2005) registry logins. The recovery document names it as the first step.
    The Job logs the same counts before the forget, and the audit event holds them.
12. **Recovery document.** `docs/dev/gateway-recipient-key.md`, section "A lost gateway key and MCP sign-ins":
    read `keys status`; back up and remove the entry; set the action `forget` and `forgetKeyId`; read `keys
    status` again; the admins enter the credentials and the client secrets again; people sign in again. Delete
    nothing by hand.

**Prior art.** Each source was read again for this amendment.

- Kubernetes KEP-3926: a delete option for objects that the API server cannot read from storage
  (`ignoreStoreReadErrorWithClusterBreakingPotential`). It needs its own RBAC verb
  (`unsafe-delete-ignore-read-errors`, the name in `k8s.io/apiserver` `pkg/endpoints/handlers/delete.go`),
  so the right to give up data is separate from the normal rights. Item 1 does the same with one function and one
  role.
- Kubernetes, "Encrypting Confidential Data at Rest": "If you lose all copies of this key you would need to delete
  all the resources were encrypted under the lost key". Items 4 to 8 do this for each kind of value.
- AWS KMS, "Delete an AWS KMS key" (read 2026-12-17): "AWS KMS requires you to set a waiting period of 7 – 30
  days."; "After the waiting period ends you cannot cancel key deletion."; "You can re-enable a disabled KMS key."
  The page does not say whether a denied access means that a key is lost. So item 2 does not try to tell a
  disabled key from a deleted one: the entry in the Secret decides.
- The rule "an entry in the Secret means not lost" is Koinon's own rule, from ADR 0085 decision 13. The sources
  above do not have it.

**Specs.** Each rule has a spec with a negative control:

| Item | Spec | Negative control |
| --- | --- | --- |
| 1 | `internal/db/migrations`: koinon_app, the gateway role and the re-seal role get "permission denied" on the function | the key-admin role runs it |
| 2 | `internal/gatewaykeys` (Docker Postgres): entry present and it unwraps; entry present and the KMS denies; entry present and the KMS is not reachable: each refused, and no row changes | the same key with its entry removed is forgotten |
| 2 | the Secret is not found; the read is denied; the read fails with another error: each refused, and no row changes | the same key with a readable Secret that has no entry is forgotten |
| 3 | after the forget the row is `retired` with `lost_at` and `retired_at`, and the event holds the counts | a plain UPDATE to `retired` or of `lost_at` as the key-admin role is refused |
| 4 | a v2 credential under the key is NULL with `credential_lost_at` | a credential under another key is untouched |
| 5 | `active` and `needs_sign_in` rows under the key are `lost` | a row under another key and a `revoked` row are not changed |
| 6 | the DCR client is gone; the admin client has no secret and has `secret_lost_at` | clients under another key are untouched |
| 7 | the passport keys under the key are `revoked` | passport keys under another key are not |
| 8 | a listener on the reconcile channel gets the NOTIFY at commit | a refused forget sends none |
| 9 | the forget of the `active` key ends with a new `active` key | the forget of a `retiring` key adds no key |
| 10 | a second run, and a later run with the same `forgetKeyId`, change nothing and write no event | the first run changes rows |
| 9, 10 | `charts/`: the chart check renders the action `forget` only with `forgetKeyId` set | a missing `forgetKeyId` fails the render |

No kind e2e: the integration specs and the chart check cover the issue's "an e2e or integration spec".

**What is only judgement.** `retired` with `lost_at` and no new state (item 3); the DCR row deleted but the admin
row kept (item 6); one Job run (item 9); the existing resync and NOTIFY for the State (item 8), not a new
mechanism.

## Amendment 2026-12-17: the scoped package names of the npm registry (#1996)

- Status: **Accepted** (2026-12-17). The maintainer decided it on #1996.
- It changes the known limit of the route model in the record of the org routes above: one encoded slash
  is accepted.

1. **The rule.** The route model accepts one encoded slash, in the metadata path of a scoped npm package:
   `/@<scope>%2f<name>` or `/@<scope>%2F<name>`, on `registry.npmjs.org` at port 443. Scope and name are lower
   case letters, digits, `-`, `.` and `_`, and do not start with `.` or `_`. The gate matches the routes on
   `/@<scope>/<name>`, the path of the package's tarballs, and the upstream gets the path as the client wrote
   it. Every other encoded slash stays refused, on every host. See `docs/dev/egress-clients.md`.
2. **What follows the clients and the registry products.**
   - The form and the letter case: npm 10.9.9 and yarn 1.22.22 send `/@acme%2fleft-pad`, pnpm 12.29.0 sends
     `/@acme%2Fleft-pad`, and all three ask for the tarball with a literal slash (captures against a recording
     registry, issue #1996).
   - No decoding for the upstream: npm escapes the slash by default, and a proxy in front of a registry must
     not decode it ([JFrog: npm scope packages](https://jfrog.com/help/r/jfrog-artifactory-documentation/npm-scope-packages),
     [JFrog: scoped package publish fails with 405](https://jfrog.com/help/r/how-to-resolve-npm-scoped-package-publish-failure-that-result-in-error-405),
     [Sonatype: run behind a reverse proxy](https://help.sonatype.com/repomanager3/planning-your-implementation/run-behind-a-reverse-proxy)).
   - The same package for both forms: Verdaccio reads `/@scope%2ffoo` as `@scope/foo` for metadata and
     tarballs ([`packages/middleware/test/encode.spec.ts`](https://ark.sudovanilla.org/Infrastructure/verdaccio/src/commit/9041b0f9adaa39b42bdd70fe5bc0fe5914b000bf/packages/middleware/test/encode.spec.ts)).
   - The characters: npm package names are URL-safe and do not start with `.` or `_`
     ([validate-npm-package-name](https://github.com/npm/validate-npm-package-name)).
3. **What is a choice of Koinon.**
   - The host key: Koinon sets npm up for `registry.npmjs.org` only, so an org's own npm mirror on another
     host still gets 400 for the escaped form.
   - Lower case only: new npm names are lower case, so an older name with capitals is refused in the escaped
     form.
   - The bare name only: none of the three clients sends a path after the escaped name, so the gate accepts
     none.

## Links

- Research (outside the repository, 2026-11-06): "Why is Koinon so dependent on agentgateway?", "agentgateway
  dependency review" and "Gateway config and credential pickup (#250)", in the research store. The last is kept as the
  evidence for closing #250 without building it.
- Research: "Koinon's own gateway: gaps, prior art, libraries, architecture, user stories"
  (`2026-11-06-own-gateway-design.md`, research store), and its page:
  https://claude.ai/artifact/XvE2bhuyVvbnjPrSjpT2BH
- Research: "Koinon gateway: what is open, why not Redis, scaling, Envoy prior art"
  (`2026-11-06-gateway-scale-redis-envoy.md`, research store)
- Research (research store, 2026-11-06): "Gateway placement and unpriced models"
  (`2026-11-06-gateway-placement-unpriced.md`) and "MCP server-initiated requests: refuse, or allow and
  taint?" (`2026-11-06-mcp-server-initiated-requests.md`)
- Research (research store, 2026-11-06): "Removing agentgateway, integrating platform gateways, and
  using a platform's SPIRE" (`2026-11-06-gateway-removal-integrations-spire.md`); the removal
  research cited above. Sources there: Agent Router MCP docs, Azure API Management `llm-token-limit`,
  SPIRE server and Delegated Identity APIs, go-spiffe v2, draft-ietf-oauth-spiffe-client-auth.
- [0040](0040-agentgateway-model-and-mcp-gateway.md), [0041](0041-koinon-spend-ledger-and-budget-stops.md),
  [0049](0049-v01-scope-decisions.md), [0057](0057-mcp-servers.md), [0058](0058-gateway-modes.md),
  [0073](0073-agent-passport.md), [0084](0084-leak-guard.md), [0091](0091-leak-guard-by-destination.md)
- ADR 0096 (MCP sign-in): [PR #248](https://github.com/stateracloud/koinon/pull/248)
- Issues: [#258](https://github.com/stateracloud/koinon/issues/258), #254, #250, #249, #238, #237, #112,
  #98, #78, #57, #54, #47, #40
- https://github.com/agentgateway/agentgateway/issues/4245
- https://github.com/modelcontextprotocol/go-sdk
- https://github.com/coder/aibridge
