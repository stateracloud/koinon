---
status: proposed
date: 2026-12-04
area: security-audit
tags: [egress, security, mcp, connectors]
amends: ["0056"]
relates: ["0096"]
---
# 0136. The URL policy refuses addresses that IANA marks not globally reachable

- Status: Proposed
- Date: 2026-12-04
- Area: security-audit
- Tags: egress, security, mcp, connectors
- Amends: [0056](0056-model-providers-pricing-and-budgets-per-org.md) (decision 8: upstream URLs)
- Relates to: [0096](0096-mcp-oauth-sign-in.md) (its amendment of 2026-12-09 sends every MCP sign-in OAuth request
  through the URL policy)
- Related: [0057](0057-mcp-servers.md) (amendment 2026-10-24, item 3: one URL policy for everything the
  gateway is pointed at, so this rule applies there too)

## Context

`catalog.URLPolicy` guards every fetch that Koinon makes for a URL that an operator gives: model
providers, remote MCP servers, code-host base URLs and the gateway's egress routes. ADR 0056 decision 8
names the ranges it refuses: loopback, link-local, private, shared and metadata addresses. ADR 0057
(amendment 2026-10-24, item 3) applies the same policy to everything the gateway is pointed at.

The policy kept its own list of ranges. The IANA special-purpose address registries (RFC 6890) are
the maintained list of address blocks that are not globally reachable. A list that copies them is
easier to check than a list made by hand.

## Decision

1. **The registries are the source.** The URL policy refuses every address that the IANA IPv4
   Special-Purpose Address Registry or the IANA IPv6 Special-Purpose Address Registry marks not globally
   reachable, in every written form of the address (WHATWG IPv4 short forms, IPv4-mapped IPv6, and a
   resolved address). The code keeps the two registries as one table, one row per address block, with
   the name and the RFC of each entry and the date of the registry it copies.
2. **The most specific entry decides.** An entry that the registry marks globally reachable inside a
   block that it marks not globally reachable is allowed (for example 192.0.0.9/32 in 192.0.0.0/24).
   An entry without a True or False value ("N/A" for Teredo and 6to4, or none for a terminated entry) is
   refused.
3. **An IPv4-mapped IPv6 address is judged as its IPv4 address.** The registry row ::ffff:0:0/96 is not
   in the table, because a resolver can return every IPv4 address in that form.
4. **The older rules stay.** The policy still refuses loopback, unspecified, link-local, private and
   shared addresses, all multicast, the cloud metadata addresses, and the IPv6 forms that carry an IPv4
   address (::/96, ::ffff:0:0:0/96, 64:ff9b::/96, 64:ff9b:1::/48, 2002::/16), also where the registry marks an entry
   globally reachable (64:ff9b::/96). It also refuses fec0::/10 (site-local, deprecated by RFC 3879),
   which is not in the registry.
5. **An IPv6 zone is refused.** A URL host or a dialled host with a zone (`fe80::1%eth0`) is refused
   before the allow list: a zone names an interface of the node, never a remote server. An address
   that a resolver returns is judged without its zone.
6. **The allow list still wins** over every other address rule. A host, IP or CIDR in
   `egress.allowedInternalHosts` is exempt from them, the registry rows included.

The whole current rule of ADR 0056 decision 8 is now: upstream URLs may not name loopback,
link-local, private, shared, multicast or metadata addresses, an IPv6 form that carries an IPv4
address, an IANA special-purpose address that is not globally reachable, or an IPv6 address with a
zone; nor names without a dot
or hosts in Koinon's namespace. Hosts are read as WHATWG does. The name is resolved when the URL is
saved and again, failing closed, when it is rendered. A platform admin lists exceptions (names, IPs,
CIDRs) in `egress.allowedInternalHosts`. ADR 0057's item 3 applies this one policy to everything the
gateway is pointed at.

## Alternatives considered

- **Allow only global unicast for IPv6 (2000::/3), as the Go library `code.dny.dev/ssrf` does.** It
  refuses more (all of 0100::/8, for example), but it is a second rule beside the registry. Not
  chosen: the maintainer chose the registry as the one source.
- **Refuse every registry entry, also the ones marked globally reachable**, as `code.dny.dev/ssrf` does
  for IPv4. Not chosen: it refuses anycast services that are public by design (AS112, AMT).
- **Keep a hand list, as Mastodon does.** A hand list drifts: Mastodon's list has no 5f00::/16 and no
  2001:2::/48.

## Consequences

- Positive: one table that a reviewer can compare row by row with the registry. A new registry entry is
  one new row.
- Negative: a URL with a documentation address (192.0.2.0/24, 2001:db8::/32) is refused. Tests that
  need a public address use a globally reachable one (93.184.216.34, 2606:4700:4700::1111,
  192.31.196.1). A URL with an IPv6 zone is refused, also for an allowed address.
- Follow-ups: compare the table with the registry when IANA updates it. _(inferred)_

## Open questions

None.

## Upstream verification

Checked 2026-12-04 against the CSV and XML forms of both registries (each last updated 2025-10-09).

## Links

- [IANA IPv4 Special-Purpose Address Registry](https://www.iana.org/assignments/iana-ipv4-special-registry/)
- [IANA IPv6 Special-Purpose Address Registry](https://www.iana.org/assignments/iana-ipv6-special-registry/)
- [RFC 6890](https://www.rfc-editor.org/rfc/rfc6890), [RFC 8190](https://www.rfc-editor.org/rfc/rfc8190)
- `internal/catalog/urlpolicy.go` (`specialPurposes`)
- ADRs [0056](0056-model-providers-pricing-and-budgets-per-org.md), [0057](0057-mcp-servers.md)
