---
status: accepted
date: 2026-12-17
area: runtime-sandbox
tags: [egress, sandbox, gateway, registry]
amends: ["0075", "0080", "0091", "0092", "0097", "0113", "0119", "0120", "0129", "0132"]
relates: ["0032", "0063", "0136"]
---
# 0139. Package access at normal addresses: Substrate ends TLS, koinon-gateway decides

- Status: Accepted (2026-12-17, the maintainer decided on #1998). Not built yet: the old rules hold until the switch of this design is on
- Date: 2026-12-17
- Area: runtime-sandbox
- Tags: egress, sandbox, gateway, registry
- Amends: [0075](0075-isolation-tiers.md), [0080](0080-tool-set-matches-egress-and-escape-hosts.md), [0091](0091-leak-guard-by-destination.md), [0092](0092-leak-guard-judge-model.md), [0097](0097-koinon-owned-gateway.md), [0113](0113-agent-package-access.md), [0119](0119-agent-substrate-execution-layer.md), [0120](0120-execution-hardening-defaults.md), [0129](0129-agent-environment-requests.md), [0132](0132-remove-previous-gateway-driver.md)
- Relates to: [0032](0032-agent-home-checkpoints.md), [0063](0063-forge-credential-classes.md), [0136](0136-url-policy-refuses-non-global-addresses.md)

## Context

An agent sets up its own environment ([0015](0015-agent-environment-and-browser.md)). Today each package manager in a
sandbox gets a setting of its own that points at koinon-gateway ([0129](0129-agent-environment-requests.md) decisions 7
and 14). This has limits that no fix per tool removes:

- A language or a tool without such a setting has no package access (for example Maven, Cargo and NuGet).
- A package index that a project names in its own files is not used, or fails.
- A lock file can hold the address of the gateway.
- Each new package manager, and each new version of one, is work for Koinon.

Koinon cannot choose the language, the package manager or the repository of a project. So the platform must let the normal
command at the normal address work, for public registries and for an organization's own registry, such as Artifactory.

What upstream gives: Agent Substrate sends all TCP of an actor to its egress gateway (atenet-egress). For a host with an
`https` rule it ends TLS with a CA of the install and can ask an external service about each request before it opens the
connection to the host. Its DNS relay answers only names that the policy of the actor permits.

A test of this design on 2026-12-16 (Substrate v1.1.0, kind, arm64, gVisor, a small test service in place of
koinon-gateway, a stand-in private registry) gave:

- 12 of 12 package managers installed public packages with their normal commands, with one fixed group of CA settings: pip, uv,
  npm, pnpm, yarn (1 and 4), Maven, Gradle, Go, Cargo, NuGet, Bundler and Composer. Without the CA settings none did.
- 16 of 23 forms of a project with a private registry worked with no further setting and no login in the sandbox. Five of
  the other seven worked with a placeholder, and Go worked with `GOPRIVATE`. One was not tested with a placeholder.
- The client got 403 for a refused request, and a stopped service closed all access. The test did not count the connections at the host.

## Decision

1. **A sandbox uses normal addresses.** Koinon sets no address, mirror or index for a package manager. Decision 7 of ADR
   0129, the part on package managers, and its decision 14 end when the last slice (decision 13) is done. Until the switch of this design
   is on for an install, the old rules of each ADR that it changes hold there.

2. **One place decides, and two places apply.** koinon-gateway decides each L7 rule, from one route table and with one function.
   It applies the decision itself for model, MCP and code-host traffic. For all other HTTPS traffic Agent Substrate applies it:
   it asks koinon-gateway about each request before it connects to the host. No answer, a late answer and an error
   are a refusal. There is no mode that only logs.

3. **L4 and DNS.** The execution layer denies all egress of an actor by default. It permits the Koinon gateway listeners, and
   HTTPS to the names that decision 6 gives the agent, on port 443 or on the port of a registry connection. The execution layer
   resolves only those names. A NetworkPolicy stops atenet-egress from private, node and cluster addresses and from each range that
   [0136](0136-url-policy-refuses-non-global-addresses.md) refuses, apart from a range that a platform admin names for a private
   registry. A platform admin permits each port other than 443 in it. This policy is a first fence here, so it is a condition: on a cluster that does not enforce it, or with it switched off,
   Koinon writes no `https` rule and the preflight says why.

4. **Keys.** Koinon holds no key that can sign for a host. The CA key stays with Agent Substrate, outside the sandbox. The sandbox
   gets only the public certificate, in one CA file, with the variables that each language runtime reads for it, and a trust store
   for the JVM. An environment request or an operator setting cannot set these variables. A rule for a normal address never carries the actor token.

5. **The part that answers Substrate runs apart.** It is the koinon-gateway program in a mode and a Deployment of its own, with two
   or more copies and a PodDisruptionBudget. It has no route to the internet. It passes a call to a Koinon gateway listener
   unchanged and logs no header value.

6. **What an agent may reach follows from what it can read.** A pure function of the agent's grants, of what its present home has held and of
   the choice of an admin gives one of two classes. The
   platform computes it and shows it. The agent cannot change it.
   - **Listed:** the agent has a source of private data. It reaches the known-host list, the hosts of its grants and the hosts that a
     person approved. For another host it asks, and its run goes on. Each entry is an exact name. A request or an operator entry with a
     wildcard is refused. Substrate gets these names, so another name does not resolve.
   - **Open:** the agent has no source of private data. It reaches any public host.
   - A source of private data is each grant to a code host, a registry connection, an MCP server of the org, a connector, a shared
     memory, and each agent that is listed or remote and that it can call or that can send it work. When Koinon cannot tell, the class is listed.
   - A new source starts only after the stricter policy is in effect at Substrate and at each copy of decision 5.
   - An agent that was listed stays listed until it has a new, empty home, because the home keeps what the agent read. Only the choice of
     an admin below can open it earlier.
   - Text and files that a person or a trigger sends do not change the class. The UI says this where an open agent gets them.
   - An org admin can make an agent or the org stricter. An org admin can choose open for an agent with private data only when the
     platform admin enabled the unrestricted level. This is audited, and the agent shows the badge of
     [0113](0113-agent-package-access.md) decision 6. The badge marks only such an agent, not an agent that is open by its grants.
   - The level Off gives no host, as today. The block list of the platform wins over each class and each approval.

7. **The known-host list** names package registries, toolchain download sites, code hosts and documentation sites. It is data in the
   Koinon repository, with a source for each entry, and a platform admin can add to it or replace it. It has no entry for a whole cloud
   domain. It replaces the presets of ADR 0129 decision 11.

8. **A request without a login reads only.** It permits GET and HEAD with no request body and no protocol upgrade. The one further form is the
   read step of git over HTTPS (`POST` to a path that ends in `/git-upload-pack`), on each host that the agent reaches. Another
   write method needs an approval, as in ADR 0129 decision 5.

9. **A private registry is a registry connection of the org.** It names one host and port, the paths, the login and, when needed,
   the CA of the company.
   - The login is added outside the sandbox, only for `https`, only to that host and port, and only after the path rule passed. It
     never follows a redirect to another host.
   - It can name the download hosts of the registry, for example the cloud storage that Artifactory redirects to. The agent reaches them
     with no login.
   - It sets `GOPRIVATE` for its Go hosts, so Go does not send a private module name to a public service.
   - It must be a login that only reads. The document for admins says that a registry could return the login in an answer.
   - Where a tool refuses to start without a login, the connection gives the sandbox a public placeholder under the name that the project
     uses.
   - The CA file is one for the install. A company CA in it counts for each org, so only a platform admin adds one.

10. **The sandbox's own `Authorization` header** passes on a host with no registry connection, so an anonymous image pull works. On the host
    and paths of a registry connection Koinon replaces it.

11. **Code hosts keep their route.** All git traffic to the host of the agent's grant goes through the `/egress/` path of koinon-gateway, because that
    login can write and the gateway must see the answer. koinon-gateway adds the login only for a repository of the grant. For another
    repository on that host, for example a public submodule, it permits only the read step of git and adds no login. A download of a release file
    goes direct, under decision 8, with no login.

12. **Log.** koinon-gateway logs each decision with the org, the agent, the run, the host, the method and the reason, before the request leaves.
    It logs no path, query or header value. It does not see the status or the size of the answer, and the documents say so.

13. **Build order.** Each slice is off by default until slice 7 passes.

    | Slice | Content | It must prove |
    | --- | --- | --- |
    | 1 | The answering part, which passes only calls to Koinon's own listeners | Model, MCP and git calls survive a killed copy, a stuck copy and a rollout |
    | 2 | The TLS rule, the names that the agent has today in the actor policy, and the NetworkPolicy | A refused request opens no connection: a wrong method, a body, an upgrade, a blocked host. No private address is reachable. Each decision is in the log |
    | 3 | Trust in the sandbox | Normal commands work in the Koinon image, on gVisor and microVM, arm64 and amd64 |
    | 4 | The two classes, the known-host list and the ask | An agent sets up an unknown project. A listed agent reaches no other host. A new grant, and the end of a grant, never leave an agent open that read private data. A public submodule installs |
    | 5 | The registry connection and its placeholders | Private packages install. No login is in the sandbox. One org never gets the login of another. An anonymous image pull works |
    | 6 | Change of the CA. Koinon restarts each process that started before the new CA was in its file, before the new CA signs | No request fails in a running or a resumed sandbox |
    | 7 | The check with unknown tools | See decision 14 |
    | 8 | Removal of the settings per tool, the presets and the index link rewrite | Less code, and one way out |

14. **Proof.** Each rule has a test and a negative control: the test must fail when the rule is taken out. "Any language" is claimed only after
    a check with 10 tools from at least 8 ecosystems that no document of this design names. They are picked by someone who did not build it, and
    the settings do not change during the check. At least 8 must pass, and each failure must name its cause.
    If not, the documents give the list of tools that work.

15. **Stop rules.** The design stops, and this ADR is opened again, when one of these holds:
    - model calls still fail 30 s after one copy gets stuck, and no setting corrects it;
    - a permitted name reaches a private address on a supported network;
    - Agent Substrate removes the hook, or gives no way to permit a private registry address.

    The fallback is alternative 2.

### What backs each rule

| Decision | Backed by | Only judgement |
| --- | --- | --- |
| 1 | The test: 12 of 12 package managers | - |
| 2, fail closed | The test. The Substrate source sets a limit of 2 s and closes on an error | That one decision place and two apply places are as easy to prove as one |
| 3 | The Substrate documents: a name outside the policy is not resolved | That the NetworkPolicy is enough: slice 2 tests it |
| 4 | Platforms that end TLS for a sandbox keep the key outside it | One CA for the install, where others use one for each sandbox |
| 5 | - | A Deployment of its own, two copies. Slice 1 tests it |
| 6 | Products do both: Cursor, Vercel and Modal start open; Claude Code and GitHub Copilot start with a list. OpenAI and GitHub name data theft as the risk of open access | The rule that picks the class by what the agent can read. No product that we read does this |
| 7 | Claude Code and GitHub Copilot ship such a list | The entries |
| 8 | Codex offers a limit to read methods, as extra protection beside a list | The git form. Its body is not checked |
| 9 | The test. Other platforms also warn that a host can return a login | - |
| 10 | Docker Hub needs a token for an anonymous pull | That this is worth it: an agent can also use a key that it found |
| 14, 15 | - | The numbers |

### The proof of decision 5 in slice 1

Added on 2026-12-18 (#2015). Each rule of the answering part has a check, and a negative control: the check must fail
when the rule is taken out. A control that needs a kind run is named in the pull request that changes the rule.

| Rule | Check | Negative control |
| --- | --- | --- |
| atenet-egress checks the gRPC health of each copy | e2e "one copy stuck": each call recovers less than 5 s after one copy of two gets stuck | A kind run without the health check in the cluster of atenet-egress fails the check |
| A copy reports NOT_SERVING and not ready while a decision runs longer than its limit (1 s) | Specs of package egresscallout; e2e "decisions of one copy held": the log of one copy is held while its process runs, and each call recovers in less than 8 s | The specs fail without the limit. A kind run without the limit fails the e2e check: the copy stays in the set of hosts until the hold ends (12 s) |
| A copy whose decisions stay over the limit for 30 s without a pause reports that it does not live, so the kubelet restarts it | Spec of package egresscallout | The spec fails without the rule |
| The copies run on separate nodes when there are two or more, and leave a lost node after 30 s | `hack/chart-check.d/57-egress-callout.sh` | The check fails on the soft spread of slice 1 and on the default tolerations |
| The callout gets only the request headers that it reads | Test of package substrateinstall: `forward_rules.allowed_headers` holds `:scheme` and `:authority` only | The test fails without the forward rules |
| The drain: on SIGTERM a copy reports NOT_SERVING and still answers for `drainDelaySeconds` | e2e "copies rolled": no call fails for more than 5 s | A kind run with `gateway.egressCallout.drainDelaySeconds: 0` fails the check. Until such a run fails, the drain is not proved, and the drain delay can go |

### Changes to earlier ADRs

Each line gives the whole rule after this ADR.

- [0075](0075-isolation-tiers.md) amendment 13: "A wildcard egress host is refused in each tier for an agent of the class listed. An agent of the class open
  may have it in each tier: the reason of the old rule is data in a DNS name, and such an agent has no source of private data and may already send a
  request to any public host."
- [0080](0080-tool-set-matches-egress-and-escape-hosts.md) and [0113](0113-agent-package-access.md) decision 7: "The built-in web tools of a harness are offered to an
  open agent only."
- [0092](0092-leak-guard-judge-model.md), the guarantee, and [0091](0091-leak-guard-by-destination.md) decision 8 stay for MCP calls. Only the words on traffic outside
  MCP in "Not guaranteed" change: "Traffic outside MCP follows the class of the agent. A listed agent reaches only the hosts on its list. An agent that an admin opened reaches any
  public host. Koinon does not check the text of a request to a permitted host."
- [0097](0097-koinon-owned-gateway.md), record of 2026-11-24, #1086 part A, the sentence on TLS: "Koinon ends no TLS for a host that it does not own, and holds no key
  that can sign for one. Agent Substrate ends the TLS of the sandbox. The path form `/egress/` is for code hosts." Its other rules stay.
- [0113](0113-agent-package-access.md):
  - Decisions 4 and 5: "The level Off gives no host. The level Default gives the class of the agent. Default plus custom adds the hosts of the org within the ceiling
    of the platform. Unrestricted gives open to an agent with private data."
  - Decision 6, the badge: as in decision 6 of this ADR. Its other rules stay.
  - Decision 8, the minimum package age, stays, with one limit: "Koinon does not set it for an agent with a registry connection, because pip and uv need upload
    times that a private index often does not give. There the registry of the org sets the age."
- [0119](0119-agent-substrate-execution-layer.md), and [0120](0120-execution-hardening-defaults.md) section 2 items 1 and 2: decisions 2 and 3 of this ADR.
- [0120](0120-execution-hardening-defaults.md) section 2 item 4: "The NetworkPolicy of atenet-egress is a condition of the `https` rules (decision 3). For the rest it stays a second fence."
- [0120](0120-execution-hardening-defaults.md) amendment 10, the item on atenet-egress, and [0132](0132-remove-previous-gateway-driver.md), the one egress path: "Egress leaves a sandbox only
  through atenet-egress. It connects to koinon-gateway, and for a request that koinon-gateway permitted to a public address or to a named private registry."
- [0120](0120-execution-hardening-defaults.md), the amendment for #1386, decision 3: "The driver writes no `HttpsRule` with a header effect. The actor token goes only to the
  clear-text rule of a gateway listener."
- [0129](0129-agent-environment-requests.md):
  - Decision 1: the default is the class of the agent. An entry of a listed agent is an exact name.
  - Decision 2: replaced by decisions 2 and 3 of this ADR.
  - Decision 3: "The refusal of an exact route is final for a repository of the grant, and for a host and path of a registry connection. It does not
    refuse the read step of git, without a login, for another repository, or a direct download under decision 8." The rest stays.
  - Decision 4: the request kind `registry` ends.
  - Decision 5: decisions 6, 7 and 8 of this ADR decide which host needs a request. Its rules for write methods, tools, variables and setup steps, and its
    refusals, stay.
  - Decisions 9 and 11: replaced by decisions 6 and 7 of this ADR.
  - Decisions 7 (package managers) and 14: end with the last slice.
  - Decision 8: "An approved host also changes the actor policy. It applies with no restart, in about 10 s."
  - Decision 13: a registry connection replaces the pattern of an org mirror.
  - Decisions 6, 10 and 12 stay.

## Alternatives considered

1. **A setting for each package manager** (today). The least code now. It never ends, and it does not cover a tool that nobody planned for.
2. **koinon-gateway ends TLS itself.** No dependency on an experimental hook, and the gateway could take a login out of an answer. But
   Koinon then holds a key that can sign for each host, and needs an identity check for each connection. It is the fallback.
3. **Pass TLS through and check only the name.** No CA in the sandbox. But no method or path rule and no login for a private registry.
4. **Open for each agent.** The least friction. But an agent with private data could then send it to any host.
5. **A list for each agent.** Simple and strict. But an agent with nothing to protect then asks for each rare host.
6. **A Koinon package proxy.** Rejected in ADR 0113 decision 3, and that stays. An org can point a registry connection at its own.

## Consequences

- Positive: each tool that uses HTTPS and the trust store of its runtime works with no work in Koinon.
- Positive: a project and its lock files are the same inside and outside a sandbox, apart from the minimum age that uv writes in its lock file.
- Positive: a listed agent cannot resolve a name that is not on its list.
- Negative: Substrate asks koinon-gateway about model, MCP and git calls too. A fault in the answering part then stops all agents. Slice 1 tests
  this before anything depends on it.
- Negative: the hook of Agent Substrate is marked experimental and can change.
- Negative: an agent can put data in a request to a permitted host. A list makes the number of such hosts small. It does not make it zero.
- Negative: a refused name gives the agent only "cannot resolve host". The prompt of a listed agent says what this means and how to ask.
- Negative: a tool that pins a certificate, uses plain HTTP or has a trust store of its own does not work.
- Negative: an agent that once had private data needs a new home before it can be open.
- Negative: a cluster that does not enforce NetworkPolicy has no package access after the last slice.
- Negative: a listed agent cannot get a whole domain. It asks for each name.
- Negative: most coding agents have a code-host grant, so most are of the class listed.
- Follow-ups: #1998 is split into the slices. #1759, #1761 and #1762 close with the slices that replace them.

## Open questions

- Whether Agent Substrate accepts an option to ask only about HTTPS traffic. This would take the new part off the path of a model call.
  Tracked in #1998.
- Which real registry products the test of slice 5 uses, besides open-source ones. Tracked in #1998.

## Upstream verification

Read on 2026-12-16 and 2026-12-17 at Agent Substrate v1.1.0 (`16a64bfc`): `docs/guides/egress-traffic.md` (DNS relay, protocols, refusals),
`docs/guides/egress-trust-bundle.md` (the CA in the sandbox), `docs/security/extensibility.md` (the hook is experimental) and
`cmd/ate-setup/internal/steps/overlay.go` (limit of 2 s, closed on failure, headers only).

The actor policy takes 256 rules of 256 names each (`ateapi.proto`), so a long list fits.

Not checked yet: a run with koinon-gateway itself, two copies, microVM, amd64, a real registry product, and WebSocket, on which two
parts of the Substrate documents disagree.

## Links

- #1998 (the feature), #616 (package access), #1759, #1761, #1762, #1974, #1996.
- [Agent Substrate v1.1.0](https://github.com/agent-substrate/substrate/tree/v1.1.0)
- [Claude Code cloud environments](https://code.claude.com/docs/en/cloud-environments.md)
- [GitHub Copilot agent firewall](https://docs.github.com/en/copilot/how-tos/copilot-on-github/customize-copilot/customize-the-firewall)
- [Codex internet access](https://learn.chatgpt.com/docs/cloud/internet-access)
