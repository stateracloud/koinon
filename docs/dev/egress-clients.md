<!-- SPDX-License-Identifier: Apache-2.0 -->

# Package clients through the gateway's egress listener

- Status: Accepted, with [ADR 0120](../adr/0120-execution-hardening-defaults.md), [amendment of 2026-12-01](../adr/0120-execution-hardening-defaults.md#amendment-2026-12-01-issue-1086-authorization-is-a-second-carrier-of-the-actor-token-on-the-egress-rule) (the reasons; the ADR wins if the two disagree)
- Area: security-audit
- Tags: egress

A Substrate guest holds no token (ADR 0120, issue #1386). A client in the guest sends a public
placeholder, and atenet-egress, outside the guest, replaces it with the actor's JWT on the rule for the
gateway's egress listener. The replacement happens only on a header that the request carries, and only
on that rule. This page says which header each client carries (issue #1086).

| Client | How it sends the placeholder | Header at the gateway | Checked |
| --- | --- | --- | --- |
| git | `http.<base>/egress/.extraHeader` | `Koinon-Actor-Token` | kind e2e (`egressCloneE2E`) |
| curl | `-H "Koinon-Actor-Token: koinon-actor-placeholder"` | `Koinon-Actor-Token` | by hand: a request capture |
| npm | `//<host>/egress/registry.npmjs.org/:_authToken=koinon-actor-placeholder` | `Authorization: Bearer` | `internal/codehost` test with the real npm |
| pip, uv | the placeholder as the password of the index URL (`http://__token__:koinon-actor-placeholder@<host>/egress/<host>/simple/`) | `Authorization: Bearer` (sent as `Basic`) | by hand: a request capture of pip and uv |
| mise | none: it reads a host it names itself (GitHub releases) and has no base-URL setting | not served | not covered |

The egress rule replaces two headers: `Koinon-Actor-Token` (no prefix) and `Authorization` (prefix
`Bearer `). Substrate replaces `Authorization` whatever its scheme, so a basic header from pip or uv
reaches the gateway as `Bearer <JWT>`. The gateway reads the token from `Koinon-Actor-Token`, or, when
that header is absent, from the bearer of `Authorization`. It refuses more than one value of the header
that it reads. It never sends either header upstream, nor `Proxy-Authorization` or `Cookie`: a client's own
`Authorization` for the upstream host does not survive, and the gateway adds the upstream credential itself.
Only the egress rule replaces `Authorization` this way: the model and MCP rules put a JWT of their own
audience there, and a host with no gateway rule gets no replacement.

npm and its `_authToken` need the guest's configuration: koinon-agentd writes `/sandbox/.npmrc` (never over a
file that it did not write) for an agent with plugin installs, and the reconciler gives that agent the
egress listener and the registry route. pip, uv and curl have no route yet: a package index needs a
registry route in the default list first (issue #616). Without a route the gateway refuses the request
(default deny).
