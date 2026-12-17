---
status: proposed
date: 2026-12-17
area: runtime-sandbox
tags: [egress, sandbox, gateway, registry]
amends: ["0075", "0080", "0091", "0097", "0113", "0119", "0120", "0129"]
relates: ["0032", "0063", "0092", "0136"]
---
# 0139. Package access at normal addresses: Substrate ends TLS, koinon-gateway decides

- Status: Proposed
- Date: 2026-12-17
- Area: runtime-sandbox
- Tags: egress, sandbox, gateway, registry
- Amends: [0075](0075-isolation-tiers.md), [0080](0080-tool-set-matches-egress-and-escape-hosts.md), [0091](0091-leak-guard-by-destination.md), [0097](0097-koinon-owned-gateway.md), [0113](0113-agent-package-access.md), [0119](0119-agent-substrate-execution-layer.md), [0120](0120-execution-hardening-defaults.md), [0129](0129-agent-environment-requests.md)
- Relates to: [0032](0032-agent-home-checkpoints.md), [0063](0063-forge-credential-classes.md), [0092](0092-leak-guard-judge-model.md), [0136](0136-url-policy-refuses-non-global-addresses.md)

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
- 16 of 23 forms of a project with a private registry worked with no further setting and no login in the sandbox. Six of
  the other seven worked with a placeholder. One was not tested with a placeholder.
- A refused request did not reach the host, and a stopped service closed all access.

## Decision

1. **A sandbox uses normal addresses.** Koinon sets no address, mirror or index for a package manager. Decision 7 of ADR
   0129, the part on package managers, and its decision 14 end when the last slice (decision 13) is done.

2. **One place decides, and two places apply.** koinon-gateway decides each L7 rule, from one route table and with one function.
   It applies the decision itself for model, MCP and code-host traffic. For all other HTTPS traffic Agent Substrate applies it:
   it asks koinon-gateway about each request before it connects to the host. No answer, a late answer and an error
   are a refusal. There is no mode that only logs.

3. **L4 and DNS.** The execution layer denies all egress of an actor by default. It permits the Koinon gateway listeners, and
   HTTPS on port 443 to the names that decision 6 gives the agent. The execution layer resolves only those names. A
   NetworkPolicy stops atenet-egress from private, node and cluster addresses, apart from a range that a platform admin names
   for a private registry.

4. **Keys.** Koinon holds no key that can sign for a host. The CA key stays with Agent Substrate, outside the sandbox. The sandbox
   gets only the public certificate, in one CA file, with the variables that each language runtime reads for it, and a trust store
   for the JVM. An agent cannot set these variables. A rule for a normal address never carries the actor token.

5. **The part that answers Substrate runs apart.** It is the koinon-gateway program in a mode and a Deployment of its own, with two
   or more copies and a PodDisruptionBudget. It has no route to the internet. It passes a call to a Koinon gateway listener
   unchanged and logs no header value.

6. **What an agent may reach follows from what it can read.** A pure function of the agent's grants gives one of two classes. The
   platform computes it and shows it. The agent cannot change it.
   - **Listed:** the agent has a source of private data. It reaches the known-host list, the hosts of its grants and the hosts that a
     person approved. For another host it asks, and its run goes on. Substrate gets the exact names, so another name does not
     resolve.
   - **Open:** the agent has no source of private data. It reaches any public host.
   - A source of private data is each grant to a code host, a registry connection, an MCP server of the org, a connector, a shared
     memory or an agent that has such a source. When Koinon cannot tell, the class is listed. A grant that makes an agent listed
     takes effect before the grant itself does.
   - An org admin can make an agent or the org stricter. An org admin can choose open for an agent with private data only when the
     platform admin enabled the unrestricted level. This is audited, and the agent shows the badge of
     [0113](0113-agent-package-access.md) decision 6.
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
   - It must be a login that only reads. The document for admins says that a registry could return the login in an answer.
   - Where a tool refuses to start without a login, the connection gives the sandbox a public placeholder under the name that the project
     uses.
   - The CA file is one for the install. A company CA in it counts for each org, so only a platform admin adds one.

10. **The sandbox's own `Authorization` header** passes on a host with no registry connection, so an anonymous image pull works. On a host with a
    connection Koinon replaces it.

11. **Code hosts keep their route.** Git with the org's login goes through the `/egress/` path of koinon-gateway, because that login can write and the
    gateway must see the answer. A direct download from the same host gets the rules of decisions 6 and 8 and no login.

12. **Log.** koinon-gateway logs each decision with the org, the agent, the run, the host, the method and the reason, before the request leaves.
    It logs no path, query or header value. It does not see the status or the size of the answer, and the documents say so.

13. **Build order.** Each slice is off by default until slice 7 passes.

    | Slice | Content | It must prove |
    | --- | --- | --- |
    | 1 | The answering part, which passes only calls to Koinon's own listeners | Model, MCP and git calls survive a killed copy, a stuck copy and a rollout |
    | 2 | The TLS rule, the names in the actor policy and the NetworkPolicy | A refused request never leaves. No private address is reachable |
    | 3 | Trust in the sandbox | Normal commands work in the Koinon image, on gVisor and microVM, arm64 and amd64 |
    | 4 | The two classes, the known-host list and the ask | An agent sets up an unknown project. A listed agent reaches no other host |
    | 5 | The registry connection and its placeholders | Private packages install. No login is in the sandbox. One org never gets the login of another |
    | 6 | Change of the CA | No running or suspended sandbox breaks |
    | 7 | The check with unknown tools | See decision 14 |
    | 8 | Removal of the settings per tool, the presets and the index link rewrite | Less code, and one way out |

14. **Proof.** Each rule has a test and a negative control: the test must fail when the rule is taken out. "Any language" is claimed only after
    a check with 10 tools from at least 8 ecosystems that no document of this design names. They are picked by someone who did not build it, and
    the settings do not change during the check. At least 8 must pass, and each failure must name its cause.
    If not, the documents give the list of tools that work.

15. **Stop rules.** The design stops, and this ADR is opened again, when one of these holds:
    - a stuck copy stops more than half of the model calls for longer than 30 s, and no setting corrects it;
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

### Changes to earlier ADRs

Each line gives the whole rule after this ADR.

- [0075](0075-isolation-tiers.md) amendment 13: "A wildcard egress host is refused in each tier for an agent of the class listed. An agent of the class open may have
  it in each tier: the reason of the old rule is data in a DNS name, and such an agent has no source of private data and may already send a request to any
  public host."
- [0080](0080-tool-set-matches-egress-and-escape-hosts.md) and [0113](0113-agent-package-access.md) decision 7: "The built-in web tools of a harness are offered to an agent
  of the class open. An agent of the class listed gets them only at the unrestricted level."
- [0091](0091-leak-guard-by-destination.md) decision 8: "The guarantee covers MCP calls. For other traffic the class of the agent applies: an agent with a source of
  private data cannot send a request to a host that nobody named. Koinon does not check the text of a request to a permitted host."
- [0097](0097-koinon-owned-gateway.md), record of 2026-11-24: "Koinon ends no TLS for a host that it does not own, and holds no key that can sign for one. Agent
  Substrate ends the TLS of the sandbox. The path form `/egress/` is for code hosts."
- [0113](0113-agent-package-access.md) decisions 4 and 5: "The level Off gives no host. The levels Default and Default plus custom give the class of the agent. The
  level Unrestricted gives open to an agent with private data." Decision 8, the minimum package age, stays.
- [0119](0119-agent-substrate-execution-layer.md) and [0120](0120-execution-hardening-defaults.md) section 2 items 1 and 2: decisions 2 and 3 of this ADR.
- [0120](0120-execution-hardening-defaults.md), the amendment for #1386, decision 3: "The driver writes no `HttpsRule` with a header effect. The actor token goes only to
  the clear-text rule of a gateway listener."
- [0129](0129-agent-environment-requests.md) decision 1 (the default), 5, 7 and 14 (package managers), 9 (the badge), 11 (the presets) and 13 (an org mirror): decisions
  1, 6, 7 and 9 of this ADR. Its decisions 3, 4, 6, 8 and 10 stay.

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
- Positive: a project and its lock files are the same inside and outside a sandbox.
- Positive: a listed agent cannot resolve a name that is not on its list.
- Negative: Substrate asks koinon-gateway about model, MCP and git calls too. A fault in the answering part then stops all agents. Slice 1 tests
  this before anything depends on it.
- Negative: the hook of Agent Substrate is marked experimental and can change.
- Negative: an agent can put data in a request to a permitted host. A list makes the number of such hosts small. It does not make it zero.
- Negative: a refused name gives the agent only "cannot resolve host". The prompt of a listed agent says what this means and how to ask.
- Negative: a tool that pins a certificate, uses plain HTTP or has a trust store of its own does not work.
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

Not checked yet: a run with koinon-gateway itself, two copies, microVM, amd64, a real registry product, and the actor policy with a long
list of exact names.

## Links

- #1998 (the feature), #616 (package access), #1759, #1761, #1762, #1974, #1996.
- [Agent Substrate v1.1.0](https://github.com/agent-substrate/substrate/tree/v1.1.0)
- [Claude Code cloud environments](https://code.claude.com/docs/en/cloud-environments.md)
- [GitHub Copilot agent firewall](https://docs.github.com/en/copilot/how-tos/copilot-on-github/customize-copilot/customize-the-firewall)
- [Codex internet access](https://learn.chatgpt.com/docs/cloud/internet-access)
