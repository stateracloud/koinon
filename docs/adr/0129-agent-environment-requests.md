---
status: accepted
date: 2026-11-30
area: runtime-sandbox
tags: [egress, sandbox, mcp, approvals, agent-home, registry]
amends: ["0015", "0113", "0120"]
relates: ["0032", "0042", "0065", "0075", "0080", "0091", "0119"]
---
# 0129. Agent environment requests and network patterns

- Status: Accepted (the maintainer decided on 2026-11-30, issue #616). Amends [0015](0015-agent-environment-and-browser.md), [0113](0113-agent-package-access.md) and [0120](0120-execution-hardening-defaults.md) section 2, items 1 and 5
- Amended by: [0139](0139-package-access-at-normal-addresses-substrate-ends-tls-koinon.md)
- Date: 2026-11-30
- Area: runtime-sandbox
- Tags: egress, sandbox, mcp, approvals, agent-home, registry
- Amends: [0015](0015-agent-environment-and-browser.md), [0113](0113-agent-package-access.md), [0120](0120-execution-hardening-defaults.md) (section 2, items 1 and 5)
- Relates to: [0032](0032-agent-home-checkpoints.md), [0042](0042-ask-tier-park-and-execute.md), [0065](0065-work-model-tasks-inbox.md), [0075](0075-isolation-tiers.md), [0080](0080-tool-set-matches-egress-and-escape-hosts.md), [0091](0091-leak-guard-by-destination.md), [0119](0119-agent-substrate-execution-layer.md)

## Context

An agent sets up its own environment ([0015](0015-agent-environment-and-browser.md)): no image holds a language
toolchain, and the agent installs what it needs. Today it cannot get a new registry or host. A human has to
change the grant ([0113](0113-agent-package-access.md) decision 4). `agentconfig.WebEgress()` returns false, so no
grant opens an arbitrary host, and a new research agent cannot fetch a public web page.

Prior art (research of 2026-11-30, primary docs read): no hosted platform lets the agent change its own egress by
itself. Claude Code cloud, Codex cloud, Copilot and Cursor use an environment that a human edits. Devin needs a
human approval for each proposal. Claude Code's local sandbox prompts on the first request to a new domain. All of
them persist a setup script or a snapshot, never what the agent did in a session. Claude Code cloud (None,
Limited with a `*.` wildcard, Full) and Codex (None, Common dependencies, All) show the level and pattern shape. Our
flow has no product prior art as a whole; each part has some. The Koinon API already decides ask-tier calls
([0042](0042-ask-tier-park-and-execute.md), [0120](0120-execution-hardening-defaults.md) section 3).

Facts of the code on `main`: egress hosts are gateway routes with an exact host
(`internal/gateway/route`); org and agent routes reach the gateway through the State stream; the actor egress
policy of the sandbox allows only Koinon's gateway listeners
(`internal/execution/substrate/egresspolicy.go`). L4 default-deny and the refusal of wildcard hosts at L4
([0075](0075-isolation-tiers.md) amendment 13) hold in every tier.

## Decision

1. **Network config is a list of host patterns per agent.** A pattern is an exact host (`pypi.org`), a suffix
   glob (`*.pythonhosted.org`) or `*`. `*.example.com` matches one or more labels below `example.com`, never
   `example.com` itself. `*` matches every host. A pattern has no port, path, IP literal or other wildcard. The
   default stays deny: an agent with no pattern reaches no host. A pattern gives the methods GET and HEAD on
   every path of the host. A write method needs an explicit rule and a human decision.
   _(Changed by [0139](0139-package-access-at-normal-addresses-substrate-ends-tls-koinon.md): the default is the class of the agent; a listed agent has exact names only.)_
2. **All traffic still goes through the gateway.** A pattern is a gateway route (ADR 0120 section 2 item 5 and
   [0080](0080-tool-set-matches-egress-and-escape-hosts.md)): logged, with L7 rules, method and path enforced, the
   refusal header `Koinon-Egress-Refusal`, and the existing URL policy at the dial (no loopback, link-local,
   metadata or private address, for a name that resolves to one too). The L4 layer stays as it is: the sandbox
   reaches only the gateway, so the wildcard-host refusal at L4 holds. A pattern is a match rule inside the
   gateway, not an L4 destination. This amends ADR 0120 section 2 item 1 in text only: "wildcard hosts stay
   refused" applies to L4 and to credentialed routes, and no longer to a gateway route without a credential.
   _(Changed by [0139](0139-package-access-at-normal-addresses-substrate-ends-tls-koinon.md): decisions 2 and 3.)_
3. **A pattern never carries a credential.** A credentialed route stays an exact host. `route.Compile` refuses a
   pattern route with a credential. When an exact route and a pattern both match a request, the exact route
   decides, so the credential of the exact route is attached and the pattern never changes that. **The refusal
   of an exact route is final:** when an exact-host route of the same host and port serves the agent (a
   platform, org or agent route), no pattern is consulted for that host. A request that the exact route
   refuses (method, path or query) stays refused, and a `*` or glob never reaches a path that an org kept narrow
   on a registry or forge route. A route of another org does not serve the agent and settles nothing. **The
   platform block list wins over every pattern:** each entry (an exact host or a glob) becomes a block route of
   each agent that has a glob or `*` (`route.Route.Block`, carried in the State stream). The gateway checks the
   block routes in its route decision before it consults any pattern, so an approved `*` or `*.example.com`
   never reaches `bad.example.com` when the block list names it. A block route does not refuse a request that
   an exact-host route serves: the block list limits patterns, not the org's own registry and forge grants.
   _(Changed by [0139](0139-package-access-at-normal-addresses-substrate-ends-tls-koinon.md): where the refusal of an exact route is final.)_
4. **The agent asks at run time with an MCP tool `environment_request`** on the Koinon MCP listener of the
   gateway (every actor already reaches it). One call carries one request of one kind:
   - `network`: host patterns and, optionally, extra methods, with a purpose text;
   - `registry`: the name of a preset of Koinon's default list (`pypi`, `npm`, `crates`, ...);
   - `tool`: a mise tool and version (the agent installs it; this entry only records it in the spec);
   - `env_var`: a non-secret name and value;
   - `setup_step`: an idempotent command that is replayed (decision 7).
   The result is `applied`, `pending` (with a request id) or `denied` (with a fixed reason code). A request for
   a credential is not a kind: credentials come only from org grants, never from a request.
   The tool is a built-in target of the Koinon MCP gateway ([0123](0123-a2a-external-edge.md)):
   the target `environment` with the tool `request`, which an agent sees as `environment_request`. It is a
   platform target, not an org target, and the reconciler grants it to every active agent when the gateway
   serves the MCP path. The gateway runs the tool and asks koinon-api over a route on the internal listener
   (`GatewayEnvironmentService`, behind the gateway bearer token, like the approval route). The gateway database
   login has no right on the spec or approval tables. koinon-api reads the org and the agent itself and refuses a
   request for an agent that is not active.
   _(Changed by [0139](0139-package-access-at-normal-addresses-substrate-ends-tls-koinon.md): the kind `registry` ends.)_
5. **The Koinon API decides, never the guest** (ADR 0120 section 3). The policy is a pure function of the
   request, the agent's [0113](0113-agent-package-access.md) level and the platform ceiling:
   - auto: a preset or an exact host or suffix glob inside the level (Default: the default list; Default plus
     custom: the default list and what the ceiling allows; Unrestricted: any host, but the wide patterns below
     still ask); GET and HEAD only; `tool`, non-secret `env_var` and `setup_step` at a level other than Off.
     Routine is auto. An approval on a routine call is a bug. Auto decisions are audited, not prompted: each
     one writes the org audit event `agent.environment.auto_applied` with the kind and the subject (a host, a
     preset, a tool or a variable name, never a value). "The org's hosts" of ADR 0113 are the hosts that an org
     admin sets in the operator settings (decision 6), inside the ceiling; there is no other org host list, so
     an agent's request is auto only inside the default list and the ceiling. This is the narrower reading of
     issue #616 ("the ceiling: how a platform admin expresses the limit within which org admins add hosts").
   - ask: a host or glob outside the ceiling when the level allows custom hosts; any write method; and **the
     wide patterns, always, at every level that has patterns**: `*`; a glob over a public suffix of the public
     suffix list (ICANN or private section: `*.co.uk`, `*.github.io`, `*.githubusercontent.com`), a glob at a
     wildcard rule of that list (`*.compute.amazonaws.com`), or a glob over a multi-tenant cloud domain that
     the list covers below it (`*.amazonaws.com`, `*.us-east-1.amazonaws.com`), with reason `public_suffix`;
     and a glob wider than a block list entry (`*.example.com` while `bad.example.com` is blocked), with reason
     `covers_blocked_host`. Such a glob is refused in `agentEnvironment.allowedHosts` too. The gateway still
     refuses the blocked hosts of an approved wide pattern (decision 3). An ask parks as an ask-tier call and uses the approval flow and `ApprovalScope`
     (once, task, agent) with the usual expiry. In detail: one approval request per host pattern, with the
     connector `koinon-environment`, the tool `environment_request` and the pattern as its target, so a scope
     that a human gave once matches the same pattern later (`approvalscope.Match` is exact on agent, connector,
     tool and target). A scope of `once` makes the entry a task entry that ends with the task; `task` does the
     same; `agent` makes an agent entry that ends at the scope expiry. The human decides in the usual approval
     view, and there is no second approval UI. A denied, expired or failed approval ends the pending entry.
     An ask needs a running run to park; a request without one is refused with a fixed reason code.
   - The Unrestricted level counts only when the platform admin enabled it. An agent row that says Unrestricted
     while the ceiling does not allow it is treated as Default plus custom, for a new request and for every
     reconcile pass. A host of an active entry that the ceiling denies later (a block list entry, Unrestricted
     switched off) gets no route; the reconciler drops it and logs it.
   - deny: the Off level (for every kind); an IP literal, a private or metadata name; a pattern that the platform block list
     covers; `*` when the platform admin did not enable Unrestricted; a value that looks like a secret in an
     `env_var` or a setup step; any request that would put a credential in the sandbox.
   The platform ceiling is install config, not a hard-coded list: the chart values `agentEnvironment.allowedHosts`,
   `agentEnvironment.blockedHosts` and `agentEnvironment.unrestrictedEnabled` become flags of koinon-api and of the
   reconciler (platform settings of ADR 0100 are Helm-set flags, so the flags are recorded there). The values are
   validated by the chart schema and again at start. Only a platform admin changes them.
   _(Changed by [0139](0139-package-access-at-normal-addresses-substrate-ends-tls-koinon.md): which host needs a request: decisions 6 to 8.)_
6. **Operator settings per agent.** An org admin edits the same record by hand: host patterns, non-secret
   environment variables and one setup script. This is a human decision, so it needs no ask, but it is bound by
   the ceiling of decision 5 (an operator sets `*` only when the platform enabled Unrestricted) and it is audited.
   The RPCs are `GetAgentEnvironment`, `SetAgentEnvironment` (the operator's entries become equal to the request;
   the agent's own requests stay), `DecideAgentEnvironmentEntry` (only for a pending entry that has no approval
   request) and `RevokeAgentEnvironmentEntry`, for admins and owners. The audit rows carry names and hosts, never
   a variable value.
7. **A server-side environment spec persists the approved changes.** The spec is a versioned record per agent:
   host patterns, tools, environment variables, setup steps, each with its source (operator or request), scope
   and expiry. The record is the authority; the agent home never holds policy and no file in the home opens
   egress. The home keeps the project's own lock files (`mise.toml` with `mise.lock`, `uv.lock`,
   `package-lock.json`). On create and on restore of a sandbox, agentd replays the spec: it sets the
   environment variables, runs `mise install --locked` and then the setup steps, as the agent user, with the
   same network rules as the agent. Home checkpoints exclude caches and `node_modules` ([0032](0032-agent-home-checkpoints.md)),
   so the replay is what makes a restored sandbox equal. The variables and the package manager settings go in the
   environment of the harness process (an `env` prefix of the launch command), so nothing is written to the home.
   For each registry preset that the agent may reach, the package manager points at the gateway egress base URL
   (`<egress>/egress/<host>/`): `PIP_INDEX_URL` and `UV_DEFAULT_INDEX`, `npm_config_registry`, `GOPROXY` and
   `GOSUMDB`, and mise's `MISE_URL_REPLACEMENTS` (decision 14). A replay marker (the hash of the replayed spec)
   lives in the sandbox's `/tmp`, not in the home, so a new or restored sandbox replays and a running one does
   not. A replay step that exits non-zero does not fail the run, because a setup that cannot work would fail
   every run of the agent and the agent could not fix it: the replay stops at that step and writes no marker
   (the next new sandbox tries again), koinon-agentd records the run event `run.environment_replay_failed`
   (step, exit code, end of the error output) for the operator, and the same text opens the agent's prompt
   with a pointer to `environment_request`. A fault of the sandbox itself (the exec fails) still fails the run.
   A refusal of a host without a route (`Koinon-Egress-Refusal: no_route`) names the tool `environment_request`
   and no host, so the agent can ask and learns nothing about the routes of others.
   _(Changed 2026-12-15, issue #1932: uv gets `UV_INDEX_URL` in place of `UV_DEFAULT_INDEX`, so a `--index-url`
   flag of the agent wins. See `docs/dev/egress-clients.md`.)_
   _(Changed by [0139](0139-package-access-at-normal-addresses-substrate-ends-tls-koinon.md): the package manager settings end.)_
8. **Applied live.** An approved pattern becomes a route of that agent in the State stream and the gateway
   applies it without a sandbox restart. The actor egress policy does not change, because it already allows the
   gateway. A route that fails to compile closes the org routes, as before (ADR 0120 section 2 item 2).
   _(Changed by [0139](0139-package-access-at-normal-addresses-substrate-ends-tls-koinon.md): an approved host also changes the actor policy.)_
9. **`*` and the leak guard.** An agent with `*` is outside the destination model of the leak guard
   ([0091](0091-leak-guard-by-destination.md) has no fixed sinks to reason about for it). The agent shows the badge of
   [0113](0113-agent-package-access.md) decision 6, and each grant of `*` is audited. Credentials stay out of
   the sandbox, so `*` lets an agent send its own data out, not a secret.
   _(Changed 2026-12-14, issue #1748: the badge is the field `unrestricted_network` that the server computes.
   It is true for an active `*` entry while the platform enables the unrestricted level, at every level but off.
   See the amendment of 2026-12-14 in [0113](0113-agent-package-access.md).)_
   _(Changed by [0139](0139-package-access-at-normal-addresses-substrate-ends-tls-koinon.md): decision 6.)_
10. **Promotion.** An org admin can promote an agent's spec into a template or the org default (ADR 0015 keeps
    this), and sees which requests were auto-approved most.

11. **The default list** (the presets of decision 4) is kept in code, in `internal/agentenv`: `pypi`, `npm`,
    `crates`, `go`, `mise` and `github`, each a fixed set of hosts with GET and HEAD. A maintainer changes it in
    a normal pull request, with the dependency-age and review rules of any code change; a preset names hosts,
    never a path and never a credential. A request for a preset that is not in the list is denied with the
    reason `unknown_preset`. A platform setting for extra presets is not part of this ADR; the platform ceiling
    (decision 5) is the way to extend it.
   _(Changed by [0139](0139-package-access-at-normal-addresses-substrate-ends-tls-koinon.md): the known-host list, decision 7.)_
12. **Block list by path per registry is not a v0.1 control.** The platform block list names hosts and host
    globs only (decision 5, `ReasonBlocked`). A route that allows a whole registry host cannot hide one
    package or one path on it. An operator who needs that keeps the registry out of the ceiling and uses an
    exact route with explicit path prefixes (the route classes of [0080](0080-tool-set-matches-egress-and-escape-hosts.md)
    already enforce paths). A per-path block list on a pattern route is deferred to a follow-up issue.
13. **No reference proxy ships with Koinon.** The gateway is the only enforcement point and it already logs and
    enforces L7 rules. An org that runs its own mirror (Artifactory, Nexus, devpi) adds its host as an exact
    pattern (decision 1) or an exact route with a credential (decision 3); the platform allows its internal
    address through `--egress-allowed-hosts`. That allowance never reaches a pattern route: a route that only a
    pattern allowed dials with a URL policy that has no allowed internal hosts (decision 2).
   _(Changed by [0139](0139-package-access-at-normal-addresses-substrate-ends-tls-koinon.md): a registry connection, decision 9.)_
14. **Downloads go through the gateway too, with L7 on every route.** A package manager reads an index on
    one host and downloads from another. No raw CONNECT tunnel is opened for that (ADR 0120). Per manager:
    - pip and uv: a PyPI simple index (PEP 503 HTML, PEP 691 JSON) links to absolute
      `https://files.pythonhosted.org/...` URLs, and neither tool has a setting for a download base. The
      gateway does what an artifact proxy does (devpi, which serves mirrored files through itself unless
      `mirror_use_external_urls` is set; Artifactory and Nexus remote repositories): for a GET of a path under
      `/simple/` with an index media type, it rewrites each absolute `https://<host>/` link to the gateway form
      `/egress/<host>/`, which the client resolves against the index URL. The download then comes to the
      gateway again and its route table decides it (the `pypi` preset holds `files.pythonhosted.org`). Only
      index pages are rewritten, up to 32 MiB; package files and pages fetched through `*` pass unchanged.
    - npm: its `replace-registry-host` default (`npmjs`) already replaces `registry.npmjs.org` in tarball URLs
      with the configured registry, so `npm_config_registry` is enough.
    - Go: the module proxy protocol has only paths relative to `GOPROXY`.
    - mise: its documented `url_replacements` setting (`MISE_URL_REPLACEMENTS`, a JSON object of `regex:`
      rules applied in order) gets one anchored rule per host pattern of the agent, which sends
      `https://<host>/...` to `<egress>/egress/<host>/...`; a redirect comes back from the gateway already in
      its form.
    Prior art read on 2026-12-01: mise settings (`url_replacements`, `node.mirror_url`), npm config
    (`replace-registry-host`), the devpi-server changelog (`mirror_use_external_urls`).
    **Open:** these clients send no actor token header. On OpenShell only git carries the token (its token
    file is a git configuration, ADR 0120 interim of 2026-11-26), so pip, uv, npm, mise and a plain web fetch
    reach the gateway without an identity and get `no_token`. On Agent Substrate the egress hop outside the
    guest replaces the actor token placeholder, but only in a header that the request already carries (#1386).
    Update of 2026-12-01 (#616): a sandbox gets the gateway's egress listener when its agent has environment
    routes, not only when it has a code-host grant. The agent daemon sets `KOINON_EGRESS_URL` (the
    `/egress/` base) and `KOINON_EGRESS_HEADER` (the token header with the public placeholder, not a secret)
    when the agent has a host, so the agent's own HTTP clients (curl, a script) send the header and reach
    an allowed host. pip, uv and mise cannot add a custom header; they can only send `Authorization` from
    the userinfo of the index URL. Their downloads wait for the gateway to read the actor token from an
    `Authorization` bearer and for the egress hop to replace the placeholder there (#1086). Until then the
    manager settings above are correct but those downloads are refused; see the follow-ups.
    Update of 2026-12-08 (#1743): the gateway reads the bearer and the egress hop replaces the placeholder (ADR
    0120, amendment of 2026-12-01), and koinon-agentd now writes the placeholder as the password of the pip and
    uv index URL, and `PIP_TRUSTED_HOST` for pip (pip ignores a plain-http index on a host it does not trust). The egress listener is on by default. With it off, a network or registry request is denied with
    the reason `no_egress_listener`.
   _(Changed by [0139](0139-package-access-at-normal-addresses-substrate-ends-tls-koinon.md): ends with the last slice.)_

### Amendments to earlier ADRs

- [0113](0113-agent-package-access.md): the four levels are the ceiling of the request policy. Decision 1 holds
  (read-only installs by default). The rejected alternative "The agent asks Koinon and the control plane
  delivers" stays rejected for installs (they run in the sandbox) and is reversed only for access.
  Open question 1 (where `environment.lock` lives) is answered by decision 7.
- [0015](0015-agent-environment-and-browser.md): `environment.lock` in the home becomes the server-side spec plus
  the standard lock files in the home, replayed on restore.
- [0120](0120-execution-hardening-defaults.md) section 2 items 1 and 5: the grant record also holds approved agent
  requests and operator patterns, with scope and expiry. Item 1 changes as decision 2 says. No control
  weakens: default-deny, enforced L7 on every route and the isolation tiers of
  [0075](0075-isolation-tiers.md) stay.

## Alternatives considered

- **Human-only environment settings** (Claude Code cloud, Codex, Copilot). Simple. Every new host is a human
  round trip, which breaks the no-nannying rule. It stays as decision 6, not as the only path.
- **The agent edits a file in its home that the reconciler reads.** Fast. The authority would sit in a file
  the guest can write: a prompt-injected agent opens its own egress. Rejected by ADR 0120 section 3.
- **Devin's model: the agent proposes, a human always approves.** Safe, but an approval on a routine registry
  call trains humans to click Approve.
- **Wildcards at L4.** Rejected: the L4 layer must stay a short list of Koinon destinations.
- **Bake toolchains into images.** Rejected by the maintainer.
- **Credentials on pattern routes.** One glob could then send a credential to a host the org never named.

## Consequences

- Positive: an agent on the Default level gets PyPI with no human step; a new research agent can fetch a public
  page when an operator or a human grants `*`; a restored sandbox has the same routes and tools.
- Positive: all traffic keeps one enforcement point, one log and one refusal vocabulary.
- Negative: `*` lets an agent send data to any host. The leak guard has no sinks for it, and a human must decide.
- Negative: the replay makes the start of a restored sandbox slower, in proportion to the spec.
- Negative: a glob route needs a match rule at the gateway that an exact map lookup did not need (a linear
  scan of the agent's routes, which are few).
- Negative: the package managers and a plain web fetch send no actor token header by themselves (decision 14,
  open). The index links of pip are solved by the gateway's rewrite, and a plain web fetch sends
  `KOINON_EGRESS_HEADER`; the identity of a client that can send only `Authorization` is not solved (#1086).
- Follow-ups: the full UI pass (#1594); a per-path block list on a pattern route (decision 12); promotion of a
  spec to a template; the actor identity of mise, which has no base-URL setting and no userinfo (decision 14, #1086). pip and uv send it through the userinfo of the index URL (update of 2026-12-08).

## Open questions

- Whether `tool` requests need a registry level check beyond the network pattern (the agent installs from an
  allowed host or the install fails). No tracking issue yet: file one if a real case needs it.

## Upstream verification

Primary docs read on 2026-11-30: Claude Code cloud environments and sandboxing, Codex cloud internet access,
GitHub Copilot agent firewall, Cursor cloud agent setup, Devin blueprints and secrets, E2B internet access,
OpenHands SDK security, mise lock files. Details: the research note of that date.

## Links

- Issue #616; related #609, #1086, #1594.
- [0015](0015-agent-environment-and-browser.md), [0042](0042-ask-tier-park-and-execute.md),
  [0075](0075-isolation-tiers.md), [0080](0080-tool-set-matches-egress-and-escape-hosts.md),
  [0113](0113-agent-package-access.md), [0120](0120-execution-hardening-defaults.md).
