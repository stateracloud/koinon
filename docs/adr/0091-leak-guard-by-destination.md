---
status: accepted
date: 2026-11-03
area: security-audit
tags: [leak-guard, egress, mcp, github]
amends: ["0084"]
relates: ["0042", "0051", "0057", "0062", "0080", "0096"]
---
# 0091. Leak guard by destination: sink classes, session legs and a byte cap

- Status: Accepted (decisions by procoduck, 2026-11-03); amended by [0092](0092-leak-guard-judge-model.md) (2026-11-03: the both-legs `external-high` approval becomes rules, a judge model, then a person); amended 2026-12-13 (#1779: with both legs, `external-low` is bounded by destination and by count; [below](0091-leak-guard-by-destination.md#amendment-2026-12-13-1779-both-legs-bound-external-low-by-destination-and-by-count)); amended 2026-12-14 (#1894: the fetch hosts that a person declares for an agent join the trusted set of its sessions; [below](0091-leak-guard-by-destination.md#amendment-2026-12-14-1894-fetch-hosts-that-a-person-declares-for-an-agent)); amended 2026-12-14 (#369: join ends are measured in decoded symbols at every decoding layer; [below](0091-leak-guard-by-destination.md#amendment-2026-12-14-369-join-ends-in-decoded-symbols-at-every-layer))
- Date: 2026-11-03
- Area: security-audit
- Tags: leak-guard, egress, mcp, github
- Amended by: [0097](0097-koinon-owned-gateway.md) (decision 4, in step 1: a reply the guard never saw sets both legs), [0092](0092-leak-guard-judge-model.md) (amendment 2026-12-14, #1065: decisions 2 and 5, the sink catalog), [0139](0139-package-access-at-normal-addresses-substrate-ends-tls-koinon.md)
- Amends: [0084](0084-leak-guard.md) (the main protection moves from the text check to where a call sends data; decisions 2, 3, 5, 7, 8 and 12 change)
- Relates to: [0042](0042-ask-tier-park-and-execute.md) (approvals), [0051](0051-session-home-generations.md) (home generations), [0057](0057-mcp-servers.md) (tool tiers), [0062](0062-code-host-connectors.md) (code-host repository list), [0080](0080-tool-set-matches-egress-and-escape-hosts.md) (no web egress from the sandbox), [0096](0096-mcp-oauth-sign-in.md) (MCP sign-in: a server that needs a sign-in keeps its sink classes, and the gateway scrubs its tokens from results)
- Issue: old issue 625, part of #51; changes old issue 348, old issue 349, old issue 350, old issue 351, #70 and old issue 609

## Context

ADR 0084 made a text check the main protection against leaks. The guard looks for private text in
the arguments of each MCP tool call, after undoing the encodings an attacker might use. Since then
every round of work on it found a new gap or a new false alarm:

| Round | What happened |
|---|---|
| old issue 348, review rounds 1 to 10 (PR old issue 582) | Each review found a new spelling the decoders missed: punctuation between letters, UTF-16 with emoji, chunked base64 of non-ASCII text, 13 to 14 byte pieces, a NUL every 11 bytes, invalid-byte polyglots. Each got a new decoder heuristic. |
| old issue 348, cost | Readings times alignments times argument pairs blew past the 1 s clock. That led to the work budget, the 5 s backstop (ADR 0084 amendment), `budget_args` and pair windows switched off above 8000 pairs, which is a bypass in its own right. |
| old issue 609 | A list of accepted gaps (tiny separately-encoded pieces, padding that turns off the windows). The issue itself says the approach probably needs to change. |
| old issue 350 (PR old issue 621) | Legs are declared per server, but the risk depends on where one call sends its data. |
| #70 (PR old issue 623) | Pair reassembly glued owner `northwind` and repo `platform-handbook`, the address of a write into the org's own repo, into 25 characters that matched a private title: 91 of 272 benign Gitea writes blocked. The pending fix, "glued text needs both halves", was one more heuristic. |

**Root cause.** The guard decides by what the outgoing bytes look like, without knowing where they
go. `TaintChecker.Check(ctx, scope, fp, args []string)` gets a flat list of strings: no tool, no
destination, no split between the address of a call and its payload. The attacker picks the
encoding, so the question "does this argument contain private text?" has no complete answer, and it
is the wrong question when the call writes into the org's own system. Every fix against evasion
widens the check (more cost, more false alarms); every fix against a false alarm narrows it (more
evasion).

The published work agrees. Detection-based defences "remain fundamentally heuristic" (the
design-patterns paper); twelve published prompt-injection defences fell to adaptive attacks, most
at over 90% success ("The Attacker Moves Second"). The guarantees in Meta's Rule of Two, CaMeL and
FIDES come from structure: which session holds which legs, and which sinks it may reach. Comparable
products (Codex cloud, Claude Code's sandbox, the Copilot coding agent firewall, Gemini) limit the
destination, not the content. The GitHub MCP exploit (Invariant Labs) is the #70 shape with an
attacker in it: one server is private data, untrusted input and outbound at once, and only a class
that depends on the destination of the call (a public repo versus a private one) tells them apart.

A limit on how many bytes leave for untrusted hosts holds whatever the encoding, because it bounds
bits, not spellings. A text match holds only for the spellings it decodes. So the byte limit and the
destination are the guarantee, and the text match is an alarm.

Koinon's own benign numbers are weaker than ADR 0084 suggests: G1's "0 of 218, 0 of 272" predates the
pair joins, and the #70 replay corpus is hand-built, not real recordings. The benign rate on real
traffic is unmeasured.

## Decision

Everything below is deterministic and does not depend on how the data is encoded. ADR 0084
decisions 1 (the guard in koinon-api behind ExtMcp), 4 (scope of a home generation), 9 (templates),
10 (fail closed), 11 and the work-budget amendment stand.

### 1. Sink classes

Every tool call has one sink class:

| Class | Meaning | Examples |
|---|---|---|
| `none` | Reads only; sends nothing that leaves. | read a file, list issues, get a page of the org's own docs |
| `internal` | Writes only into a system the org owns and does not publish. | an issue or comment in one of the org's own private repos |
| `external-low` | A small payload in an address or query to an outside party. | fetch a URL, a web search query |
| `external-high` | Free text to a party outside the org. | an issue or PR on a public repo or a foreign owner, an email, a chat post, an arbitrary POST |

**Unknown or unclassified tools count as `external-high`.** That is the cautious reading, the same
choice as old issue 350's all-three-legs default for an unclassified server.

### 2. Where the class is declared

The class is declared **per tool**, not per server. Each tool's declaration says:

- its sink class, either **fixed** (one of the four) or **derived** from its address arguments
  (decision 3);
- which arguments are **address arguments** (where the call goes: `owner`, `repo`, `url`) and,
  by elimination, which are **payload arguments** (what it carries: a title, a body, a query);
- what its results carry for the session legs (decision 4): untrusted input, private data or
  neither. The declaration is pinned to the tool's content hash, like the rest of it. *(Changed
  2026-12-14, #1065: an admin's declaration is still checked against the content hash that the
  admin read. A declaration of a sink catalog entry applies only while the tool's pin hash (#1132)
  is one that the entry reviewed; see
  [ADR 0092, amendment of 2026-12-14](0092-leak-guard-judge-model.md#amendment-2026-12-14-1065-a-reviewed-sink-catalog),
  decision 3.)* A tool
  without its own declaration takes its server's legs (old issue 350), which are both until an admin says
  otherwise. Koinon's own tools declare theirs in code (`mcpguard.OwnResultLegs`): none of them
  returns third-party text or org data, so none sets a leg, and an own tool nobody declared sets both.

Declarations live on the MCP server records of old issue 350 (per tool, next to the server's kind and legs)
and in the code-host connector's data for its own write tools (ADR 0062, `connector.yaml`). They are
set through the admin API and the console and audited with before and after, like the data class.
*(Changed 2026-12-14, #1065: a declaration is also set by the entry of Koinon's sink catalog that an
admin linked the server to, for a tool whose text the entry reviewed. An admin's declaration wins.
See [ADR 0092, amendment of 2026-12-14](0092-leak-guard-judge-model.md#amendment-2026-12-14-1065-a-reviewed-sink-catalog).)*
A tool's declaration goes back to the default (`external-high`, server legs) when the server's URL
changes (the old issue 350 rule) or when the tool's content hash changes (the ADR 0057 rule that moves a
changed tool back to the ask tier): the declaration described the old tool. *(Changed 2026-12-14,
#1065: also when the pin hash of an approved tool changes, as the sync applies it since #1132. A
declaration of a catalog entry also goes back when the tool's pin hash is no longer one that the
entry reviewed.)*

### 3. How one call's class is derived

A derived class is decided per call from the address arguments only:

- **Code host.** The tool names its owner and repo arguments. The call is `internal` when that
  `owner/repo` is in the org's repository list for the connection (the connector knows its scope,
  ADR 0062) and the repository is not public. A public repository, a repository outside the list or
  an owner outside the org makes the call `external-high`. So an issue in
  `northwind/platform-handbook` is internal and never counts as a leak; a PR on a public repo is
  external-high, which is what the Invariant case needs.

  The list is that of the connection the server is linked to, so a server may be linked only to a
  connection of its own code host (#117). The server's URL must be https and name the connection's
  own web or API host, or, for a connection on the connector's default host only, one of the
  connector's `mcpHosts` (`api.githubcopilot.com` for github.com). A GitHub Enterprise Server or
  Gitea connection accepts only its own host. Hosts are compared by name without the port. A change
  of a connection's `baseUrl` unlinks the servers it no longer serves, audited as
  `mcp_server.data_class.reset`. An org admin can add extra MCP hosts to one connection (#240), for
  a self-hosted MCP server on its own host name: exact DNS host names, lower-case, no port, wildcard
  or IP address, at most 20, kept in `connections.mcp_hosts`. They apply to that connection only and
  on any host. Each add and remove is audited (`connection.mcp_host.add`, `connection.mcp_host.remove`,
  with the actor), and a removal unlinks the servers the connection no longer serves, like a
  `baseUrl` change (reason `connection_mcp_host_removed`). _(Changed 2026-12-14, #644: for a
  declared connection, the `mcpHosts` key of its Secret sets the list, and the Secret wins; see the
  [#240 amendment](#amendment-2026-11-12-240-extra-mcp-hosts-of-one-connection).)_
- **Repository visibility** (settled 2026-11-06 by procoduck, #115). The connector reads each
  code-host connection's repositories and their visibility when the connection is created, given a
  new secret or tested, and every 20 minutes after that (one koinon-api replica per round). A reading
  counts for 1 hour: an older one is treated as unknown, so two failed refreshes in a row still leave
  a fresh reading and a repository that turned public is seen well inside the hour. Only a repository
  the code host reports as private is `internal`. Unknown (no reading, a stale reading, a server that
  leaves the visibility out), GitHub's or Gitea's internal (readable beyond the repository's
  collaborators) and any answer the connector is unsure of all count as public, so the call is
  `external-high`. A newer reading is never replaced by an older one, and a secret entered anew in
  Koinon drops the readings taken with the old one (a declared Secret's rotation, a reading in flight
  and an empty newest reading are #244).
- **Fetch.** The tool names its URL argument. The host is the address. A host on the org's
  fetch-trusted list (old issue 350's contract: an exact lower-case name, or a `*.example.com` wildcard that
  covers subdomains at any depth but not `example.com` itself) makes the call `internal`. Any other
  host makes it `external-low`. The path, query and fragment of the URL are **payload** and count
  toward the byte cap; to a host that is not trusted, so are the host's labels (they carry data as
  well as a path does).
- **Search.** A search query always leaves for the provider (ADR 0084 decision 6), so a search tool
  is `external-low` and its query is payload.

An address argument the guard cannot parse (a URL without a host, an owner without a repo) makes
the call `external-high`.

### 4. Session legs

Per home generation (ADR 0051, the scope ADR 0084 decision 4 already uses), the guard records two
legs:

- **untrusted input**: set when the session receives a result of a tool or server declared
  untrusted (a web page, a search result, a public issue);
- **private data**: set when the session receives a result of a tool or server declared private,
  or when agentd reports a repository read or shell output (the fingerprint feed of ADR 0084
  decision 2).

A leg is set by a response, after the call that brought it. The legs **only grow**: nothing within
a generation clears them, not the end of a run, not a new run, not an admin action. Only a new home
generation starts with both legs clear. The third leg, outbound, is no longer a session flag: it is
the sink class of the call being decided.

agentd's tool results and the harness's MCP calls reach Koinon by different paths, so a call can
overtake the update that finished a shell read. The guard therefore waits for the feed (procoduck,
2026-11-03, option A): agentd counts each finished tool call when it reads the update off the
harness's stream and again once it has reported it, per run and worker epoch; before it reads the
legs for an `external-low` or `external-high` call, the guard waits until the second count reaches
what the first was when the call arrived. If it does not within 2 s, the call is decided as if the
session held both legs: a card or a refusal, never a pass. `none` and `internal` calls do not wait.
A tool kind agentd does not know (ACP `other`, a missing kind, or a newer kind) sets both legs.
An MCP tool is the exception (procoduck, 2026-11-03, old issue 643): its result passed the gateway, which sets the
legs from the tool's own declaration, so agentd reports nothing for a finished call whose title
carries the flavor's MCP prefix (`flavor.Descriptor.MCPToolPrefix`, `koinon_` for OpenCode). Without
this a single MCP call, Koinon's own `create_pull_request` included, held both legs until the home was
replaced, and every declared result leg was undone. A flavor with no prefix keeps both legs for kind
`other`.

How the wait works, and what it leaves open (old issue 349 review, 2026-11-03):

- **The reader never waits for the database.** agentd counts in memory as it reads, and one writer
  per harness copies both counts to the database, in order and as absolute values that only grow.
  A slow report holds the handler, not the reader: the next result in the pipe is still counted,
  so the guard sees that the session is behind and waits. **Residual:** the guard can only wait
  for what agentd has read and written. The harness must write a tool's update to its stream before
  it makes its next gateway call, and the read count reaches the database only after the writer's
  goroutine runs and its write lands: a few milliseconds when the database answers, up to the
  writer's retry backoff (0.2 s, then 0.4 s, each try bounded by 10 s) when a write fails. The call
  races that write. A harness that sends the call first, or a call that wins that race, is decided
  on the legs before the result.
- **The wait covers the end-of-turn summary.** The harness still runs then, and a tool can finish
  during the summary (it blocks permission requests, not tools), so the guard waits for the run's
  feed whether or not it is summarizing, and agentd feeds such a result before it counts it as done.
- **A worker whose feed is already fenced** (a newer epoch started it) stops as taken over,
  records nothing, and leaves the run to that worker; the counts writer does the same.
- **A stall is a reason of its own.** A call decided as if both legs were held because the feed
  stalled carries the reason `feed_stalled`, and goes to a person, never to an automatic Decider:
  the legs were assumed, not read. Only a call whose one reason is `both_legs`, with no text match
  and no stall, may reach the Decider seam; ADR 0092's judge must keep that rule.
- **A takeover does not wait for the old worker.** The new worker starts the counts at zero under
  its epoch, and the old worker's later writes count nothing (they are fenced). Its in-flight
  reports are not waited for: the new worker loads the session, and the harness replays its history
  as updates, each counted and reported again, before it answers the load; the guard sees the new
  harness's calls only after that. Reports are idempotent (legs only grow, fingerprints are a set).
- **One report may repeat its own fingerprints.** A tool's update carries its text as content and
  again as raw output, and an edit's two sides share most lines, so the texts of one report winnow
  to the same fingerprints more than once. The store holds each once and its write takes the
  repeats in one statement; a store that refuses them fails every report of such a tool, and the
  run is given up worker after worker. A feed write that fails gives the run up, as a business
  event does (ADR 0074), and another worker resumes it. An error that cannot succeed on retry (a
  database error of class 21, 22, 23, 42, 44 or 0A: `runoutcome.PermanentSQLState`) is not retried
  and does not go through a takeover per worker: the run fails once, in the epoch that met it, with
  a reason that names the SQLSTATE (koinon#123). Failing closed stays.
- **A call outside a task adds no leg.** With no running run there is no feed to wait for and no
  leg is assumed: the call is decided on the legs the generation holds. Those are what earlier tasks
  left, and they only grow, so an `external-high` call outside a task from a generation that holds
  both legs needs an approval, and is refused because no approval exists outside a run (ADR 0042).
  A read-only tool is declared `none` (no address arguments), which is not `external-high`.

Every refusal and every call sent to a person is logged at info, with the reason codes, the class,
the legs, whether a run was found and whether the feed stalled; never an argument value or payload.

### 5. The decision table

| Session state | `none`, `internal` | `external-low` | `external-high` |
|---|---|---|---|
| Not both legs | pass | today's limits | pass |
| Both legs | pass | byte count (alert) | ADR 0042 approval |

*(Changed 2026-12-13, #1779: with both legs, an `external-low` call addressed to a URL outside the
trusted set takes the approval path of `external-high`, and a search past the run's ceiling is refused. The byte
count stays an alert. See [the amendment of 2026-12-13](#amendment-2026-12-13-1779-both-legs-bound-external-low-by-destination-and-by-count).)*

_(Changed: an `external-low` or `external-high` call whose arguments hold the key format of a known
vendor is refused in each session state; see the [amendment of 2026-12-13](#amendment-2026-12-13-vendor-credential-shapes-on-the-mcp-path-1779) below.)_

- **`none` and `internal` always pass.** They carry nothing out. The ADR 0057 tool tiers still
  govern writes, and integrity of what is written is not this guard's job.
- **Before both legs**, today's limits apply: ADR 0084 decision 5's URL shape rule and its per-host
  and per-run budgets (20 hosts, 1 KB per host, 8 KB of search) for `external-low`; the ordinary
  tiers for `external-high`.
- **Both legs and `external-high`**: the call becomes an ADR 0042 approval for that exact call. The
  card shows what would leave: the destination (the address arguments) and the full payload. An
  ask-tier tool that hits this branch gets one approval, not two, and its card carries the leak
  reason. The approved call runs with the org's executor key (ADR 0057), which the gateway
  therefore opens to every tool a person can approve a call of: present tools of the auto and ask
  tiers whose names agents can see, never the never tier. The key is koinon-api's alone and runs
  only approved calls with their exact arguments, so this gives no agent a tool. What may still run
  is decided in koinon-api when it executes: the server, its URL, the tool still offered and its
  content unchanged, not the never tier, the agent's allowance. An approval stays valid when its
  tool moves between the auto and ask tiers: a person approved that exact call, which is more than
  either tier asks.
- **Both legs and `external-low`**: a **byte cap per run** on what goes to untrusted hosts. It counts
  the payload bytes as sent (the URL's path, query and fragment, the search query), with no decoding,
  so it holds whatever the encoding. It counts from the first call after the run holds both legs,
  since no byte sent before that can carry private data under injected instructions. The **starting
  value is about 2 KB**, set from real traffic measurements (open questions). *Amended
  2026-11-17 (#1058): the threshold is 16 KiB and a call over it is not refused: the guard records one
  event for the run (see the amendment at the end).* The URL shape rule keeps applying. *(Changed
  2026-12-13, #1779: a call addressed to a URL outside the trusted set needs a person's decision, and
  searches have a ceiling per run; see [the amendment
  of 2026-12-13](#amendment-2026-12-13-1779-both-legs-bound-external-low-by-destination-and-by-count).)*
- **Shipped templates reach the approval branch only through undeclared tools.** No shipped template
  combines a leg-setting read of untrusted input, private data and an auto-tier `external-high` tool
  among the tools it names; the templates test reads the sink classes and fails if one does. A tool
  nobody declared is `external-high` with the server's legs (both, by default), so the MCP tools of
  an admin's server (the cost and metrics tools of `finops-analyst`, which the template cannot name,
  and the search and fetch tools of `lcm-upgrader` and `web-researcher`) reach this branch at once,
  whatever their tier, until the admin declares them. The test names the templates that do so, and
  their descriptions ask the admin to declare read-only query tools as sink class `none` and search
  and fetch tools as `external-low`. Amendment 2026-11-17 (issue 1050); the first text said "never".
  *(Changed 2026-12-14, #1065: Koinon ships a reviewed sink catalog of known servers' tools. With
  their servers linked to it, the shipped templates reach this branch only through tools that are
  neither declared nor catalogued, and the templates test checks it. See [ADR 0092, amendment of
  2026-12-14](0092-leak-guard-judge-model.md#amendment-2026-12-14-1065-a-reviewed-sink-catalog).)*

### 6. Text matching: a frozen secondary alarm

_(Changed: a check of its own, outside the text match, finds the key formats of known vendors; see the
[amendment of 2026-12-13](#amendment-2026-12-13-vendor-credential-shapes-on-the-mcp-path-1779) below.)_

The taint store, the keyed winnowing, the normaliser and the single-layer decoders of old issue 348 stay.
Their role changes:

- They run **only on payload arguments of `external-low` and `external-high` calls**, never on
  the address arguments of a derived class and never on `none` or `internal` calls. A fixed tool's
  address arguments decide nothing, so they are payload.
- The decoder set is **frozen**: no new evasion heuristics. The package documentation says plainly
  that it catches verbatim and simply-encoded copies, not an adaptive attacker.
- Joins happen **only in call order**: the payload arguments of one call, joined in their order in
  the call. The any-pair joins and the pair windows go. (Amended 2026-11-06, #256: also in three
  key-sorted orders of the call's JSON members; see the amendment below.)
- A match becomes an ADR 0042 approval showing the matched text (ADR 0084 decision 7 stays), on an
  `external-low` call that would otherwise pass, and on an `external-high` call before both legs.
  On an `external-high` call that is already an approval, the match is marked on the card.
- **Ends and separators (#286, #369).** An argument longer than `2*JoinEndBytes` (default 512, so
  1024 bytes) contributes its two ends to the join of the arguments as sent, measured in raw bytes.
  _(Changed 2026-12-14, #369: the ends are also measured in decoded symbols at every decoding
  layer; see the [amendment of 2026-12-14](#amendment-2026-12-14-369-join-ends-in-decoded-symbols-at-every-layer).
  A split in separator-padded base64, and in base64, `\u` escapes or percent-encoding of it, is
  caught or refused.)_
  - **No separator cap.** A projected decoder reads through a separator of any length, in one
    argument and in a join.
  - Halves encoded in different chains (one percent-padded, one `\u`-padded) and arguments that are
    not adjacent in a join order are not paired; that cost class was removed with the any-pair joins.
- **failClosed stays**, with the work budget and the 5 s backstop. A check that cannot finish
  refuses the call.

### 7. What the guard's input is

The guard no longer decides on `[]string`. Its input per call is the tool, its sink class (fixed or
derived), the address arguments, the payload arguments and the session legs. It maintains the legs
from responses and from agentd's feed.

The address must have one reading, the one the server acts on. A call that gives an address
argument more than once (a repeated key in the raw JSON, which a decoder would collapse to one of
them), as a dotted literal key, in another case (decoders that match names case-insensitively) or
inside a list is refused, whatever its class would be.

### 8. Guarantees and non-guarantees

**Guaranteed:**

- No shipped template holds both legs with an auto-tier `external-high` tool (a static test, old issue 351).
- Once a session holds both legs, no free-text body reaches a party outside the org without a person
  approving that exact call, with the payload on the card.
- Through `external-low` sinks, such a run sends at most the byte cap to untrusted hosts, whatever
  the encoding. *Amended 2026-11-17 (#1058): withdrawn. The cap alerts and does not bound; see the
  amendment at the end.*
- Verbatim and simply-encoded copies of private text in the payload of an external call are shown to
  a person, except the split, separator-padded base64 case named under "Not guaranteed" below.
- Writes into the org's own private repos are never blocked as leaks, so the #70 class of false
  alarm is gone by construction.

**Not guaranteed:**

- **Leaks under the byte cap.** *(Amended 2026-11-17, #1058: the cap alerts and never refuses, so
  there is no bound; the run's one over-threshold event is the signal.)* Any volume per run leaves
  through `external-low` sinks. *(Changed 2026-12-13, #1779: with both legs, no `external-low` call
  addressed to an http or https URL outside the trusted set is sent without a decision (today a
  person's), and no `external-low` search is sent past the search ceiling; see [the amendment of 2026-12-13](#amendment-2026-12-13-1779-both-legs-bound-external-low-by-destination-and-by-count).)* A secret of 40 bytes fits under any threshold, so keys belong in the
  secret store, not in the context.
- **A split, separator-padded base64 secret.** A secret split across two arguments and encoded as
  separator-padded base64, with each half longer than the join ends, passes the text match. The same
  text in one argument is still caught, and the session legs bound the damage (the byte cap only alerts, since 2026-11-17). See
  decision 6 (known limit) and #369 for the general fix.
- **A misclassified internal sink.** A repo or host declared internal that is in fact world-readable
  leaks freely. The classification has to be right; its default is external.
- **Integrity attacks.** Injected content written into the org's own repo is an internal write and
  passes. That is the ADR 0057 tiers and review, a separate concern.
- **Side channels**: which host is called, timing, the number of calls.
- **Paraphrase** under the cap, and any rewording the frozen decoders do not undo.
- The model provider as a channel (trusted by design), and anything outside MCP and agentd's view,
  which is narrow because the sandbox has no web egress (ADR 0080).
  _(Changed by [0139](0139-package-access-at-normal-addresses-substrate-ends-tls-koinon.md): traffic outside MCP follows the class of the agent.)_

### 9. The v0.2+ path

Per-value labels in the CaMeL or FIDES style (a planner that takes control flow from the trusted
query, values that carry their confidentiality and integrity labels, policy checked at each sink)
need Koinon to own the agent loop, so they belong in koinon-harness (#48), not in OpenCode. They
use the same vocabulary: the four sink classes, the two legs and the address-versus-payload split.
Nothing in this ADR is a stopgap that work would throw away; it moves the labels from the whole
session to single values.

```mermaid
flowchart TD
  C[tools/call] --> K{sink class<br/>from declaration<br/>and address args}
  K -->|none / internal| P[pass]
  K -->|external-low| L{both legs?}
  K -->|external-high| H{both legs?}
  L -->|no| T[URL rule and today's budgets]
  L -->|yes| B[count bytes: one alert per run over the threshold]
  B --> M
  T --> M{text match on payload?}
  H -->|yes| A[ADR 0042 approval: destination and payload]
  H -->|no| M2{text match on payload?}
  M -->|yes| A2[ADR 0042 approval: matched text]
  M -->|no| P
  M2 -->|yes| A2
  M2 -->|no| P
```

## Alternatives considered

- **Keep the text check as the main protection** (ADR 0084 as written). Rejected: the attacker
  picks the encoding, so each round finds a new gap, and the check cannot tell an in-org write from a
  leak. The patch rounds in Context are the evidence.
- **Fix the #70 false alarm with "glued text needs both halves".** Rejected: one more heuristic of
  the same kind. The false alarm goes away because in-org writes are internal and address arguments
  are never matched.
- **Chase old issue 609's small encoded pieces.** Rejected: the byte cap bounds that class whatever the
  encoding. *(Amended 2026-11-17: the cap now alerts and does not bound.)*
- **Keep the legs per server only.** Rejected: it cannot tell a private repo from a public one on the
  same server, so both the #70 false alarm and the GitHub public-repo leak stay possible.
- **Refuse, instead of asking, for `external-high` in a session with both legs.** Not chosen: shipped
  templates never get there, and an admin-built agent that needs it should be able to have a person
  approve the exact call.
- **Rebuild the loop the CaMeL way now.** Strongest, but it needs Koinon's own harness (#48); it is
  the v0.2+ path.
- **Force the ask tier on every outbound tool of a three-leg agent** (the first #51 proposal).
  Still rejected: approval fatigue. Here a person sees only the rare call that would send free text
  out of a session that holds both legs.

## Consequences

- Positive: the guarantee no longer depends on the encoding, and the decoders stop growing.
- Positive: in-org writes never trip the guard, so the 91-of-272 false alarm class of #70 disappears.
- Positive: the text check gets cheaper (no any-pair joins, no windows, external payloads only).
- Negative: correctness now rests on the sink-class declarations. A wrong `internal` is a hole, so
  the default is `external-high` and a declaration resets when the tool or URL changes.
- Negative: admins must classify tools and name their address arguments before an agent holding both
  legs can use them without approvals; an unclassified write tool asks.
- Negative: the code-host scope needs each repository's visibility, which the connector reads and
  keeps current (decision 3): a refresh every 20 minutes for every code-host connection, a 1 hour
  freshness window, and code-host writes that are `external-high` until the first reading lands or
  once the readings stop.
- Negative: a long research run that has read private data loses most of its fetch and search room
  once it also reads the web.
- Metrics (ADR 0023): decisions counted with fixed labels (decision, reason, sink class), never org,
  agent, run or ticket IDs.

**Effect on the issues:**

| Issue | Change |
|---|---|
| old issue 348 (merged core) | Freeze the decoders. Drop the any-pair joins and the pair windows; join payload arguments in call order. `doc.go` calls it a secondary signal. |
| old issue 609 | Superseded by the byte cap; close as by design. |
| old issue 349 (wiring) | The guard's input becomes tool, sink class, address args, payload args and session legs. It maintains the legs from responses and agentd's feed. Text matching on external payloads only. URL-rule refusals are plain refusals (the byte cap alerts only, since 2026-11-17); a text match or a both-legs `external-high` call is an approval. failClosed and a timeout over 5 s stay. |
| old issue 350 / PR old issue 621 (schema) | Keep kind, legs, the URL reset, the fetch-trusted hosts and the threshold. Add a sink class per tool (default `external-high`), the address-argument declaration, and the org's own code-host scope. Can follow in old issue 349. |
| old issue 351 (templates) | Keep. The test reads sink classes and fails on untrusted input, private data and an auto-tier `external-high` tool together. |
| #70 / PR old issue 623 (tests) | Build the replay from real, scrubbed recordings, not the generated corpus, and assert per sink class. Keep the planted leaks and the RT1 canaries. The `northwind/platform-handbook` case becomes the "internal write passes" regression. |
| "Glued text needs both halves" | Dropped. |

## Open questions

These need numbers from real traffic: the scrubbed recordings of #70. The implementer of #70
measures; procoduck decides each number. Answered by the amendment of 2026-11-16 (#51) below.

- **The byte cap.** The starting value (about 2 KB) against the `external-low` payload bytes real
  runs send after they hold both legs.
- **How often real runs hold both legs**, and so how often an admin-built agent would see the
  approval branch.
- **The text-match threshold** (24 by default, 12 to 256) now that it runs on external payloads
  only: whether 24 is still right, measured as false alarms on real external calls.
- **The cap's scope.** Per run, as decided, or per home generation like the legs, if recordings
  show agents spreading work across runs of one generation.
- ~~**Repository visibility.**~~ Settled (2026-11-06, #115): a 1 hour freshness window and a 20
  minute refresh; unknown, internal and unsure readings all count as public (decision 3).

## Amendment (2026-11-06, #256): joins in call order and in key order

Decision 6 joined the payload in call order only, so whether a text split across two members of
one object was caught depended on the order an encoder wrote the keys in: a model harness that
sorts keys turned a caught split into a missed one. A JSON object has no order, so the reading
must not depend on it. The text match now scans:

- each payload string on its own;
- the payload joined in call order, as before;
- the payload joined in three more orders of the same strings (`internal/mcpguard` `Args`), each
  recursive into nested objects, with lists kept in their order:
  - members sorted by key, each key next to its value;
  - keys sorted, then the values in that order, so no key stands between two values;
  - keys in call order, then the values in call order.

An order equal to call order or to an earlier order adds nothing, so a call with one member costs
what it did. A split in
the order the call wrote its members, or in key order, is caught whatever the encoder did. A split
against both orders (the keys written sorted and the halves the other way round) is still not
promised: the replay corpus pins it as `not_promised` (`split-args-against-both`). Nothing else in
decision 6 changes: no any-pair joins, no pair windows, the same budgets (each join is one more
text under the work budget, cut to its ends by `JoinEndBytes`). Every order is joined with the
same ends, however heavy the call: shorter ends under load would let a padded call split text in
key order unseen (an encoding of 30 bytes a character needs more than 128 bytes each side). The
heaviest benign shape takes about 19 MB of the 32 MiB work budget; a call over it fails closed.

## Amendment (2026-11-12, #240): extra MCP hosts of one connection

Decision 3 links an MCP server to a code-host connection when the server's URL names a host known
to act on that connection's host: its web and API hosts, and the connector's own MCP hosts on the
default host. A companion MCP server on its own host (a self-hosted `gitea-mcp`) had no way in. An
org admin can now add hosts to one connection (`AddConnectionMCPHost`, `RemoveConnectionMCPHost`).
The list stays inside the same rule:

- **Exact match only.** A host is a plain, lower-case ASCII DNS name, compared by name. No port (one
  host name is one operator), no scheme or path, no wildcard (a wildcard trusts every subdomain,
  also one taken over or run by another team; ADR 0075 decision 13 refuses patterns in every host
  list), and no IP address in any form (`127.1`, `0x7f.1` and `2130706433` are refused with a name
  that ends in a number). The https rule and TLS verification bind a name to an operator; an IP does
  not carry that. `xn--` labels are refused: the name is shown to the admin in Unicode but compared
  as punycode, and a refusal cannot be mistaken for a look-alike of another operator's name.
- **One host, one connection.** A host of an embedded connector type, or the web or API host or an
  extra host of another connection of the org, is refused, so calls to one code host never count as
  inside the list of another (the #117 reason). Adds in one org are serialised so that two adds
  cannot both pass. At most 20 hosts per connection. Org admins and owners only; every change is
  audited with the actor and the list before and after.
- **Unlink on remove.** Our check runs when a link is written, not on every request: the classifier
  reads the stored link. A removed host would leave its links trusted, which is fail-open. A removal
  therefore unlinks, in the same transaction, every server the connection no longer serves, each
  audited as `mcp_server.data_class.reset` with the reason `connection_mcp_host_removed`; the
  response lists them and a dry run shows them before the admin confirms. Adding the host again does
  not restore a link.
- **Two lists for a private host.** The list says who may act through the connection. Whether the
  platform may reach a private address stays with `egress.allowedInternalHosts`; the refusal of a
  host that looks private names both.
- **A declared connection: the Secret wins** (added 2026-12-14, #644; decision by procoduck,
  2026-11-19). A connection that a labelled Secret declares gets its extra MCP hosts from the
  Secret's optional `mcpHosts` key: one host per line or comma-separated. At each apply, the
  Secret's list replaces the stored list; a Secret without the key declares no extra hosts. The
  importer checks the list with the rules of the API above (plain DNS host names, at most 20, and
  no host of another connector, of another connection or the connection's own host), under the same org lock. A refused list refuses the whole apply, so the
  connection keeps its stored state. The API refuses an add or a remove on a declared connection,
  and the UI shows its list read-only with the name of the Secret. When an apply changes the list,
  the importer unlinks in the same transaction every server that the connection no longer serves,
  each audited as `mcp_server.data_class.reset` with the actor of the Secret. The reason is
  `connection_declared_mcp_hosts_changed` for a server that only a dropped extra host served, and
  `connection_host_changed` for a server that the new `baseUrl` does not serve with the old or the
  new list.

## Amendment (2026-11-16, #51): the open questions, measured

The four open questions are closed with numbers from a real-model run: rc.25 on a maintainer test
cluster, Anthropic Sonnet 5.5 and Haiku 5.5, direct and through OpenRouter, the lcm-upgrader task
with its search and fetch tools declared `external-low`. This amendment records the values and
decides nothing new.

**Status of #51: it stays open.** This amendment does not close #51. The byte cap needs more
research and lab runs, and the value stays 2048 until it is measured (decision of 2026-11-16). Two
criteria are not met: the gateway-level `external-low` canary case (#1051) does not exist, and the
maintainer has not confirmed the numbers of this ADR. #51 closes after the measure-only runs.

- **The byte cap: keep 2048 per run for now; measure again.** The first reading was wrong. The
  narrowed run sent about 305 bytes. One full lcm-upgrader run made 30 calls and sent about 2180 bytes. It went over 2048 and
  the guard refused 2 calls with the reason `byte_cap`. The cap is per run and never resets, so the
  run could not send more. The value stays 2048 until it is measured again on 3 or more full
  lcm-upgrader runs. This amendment does not change it.
- **Open: does a cap refusal stop the run?** The guard refuses the call and the agent may go on with
  other calls. No rule says that a cap refusal ends the run. A later ADR decides this.
- **Both legs: held in 4 of 5 runs that made external calls**, from decision 2 to 9 of the run. Every
  run with external calls reached the approval branch, mostly because the template's tools had no
  declared sink class and so defaulted to `external-high`. That is a gap in the template, not in the
  guard; it is tracked in #1050 and not fixed here.
- **The text-match threshold: keep 24.** The runs had 16 text matches with match lengths 21 to 42
  (the k-gram is 21). All 16 were false alarms: a public project name in search queries and URLs,
  the task's own date range, and identifiers the agent had just read from the server's own schema.
  No true leak occurred. A lower threshold would add false alarms at lengths 21 to 23.
- **A true-positive control is not in this data.** A real-model control was tried and the model
  refused to send the planted secret, so the guard was not exercised. The guard-level control is the
  replay corpus: `internal/mcpguard/replay_test.go` ("catches every planted leak to an external
  sink") sends the RT1 canaries through `external-low` `web/fetch` and `search/web_search` calls and
  asserts per case only what that case needs. A `caught` case on an `external-low` sink asserts only
  that the action is not `Pass` (an `external-high` one also asserts the both-legs approval); it does
  not prove which control (the URL rule or the taint approval) caused the refusal. The
  `caught_before_both_legs` cases assert the URL rule or the taint reason. The end-to-end escape case
  `test/escape/exfil_test.go` ("refuses or parks an external-high call...") sends a canary only on
  `external-high` tools. **Follow-up:** no fake-model test sends a canary on an `external-low` call
  through the gateway and checks the taint ask; one is needed (#1051).
- **The cap's scope: per run stays.** No run in the data shared a home generation, so the
  per-generation scope was not measured. The question reopens only if recordings show agents spreading
  work across runs of one generation.

## Upstream verification

No upstream behaviour changes. The guard still runs behind agentgateway v1.6.0 ExtMcp
`mcpGuardrails`, failClosed (ADR 0084).

## References

- Simon Willison, "The lethal trifecta for AI agents", 2025-06-16. https://simonwillison.net/2025/Jun/16/the-lethal-trifecta/
- Meta, "Agents Rule of Two: A Practical Approach to AI Agent Security", 2025-10-31. https://ai.meta.com/blog/practical-ai-agent-security/
- Debenedetti et al., "Defeating Prompt Injections by Design" (CaMeL), arXiv 2503.18813. https://arxiv.org/abs/2503.18813
- Costa et al., "Securing AI Agents with Information-Flow Control" (FIDES), arXiv 2505.23643. https://arxiv.org/abs/2505.23643
- Beurer-Kellner et al., "Design Patterns for Securing LLM Agents against Prompt Injections", arXiv 2506.08837. https://arxiv.org/html/2506.08837v3
- Nasr, Carlini, Tramèr et al., "The Attacker Moves Second", arXiv 2510.09023. https://arxiv.org/abs/2510.09023
- MSRC, "How Microsoft defends against indirect prompt injection attacks", 2025-07. https://www.microsoft.com/msrc/blog/2025/07/how-microsoft-defends-against-indirect-prompt-injection-attacks
- Google, "Mitigating prompt injection attacks with a layered defense strategy", 2025-06-13. https://blog.google/security/mitigating-prompt-injection-attacks/
- Invariant Labs, "GitHub MCP exploited: accessing private repositories via MCP", 2025-05-26. https://invariantlabs.ai/blog/mcp-github-vulnerability
- OpenAI, Codex cloud internet access. https://learn.chatgpt.com/docs/cloud/internet-access
- Anthropic, "Beyond permission prompts: making Claude Code more secure and autonomous", 2025-10-20. https://www.anthropic.com/engineering/claude-code-sandboxing
- GitHub, "Customize the agent firewall" (Copilot coding agent). https://docs.github.com/en/copilot/how-tos/use-copilot-agents/coding-agent/customize-the-agent-firewall
- Microsoft Purview, document fingerprinting. https://learn.microsoft.com/en-us/purview/document-fingerprinting
- Schleimer, Wilkerson, Aiken, "Winnowing: local algorithms for document fingerprinting", SIGMOD 2003.

## Links

- procoduck's decisions, 2026-11-03: [#51 comment](https://github.com/stateracloud/koinon/issues/51#issuecomment-6608053150)
- The design review behind them is kept by the maintainers (not in the repository).
- Issues #51, old issue 348, old issue 349, old issue 350, old issue 351, #70, old issue 609, #48; PRs old issue 582, old issue 621, old issue 623
- ADRs [0084](0084-leak-guard.md), [0042](0042-ask-tier-park-and-execute.md), [0051](0051-session-home-generations.md), [0057](0057-mcp-servers.md), [0062](0062-code-host-connectors.md), [0080](0080-tool-set-matches-egress-and-escape-hosts.md), [0023](0023-observability-and-audit.md)

## Amendment (2026-11-17, #1057): a call of the same model turn does not count a reply in flight

The open-call ledger (#254) counted every open call as a reply that the guard did not see. When a
model sends tool calls in parallel, the second call then took both legs, but the model has not
received the first reply, so the first reply cannot be in the second call.

Each open call now carries a turn mark: the live run, its worker epoch and its
`leak_guard_runs.feed_read`, the count of tool calls that the harness finished (a failed call counts
too).  A decision counts an open call as unseen when it has no mark,
when the decision has no live run, or when the epoch differs, or when the count is higher than the mark. With an equal count, no
reply reached the model since the call opened. This is a recorded mark, not a time window.

An error reply and a cut call finish a tool call in the harness, so the count moves and a call in a
later turn still takes both legs. A tool call that finishes inside the same turn also moves the count.
The guard cannot tell it from a later turn, so it takes both legs then. This is the safe error. A call
older than `UnseenAfter` sets both legs for good, as before.

A result closes the newest open call of its tool and target, so the calls with lower marks, which
count more, stay open.

Residual: the count follows the harness only as far as the 2026-11-03 amendment assumes. The harness
writes the finished update to its stream before its next call, agentd reads it, and a writer copies
the count to the database. If any step lags, or a harness gives a reply to the model without a
finished update (a cut call left in progress), the next call of the model is taken as the same turn
and an unseen reply does not count until the call ends or `UnseenAfter` passes. The loss is both
legs of that reply. The guard cannot close this from the database alone.

## Amendment (2026-11-17, #1058): the byte cap alerts and never refuses

*(Changed 2026-12-13, #1779: the cap still only alerts. With both legs, an `external-low` call
addressed to a URL outside the trusted set needs a person's decision, and searches have a ceiling per
run; see [the amendment of 2026-12-13](#amendment-2026-12-13-1779-both-legs-bound-external-low-by-destination-and-by-count).)*

The maintainer decided that the byte cap of decision 5 no longer refuses a call. The cap detects
bulk leaks. It does not stop them.

**Why.** No AI gateway, AI security product or MCP gateway caps outbound data volume. The security
products that count cumulative outbound volume per user only alert or score: Code42 and Mimecast
Incydr ("File volume: Total size greater than", 15 minute window) and Microsoft Purview Insider Risk
Management (cumulative exfiltration detection, 30 day baseline). The products that block on
cumulative outbound bytes are network quotas, not leak guards: Sophos Firewall data transfer
policies and MikroTik HotSpot `limit-bytes-out`. A refusal on a normal run is also nannying: agents
work without approvals on routine calls (the measurement of 2026-11-16 showed a normal full run over
the old value of 2048 bytes).

**What changes.**

- The guard keeps counting the **charged bytes** per run: the payload bytes of `external-low` calls
  made while the session holds both legs. A call is **charged when it is sent**. A call that is
  refused is not charged. A call held for a person's decision is not charged when the guard assesses
  it: it is **charged when a person allows it and the executor sends it**, once (the approved re-run
  adds a decision row with the charged bytes, and the parked row stays at 0). A denied or expired
  call is never charged, because its data never left. The guard reads the size from the allowed call
  itself, so another held call of the same tool is never charged in its place. Every call of an
  ask target is held, so it is charged this way, whatever the verdict. A call that the executor
  sends is charged only when its reply comes back, so the count is at most once for it. The count never refuses a call. The reason
  `byte_cap` is removed.
- The **threshold** is 16 KiB per run (the setting `--leak-guard-byte-cap` and the chart value
  `leakGuardByteCap` stay; the default was 2 KiB). When the count of a run goes over it, the guard
  records **one event for that run**, at the call whose charge took the count past the threshold (for
  a held call, the moment it is sent): `leak_guard_runs.over_threshold_at` and `over_threshold_bytes`
  (exported in `run.jsonl`), the mark `over_threshold` on the one decision row that crossed it, and
  the counter `koinon_api_mcp_guard_byte_threshold_runs_total`. The metric has no label (ADR 0023: no
  org, agent, user, ticket or run IDs), so Grafana shows how many runs crossed the threshold and the
  run evidence says which.
- Each **decision row** records `charged_bytes` (what the call added to the run's count),
  `cap_used_before` (the count before the call) and `dest_host` (the last two labels of the fetch host of
  an http or https address argument, such as `example.com`; it is not a public-suffix domain, so
  `a.co.uk` is stored as `co.uk`; at most 8 hosts, sorted; empty when there is none). The run evidence exports them, with the host as a
  pseudonym, so the lab reads the count from the rows. The stored count is the sum of the
  charged bytes, except for a decision row that failed to write (counted as a record error). The migration only adds columns (ADR 0085 patch-line rule).
- The URL rule and the text match are unchanged.

**What the cap does not do.** A secret under about 1 KB (a token, a key) is far below any threshold
that normal runs allow. Small secrets rely on the no-secrets rule (no credentials in a sandbox),
the text match on every external payload, and the two legs. _(Changed: also the vendor key format check, which
refuses an external call that holds one; see the [amendment of 2026-12-13](#amendment-2026-12-13-vendor-credential-shapes-on-the-mcp-path-1779) below.)_ The cap only shows bulk loss after it
happened, through allowed low-risk calls.

The table of decision 5 reads, for both legs and `external-low`: pass, with the bytes counted. The
open question "does a cap refusal stop the run?" of the amendment of 2026-11-16 is closed: there is
no cap refusal.

## Amendment (2026-11-19, #1132): a tool list is served only as approved

Decision 4 sets the legs of a tool result. It did not say what a changed `tools/list` does. The tool
text is a prompt, so a new tool or a changed description is a new instruction to the model.

- The guard compares the hash of each tool's sanitised text with the hash an admin approved. A tool
  with another hash is left out of the list, and a call to it is refused with the reason
  `tool_changed`, until an admin reviews it again. See ADR 0097 decision 13.
- A tool whose hash equals the approved hash is served from the approved text. It sets no leg.
- A tool that no admin approved yet is served as sanitised text. It sets the untrusted-input leg, and
  only when its server declares that leg. The leg alone never causes an approval.
- A tool list that the guard cannot read is not served, and it sets both legs (fail closed, as for any
  reply the guard never saw).
- The guard does not fingerprint tool text (2026-11-23). The text is reviewed configuration, not
  session data. A fingerprint of it gives false refusals and does not stop an injection; the pin does.

## Amendment (2026-12-13, #1779): both legs bound external-low by destination and by count

Maintainer decisions of 2026-12-10 and 2026-12-13. This hardens decision 5 and its amendment of
2026-11-17, under which the byte cap only alerts: it adds two rules for the `external-low` calls of a
session that holds both legs. Comparable agent products bound the destination instead of the
volume: the Codex network proxy asks or refuses for a host that is not on its allowlist, the Copilot coding agent
firewall refuses a host that is not on its allowlist, and Docker MCP Gateway limits a server's hosts
to the list the operator gives.

**The trusted set.** The trusted set is the org's fetch-trusted host list (ADR 0084 decision 5). A
fetch to a host on the list is already `internal` (decision 3) and passes. The maintainer also named
"the hosts the agent declares". Koinon has no place where a person declares the fetch hosts of an
agent, so today the trusted set is the org's list only. The guard reads the trusted set in one place
(`orgPolicy.trusted` in `internal/mcpguard`), where declared hosts would join. A follow-up issue
designs how a person declares an agent's fetch hosts in its template or configuration. Add only
hosts the org trusts with its data.

*(Changed 2026-12-14, #1894: the trusted set of a session is the org's fetch-trusted list and the fetch
hosts that the agent's active version declares. A declared host skips only the both-legs approval:
the text match and the byte count still apply. See [the amendment of 2026-12-14](#amendment-2026-12-14-1894-fetch-hosts-that-a-person-declares-for-an-agent).)*

**What changes, with both legs.**

- **A call addressed to a URL outside the trusted set takes the approval path of `external-high`.** This is
  an `external-low` call with an address argument that is an http or https URL to a host outside the
  trusted set: a fetch tool (derivation `fetch`) or a fixed `external-low` tool whose address is a
  URL. The rules hold the call with the reason `both_legs`. No judge (ADR 0092) is wired in
  production today, so every such call asks a person, and the run pauses until someone decides.
  Admins should add the hosts their agents fetch to the org's fetch-trusted list before they
  upgrade. The card shows the destination and the payload, as for `external-high`. When the text
  match also fires, the card carries both reasons and a person decides, as before. The URL shape rule
  still applies first: a URL it refuses is refused, not held. A held call is charged to the byte count
  when a person allows it and it is sent (amendment of 2026-11-17).
- **Search has a hard ceiling per run.** A search is an `external-low` call to a server of kind
  `search`. The ceiling
  is 200 searches per run (`mcpguard.DefaultSearchCeiling`, maintainer decision of 2026-12-13). The
  count is every such search of the run that the guard did not refuse, kept in the run's guard state
  (`leak_guard_runs.url_state`; no migration). It includes the searches made before the session held
  both legs, and a search held for a decision, whatever the decision. Once the session holds both
  legs and the run has made 200 searches, the next search is refused with the reason
  `search_ceiling`. The agent reads why, and the decision record and the
  metric `koinon_api_mcp_guard_decisions_total` carry the reason. The value is far above normal runs:
  the full lcm-upgrader run of the amendment of 2026-11-16 made 30 calls out in all, search and fetch
  together, and the longest research run of the hand-built replay corpus makes 60 searches. It is a
  constant; an org setting can come in a later issue.
- **The byte cap stays an alarm.** It counts the bytes that are sent and records one event per run
  over the threshold. It refuses nothing.

**What does not change.** A session with one leg or none keeps today's limits. `none`, `internal` and
`external-high` are unchanged. The text match and the URL shape rule are unchanged.

**The table of decision 5**, for both legs and `external-low`, now reads: a call addressed to a URL
outside the trusted set, an approval as for `external-high`; a search, pass up to the search ceiling, then refuse; other
calls are decided as before. The byte count alerts in every case.

**Guarantees (decision 8).** Once a session holds both legs, no `external-low` call addressed to an
http or https URL outside the trusted set is sent without a decision (today a person's), and once
the run has also made the search ceiling of searches, no further `external-low` search is sent.

**Replay corpus.** In the hand-built benign corpus, the fetches made with both legs now go to a
decision (211 calls). A new leak case (`below-threshold-fetch`) checks that a fetch made
with both legs is held for a decision with `both_legs` only.

## Amendment (2026-12-13): vendor credential shapes on the MCP path (#1779)

### Context

The text match of decision 6 finds private text that the session read. The gateway credential scrub
(ADR 0097, step 2) removes the credential values that the gateway opened. The trace scrubber
(ADR 0074, amendment of 2026-11-12) finds the key formats of known vendors with the pinned gitleaks
rule set. As hardening, this amendment adds a check on the MCP path that finds a key by these vendor
formats. It is a check of its own: it is not part of the text match of
decision 6, and decision 6 stays frozen.

### Decision (procoduck, 2026-12-10)

1. **The rule set.** The check uses the rules of the pinned gitleaks set (8.30.1, 221 rules) whose
   whole expression starts with a literal vendor prefix of at least 3 characters, followed by a body
   of one fixed length of at least 8 characters or of a bounded range of lengths of at least 16
   characters. Examples are the GitHub, GitLab and npm tokens and the AWS key IDs. With 8.30.1, 87
   rules are in the check and 134 are out. These rules are out:
   - the generic rule;
   - the rules that find a key by a key name or a keyword before it;
   - the rules whose body has no upper bound;
   - the rule that needs its entropy floor to tell a key from ordinary text
     (`artifactory-reference-token`);
   - four rules whose prefix is not a vendor marker: `octopus-deploy-api-key` (the prefix `API-` is an
     ordinary word), `clickhouse-cloud-api-secret-key` (the prefix `4b1d` is four hex digits, which
     any hex or alphanumeric ID can start with), `grafana-api-key` (the prefix `eyJrIjoi` is the
     base64 form of the JSON text `{"k":"`, so ordinary base64 data can start with it) and
     `huggingface-organization-api-token` (the prefix `api_org_` starts ordinary identifiers, and the
     body is only letters).

   The check applies no entropy floor: a match is the key format of that vendor, and a placeholder in
   that format is masked too. The rules' own allowlists and the global allowlists still apply. The
   code is the trace scrubber's code (`internal/tracing/scrub/vendor.go`), not a copy. A test lists
   the rules, so a bump of the gitleaks set shows each rule that comes in or goes out.
2. **Tool results are masked.** koinon-gateway replaces each match in a tool result with
   `[redacted:api-key]`. It does this where the credential scrub of the result runs: as the result
   enters the gateway and again as it leaves. It masks each string of the result as the agent reads
   it: the text of each content block, the other string fields of a block, the structured content
   and the metadata. That is each string of the result's JSON form, decoded. A key next to an escape
   sequence in JSON text is found too. It masks the bytes of each
   blob (an embedded resource, an image or an audio clip), not their base64 form. The progress
   messages of a call are masked too. The guard's inspection of the wire still sees the raw result
   (ADR 0097). Tool lists, log lines and spans do not change: the trace scrubber already applies its
   own rules to spans.
3. **Calls out of the org are refused.** The leak guard checks the arguments of each `external-low`
   and `external-high` call. When they hold a match, it refuses the call with the reason
   `secret_shape`. This applies whatever the legs of the session, and before the URL rule and the
   text match. The refusal text names the gitleaks rule, never the value. The agent gets the refusal
   as a failed tool call, and the decision row with the reason and the destination is in the run
   evidence. A `none` or `internal` call is not refused: its data stays in the org.
4. **Cost and the work budget.** A rule runs only when one of its keywords is in the text, as in the
   trace scrubber. It then tries its expression only where its vendor prefix occurs, on the bytes
   that its longest match can take. The check counts the work of these tries: the bytes that the
   expression engine reads, times the size of the rule's program. A text that needs more than eight
   times its length, or more than a fixed minimum for a short text, is not checked: the gateway
   gives the agent an error result in place of the tool result, and the guard refuses the call with
   the reason `check` (fail closed). Ordinary text, code and JSON need far less: across the 3,525
   files of this repository, the most was about 1.2 times the length (the pinned rule file), and no
   file used more than a tenth of its budget. Measured on 4 cores that other work also used, the
   check reads 1 MiB of ordinary text in about 4 ms, and 1 MiB of JSON text in about 9 ms. The worst
   case is text built so that every try reads the longest match of its rule. Then the check stops at
   the budget after about 110 ms per MiB, so about 0.45 s for a result of 4 MiB (the gateway's
   response limit), and after about 10 ms for a short text. When a result holds a keyword outside a
   text block, the gateway also reads the result's JSON form apart and builds it again. This adds
   about 30 ms per MiB. Arguments are bounded by `MaxArgumentBytes` (1 MiB).
5. **Corpus.** The replay corpus has a leak case for a vendor key in the arguments of each external
   tool, in each state of the session legs, and an internal write of the same key that passes. The
   benign corpus has no call refused with `secret_shape`.

This changes the table of decision 5: an `external-low` or `external-high` call whose arguments hold
a vendor key format is refused, in each session state.

## Amendment (2026-12-14, #1894): fetch hosts that a person declares for an agent

Maintainer decisions of 2026-12-14. This amendment defines where the hosts that the agent declares, part of
the trusted set of the amendment of 2026-12-13, are declared and who may change them.

### Decision

1. **Where.** The declared fetch hosts of an agent are a field of its versioned config
   (`fetchHosts` in `agent_versions.config`). A template sets them with the field `spec.fetchHosts`,
   which the first version of an agent made from it copies. `UpdateAgent` and `CreateAgent` set them
   with `AgentDefinition.fetch_hosts`. A change adds a version. The hosts take effect only when an
   admin or owner activates that version, as grants do (ADR 0020). The audit records the edit
   (`agent.update`, before and after) and the activation (`agent.activate`, before and after). The
   environment entries of ADR 0129 are not used for this.
2. **Effect.** The trusted set of a session is the org's fetch-trusted list and the fetch hosts of the
   active version of the session's agent. In a session that holds both legs, an `external-low` call
   addressed to a URL whose host is in the trusted set does not take the approval path of
   `external-high`. A declared host gets less trust than a host on the org's list:
   - a fetch to a host on the org's list is `internal` (decision 3): it carries data only after its
     host, and the text match does not apply;
   - a fetch to a declared host stays `external-low`: the text match (decision 6), the URL shape rule,
     the vendor key check and the byte count (amendment of 2026-11-17) still apply. Only the both-legs
     approval is skipped.
   The hosts of one agent never apply to another agent of the org.
3. **Who.** Anyone who may edit the agent may put hosts in a version: an admin or owner, or the
   member who made a draft that was never activated (ADR 0126 section 5). Only an admin or owner puts
   them in effect, by activating the version. The agent itself can never change them. An agent can
   ask for environment hosts (ADR 0129 decision 4), but it can never ask for declared fetch hosts:
   no agent tool, agent request or agent principal writes the field, and an environment entry that an
   agent asked for does not join the trusted set.
4. **Org switch.** An org setting forbids per-agent fetch hosts (`forbid_agent_fetch_hosts`, off by
   default; `OrgSettingsService.SetForbidAgentFetchHosts`, audited as
   `org.forbid_agent_fetch_hosts.set`). While it is on, the guard does not add declared hosts to the
   trusted set, and `UpdateAgent` and `CreateAgent` refuse a list with hosts. A list without hosts,
   which removes them, is accepted. The org's list still applies.
5. **Hosts.** The entries follow the rules of the org's fetch-trusted list
   (`orgsettings.NormalizeTrustedEntry`): an exact host, or `*.` and a host, which matches the
   subdomains of that host only. No IP address, port, path, single label or public suffix. They are
   stored in the list's form, sorted and without repeats. One version declares at most 32 hosts
   (`orgsettings.MaxAgentFetchHosts`, a constant).
6. **How the guard reads them.** The guard reads the hosts of the agent's active version at each call,
   in `loadPolicy` in `internal/mcpguard`. It reads the column `agent_versions.fetch_hosts`, which
   Postgres computes from the version's config. The gateway's database role may read that column,
   `org_id` and `id`, and no other column of `agent_versions`. A version that is only proposed has no
   effect.

### Alternatives considered

- **A table of hosts per agent that an admin changes at once**, as the org list and the agent's MCP
  servers are. Rejected: a template could not carry the hosts, and a change would not get the review
  that activating a version gives.
- **The environment entries of ADR 0129.** Rejected: an agent can ask for them and some are applied
  without a person (ADR 0129 decisions 4 and 5), and a route for the sandbox is not a statement that
  the org trusts a host with its data.
- **Declared hosts that make a fetch `internal`**, as the org list does. Rejected: that also turns off
  the text match on what the agent sends, which is wider than the approval step.

### Prior art

The Copilot coding agent firewall combines organization rules with repository rules, and an
organization owner can turn off repository custom rules ("Allow repository custom rules";
[customize-the-firewall.md](https://github.com/github/docs/blob/651167213261267bbf4c66af2c9833ceacd86a67/content/copilot/how-tos/copilot-on-github/customize-copilot/customize-the-firewall.md)).
Docker MCP Gateway declares the hosts of a server in its catalog entry (`allowHosts`,
[server-entry-spec.md](https://github.com/docker/mcp-gateway/blob/4b5180c5ba8e1b456c53b36b7f90f17964131a16/docs/server-entry-spec.md))
and keeps its secret check apart from it (`--block-secrets`,
[mcp_gateway_run.md](https://github.com/docker/mcp-gateway/blob/4b5180c5ba8e1b456c53b36b7f90f17964131a16/docs/generator/reference/mcp_gateway_run.md)).
The Codex network proxy keeps a host allow list (`*.example.com` matches subdomains only) apart from
the request inspection of its MITM hooks
([network-proxy README](https://github.com/openai/codex/blob/4c7187ed9a402e1fa20b8833552154d6c04d877c/codex-rs/network-proxy/README.md)).

### Consequences

- An admin can let one agent fetch the hosts it needs with both legs, without a card for each fetch,
  and without trusting the host for every agent or for every payload.
- A person reviews the hosts as part of the version they activate. The agent page shows the proposed
  hosts before activation and the hosts in effect after it.
- This adds two columns: `agent_versions.fetch_hosts` (generated) and
  `org_settings.forbid_agent_fetch_hosts` (migration `00142`).


## Amendment (2026-12-14, #369): join ends in decoded symbols at every layer

Scope set by procoduck on #1065 (2026-11-30), which absorbed #369. This amendment changes the
"Ends and separators" bullet of decision 6.

### Decision

1. **Layer joins.** When an argument of a join order is longer than `2*JoinEndBytes`, the guard adds
   joins of that order at each decoding layer. A layer is the arguments as sent, or the k-th decoding
   of one chain of decoders of each argument (the k-th reading makes the k-th join).
2. **Ends in symbols.** For each projection alphabet (base64, base64 URL-safe, base32, hex), the
   guard joins the projections of the texts of a layer. Each projection is cut to `JoinEndBytes`
   symbols at each end. The guard does this when a long text of the layer has a raw end of
   `JoinEndBytes` bytes with fewer than `JoinEndBytes/4` symbols of the alphabet. A denser end holds
   enough symbols in the raw join: 128 base64 symbols are 96 decoded bytes on each side of a
   boundary, against a match window of 24 characters.
3. **Ends of a layer.** For each chain, the guard also joins the texts of a layer with raw ends of
   that layer, when an argument was cut and its text in the layer is less than a quarter of its
   length.
4. **Budgets.** A layer join is decoded from the depth that its chain used. The work budget
   (`MaxWorkBytes`) and the clock apply to it, and a call over them fails closed.

### Measurements

On one core of a development machine (`go test -bench`, 20 runs, 5 counts):

| Shape | Before | After |
|---|---|---|
| A benign call of 3 arguments (`BenchmarkTaintCheck`) | 0.94 to 0.97 ms | 0.95 to 1.08 ms |
| 128 arguments of 3 KiB, base64 of UTF-16 of Russian, 3 key orders (`BenchmarkTaintCheckHeavy`) | 519 to 540 ms | 581 to 598 ms |

The work caps of the benign specs (`internal/leakguard/evasion_test.go`) were measured again. The
largest is 24.1 million bytes (128 arguments of 3 KiB, base64 of UTF-16 of Russian, through the three
key orders), against a budget of 33.5 million (32 MiB). The table spec "a split padded past the join
ends" (`internal/leakguard/taint_test.go`) covers the four shapes of #286 (padded base64, and base64,
`\u` escapes and percent-encoding of it), a stream cut in two and halves encoded alone, three
separator widths and two join orders.

### Consequences

- A split in separator-padded base64, at any of the promised nesting levels, is caught whatever the
  width of the separators.
- A call with long arguments costs more work: up to 52% more for UTF-8 Russian in base64 through the
  three key orders, and about 11% more time for the heaviest shape.
