---
status: accepted
date: 2026-11-11
area: runtime-sandbox
tags: [egress, dependencies, registry, openshell]
amends: ["0015", "0079", "0080"]
relates: ["0006", "0045", "0061", "0084", "0091", "0112"]
---
# 0113. Agent package access: straight to allow-listed registries, in four levels

- Status: Accepted (direction by procoduck, 2026-11-11). Not built: delivery comes after the core release
- Amended by: [0119](0119-agent-substrate-execution-layer.md) (Agent Substrate execution layer); [0129](0129-agent-environment-requests.md) (agent environment requests and network patterns), [0139](0139-package-access-at-normal-addresses-substrate-ends-tls-koinon.md)
- Date: 2026-11-11
- Area: runtime-sandbox
- Tags: egress, dependencies, registry, openshell
- Amends: [0015](0015-agent-environment-and-browser.md) (self-installs no longer go through a pull-through
  cache that Koinon runs), [0079](0079-dependency-cooldown.md) (an advisory minimum age for what agents
  install), [0080](0080-tool-set-matches-egress-and-escape-hosts.md) (the tool set follows four access
  levels)
- Relates to: [0006](0006-identity-layers.md) (credentials as provider records),
  [0045](0045-openshell-hardening-defaults.md), [0061](0061-image-pull-secrets-and-registry-mirrors.md),
  [0084](0084-leak-guard.md), [0091](0091-leak-guard-by-destination.md),
  [0112](0112-harness-definitions.md) (registry connections, the block list)
- Verification: Pending, no tracking issue yet: whether an OpenShell network rule can cover any program
  (decision 2)

## Context

Agents need to install tools and a project's dependencies to do their work. ADR 0015 decided that they
install into their home with ordinary tools (mise, uv, npm) "from allowlisted sources through a
pull-through cache", and left two questions open: which cache product, and how the network policy
expresses "allowlisted sources" when installs go through many programs. Nothing of it is built; a sandbox
has no web access today (`agentconfig.Config.WebEgress` returns false).

procoduck wants a default list that can be extended, support for company package proxies with a login and
a private CA, and does not want Koinon to rebuild Artifactory.

Facts checked on 2026-11-11 (sources under "Upstream verification"):

- **Cloud-hosted agents control installs by destination host, through an egress proxy.** None documents a
  package mirror it runs, a per-package list, a minimum age or lockfile enforcement. Claude Code's cloud
  environments publish a default list of 204 hosts, GitHub's Copilot cloud agent 217; Codex's preset is
  reported at about 70. The categories are the same: language registries, OS mirrors, container
  registries, code hosts and tool download sites.
- **The levels are the same everywhere:** none, a curated default with custom additions, and unrestricted.
- **Broad entries on a default list become exfiltration channels.** A documented attack on Codex used
  `azure.com` from its preset. Claude's list contains `*.amazonaws.com` and `*.googleapis.com`. Copilot's
  is narrower and scopes some entries by URL path.
- **Private registry logins follow two models:** environment variables inside the sandbox (Copilot, Cursor,
  Codex's setup phase), or a header injected at the egress proxy so that the secret never enters the
  sandbox (Claude's network secrets, E2B, Modal).
- **OpenShell already gives Koinon the second model:** egress is denied by default, a rule matches host,
  method and URL path, and a placeholder is swapped for the real credential on the way out.
- **npm, pnpm, Yarn, Bun, uv and pip each have a native minimum-release-age setting.** A setting inside the
  sandbox can be changed by the agent.
- **Small proxies with package semantics exist:** Verdaccio for npm (allow and block lists and a minimum
  age), Athens for Go modules, and newer single binaries that cover several ecosystems.

## Decision

_(Changed by [0119](0119-agent-substrate-execution-layer.md): registry rules are gateway routes; phase 2.)_

1. **Agents install straight from allow-listed registries, read-only.** A sandbox may send read requests
   (GET and HEAD) to the registry hosts its level allows. A private registry's login is an OpenShell
   provider record, injected on the way out; it never enters the sandbox. The company's CA certificate is
   added to the sandbox's trust store: it is public material.
2. **How the rule names the calling program is decided after a spike** (Verification). Installs go through
   many programs (`node`, `uv`, `curl`, `git`), and today's rules name each program's real path.
3. **Koinon builds no package proxy.** An install that wants per-package control, a cache or an enforced
   minimum age points its registry connection (ADR 0112, decision 16) at a proxy the customer already runs
   or a small open-source one. Koinon documents this and tests one small option as a reference setup.
4. **Four levels, set per agent:**

   | Level | The sandbox may reach | Who sets it |
   | --- | --- | --- |
   | Off | no registry | org admin |
   | Default | Koinon's default list | org admin |
   | Default plus custom | the default list and hosts the org adds, within a ceiling the platform admin sets | org admin |
   | Unrestricted | any host | org admin, once a platform admin has enabled the level for the install |

   _(Changed by [0139](0139-package-access-at-normal-addresses-substrate-ends-tls-koinon.md): what each level gives, decision 6.)_

5. **The default list is narrow:** language registries, OS mirrors and tool download sites, scoped by URL
   path where a host serves more than packages, and with no wildcard over a cloud provider's domain.
   _(Changed by [0139](0139-package-access-at-normal-addresses-substrate-ends-tls-koinon.md): the known-host list, decision 7.)_
6. **Unrestricted is off for an install until a platform admin enables it**, with the consequence stated:
   an unrestricted agent can send data to any host, so Koinon's egress controls no longer protect it. Each
   such agent shows a badge, and setting the level is audited. Unrestricted lowers only Koinon's own
   egress limit for that agent. It does not change [0045](0045-openshell-hardening-defaults.md): the policy
   still runs with `enforcement: enforce` in every tier, no secret enters the sandbox environment, no
   credential goes uninspected, and this level does not relax the default-deny NetworkPolicy of that ADR.
   Nothing here leaves room to weaken [0045](0045-openshell-hardening-defaults.md).
   _(Changed 2026-12-14, issue #1748: the badge is a field that the server computes; see the amendment of
   2026-12-14 below.)_
   _(Changed by [0139](0139-package-access-at-normal-addresses-substrate-ends-tls-koinon.md): the badge, decision 6.)_
7. **The tool set follows the level** (ADR 0080): a harness's built-in web tools are offered only when the
   sandbox can use them, which is the unrestricted level.
   _(Changed by [0139](0139-package-access-at-normal-addresses-substrate-ends-tls-koinon.md): built-in web tools for an open agent only.)_
8. **A minimum age is set by default and is advisory.** Koinon configures each package manager's native
   setting in the sandbox to the three days of ADR 0079. It stops the accidental install of a release
   published minutes ago. The agent can change it; the UI and the documentation say so. Only a proxy
   (decision 3) enforces it.
   _(Changed 2026-12-14, issue #1748: the variable of each client and the cut-off; see the amendment of
   2026-12-14 below.)_
   _(Changed by [0139](0139-package-access-at-normal-addresses-substrate-ends-tls-koinon.md): not set for an agent with a registry connection.)_
9. **The platform block list of ADR 0112, decision 19, also applies here** where a rule can express it (a
   package's path on a registry host).
10. **Harness delivery is not affected.** The control plane fetches harness packages itself (ADR 0112,
    decision 12).

## Alternatives considered

- **A package proxy that Koinon builds.** Per-package lists, an enforced minimum age and a cache on every
  install. Rejected: it is the Artifactory-like component procoduck does not want to build, and no
  cloud-hosted agent runs one.
- **Bundle an existing proxy in every install.** Control and caching without writing one, at the price of
  extra services to deploy, upgrade and secure, small installs included.
- **The agent asks Koinon and the control plane delivers.** Strongest control and audit. An ordinary
  `npm install` in a repository would not work, so real projects could not be built.
- **Three levels, without unrestricted.** Keeps the egress model for every agent. procoduck chose to offer
  the level, gated by the platform admin (decision 6).
- **A broad default list.** More works without configuration, and the default then contains known
  exfiltration channels.
- **No minimum age without a proxy, or a proxy required for any install.** The first lets agents install
  releases minutes after publication by default. The second leaves a laptop or small install with agents
  that cannot install anything.

## Consequences

- Positive: no new component; the pattern is the one cloud-hosted agents use, with the stronger of their
  two login models.
- Positive: a company's existing proxy works as it is, behind the registry connection.
- Negative: without a proxy there is no per-package control, no cache and no enforced minimum age.
- Negative: the default list is a product Koinon has to keep current.
- Negative: an unrestricted agent is outside the egress model, and the leak guard by destination (ADR
  0091) has no fixed set of sinks to reason about for it.
- Negative: installs repeat after a home is restored, because home checkpoints exclude package caches and
  `node_modules` (ADR 0032).
- Follow-ups: the default list; the level on the agent and its API; the registry connection as a provider
  record with a CA bundle; the reference proxy setup; the amendments to ADR 0015 and 0080 below.

## Amendment (2026-12-14, issue #1748): the badge and the minimum age as built

The maintainer decided on 2026-12-14:

1. **An e2e-only client layer.** The kind e2e proves the package clients with an image layer on top of the
   harness overlay that adds pinned pip, uv and curl, built in `test/e2e/kind/images.sh`. The product image
   does not change.
2. **pip.** `PIP_UPLOADED_PRIOR_TO` is a fixed time three days before the start. The fake index of the e2e
   (`cmd/koinon-fakepublic`) serves the PEP 691 JSON form with an old upload time. The documentation gives the
   error that pip shows on an index without upload times, and how the agent changes or clears the setting.
3. **uv and npm.** uv gets `UV_EXCLUDE_NEWER=P3D`. npm gets `npm_config_before`, a fixed time three days
   before the start.
4. **The badge (decision 6)** is a bool that the server computes on the agent. It is true when the effective
   level is unrestricted (the level is unrestricted and the platform enabled it), or when the environment has
   an active `*` entry ([0129](0129-agent-environment-requests.md) decision 9). The web shows "Unrestricted
   network" in a warning style, with the tooltip "Koinon's egress controls do not protect this agent".

As built:

- The bool is `unrestricted_network` on `Agent` and also on `AgentSummary`, because the agents list reads
  `ListAgentSummaries`. `GetAgent`, `ListAgents` and `ListAgentSummaries` set it.
- An active `*` entry counts only where it is in effect, as `SpecOf` applies it: the badge is false at the
  level off and while the platform has not enabled the unrestricted level. The badge follows the agent's
  configuration, not the state of the install: an install without an egress listener marks the same agents.
- koinon-agentd sets the minimum age (decision 8) in the harness environment, for each registry that the
  agent can reach: `pypi.org` for pip and uv, `registry.npmjs.org` for npm. The cut-off is taken when the run
  starts. The variables are not in the replay hash of the setup, so a new cut-off does not run the setup
  again. A variable of the agent environment comes after them and replaces them.
- The setting stays advisory: the agent can change or clear it, and an environment variable has a higher
  rank than the setting of a project. The agent environment form and `docs/dev/egress-clients.md` say so.
  pip stops with `ERROR: Index <url> does not provide upload-time metadata.` on an index without upload
  times; an empty `PIP_UPLOADED_PRIOR_TO` clears its setting, and `UV_EXCLUDE_NEWER=false` clears uv's.
- The proof is the agent environment story of the kind e2e (E9 to E11): uv and pip install a package from
  the fake index through `<egress>/egress/<host>/simple/`, with the public placeholder as the password of the
  index URL and no other header, and the gateway logs each request as allowed with the agent's identity;
  curl at `KOINON_EGRESS_URL` with `KOINON_EGRESS_HEADER` gets HTTP 200. The client layer
  (`test/e2e/kind/clients/Dockerfile`) pins pip and uv by the sha256 of their wheels, and takes curl and its
  libraries from the pinned `harness-base-fetch` image of the same snapshot, so its build makes no apt call.

## Open questions

No tracking issue exists yet for these; each needs one (ADR 0046, decision 7).

- The spike of decision 2, and what Koinon does if a rule cannot cover any program.
- Whether `environment.lock` and the promotion of common tools by org admins (ADR 0015) stay as decided.
- How the leak guard treats an unrestricted agent.

## Upstream verification

Checked 2026-11-11 by reading documentation and source; nothing was run. Several documentation hosts were
not reachable, so Codex cloud and Cursor rest on search summaries.

- Claude Code cloud environments: https://code.claude.com/docs/en/cloud-environments.md (default allowed
  domains, network secrets, levels None, Limited and Full).
- GitHub Copilot cloud agent: `github/docs`, `content/copilot/reference/copilot-allowlist-reference.md`
  and `customize-the-firewall.md`.
- OpenAI Codex: `openai/codex`, `codex-rs/network-proxy/README.md` (the local proxy: read-only mode,
  credential substitution).
- E2B and Modal SDK source (header rules applied outside the sandbox).
- OpenShell: `third_party/openshell/proto/sandbox.proto` (L7 rule: method, path, query; `NetworkBinary`
  has a path only).
- Package managers: npm `min-release-age`, pnpm `minimumReleaseAge`, Yarn `npmMinimalAgeGate`, Bun
  `minimumReleaseAge`, uv `exclude-newer`, pip `--uploaded-prior-to`, each read in its repository.
- Proxies: Verdaccio 7.1.0 (`@verdaccio/package-filter`, `minAgeDays`), Athens v0.20.0 (`FilterFile`).

## Links

- [0015](0015-agent-environment-and-browser.md), [0080](0080-tool-set-matches-egress-and-escape-hosts.md),
  [0112](0112-harness-definitions.md)
- `internal/reconciler/plugins.go` (today's `npm_registry` rule), `internal/agentconfig/agentconfig.go`
