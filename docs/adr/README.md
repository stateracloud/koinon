# Architecture decision records

ADRs are the canonical record of Koinon's architecture decisions. [`../design.md`](../design.md)
is the one-page overview; each of its decisions links to the ADR with the same number. Conventions
are in [0046](0046-adr-conventions.md).

## Adding an ADR

1. Reserve the number: `hack/claim.sh adr` creates the ref `claim/adr-NNNN` and prints `NNNN`, so two
   sessions cannot take one number. Gaps are fine; duplicates fail `hack/adr-lint.sh`.
2. Copy [`0000-template.md`](0000-template.md) to `NNNN-short-title.md`. The first line must be
   `# NNNN. Title` and the file needs a `- Status:` line: the index is generated from them. Fill in the YAML
   front matter above the title (status, date, area, tags and the optional `decides`, `amends`, `supersedes`,
   `relates`; [0046](0046-adr-conventions.md)) and keep the prose header lines in step with it. Fill
   in `- Area:` and `- Tags:` from [`docs/metadata/`](../metadata/) ([ADR 0115](0115-document-metadata.md),
   [how to choose](../dev/doc-metadata.md)); `hack/doc-meta-lint.sh` checks them.
3. Fill in every section; mark reconstructed alternatives and inferred consequences.
4. If it changes an earlier ADR, add `amends` (or `supersedes`) to the front matter and "Amends" to the
   header here, and name this ADR in the Status or "Amended by" line there.
5. Run `hack/adr-index.sh` to regenerate the index below, `adrs.json` and `graph.md` (never edit them by
   hand; CI checks they are current; `hack/adr find`, `show` and `graph` read them offline) and update `docs/design.md` in the same PR when the decision is in the overview.
6. Open a pull request.

## Index

| ADR | Title | Status |
| --- | --- | --- |
| [0001](0001-full-multi-tenancy.md) | Full multi-tenancy from the start | Accepted |
| [0002](0002-namespace-per-org-isolation.md) | One namespace per org, mapped to one OpenShell workspace | Accepted |
| [0003](0003-postgres-source-of-truth.md) | Postgres via a Go API is the source of truth | Accepted; amended 2026-10-26 (below) |
| [0004](0004-human-identity.md) | Human identity: generic OIDC with roles in Postgres | Accepted; amended 2026-10-23, 2026-10-26 and 2026-10-30 (below); platform admin audit moved by [0100](0100-install-audit-chain.md) (note of 2026-11-07 below) |
| [0005](0005-agent-identity.md) | Agents act as themselves | Accepted |
| [0006](0006-identity-layers.md) | Identity layers: per-agent ServiceAccount, no usable token in the sandbox | Accepted; amended by [0043](0043-workload-identity-adapters-and-koinon-issuer.md), [0044](0044-in-sandbox-credential-exception.md), [0063](0063-forge-credential-classes.md), [0065](0065-work-model-tasks-inbox.md) and [0073](0073-agent-passport.md) |
| [0007](0007-connector-model.md) | Connector model: type, connection, grant | Accepted |
| [0008](0008-approvals-and-risk-tiers.md) | Approvals: risk tiers per scope, enforced at the boundary | Accepted; amended by [0042](0042-ask-tier-park-and-execute.md) |
| [0009](0009-agent-runtime.md) | Agent runtime: persistent agent, ephemeral compute | Accepted; amended 2026-10-30 and 2026-11-07 (below) |
| [0010](0010-eventing.md) | Eventing: the ticket board is the queue | Superseded by [0065](0065-work-model-tasks-inbox.md) and [0066](0066-triggers-and-scheduling.md) |
| [0011](0011-agent-to-agent.md) | Agent-to-agent: A2A, persisted as tickets | Accepted; amended by [0055](0055-chat-as-its-own-object.md), [0065](0065-work-model-tasks-inbox.md) |
| [0012](0012-cross-org-sharing.md) | Cross-org sharing through links with exposure profiles | Accepted; who pays amended by [0065](0065-work-model-tasks-inbox.md) |
| [0013](0013-model-access.md) | Model access through one gateway with hierarchical budgets | Accepted; amended by [0040](0040-agentgateway-model-and-mcp-gateway.md), [0041](0041-koinon-spend-ledger-and-budget-stops.md), [0044](0044-in-sandbox-credential-exception.md), [0114](0114-model-credentials-by-type.md) and 2026-10-30 (below) |
| [0014](0014-mcp-and-tools.md) | MCP and tools: shared servers outside sandboxes, one progressive endpoint per agent | Accepted; amended by [0040](0040-agentgateway-model-and-mcp-gateway.md) and [0057](0057-mcp-servers.md) |
| [0015](0015-agent-environment-and-browser.md) | Agent environment and browser | Accepted; amended by [0044](0044-in-sandbox-credential-exception.md) (and its amendment of 2026-11-11), [0113](0113-agent-package-access.md) and [0114](0114-model-credentials-by-type.md) and [0129](0129-agent-environment-requests.md) |
| [0016](0016-harness-and-deployment.md) | Harness and deployment: ExecutionBackend, agentd over ACP, dedicated agents cluster | Accepted |
| [0017](0017-board-and-chat-interaction-model.md) | Board and chat are two views of one ticket | Superseded by [0055](0055-chat-as-its-own-object.md) and [0065](0065-work-model-tasks-inbox.md) |
| [0018](0018-v1-screens.md) | v1 screens and automatic personal orgs | Accepted; the screen list, the home screen, the platform admin screen and the personal org in the org list superseded in part by [0126](0126-web-ui-v2.md) |
| [0019](0019-personal-agents-and-teams.md) | Personal agents call team agents through membership | Accepted |
| [0020](0020-agent-builder-and-templates.md) | Agent builder proposes, admins activate | Accepted |
| [0021](0021-connector-setup-guides.md) | Machine-readable connector setup guides and secure inputs | Accepted |
| [0022](0022-frontend-architecture.md) | React SPA served by the Go API over connect-rpc | Accepted |
| [0023](0023-observability-and-audit.md) | Optional observability, hash-chained audit on by default | Accepted; amended 2026-10-26, 2026-10-28, 2026-10-30 and 2026-10-31 (below); run traces by [0074](0074-run-traces-trace-router.md); install-level audit chain and anchors by [0100](0100-install-audit-chain.md) (note of 2026-11-07 below); the gateway's own traces by [0132](0132-remove-previous-gateway-driver.md) (note of 2026-12-14 below) |
| [0024](0024-roadmap.md) | Release roadmap from v0.1 to v1.0 | Accepted |
| [0025](0025-testing-strategy.md) | Deterministic, free CI with a continuous sandbox escape suite | Accepted; amended 2026-11-02 (below); the lab as e2e evidence amended by [0105](0105-merge-queue-route.md); amended 2026-11-11 (below: real-model evals are local or own-cluster runs, no nightly eval job, the escape suite's OpenShell cases run on kind); amended 2026-11-26 (below: no `go-test-lab` status, no test result reuse, #682) |
| [0026](0026-home-lab-and-license.md) | Home lab for real isolation testing; Apache-2.0 with DCO | Accepted; amended 2026-11-02 (below); the lab as merge evidence amended by [0105](0105-merge-queue-route.md); amended 2026-11-26 (below: the sign-off is checked in `quick checks`, #682) |
| [0027](0027-repo-and-versioning.md) | Monorepo, one version, supply-chain hygiene | Accepted; amended 2026-10-25 (below); the retention sentence of the amendment of 2026-11-05 superseded in part by [0138](0138-ghcr-retention-rule.md) |
| [0028](0028-name-koinon.md) | Name the project Koinon | Accepted |
| [0029](0029-run-level-resume.md) | Run-level resume through the harness session | Accepted; amended by [0051](0051-session-home-generations.md) |
| [0030](0030-run-state-machine.md) | Postgres run state machine with an ownership epoch | Accepted; amended 2026-12-08 and 2026-12-09 (below); the classification of the failure classes amendment changed by [0097](0097-koinon-owned-gateway.md) (amendment of 2026-12-13) |
| [0031](0031-artifacts-in-object-storage.md) | Artifacts in S3-compatible object storage | Accepted |
| [0032](0032-agent-home-checkpoints.md) | Agent home on a PVC, checkpointed incrementally to object storage | Accepted |
| [0033](0033-file-based-memory.md) | File-based, scoped memory stores | Accepted |
| [0034](0034-project-identity.md) | Repository, module path, domain and API groups | Accepted; amended 2026-10-26 (below) |
| [0035](0035-v01-flavors.md) | v0.1 flavors: OpenCode, Hermes and pi over ACP | Accepted; amended by [0059](0059-v01-opencode-only.md) and [0112](0112-harness-definitions.md) |
| [0036](0036-v01-demo.md) | v0.1 demo: a 15-minute quickstart ending in one approved GitHub action | Accepted |
| [0037](0037-tooling.md) | Tooling: goose, Starlight, ACP Go SDK, Tilt | Accepted; the migration run (on startup or by a subcommand) amended by [0060](0060-migrations-as-a-job.md); the docs-site decision (Starlight in `docs/site/`) superseded in part by [0108](0108-docs-site-in-its-own-repository.md) |
| [0038](0038-governance.md) | Governance: BDFL with a written path to maintainership | Accepted |
| [0039](0039-development-setup.md) | Development setup: a maintainer's Mac plus a Talos+Kata cluster | Accepted |
| [0040](0040-agentgateway-model-and-mcp-gateway.md) | agentgateway as the model gateway and MCP gateway | Accepted; amended by [0048](0048-openshell-spike-results.md) and 2026-10-26 and 2026-11-12 (below) |
| [0041](0041-koinon-spend-ledger-and-budget-stops.md) | Koinon spend ledger and budget stops | Accepted; amended 2026-10-30 (below) |
| [0042](0042-ask-tier-park-and-execute.md) | Ask tier: park the run, Koinon executes the approved call | Accepted; amended by [0048](0048-openshell-spike-results.md), [0065](0065-work-model-tasks-inbox.md) and [0084](0084-leak-guard.md) |
| [0043](0043-workload-identity-adapters-and-koinon-issuer.md) | Workload identity adapters and a Koinon OIDC issuer | Accepted |
| [0044](0044-in-sandbox-credential-exception.md) | In-sandbox credentials as a gated exception | Accepted; amended 2026-11-11 (below) and by [0114](0114-model-credentials-by-type.md) |
| [0045](0045-openshell-hardening-defaults.md) | OpenShell hardening defaults | Superseded by [0120](0120-execution-hardening-defaults.md) (was: Accepted; amended by [0048](0048-openshell-spike-results.md) and [0075](0075-isolation-tiers.md)) |
| [0046](0046-adr-conventions.md) | ADR conventions | Accepted; amended by [0115](0115-document-metadata.md) (Area and Tags in the header); amended 2026-11-17 (below) |
| [0047](0047-repository-scaffold.md) | Repository scaffold, data model foundations and CI gates | Accepted; amended 2026-10-26 (below); the pull request e2e rule amended by [0105](0105-merge-queue-route.md) (amendment of 2026-11-11, #572) |
| [0048](0048-openshell-spike-results.md) | OpenShell spike results | Accepted (2026-10-26, accepted after implementation) |
| [0049](0049-v01-scope-decisions.md) | v0.1 scope: template, approvals, gateway modes and agentd placement | Accepted |
| [0050](0050-spend-ledger-ingestion-and-net-limits.md) | Spend ledger ingestion and net limits | Accepted (2026-10-26, accepted after implementation); amended by [0056](0056-model-providers-pricing-and-budgets-per-org.md) and 2026-10-23 (below); amended 2026-12-08 and 2026-12-11 (below) |
| [0051](0051-session-home-generations.md) | Session home generations | Accepted; amended by [0054](0054-unkillable-sandbox-process.md), [0065](0065-work-model-tasks-inbox.md) and below (2026-10-23, 2026-10-24, 2026-10-26) |
| [0052](0052-opencode-v2-flavor.md) | OpenCode flavor on OpenCode v2 | Accepted |
| [0053](0053-hermes-context-file-patch.md) | Hermes context-file build patch: redo on every upgrade, with a guard test | Superseded by [0059](0059-v01-opencode-only.md) |
| [0054](0054-unkillable-sandbox-process.md) | A sandbox with an unkillable process is recreated | Accepted; amended 2026-10-24 (below): detection, saving the work, the loop guard |
| [0055](0055-chat-as-its-own-object.md) | Chat is its own object | Accepted |
| [0056](0056-model-providers-pricing-and-budgets-per-org.md) | Model providers, models, pricing and budgets per org | Accepted; amended 2026-10-23, 2026-10-24, 2026-10-28, 2026-10-29, 2026-10-31, 2026-11-06, 2026-11-11 and 2026-11-30 (below); price order amended by [0098](0098-price-catalogue-updates-from-public-sources.md); amended 2026-12-08 and 2026-12-11 (below); point 7 of the amendment of 2026-10-29 amended by [0030](0030-run-state-machine.md) (amendment of 2026-12-09); amended 2026-12-10 (below: a request without a Koinon price, #1755); point 2 of that amendment refined 2026-12-13 (#1875); point 4 of the amendment of 2026-10-31 changed by [0097](0097-koinon-owned-gateway.md) (amendment of 2026-12-13) |
| [0057](0057-mcp-servers.md) | MCP servers: remote and container, catalog, allowlists and discovery | Accepted; amended 2026-10-24, 2026-10-30, 2026-10-31 and 2026-11-01 by [0084](0084-leak-guard.md), and 2026-12-17 (below); where the MCP server screens live (the org page at `/mcp-servers`, the platform list in the console) superseded in part by [0126](0126-web-ui-v2.md) |
| [0058](0058-gateway-modes.md) | Gateway modes: standalone, kubernetes and shared | Accepted; amended 2026-10-25 and 2026-10-26 (below) |
| [0059](0059-v01-opencode-only.md) | v0.1 ships one harness: OpenCode v2 | Accepted; amended by [0112](0112-harness-definitions.md) |
| [0060](0060-migrations-as-a-job.md) | Migrations run as a Job, not on start; an Argo CD Sync hook under Argo | Accepted |
| [0061](0061-image-pull-secrets-and-registry-mirrors.md) | Image pull secrets and registry mirrors: Koinon rewrites its images; OpenShell pulls for sandboxes | Accepted |
| [0062](0062-code-host-connectors.md) | Code-host connectors: one interface per provider, capabilities as data | Accepted; amended 2026-12-09 (below) |
| [0063](0063-forge-credential-classes.md) | Code-host credential classes: allow weaker credentials, with compensation | Accepted |
| [0064](0064-work-tracker-connectors.md) | Work-tracker connectors: tools and triggers, no sync | Accepted |
| [0065](0065-work-model-tasks-inbox.md) | Work model: A2A-shaped tasks, the inbox, and asking people and agents | Accepted; amended 2026-12-09 (below) |
| [0066](0066-triggers-and-scheduling.md) | Triggers and scheduling: DBOS on Koinon's Postgres, triggers on the agent version | Accepted |
| [0067](0067-concierge.md) | The concierge: a setup and management assistant in koinon-api | Accepted |
| [0068](0068-prompt-caching-always-on.md) | Prompt caching is always on for models that support it | Accepted |
| [0069](0069-native-model-formats.md) | Models speak their family's native API format | Accepted. The OpenRouter live check (decision 7) passed in the rc.7 home-lab re-run on 2026-10-29 (`anthropic/claude-haiku-5.5` in the `anthropic` format, 5 requests, charged 31% of the uncached list price so cache reads were priced, no `run.uncached` events), and the OpenRouter pin rows are deleted (old issue 242): OpenRouter `anthropic/*` models default to `anthropic` like every other Claude model. Thinking: see the amendments of 2026-10-29 and 2026-10-31. OpenAI routes: amended 2026-12-09, 2026-12-10 and 2026-12-11 (below). |
| [0070](0070-model-metadata.md) | Model metadata: a reviewed snapshot from models.dev and OpenRouter | Accepted (procoduck, 2026-10-28; built after v0.1.0, with the UI milestone); decisions 4 and 8 amended by [0098](0098-price-catalogue-updates-from-public-sources.md); OpenRouter parts of decisions 1, 2, 3, 4, 5, 6, 8, 9 and 10 amended 2026-11-11 (never embedded) |
| [0071](0071-skill-library.md) | The skill library: pinned, scanned skills delivered by agentd | Accepted (procoduck, 2026-10-28; built with the UI milestone after v0.1.0) |
| [0072](0072-agent-model-run-now-echo-check.md) | The agent's model setting, "run now" for schedules, and the provider echo check | Accepted; amended 2026-12-09 (below) |
| [0073](0073-agent-passport.md) | Agent passport: a verifiable identity for every agent call | Accepted (delivery after v0.1.0); amended 2026-12-08 (below); amendment 2026-12-10 accepted (below, #1746); amended 2026-12-11 (below, #1758); amended 2026-12-14 (below, #1747); amended 2026-12-15 (below, #1747) |
| [0074](0074-run-traces-trace-router.md) | Run traces: a Koinon trace router to each org's OTLP backend | Accepted; option C (decision 11 step 1) ships in v0.1.0-rc.9; amended 2026-10-30, 2026-10-31 and 2026-11-11 (below); platform destination and ceiling audit moved by [0100](0100-install-audit-chain.md) (note of 2026-11-07 below); amended 2026-12-14 by [0132](0132-remove-previous-gateway-driver.md) (below: decision 1, the gateway's own operator traces) |
| [0075](0075-isolation-tiers.md) | Isolation tiers: vm, hardened and dev | Accepted (pending qualification on Bottlerocket) |
| [0076](0076-database-modes.md) | Database modes: bring your own, existing CNPG, or standalone Postgres | Accepted (delivery after v0.1.0, in v0.1.x) |
| [0077](0077-pinned-openshell-and-installer.md) | Koinon pins OpenShell and Agent Sandbox per release, and ships an installer | Superseded by [0119](0119-agent-substrate-execution-layer.md) (was: Accepted (delivery after v0.1.0, in v0.1.x)) |
| [0078](0078-sandbox-observer.md) | Sandbox observer: get-only reads of sandbox pods to explain why a sandbox never became ready | Superseded by [0119](0119-agent-substrate-execution-layer.md) (was: Accepted (delivery in rc.7)) |
| [0079](0079-dependency-cooldown.md) | Dependency cooldown: three days everywhere, and a checked fast path for security fixes | Accepted; amended by [0112](0112-harness-definitions.md) and [0113](0113-agent-package-access.md) |
| [0080](0080-tool-set-matches-egress-and-escape-hosts.md) | The tool set matches the sandbox's egress, and escape cases observe proxy decisions | Accepted; amended by [0113](0113-agent-package-access.md) |
| [0081](0081-run-limits.md) | Run limits: model requests, spend and time; tokens are reported, not enforced | Accepted |
| [0082](0082-work-claims-and-ready-queue.md) | Work claims and the ready queue: a claim branch is the lock, the board is the queue | Accepted; amended by [0094](0094-work-claims-on-the-public-repository.md) (2026-11-05) and [0104](0104-work-claims-reduced-to-the-lock.md) (2026-11-09: no lease, heartbeat, sweeper, takeover or board mirror; holder `<login>#<lane>`); decision 4 (who sets Ready) amended by [0133](0133-work-items-and-board-rules.md); decision 8 (the updater) retired by [0094](0094-work-claims-on-the-public-repository.md) (amendment of 2026-11-10) and the merge route set by [0105](0105-merge-queue-route.md); decision 9 (approval on sensitive paths) amended by [0103](0103-recorded-review-verdict-check.md), which is itself deprecated (2026-11-11, #546: the check is removed), so only the CODEOWNERS approval on `.github/**` remains ([0105](0105-merge-queue-route.md)) |
| [0083](0083-sandbox-resources.md) | Sandbox resources: template defaults, platform bounds, requests and limits | Accepted |
| [0084](0084-leak-guard.md) | Leak guard: a taint check on every MCP tool call, in koinon-api | Accepted (decisions by procoduck, 2026-10-31; delivery before v0.1.0); amended by [0091](0091-leak-guard-by-destination.md) (2026-11-03: the main protection is where a call sends data; the text check is a frozen secondary alarm) |
| [0085](0085-upgrade-compatibility-and-recovery-policy.md) | Upgrade, compatibility and recovery policy | Accepted (scope decided by procoduck, 2026-10-31; decisions of 2026-11-01; a v0.1.0 gate; amended 2026-11-06: the schema promise starts at v0.3, see [0099](0099-no-schema-or-upgrade-promise-before-v0-3.md); amended 2026-11-11: storage probe before a rotation, #285; amended 2026-11-16: the restore drill passes in project CI for the tag, #1039) |
| [0086](0086-stored-org-default-model.md) | The org default model is stored, not derived | Accepted |
| [0087](0087-turn-policy-is-a-pure-state-machine.md) | Turn policy is a pure state machine | Accepted |
| [0088](0088-cli-stack.md) | The command-line stack: cobra, pflag and viper, with Charm on a terminal only | Accepted |
| [0089](0089-run-outcome-writer.md) | One writer ends a run | Accepted |
| [0090](0090-scripts-require-bash-5.md) | Every repository script requires bash 5 | Accepted; the lab as merge evidence (note of 2026-11-07 below) amended by [0105](0105-merge-queue-route.md) |
| [0091](0091-leak-guard-by-destination.md) | Leak guard by destination: sink classes, session legs and a byte cap | Accepted (decisions by procoduck, 2026-11-03); amended by [0092](0092-leak-guard-judge-model.md) (2026-11-03: the both-legs `external-high` approval becomes rules, a judge model, then a person); amended 2026-12-13 (#1779: with both legs, `external-low` is bounded by destination and by count; [below](0091-leak-guard-by-destination.md#amendment-2026-12-13-1779-both-legs-bound-external-low-by-destination-and-by-count)); amended 2026-12-14 (#1894: the fetch hosts that a person declares for an agent join the trusted set of its sessions; [below](0091-leak-guard-by-destination.md#amendment-2026-12-14-1894-fetch-hosts-that-a-person-declares-for-an-agent)); amended 2026-12-14 (#369: join ends are measured in decoded symbols at every decoding layer; [below](0091-leak-guard-by-destination.md#amendment-2026-12-14-369-join-ends-in-decoded-symbols-at-every-layer)) |
| [0092](0092-leak-guard-judge-model.md) | Leak guard judge: rules, then a cheap judge model, then a person | Accepted (decisions by procoduck, 2026-11-03); amended 2026-12-14 (#1065: a reviewed sink catalog of known MCP servers' tools; [below](0092-leak-guard-judge-model.md#amendment-2026-12-14-1065-a-reviewed-sink-catalog)) |
| [0093](0093-koinon-core-opencode-plugin.md) | koinon.core: one Koinon-owned OpenCode plugin instead of a fork | Accepted in full (maintainer decision 2026-11-11, #603; every decision of this ADR, decision 2 included) |
| [0094](0094-work-claims-on-the-public-repository.md) | Work claims on the public repository: one lock, claims by comment, a conflict check, the native merge queue | Accepted (procoduck, 2026-11-05, after the grilling session and the probes, which changed no decision) |
| [0096](0096-mcp-oauth-sign-in.md) | MCP sign-in: OAuth-authorized remote MCP servers | Accepted (2026-11-06); amended 2026-12-09, 2026-12-10, 2026-12-14, 2026-12-15, 2026-12-16, 2026-12-17 and 2026-12-18 (below) |
| [0097](0097-koinon-owned-gateway.md) | A Koinon-owned gateway, in three steps | Accepted (2026-11-06); amended 2026-12-08, 2026-12-09, 2026-12-10, 2026-12-11, 2026-12-13 and 2026-12-14 (thirteen amendments, below; one of 2026-12-10 for #1746) |
| [0098](0098-price-catalogue-updates-from-public-sources.md) | Update the model price catalogue from public sources | Accepted (2026-11-06) |
| [0099](0099-no-schema-or-upgrade-promise-before-v0-3.md) | No schema or upgrade promise before v0.3 | Accepted (maintainer decision 2026-11-07) |
| [0100](0100-install-audit-chain.md) | An install-level audit chain for platform actions | Accepted (maintainer decision 2026-11-07; anchors in v0.1, signed checkpoints after v0.1) |
| [0101](0101-agent-substrate-and-kagent-not-adopted.md) | Agent Substrate and kagent 1.x evaluated, not adopted for v0.x | Superseded by [0119](0119-agent-substrate-execution-layer.md) (was: Accepted, maintainer decision 2026-11-04) |
| [0102](0102-merge-queue-runs-the-kind-e2e.md) | The merge queue runs the kind e2e on the queue commit | Accepted (procoduck, 2026-11-09); decisions 2, 3 and 6 superseded in part by [0105](0105-merge-queue-route.md) |
| [0103](0103-recorded-review-verdict-check.md) | A recorded review verdict, checked by `review`, replaces the second-owner approval outside `.github/` | Deprecated (2026-11-11, #546: the check is removed; see the amendment). Earlier: Accepted (direction by procoduck, 2026-11-09; details by the implementing lane); amended 2026-11-11: the review verdict is advisory, not a gate |
| [0104](0104-work-claims-reduced-to-the-lock.md) | Work claims reduced to the lock: no lease, no heartbeat, holder is login and lane | Accepted (procoduck, 2026-11-09: "reduce claims to the lock"); amended 2026-11-11 (below: the per-human cap is off by default) and 2026-11-26 (below: `claim` is not required, #682) |
| [0105](0105-merge-queue-route.md) | One route to main: the merge queue, and drafts run nothing | Accepted (procoduck, 2026-11-09; built in PR A #479 and PR B #487; amended 2026-11-11, below) |
| [0106](0106-install-mark-owns-openshell-objects.md) | An install mark decides which OpenShell objects an install owns | Superseded by [0119](0119-agent-substrate-execution-layer.md) (was: Accepted) |
| [0107](0107-restore-hold-mode.md) | Restore-hold mode: a restored install starts held | Accepted |
| [0108](0108-docs-site-in-its-own-repository.md) | The docs site lives in its own repository; this repository owns the tested commands | Accepted (maintainer decisions of 2026-11-10, issue #491); decision 9 amended 2026-11-11 (below, issue #127) |
| [0109](0109-automated-restore-drill.md) | Automated restore drill | Accepted (amended 2026-11-13: phase 3 and the OIDC provider; amended 2026-11-16: every tag is gated by its own kind drill, #1039) |
| [0110](0110-held-copy-isolation.md) | A restored copy does not act as its source | Accepted (decided by procoduck, 2026-11-10). Decisions 1, 2, 3, 5 and 6 record his answers; decision 0, the guards of decision 4 and decision 7 are the design they rest on. |
| [0111](0111-ci-requirements.md) | CI requirements | Accepted |
| [0112](0112-harness-definitions.md) | Harness definitions: any harness that speaks ACP, described as data | Accepted (direction by procoduck, 2026-11-11). Not built: delivery comes after the core release, except the groundwork under "Timing" |
| [0113](0113-agent-package-access.md) | Agent package access: straight to allow-listed registries, in four levels | Accepted (direction by procoduck, 2026-11-11). Not built: delivery comes after the core release |
| [0114](0114-model-credentials-by-type.md) | Model traffic always through the gateway; credentials handled by type | Accepted (direction by procoduck, 2026-11-11). Not built: delivery comes after the core release. Decision 5 names no qualifying auth type yet (Verification) |
| [0115](0115-document-metadata.md) | Document metadata: one area and controlled tags on every doc | Accepted |
| [0116](0116-rpc-facts-and-request-entry.md) | RPC facts and the request entry | Accepted (decided by the maintainer, 2026-11-23, in the decision comment on #771) |
| [0117](0117-simplified-technical-english.md) | Simplified Technical English for public project text | Accepted |
| [0118](0118-hack-logic-in-go.md) | Logic in hack/ moves to Go programs that run with go tool | Accepted; amended 2026-11-17 (wrapper deletion) and 2026-12-04 (built tools, group ports), below |
| [0119](0119-agent-substrate-execution-layer.md) | Agent Substrate is Koinon's execution layer | Accepted (decisions D1-D11 settled by the maintainer on 2026-11-18; accepted 2026-11-18 after the phase 0 proofs reported, see Verification) |
| [0120](0120-execution-hardening-defaults.md) | Execution hardening defaults | Accepted (decisions D1, D2, D5 and D7 settled by the maintainer on 2026-11-18) |
| [0121](0121-run-evidence-export-job.md) | Run-evidence export as a chart Job | Proposed |
| [0123](0123-a2a-external-edge.md) | External A2A edge | Proposed |
| [0124](0124-mise-lint-tool-versions.md) | Trial of mise for the versions of five lint tools | Accepted |
| [0125](0125-hide-unreviewed-mcp-tools.md) | Hide MCP tools that no admin reviewed | Proposed (needs main: ADR number) |
| [0126](0126-web-ui-v2.md) | Web UI v2: brand look, org home, platform console and new-agent flow | Accepted (maintainer decisions of 2026-11-24; mockups approved: "Mocks lgtm") |
| [0127](0127-chat-adapter-pure-core.md) | Slack and Teams adapter as a pure event-to-actions core | Proposed (step 1 of #24: the maintainer reviews this ADR before any code); amended by [0130](0130-external-actor-kind.md) (the identity of an `external` actor is a row, not payload fields) |
| [0128](0128-substrate-provisioner.md) | A provisioner holds the global Substrate role | Accepted (decided by the maintainer on 2026-11-26) |
| [0129](0129-agent-environment-requests.md) | Agent environment requests and network patterns | Accepted (the maintainer decided on 2026-11-30, issue #616). Amends [0015](0015-agent-environment-and-browser.md), [0113](0113-agent-package-access.md) and [0120](0120-execution-hardening-defaults.md) section 2, items 1 and 5 |
| [0130](0130-external-actor-kind.md) | The external actor kind: people without a Koinon account on the task timeline | Accepted (issue #1408; the maintainer accepted it on 2026-11-26) |
| [0131](0131-sealed-columns-declared-by-owner.md) | Sealed columns are declared by their owner | Proposed (issue #700, 3D-1; the maintainer accepts it); amended 2026-12-10 (below) |
| [0132](0132-remove-previous-gateway-driver.md) | Remove the previous gateway driver in v0.1 | Accepted (procoduck, 2026-12-09; issue #1334; the maintainer decided on 2026-12-01 to remove the previous gateway driver in v0.1); amendment of 2026-12-14 accepted (procoduck, 2026-12-14, #1837, below: two koinon-api replicas, the retry of a failed `Report` and the dial timeout of the State client); amendment of 2026-12-14 accepted (procoduck, 2026-12-15, #1918, below: a per-agent tool surface, `full` or `progressive`); note of 2026-12-14 (#1838, below: koinon-gateway exports its own traces when an operator turns it on) |
| [0133](0133-work-items-and-board-rules.md) | Work items and board rules | Accepted (procoduck, 2026-12-03: PR #1650 and #1652 merged); amended 2026-12-07 and 2026-12-09 (below) |
| [0134](0134-retire-work-claims.md) | Retire work claims | Proposed; amended 2026-12-07 (below) |
| [0135](0135-github-workflow-pull-requests-merge-through-the-queue.md) | GitHub workflow pull requests merge through the queue | Accepted (procoduck, 2026-12-07) |
| [0136](0136-url-policy-refuses-non-global-addresses.md) | The URL policy refuses addresses that IANA marks not globally reachable | Proposed |
| [0137](0137-outside-contributions.md) | Outside contributions | Accepted (procoduck, 2026-12-07); amended by [0134](0134-retire-work-claims.md) (amendment of 2026-12-07) and [0133](0133-work-items-and-board-rules.md) (amendment of 2026-12-09) |
| [0138](0138-ghcr-retention-rule.md) | GHCR retention rule and a cleanup tool for old package versions | Proposed |
| [0139](0139-package-access-at-normal-addresses-substrate-ends-tls-koinon.md) | Package access at normal addresses: Substrate ends TLS, koinon-gateway decides | Accepted (2026-12-17, the maintainer decided on #1998). Not built yet: the old rules hold until the switch of this design is on |
