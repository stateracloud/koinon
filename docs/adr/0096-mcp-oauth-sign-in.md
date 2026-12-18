---
status: accepted
date: 2026-11-06
area: connectors-tools
tags: [mcp, auth, credentials, encryption]
amends: ["0030", "0057", "0066", "0072", "0073", "0097"]
relates: ["0005", "0023", "0056", "0065", "0073", "0084", "0085", "0091", "0136"]
---
# 0096. MCP sign-in: OAuth-authorized remote MCP servers

- Status: Accepted (2026-11-06); amended 2026-12-09, 2026-12-10, 2026-12-14, 2026-12-15, 2026-12-16, 2026-12-17
  and 2026-12-18 (below)
- Date: 2026-11-06
- Area: connectors-tools
- Tags: mcp, auth, credentials, encryption
- Amended by: [0131](0131-sealed-columns-declared-by-owner.md) (a sealed sign-in value is a column declared by its owner), [0132](0132-remove-previous-gateway-driver.md) (decision 7: the clauses that named the previous gateway driver)
- Amends: [0057](0057-mcp-servers.md) (amendment 2026-10-24, items 2 and 5: the OAuth refusal and the
  injection path for servers that need a sign-in); [0097](0097-koinon-owned-gateway.md) (Koinon's own
  gateway; step 2 is the MCP path that delivers sign-in tokens; amendment 2026-12-09: decision 12 covers
  sign-in tokens, in their own table with a narrow gateway write grant for refresh);
  [0066](0066-triggers-and-scheduling.md) (amendment 2026-12-09: a trigger whose run waits for a sign-in is
  held); [0072](0072-agent-model-run-now-echo-check.md) (amendment 2026-12-09: "Run now" on a held trigger
  checks the sign-in, then refuses or releases the hold and fires); [0030](0030-run-state-machine.md) (amendment
  2026-12-14 for #1801: a starting run parks on a sign-in); [0073](0073-agent-passport.md) (amendment 2026-12-15,
  #1931: P3.1, a client-assertion key can be an RSA key; a passport key stays ES256)
- Relates to: [0005](0005-agent-identity.md) (agents act as themselves; `delegated-user`),
  [0073](0073-agent-passport.md) (the token service and its delivery spike, decisions 6, 11 and 12; the
  [amendment of 2026-12-10](0073-agent-passport.md#amendment-2026-12-10-the-issuer-the-signing-keys-and-the-token-service-1746),
  moves the issuer key to koinon-gateway, see A6.5),
  [0056](0056-model-providers-pricing-and-budgets-per-org.md) (the KEK and envelopes),
  [0085](0085-upgrade-compatibility-and-recovery-policy.md) (`keys forget`, `keys reencrypt`, decisions 13 and 14),
  [0084](0084-leak-guard.md) and [0091](0091-leak-guard-by-destination.md) (the leak guard and sink classes),
  [0065](0065-work-model-tasks-inbox.md) (parks and the inbox), [0023](0023-observability-and-audit.md) (fixed metric labels; the org audit chain that records a failed
  revocation),
  [0136](0136-url-policy-refuses-non-global-addresses.md) (the address blocks the URL policy refuses on every
  OAuth request)
- Issue: #237; amendment 2026-12-09: #1774; amendments 2026-12-10: #1798, #1796, #1797, #1804, #1827; amendments
  2026-12-14: #1800, #1803, #1806, #1801; amendment 2026-12-15: #1931; amendment 2026-12-16: #1856; amendment
  2026-12-17: #1964; amendment 2026-12-18: #1857
- Verification: Pending: the checks for Koinon's MCP path (below) and the stage A e2e, in the slices of
  the amendment of 2026-12-09

## Context

The maintainer connected Cloudflare's remote MCP server (`https://mcp.cloudflare.com/mcp`) to Claude
by signing in and picking permissions in the browser, with no token to copy. Koinon should connect
remote MCP servers the same way. Today it cannot: a server whose 401 carries an RFC 9728
`resource_metadata` URL is refused when it is added (`internal/mcpservers/diagnose.go`; ADR 0057
amendment item 2), and the quickstart's step 6b shows that refusal. Only one static credential per
server exists, held as a file in the gateway-only Secret (ADR 0057 item 5).
_(Changed: since ADR 0097 slice 5 the static credential is an envelope v2 sealed to the gateway key, stored in
Postgres (`mcp_servers.credential`); the Secret holds only a copy of that envelope. See the amendment of
2026-12-09 below, A5.7.)_

The MCP authorization specification (version 2026-07-28) asks the client to:

- discover the authorization server (AS) from the 401's `resource_metadata` (RFC 9728), falling back
  to the well-known URIs, then read the AS metadata by RFC 8414 or OIDC discovery, with a matching
  `issuer`;
- identify itself in this order: a pre-registered client, a Client ID Metadata Document (CIMD), Dynamic
  Client Registration (DCR, deprecated), else ask the user; pre-registered and DCR state is kept per
  issuer;
- use the authorization-code flow with PKCE S256 (refuse an AS that does not list it), send the RFC 8707
  `resource` on both the authorize and the token request, and check `iss` on the callback (RFC 9207);
- start from the 401's `scope` and, on `403 insufficient_scope`, re-authorize with the union of scopes,
  a few times at most;
- keep refresh tokens confidential (they may not be issued), send the token only in the
  `Authorization` header, and never pass it to another service.

The specification has no section for a server-side, multi-user, unattended client, which is what
Koinon is. Cloudflare (live, 2026-11-06) answers an unauthenticated POST with 401,
`resource_metadata` and `scope="user:read account:read"`; its AS lists `client_id_metadata_document_supported: true`,
a `registration_endpoint`, S256 only, `authorization_code` and `refresh_token`, token endpoint auth
including `none` and `private_key_jwt`, the `iss` parameter, and `offline_access` among its scopes.

agentgateway (read on main `5f93d44`; Koinon pins v1.7.0) has no upstream consent flow, no persistent
upstream token store and no refresh-token handling. It has a per-backend `oauthTokenExchange` policy
(RFC 8693) that exchanges the inbound credential per request and caches the result by `expires_in`,
and its ExtMcp processor result carries a `header_mutation` and a `metadata` bag. The header mutation
is applied to every backend of the call, and `*/list` methods fan out to every backend.

ADR 0005 has agents act as themselves; on-behalf-of is a per-connector opt-in (`delegated-user`).
ADR 0073 already plans the pieces this needs: a token service in koinon-api that the gateway calls per
MCP call, a spike to prove a different token per target, and per-user OAuth for MCP in v0.2.

Comparable products (Claude connectors, LibreChat, Cursor) hold tokens server-side, bound to a subject
and a server, refresh on use, retry once, then show a clear "sign in again" state. None documents
what an unattended run does with a dead token.

## Decision

### 1. Terms

An **MCP sign-in** is Koinon's stored OAuth authorization to one MCP server: the access token, the
refresh token, the issuer, the resource, the scopes and the expiry, with one owner. It is not a
**grant** (an agent's access to a connection) and not a static credential. The glossary carries the
term.

### 2. Maintainer decisions (procoduck, 2026-11-06)

1. **Owner: org-wide first, with an owner field on every sign-in.** An org admin signs in once, and
   every agent allowed to use that server uses the sign-in (ADR 0005: agents act as themselves). Every
   stored sign-in carries an owner kind, `org` or `user`, and an owner ID from its first migration, so
   per-user sign-in (`delegated-user`, personal agents of [0019](0019-personal-agents-and-teams.md))
   follows with the agent passport without migrating the table.
   _(Changed: the first slice stores one org sign-in per server and writes only the owner kind `org`; the UI
   says plainly whose upstream account the agents use. See the amendment of 2026-12-09 below, A2.)_
2. **A dead or missing sign-in parks the run and asks.** Before a run starts (before a sandbox is
   requested), Koinon checks the sign-ins of the servers the agent is allowed to use. A missing,
   lost, revoked or unrefreshable sign-in parks the run with reason `authorization_required` and posts
   an inbox item with "Sign in again" to the sign-in's owner (org admins for an org sign-in). Signing in
   resumes the run; the existing park expiry cancels it. A 401 after a refresh, or a
   `403 insufficient_scope`, during the run parks it on that call the same way. A run is never failed
   outright for this, and the server's tools are never quietly dropped (the target's `failOpen` must
   not hide a missing sign-in).
   _(Changed: the trigger or schedule that started such a run is also held until a sign-in, so later firings
   do not add parked runs; a sign-in releases the hold and resumes the parked runs. See the amendment of
   2026-12-09 below, A3.)_
3. **Milestone: v0.2, with the agent passport.** This ADR is written now. The build lands in v0.2
   together with ADR 0073's token service and Koinon's own MCP path (ADR 0097 step 2). Until then the quickstart keeps refusing
   servers that ask each user to sign in, and `diagnose.go` keeps its refusal.
   _(Changed: Koinon's MCP path, koinon-gateway, shipped in v0.1 and is the only MCP path (ADR 0132); the
   sign-in build stays in v0.2. See the amendment of 2026-12-09 below, A5.)_
4. **Testing in three stages.**
   - A: a fake AS and a fake OAuth MCP server in the kind e2e. This is the merge gate, and it replaces
     the quickstart's refusal step.
   - B: a self-hosted OIDC AS (e.g. Pocket ID), a pre-registered public client with PKCE and a real passkey sign-in;
     then CIMD (off by default, since Pocket ID v2.13).
   - C: Cloudflare's MCP server, read-only scopes, the maintainer authorizing in the browser.
   - B and C are tested on a maintainer cluster.
5. **Delivery only through Koinon's own MCP path** (maintainer decision 2026-11-06). Sign-in tokens
   reach MCP servers only through Koinon's MCP path (ADR 0097 step 2), which ships in the same release,
   v0.2. The agentgateway delivery spike is dropped: a token handoff built on agentgateway would be
   built twice, once there and again when Koinon's MCP path replaces agentgateway's MCP configuration
   in the same release.
   _(Changed: Koinon's MCP path shipped in v0.1 and is the only MCP path (ADR 0132); sign-in tokens still reach
   MCP servers only through it, and the sign-in build stays in v0.2. See the amendment of 2026-12-09 below,
   A5.5.)_
6. **The gateway renews sign-in tokens** (maintainer decision 2026-11-06, second review). Only
   koinon-gateway can decrypt stored credentials (ADR 0097), so it refreshes sign-ins too. koinon-api
   runs discovery, the browser sign-in start and the callback, and seals the new tokens under the KEK
   without ever decrypting them.
   _(Changed: koinon-api runs discovery, the browser sign-in start and the callback checks; the gateway redeems
   the code and seals the tokens to its own key (envelope v2, ADR 0097 decision 12), so koinon-api never holds a
   token. See the amendment of 2026-12-09 below, A1 and A6.)_

### 3. Koinon is the OAuth client, split between koinon-api and the gateway

agentgateway cannot sign in, store or refresh, so all of that is Koinon's job. koinon-api starts and
finishes the sign-in and seals the tokens; koinon-gateway, the only process that decrypts them,
refreshes and attaches them.
_(Changed: koinon-api runs discovery, starts the sign-in and checks the callback; koinon-gateway redeems the
code, seals and stores the tokens, refreshes, attaches and revokes them. See the amendment of 2026-12-09 below,
A6.)_

- **Discovery.** The anonymous probe of ADR 0057 item 2 becomes discovery: follow `resource_metadata`
  (RFC 9728), else the well-known protected-resource URIs; read the AS metadata by RFC 8414 or OIDC
  discovery and require `issuer` to match. The probe still dials only addresses the egress policy
  allows and carries no credential. The Servers page shows "needs sign-in" instead of the refusal.
  _(Changed: every OAuth request, in koinon-api and in the gateway, uses the URL policy's dial-time check and
  follows no redirect. See the amendment of 2026-12-09 below, A5.)_
- **Client identity, in spec order, kept per AS issuer.**
  1. An admin-entered client (client ID and, for a confidential client, its secret, sealed under the
     KEK) for an AS that offers neither CIMD nor DCR. Org-scoped.
     _(Changed: the secret is sealed to the gateway key and opens only there. See the amendment of 2026-12-09
     below, A6.)_
  2. CIMD: each install serves its client metadata document at
     `https://<public UI URL>/oauth/client-metadata.json`, naming its own callback URI. Only the
     document must be reachable by the AS; the redirect is opened by the user's browser, so a lab-only
     callback works. An install whose URL the AS cannot reach sets a public document URL (a chart
     value; the document holds no secret). Koinon prefers `private_key_jwt` with the install's JWKS
     (the ADR 0073 issuer) where the AS lists it, else `none` with PKCE.
     _(Changed: the first slices use only `none` with PKCE and, for a confidential client, its client secret;
     `private_key_jwt` comes later, in its own issue, because the token requests run in the gateway and the ADR
     0073 issuer key is in koinon-api. See the amendment of 2026-12-09 below, A6.5.)_
     _(Changed: the public UI URL is the chart value `publicUrl`; CIMD is offered only when the document URL
     is HTTPS, and every callback must be HTTPS or `localhost`. See the amendment of 2026-12-09 below, A5.)_
     _(Changed: the client metadata document stays a public client (`none`). `private_key_jwt` is for admin-entered
     and DCR clients that ask for it, with keys of their own purpose, not the install's passport JWK set. See the
     [amendment of 2026-12-14 for #1806](#amendment-2026-12-14-client-authentication-with-private_key_jwt-1806)
     below.)_
  3. DCR, when the AS has no CIMD or the install cannot publish a document. The registration is kept
     per issuer and sealed.
     _(Changed: the gateway runs the registration and seals a returned client secret and registration access token
     to its own key. See the amendment of 2026-12-09 below, A6.)_
  - A changed issuer means re-registration (pre-registered and DCR); CIMD IDs are portable.
- **The flow.** Authorization code with PKCE S256 and `resource` (RFC 8707, the server's canonical
  URL) on both requests. A pending flow (state, the person, the server, the recorded issuer, the
  PKCE verifier sealed, the scopes, about 10 minutes of life) is a Postgres row, so the start and the
  callback may land on different koinon-api replicas. The callback checks the state against the
  person's Koinon session and `iss` against the recorded issuer, then exchanges the code. Scopes start
  from the 401's `scope`; step-up re-authorizes with the union, by a person, never inside a run.
  `offline_access` is requested when the AS lists it, because unattended runs need a refresh token.
  _(Changed: koinon-api checks `state` and `iss` and hands the code and the verifier to the gateway over a new
  internal call; the gateway exchanges the code. See the amendment of 2026-12-09 below, A6.)_
- **Storage.** Access and refresh tokens are envelopes under the KEK (ADR 0056), in an org-owned
  table keyed by `(org_id, id)` with the owner kind and ID, the server, issuer, resource, scopes,
  expiry, status (`active`, `needs_sign_in`, `lost`, `revoked`), who signed in and when, the last
  refresh and the last error. koinon-api writes the envelopes after the callback (it seals, never
  decrypts); koinon-gateway alone decrypts them and rewrites them on refresh.
  _(Changed: the gateway, not koinon-api, writes the tokens, sealed to the gateway key (envelope v2), never
  under the KEK, in their own sign-in table; the gateway's database role gets a narrow UPDATE grant on that
  table for refresh and one store function for a redeemed code. See the amendment of 2026-12-09 below, A1 and
  A6.)_
- **Refresh by koinon-gateway.** The gateway refreshes when less than 5 minutes remain, single-flight
  per sign-in: a Postgres row lock, so only one of several gateway replicas refreshes. It stores a
  rotated refresh token in the same transaction, before the new access token is used. `invalid_grant`
  makes the sign-in `needs_sign_in` at once; network and 5xx errors retry with backoff while an
  unexpired access token is still served.
  _(Changed: single-flight is a lease on the sign-in row, not a row lock held over the call to the AS; the
  rotated token is still written before use. See the amendment of 2026-12-09 below, A1.)_
- **Delivery by Koinon's MCP path.** Koinon's MCP path (ADR 0097 step 2) reads the target's sign-in
  per upstream call, decrypts the current access token (refreshing it first when due), and attaches
  it to that target's upstream client only. The token exists only between the gateway and the MCP
  server; the sandbox holds only its gateway key placeholder. One gateway target per org and server
  stays (ADR 0057 item 4).
  _(Changed: the gateway attaches a sign-in token only while the target's canonical URL equals the sign-in's
  stored `resource`. A changed server URL makes the sign-in `needs_sign_in`, and a person must sign in again. See
  the amendment of 2026-12-09 below, A1.5.)_
- **Approvals.** An approved call runs through koinon-api with the executor key (ADR 0091 section 5).
  The gateway maps an executor call to the asking run's sign-in: the org sign-in now; for a
  per-user sign-in later, the run's `on_behalf_of` through the passport's `act` chain.
- **Library.** go-sdk `oauthex` (protected-resource and AS metadata, DCR) and `golang.org/x/oauth2`
  (code exchange, refresh), both already in `go.mod`. Koinon owns the persisted state machine; the
  go-sdk `AuthorizationCodeHandler` keeps tokens in one process's memory and does not fit a split
  start and callback across replicas _(inferred)_.
  _(Changed: `go.mod` has go-sdk v1.9.0; its handler still keeps tokens in one process's memory (now read,
  not inferred), and Koinon passes its own HTTP client to `oauthex`, with the URL policy dialer and no
  redirects. See the amendment of 2026-12-09 below, A5.)_

### 4. Traps the design must avoid

- **Never let the token reach the sandbox or the agent.** The token goes only on the upstream
  request to its own server, never into a header, field or result the agent can see, and never into
  anything shared by every server of a call: `tools/list` fans out, so a shared header would send one
  server's token to every server of the org.
- **Never rewrite the gateway Secret on refresh.** Kubelet propagation lag would force early refresh,
  every refresh would churn the Secret and the config, and per-user sign-in would need a target per
  user. Static credentials keep ADR 0057 item 5; sign-ins never go into that Secret.
  _(Changed: static credentials no longer keep ADR 0057 item 5. Since ADR 0097 slice 5 they are envelopes v2 in
  Postgres, and the Secret holds only a copy of each envelope. Sign-ins still never go into that Secret. See the
  amendment of 2026-12-09 below, A5.7.)_
- **The leak guard strips a server's current token from tool results.** The response phase knows the
  exact access token of that target and redacts it, closing the echo case (a server that reflects
  the `Authorization` header into a result). Sink classes do not change: a server that needs a
  sign-in declares its tools like any other, and its results count as private data (ADR 0091).
  _(Changed: the gateway's credential scrub (ADR 0097 12.5, kind `signin`) does this by value, for the access
  and the refresh token, in the texts of the sign-in's org. See the amendment of 2026-12-09 below, A5.)_
- **`keys forget` takes the same "sign in again" path.** Every sign-in envelope, the pending verifier
  and the admin-entered or DCR client secrets are listed in the keys tool (`internal/keyset`). A
  forgotten key marks the sign-ins `lost`, which parks runs and posts "Sign in again" like
  `needs_sign_in`.
  _(Changed: sign-in tokens and confidential client secrets are sealed to the gateway key, so `keys forget` of a
  KEK does not touch them; a sign-in is `lost` when the gateway key of its envelope is lost. See the amendment
  of 2026-12-09 below, A1 and A6.)_
  _(Changed: no command makes a sign-in `lost` today. A key retires only when no value names it, and a key whose
  private key is gone stays `active` or `retiring`. See the
  [amendment of 2026-12-10 for #1804](#amendment-2026-12-10-the-keys-of-the-sign-in-rows-1804) below, item 4.)_
- **Deleting a server or removing a user revokes at the provider.** Deleting a server, removing a user
  from the org (their per-user sign-ins, later) or an admin's "Revoke" calls RFC 7009 revocation at
  the AS when it advertises an endpoint, then deletes the envelopes. An org sign-in whose signer leaves
  the org is flagged on the Servers page, not silently kept.
  _(Changed: Koinon's copy is deleted also when the revocation fails or the AS has no revocation endpoint;
  the failure goes to the audit log and the operator sees a warning that names the provider. See the
  amendment of 2026-12-09 below, A4.)_
- **A compromise adds "revoke all sign-ins".** `keys reencrypt` reseals but does not revoke (ADR 0085
  decision 14), so the compromise runbook gains a step that revokes every sign-in at its AS and marks
  them `revoked`, which feeds the same "Sign in again" path.
  _(Changed: `keys reencrypt` does not touch sign-in tokens; a gateway key rotation reseals them, and the
  revoke step belongs to a compromise of the gateway or its key. See the amendment of 2026-12-09 below, A1.)_
  _(Changed: "revoke all sign-ins" follows A4 for each sign-in: it revokes at the AS, always deletes Koinon's copy,
  and on a failed revocation writes the audit event and shows the warning. A revoked row is not kept. See the
  amendment of 2026-12-09 below, A4.)_
- **A sign-in is a person's account.** An org sign-in acts with the upstream account of whoever signed
  in (Cloudflare has no bot accounts). The UI names the signer and advises a dedicated service account
  at the upstream.
  _(Changed: the UI text is fixed in the amendment of 2026-12-09 below, A2.)_

### 5. Audit and observability

- Audit events: signed in (signer, issuer, scopes), refresh failed, signed in again, revoked, lost.
  Refreshes go to a ledger-style row per sign-in, not one audit event per call (ADR 0073 decision 10).
  _(Changed: also revocation failed, trigger held and hold released. See the amendment of 2026-12-09 below,
  A3 and A4.)_
- A token is never logged, in the access log, the run timeline, traces or audit; only the sign-in ID.
  _(Changed: this rule covers the access token, the refresh token, the authorization code, the PKCE verifier,
  every client secret and the registration access token, in koinon-api and in the gateway. See the amendment of
  2026-12-09 below, A6.3.)_
- Metrics use fixed label sets (ADR 0023): for example refresh outcome and AS issuer class, never an
  org, user, agent, run or sign-in ID.

### 6. Rules that stay

- No secrets in sandboxes: tokens, refresh tokens, client secrets and PKCE verifiers stay in Postgres
  envelopes, koinon-api and the gateway. The escape suite checks that no sign-in token is readable in
  the sandbox's environment, files or home.
  _(Changed: koinon-api keeps only the PKCE verifiers of pending flows, under the KEK; the tokens and the client
  secrets are sealed to the gateway key and open only in the gateway. See the amendment of 2026-12-09 below, A1
  and A6.)_
- No Kyverno: nothing here needs admission policy beyond the native ValidatingAdmissionPolicy in use.
- No CNI-specific features: egress to an AS and an MCP server uses the existing NetworkPolicy and
  `egress.allowedInternalHosts`.
- Metric labels never carry org, agent, user, ticket or run IDs.

## Checks for Koinon's MCP path

The agentgateway delivery spike is dropped (decision 2.5). Koinon's MCP path (ADR 0097 step 2) must
pass these checks instead, as tests with a fake AS and fake MCP servers (one that requires a bearer
token for its audience and records every `Authorization` header it sees, and one with a static
credential), in the gateway behaviour suite and the stage A e2e:

1. **Each server gets only its own token on fan-out.** On a fan-out `tools/list` and `tools/call`,
   each server receives only its own token, and the static server none (ADR 0097 step 2, exit
   criterion 2).
2. **`initialize` carries the token.** The upstream session's `initialize` request already carries
   the target's token.
3. **A dead sign-in parks the run cleanly.** When the target's sign-in is dead, lost, revoked or
   cannot be refreshed, the agent gets a clean error the run parks on with `authorization_required` (decision
   2.2), not a 500.
   _(Changed: slice 4 gives the clean error, and slice 5 parks the run on it. See the amendment of 2026-12-09
   below, A10.)_
4. **Refreshed tokens are picked up without reload.** After one gateway replica refreshes a sign-in, the
   next upstream call on any replica uses the new access token, with no config reload and no gateway
   restart; concurrent calls on one sign-in refresh it once.

A failing check goes back to the maintainer before the build continues, not into a workaround.

## Open, unverified points

These are checked in the build stages named in the table; a failed check leads to an amendment of this ADR.

| Point | How it is answered |
|---|---|
| How the gateway's refresh row lock behaves under load (lock wait, a replica that dies mid-refresh) | ADR 0097 step 2 tests: concurrent calls on one sign-in refresh once; a killed refresher leaves the old refresh token usable |
| How the refresh lease behaves under load (a copy that waits for the lease, a copy that dies while it holds the lease) (amendment of 2026-12-09, A1.6) | Slice 4 tests (A10): concurrent calls on one sign-in refresh once; a killed refresher leaves the old refresh token usable unless the AS rotated it, and then the sign-in becomes `needs_sign_in`. _(Answered by the specs of #1800: see the [amendment of 2026-12-14](#amendment-2026-12-14-delivery-and-refresh-in-the-gateway-1800).)_ |
| Cloudflare's access-token lifetime, and whether a refresh token comes without `offline_access` | Stage C: record `expires_in` and the refresh behaviour over a day |
| Cloudflare accepts a redirect URI on a private hostname | Stage C: CIMD with a private callback; fall back to a public callback if refused |
| Pocket ID supports RFC 8707 `resource` (and DCR) | Stage B: a live check of the authorize and token requests with `resource` |
| How the gateway authenticates koinon-api on the new internal call without Kubernetes API access (amendment of 2026-12-09, A6.4) | Slice 3a decides the mechanism and records it here; its tests refuse a caller that is not koinon-api |

_(Changed: the first row is closed. A1.6 replaces the row lock with a lease, and the second row is the open point
for the lease. See the amendment of 2026-12-09 below, A1.)_

_(Changed: the last row is closed. The gateway checks a sign-in key of its own on a listener of its own, and a
NetworkPolicy admits only koinon-api pods to that listener. See the [amendment of 2026-12-10](#amendment-2026-12-10-the-caller-check-of-the-sign-in-call-1798) below.)_

## Alternatives considered

- **Per-user sign-in first.** Matches Claude connectors, but it needs the passport's `on_behalf_of` to
  know whose token a call uses, conflicts with ADR 0005 for shared agents, and leaves scheduled runs
  without a token. Rejected for the first slice; the owner field keeps it open.
- **Org-only sign-in without an owner field.** Cheaper now, but per-user sign-in later would migrate a
  live credential table and rework the token lookup and the audit actor. Rejected.
- **Per-agent sign-ins.** Two upstream accounts for two agents are two servers with two names, and
  per-agent narrowing is already the grant (`mcpAuthorization`). Not needed.
- **Fail the run, or let `failOpen` skip the server, when a sign-in is dead.** Failing loses a scheduled
  job and gives a person a failure instead of a button; skipping lets the agent run without the tools
  and perhaps do the wrong thing. Rejected for park and ask.
- **A refresher that rewrites the gateway Secret.** Reuses ADR 0057 item 5, but see section 4: early
  refresh, Secret churn, and no path to per-user. Rejected.
- **The ExtMcp `header_mutation` as delivery.** Sends one server's token to every server on a fan-out.
  Rejected.
- **Token delivery through agentgateway** (per-target `oauthTokenExchange`, or ExtMcp metadata placed
  by `backendAuth` CEL, tested in a spike). Koinon's MCP path replaces agentgateway's MCP
  configuration in the same release (ADR 0097 step 2), so the handoff would be built twice. Dropped
  (decision 2.5).
- **The sign-in flow in agentgateway.** It has none (no consent flow, store or refresh), and an
  upstream feature would still not hold per-org state under the KEK. Rejected.
- **DCR only.** Works with Cloudflare today, but DCR is deprecated, leaves a registration per install
  at every AS, and many enterprise ASes refuse it. Kept as the third choice.
- **Tokens in the sandbox (an OpenShell provider record per server).** Breaks "no secrets in
  sandboxes" and puts the token in reach of the model. Rejected.

## Consequences

- Positive: servers like Cloudflare's connect with a browser sign-in and no token to copy; unattended
  runs ask for a sign-in instead of failing; per-user sign-in needs no table migration.
- Positive: sign-in tokens are decrypted only in koinon-gateway, the same as every other stored
  credential (ADR 0097); the internet-facing koinon-api only seals them.
  _(Changed: koinon-api does not seal them either; it never holds a token (amendment of 2026-12-09, A6).)_
- Negative: Koinon owns an OAuth client state machine (discovery, three client-identity methods,
  pending flows, refresh, revocation), split across koinon-api (sign-in) and koinon-gateway
  (refresh), and the gateway needs Postgres and egress to each AS for these servers.
  _(Changed: koinon-api keeps discovery, the start and the callback checks; the code exchange, DCR, refresh and
  revocation are in koinon-gateway (amendment of 2026-12-09, A6).)_
- Negative: an org sign-in acts as one person's upstream account _(inferred)_.
- Follow-ups: the checks for Koinon's MCP path, in ADR 0097's step 2 work; amend ADR 0057 items 2 and 5 when the build lands; the stage A fixtures and
  the quickstart step that replaces 6b; stages B and C tested on a maintainer cluster; the "revoke all
  sign-ins" step in the compromise runbook; the keys tool list.
  _(Changed: the follow-ups are the slices of the amendment of 2026-12-09 below, A10; the checks for Koinon's MCP
  path are in slices 4 and 5, not in ADR 0097's step 2 work, which shipped.)_

## Amendment 2026-12-09: sealed sign-in tokens, held triggers and failed revocation (#1774)

Issue #1774, parent #237. Nothing of this ADR is built yet: the server check still refuses OAuth servers
(`internal/mcpservers/diagnose.go:21-22`, `:110-112`), and the park reasons are `approval`, `budget`, `a2a` and
`input_required` only (`internal/db/migrations/00003_tickets_and_runs.sql:46`). Since 2026-11-06, main has moved
under the design. ADR 0097 decision 12 seals static MCP credentials to a gateway key (envelope v2), and its slice 5
(commit `b47e74f2d`, "serve MCP credentials sealed to the gateway key only", PR #1766) removed every v1 reader. ADR
0132 made koinon-gateway the only MCP path, in v0.1.

The maintainer decided A1 to A4 and A6 on 2026-12-09. A5 corrects points that main or the specification has
overtaken; each was read in the code or the spec, and none is a new design choice. The text of the
decisions above stays as it was decided; a marker at each changed decision points here.

### A1. Storage: sign-in tokens sealed to the gateway key, in their own table

1. **Format.** The access token and the refresh token are sealed to the gateway key: envelope v2, HPKE, the same
   format as a static MCP credential (ADR 0097 12.1 and 12.2; `secretstore.SealV2` in
   `internal/secretstore/recipient.go`). The binding names the org, the table, the row and the column, so an
   envelope copied into another row, column or org does not open. The gateway redeems the code and seals the
   tokens (A6), so koinon-api never holds a token in clear and cannot open a stored one. No sign-in token is
   ever written under the KEK (v1). With no `active` gateway key, Koinon starts no sign-in and says why (Connect
   `Unavailable`, as for a static credential since slice 5).
2. **Custody.** On the `openbao` and `awskms` backends only the gateway can unwrap its key. On the `local`
   backend koinon-api can read the wrapping key (ADR 0097 12.3), so no text or screen claims there that
   koinon-api cannot decrypt a sign-in.
3. **Their own table.** Sign-ins live in a sign-in table (working name `mcp_sign_ins`), keyed by
   `(org_id, id)`, with the columns of section 3 ("Storage"). They are not a column of `mcp_servers`: there the
   gateway keeps no UPDATE on the sealed column. The token columns are declared by their owner in the sealed
   column registry (ADR 0131).
   _(Changed: the tables are `mcp_sign_ins`, `mcp_sign_in_flows` and `mcp_oauth_clients`; see the
   [amendment of 2026-12-10 for #1796](#amendment-2026-12-10-the-schema-of-slice-1-1796) below.)_
4. **Grants.** Today the gateway's database role `koinon_gateway` reads `mcp_servers` by a column list that leaves
   out the sealed `credential`, and it has no UPDATE on any sealed column (`internal/db/migrations/migrations.go`:
   `GatewayRole`, `GatewayMCPServerColumns`, `gatewayGrants`, lines 79-130). Only the re-seal role
   `koinon_gateway_reseal` can UPDATE `mcp_servers.credential` (`gatewayResealGrants`, lines 151-155). The sign-in
   table adds these grants:
   - `koinon_gateway`: SELECT on the table, and UPDATE of the refresh columns only: the two token envelopes, the
     expiry, the granted scopes, the status, the last refresh, the last error, the refresh version and the
     refresh lease (its holder and its end time). No DELETE, and no UPDATE of the owner, the server, the issuer,
     the resource or the signer. A column grant cannot limit a value, so a status trigger limits the status that
     each role may set. A gateway write may set it only to `needs_sign_in` or `lost`. A koinon-api write may set it
     only to `revoked`. Only the store function (next item) sets `active`.
   - `koinon_gateway`: EXECUTE on one function that stores a redeemed sign-in (A6). The function runs with the
     rights of its owner (`SECURITY DEFINER`). It takes the org, the owner, the server, the issuer, the resource
     and the signer from the pending flow row, not from the caller. It writes the token envelopes with status
     `active`, clears the refresh lease, increases the refresh version, and deletes the pending row. It upserts: a
     sign-in again or a step-up replaces the one org row of that server, it does not add a second one. It refuses
     to overwrite a row in status `revoked`. Then the new sign-in fails with a clear error, and the gateway revokes
     the new tokens at the AS (RFC 7009), as in A1.6. The person signs in again after the delete of A4. The
     gateway has no INSERT on the table.
   - `koinon_gateway`: SELECT on the non-secret columns of the pending flow table (the org, the server, the
     issuer, the resource, the redirect URI and the scopes), not on the PKCE verifier. These are the inputs of
     the token request (A6.2).
   - `koinon_gateway` on the client registration table: SELECT, and INSERT and UPDATE of the registrations it
     makes by DCR (A6). koinon-api writes an admin-entered client, with the secret sealed to the gateway key. The
     table has two sealed columns: the client secret and the registration access token of a DCR registration
     (A6.3).
   - The koinon-api role: SELECT of every column except the token envelopes, UPDATE of the status to `revoked`,
     and DELETE (a revocation, a deleted server). It has no INSERT and no write of a token column: it never holds
     a token. It writes the pending flow rows.
   - `koinon_gateway_reseal`: SELECT of `org_id`, `id` and the sealed columns, and UPDATE of the sealed columns,
     of the sign-in table (the two token envelopes) and of the client registration table (the client secret and
     the registration access token), for the re-seal after a gateway key rotation.
   - Each of the two tables gets a key-check trigger of the same kind as `mcp_servers_credential_key_check`
     (migration 00098), on its own sealed columns: a v1 envelope, or a v2 envelope whose key is not `active` or
     `retiring`, is refused. `gateway_recipient_key_in_use` counts the token envelopes, the client secrets and
     the registration access tokens, so a key is not retired while one of them names it.

   This changes ADR 0097 12.4 and 12.7 spec 8 (markers there).
   _(Changed: the schema settles the points that this item left open; see the
   [amendment of 2026-12-10 for #1796](#amendment-2026-12-10-the-schema-of-slice-1-1796) below.)_
5. **How the gateway reads a sign-in.** The gateway reads the row from Postgres for the upstream call. The row has a
   refresh version that each write of new tokens increases. A copy keeps the opened access token in memory only
   while the row's version is the one it opened. On each upstream call it reads the version and the status (a
   small indexed read, no envelope). On a new version it reads and opens the row again. It sends a token only
   while the status is `active`. Any other status gives the clean error of check 3. So after one copy refreshes,
   the next call on every copy uses the new token (check 4 above). No copy sends an access token that an AS may
   have invalidated at the refresh.

   **The sign-in is bound to the server URL.** An admin can change `mcp_servers.url`
   (`internal/db/queries/mcp.sql`, `UpdateMCPServer` and `UpdateDeclaredMCPServer`). The gateway attaches a
   sign-in token only while the target's canonical URL equals the sign-in's stored `resource`. On a mismatch it
   sends no token, gives the clean error of check 3, and sets the sign-in `needs_sign_in`. The token is not used
   again, and a person must sign in again. koinon-api cannot write `resource` (item 4), so a compromised
   koinon-api cannot repoint a sign-in to another host. The new sign-in takes `resource` from the new URL.

   **A 401 from the upstream.** The copy reads the row once more. If the row holds a newer token, the copy retries
   once with it. If not, the copy refreshes under the lease of item 6 and retries once. Only a 401 after that
   parks the run (decision 2.2, "a 401 after a refresh").

   Sign-ins do not go through the State stream (ADR 0132 decision 6) or a Secret. Each refresh would make a new
   State revision or a Secret write (section 4, "Never rewrite the gateway Secret on refresh").
   _(Changed: the State names the org and the server of a target, and a refresh uses the client that the sign-in
   stored. See the [amendment of 2026-12-14 for #1800](#amendment-2026-12-14-delivery-and-refresh-in-the-gateway-1800)
   below.)_
6. **Refresh is single-flight across gateway copies: a lease.** The refresh has three steps:
   - The copy takes the lease on the row with one short UPDATE. The UPDATE matches only when the status is
     `active` and the lease is free or has run out.
   - The copy calls the token endpoint outside any transaction.
   - The copy writes the new envelopes, the expiry, a new refresh version and a free lease in one UPDATE. That
     UPDATE checks that the status is still `active` and that the copy still holds the lease. The copy does this
     before it uses the new access token.

   That final UPDATE can match no row: the row is gone, the status is no longer `active`, or the copy lost the
   lease to a sign-in again or to another copy. Then the copy does not use the new tokens, and it revokes them at
   the AS (RFC 7009). Some ASes revoke the whole grant with its refresh token. Such an AS can then also end the
   tokens that another copy stored for the same grant. The next refresh of that sign-in then gets
   `invalid_grant`, and the sign-in becomes `needs_sign_in`, as after a spent refresh token (below).

   The lease is longer than the timeout of the token request (for example 30 s against 10 s). A copy that finds
   the lease taken waits for it. Meanwhile it serves the current access token while that token is still valid. A
   copy that dies while it holds the lease leaves the lease to run out. If the AS had already rotated the refresh
   token, the stored one is now spent. The next refresh then gets `invalid_grant`, and the sign-in becomes
   `needs_sign_in`. OAuth 2.1 names this cost of rotation (quote in A9).

   A row lock held over the call to the AS would keep a transaction and a pool connection open for the length of
   that call. The lease does not. The reason for single-flight: an AS that rotates refresh tokens treats a second
   use of a spent refresh token as theft. It then revokes the whole grant (OAuth 2.1 section 4.3.1, A9). The MCP
   specification requires rotation for public clients.
   _(Changed: the lease length, the wait and the time limits are fixed in the [amendment of 2026-12-14 for
   #1800](#amendment-2026-12-14-delivery-and-refresh-in-the-gateway-1800) below.)_
7. **The keys tools.**
   - `keys forget` (ADR 0085 decision 13) and `keys reencrypt` (decision 14) act on values under a KEK. They skip v2
     values (`internal/sealed/sealed.go`: `notV2` at lines 90-92, `isV2` at 277, 311 and 341-343, and the `kek_id`
     selects at 352 and 388), so neither touches a sign-in token: a lost KEK leaves sign-ins `active`, and `keys
     reencrypt` does not reseal them. A confidential client secret and a registration access token are sealed to
     the gateway key too (A6), so the same holds for them. Both commands still act on the one sign-in value under
     the KEK, the PKCE verifier of a pending flow (a lost one is deleted, and the person starts again). Neither
     command revokes anything.
   - A gateway key rotation (`koinon-gateway keys rotate`, then the re-seal Job `koinon-gateway keys reseal`, ADR
     0097 12.4) reseals each sign-in row, each client secret and each registration access token whose envelope
     names a `retiring` key, with a compare-and-swap on the old bytes. A refresh in between writes to the `active`
     key, and the compare-and-swap keeps that write.
   - A lost gateway key: there is no `keys forget` for it. The gateway fails closed (ADR 0097 12.6). It marks a
     sign-in `lost` when its envelope names a key that `gateway_recipient_keys` lists as `retired` or does not
     list at all, so a copy that has not yet loaded a new key does not drop a good sign-in. `lost` parks runs
     and posts "Sign in again", as before.
   - A compromise: on a KMS backend a KEK leak no longer exposes sign-in tokens. A leak of the gateway or of its
     key does. Then the operator rotates the gateway key and runs "revoke all sign-ins" (section 4): a rotation
     reseals, it does not revoke.

   _(Changed: the keys slice settles the points that this item left open; see the
   [amendment of 2026-12-10 for #1804](#amendment-2026-12-10-the-keys-of-the-sign-in-rows-1804) below.)_

### A2. Ownership: one org sign-in per server first

1. The first slice stores one sign-in per org and server, with owner kind `org`, as decision 2.1 says. The owner
   kind and owner ID columns exist from the first migration. The first slice allows only `org`; the per-user
   slice (`delegated-user`, personal agents, with the passport's `on_behalf_of`) adds `user` without a new table.
2. The UI says plainly whose upstream account the agents use, on the sign-in dialog, on the Servers page and in
   the server list of each agent: "Agents in this org call {server} with the account that {person} signed in
   with at {issuer host}." It names the person and the time of the sign-in, and it advises a dedicated service
   account at the provider. When the AS gives no refresh token (the specification allows this), the page says
   that runs will park when the access token expires.
   _(Changed: slice 3b shows the text in the server list of each agent; the sign-in dialog and the text on the
   Servers page come with the start of a sign-in in the UI. See the [amendment of 2026-12-10 for #1799](#amendment-2026-12-10-the-sign-in-flow-1799)
   below.)_
3. **Trade-off.** One person's upstream rights are shared by every agent with a grant to the server. The
   provider's audit shows that person for every agent's call, and the person can see and revoke Koinon's access
   from their own account. Koinon accepts this for the first slice: unattended runs need a token when no person
   is present, and agents act as themselves (ADR 0005). The outside products read for this amendment do not
   share one person's grant across many agents: LibreChat and Docker MCP Gateway bind a token to a person, and
   Cloudflare Agents to one agent instance (A8).

### A3. Unattended runs: park the run and hold its trigger

1. A run with no usable token, or whose refresh fails, parks with reason `authorization_required`, and the
   owner of the sign-in (the org admins for an org sign-in) gets an inbox item "Sign in again", as decision 2.2
   says. The run records the sign-in (or the server, when there is no sign-in) that it waits for. The park
   reason is a new value of `run_park_reason`; `runpark.Resolve` resumes only `approval` and `input_required`
   parks today (`internal/runpark/runpark.go:27-31`), so the sign-in gets its own resume path.
   _(Changed: which sign-in parks, the check before the sandbox, the park during a run, the notification and the
   resume are fixed in the [amendment of 2026-12-14 for #1801](#amendment-2026-12-14-park-a-run-on-a-sign-in-and-resume-it-1801).)_
2. **The trigger is held.** A run that a trigger started can park this way, at the check before the sandbox or
   during the run. Then Koinon also holds that trigger. A hold row names the org, the agent, the trigger, the
   sign-in or server it waits for, the time, and the number of firings it skipped. The "Sign in again" item names
   the held triggers and the skipped firings.
   - **A skipped due time goes through the normal fire.** The tick of the scheduler (ADR 0066, the TR2
     amendment) does not read holds. It enqueues each due time as today. The workflow ID and the dedupe key name
     the trigger and the due time (`durable.TriggerFireKey`). The fire workflow (`createTask` in
     `internal/triggers/schedule/schedule.go`) already checks that the trigger is still in effect. It then calls
     `services.CreateTriggeredTask` (`internal/services/notify.go`), which claims the due time with `durable.Once`
     (source `trigger`) and creates the task inside that claim. The hold check goes there, inside the claim. For a
     held trigger, the effect adds one to the skip count of the hold and creates no task and no run. The claim
     and the count commit together. So a due time counts once across replicas, DBOS recovery and retried steps.
   - **A release fires nothing that the hold skipped.** A due time that the hold skipped has its workflow and its
     dedupe record. The TR2 start-up catch-up cannot fire it. A replica that starts has an empty cursor and looks
     back `CatchUp` (1 hour, `DefaultCatchUp`, `internal/triggers/schedule/schedule.go:52-53`). It enqueues the
     latest due time whose start has passed (`:17-18`, `Tick` and `plan` at `:177-260`). That due time is a replay
     of the workflow ID and of the dedupe key, so it creates nothing. Example: the hold starts at 10:00 and skips
     the 10:00 due time. A sign-in releases the hold at 10:05. A replica restarts at 10:20. The catch-up names the
     10:00 due time again, and nothing fires. The fire reads the hold when it runs, at the jittered start. So the
     first due time whose fire runs after the release is the first that fires.
3. **Release.** A sign-in to the server (status `active`) releases every hold that waits for it and resumes the
   runs that are parked on it. A run past its park expiry was already canceled (ADR 0065). A hold is also
   released when the trigger leaves the agent's active version, when the agent loses its grant to the server,
   or when the server is deleted. An admin can release a hold by hand; the next firing then runs the check
   again.
4. **Which triggers.** Schedule triggers now, and code-host and chat event triggers when they ship (ADR 0066,
   v0.2). Whether an event that arrives during a hold is kept for later is decided with those triggers. A
   direct-message trigger is not held: a person is in the chat, the run parks, and the chat shows "Sign in
   again".
5. Audit events: trigger held and hold released, with the trigger and the sign-in or server. This changes ADR
   0066 (the TR2 amendment, "no schedule state" and "missed due times"; markers there).
6. **Run now on a held trigger** (maintainer decision 2026-12-09). "Run now" calls the same
   `services.CreateTriggeredTask` as a firing, so the hold check would skip it with no word. Instead, "Run now" on
   a held trigger checks the sign-in at once, before it creates a task:
   - The sign-in is still missing, lost, revoked or `needs_sign_in`: "Run now" is refused with
     `FailedPrecondition`, reason `authorization_required`, and a "Sign in again" link. No task is created, and the
     hold stays.
   - The sign-in is `active` again: the hold is released (audit event hold released) and the trigger fires.

   The press alone never releases the hold. This follows the refusals that "Run now" already returns with
   `triggers.ErrCannotRun` and a reason (`internal/services/triggers.go:96-100`). The check reads the sign-in
   status only. It needs no sandbox and no call to the AS; whether it also asks the gateway to refresh a due
   token is decided in slice 6. This changes ADR 0072 item 5 (a marker there).

### A4. Revocation that fails

1. When an admin deletes a sign-in ("Revoke") or a server, koinon-api asks koinon-gateway to revoke: only the
   gateway can open the tokens. The request uses the internal call from koinon-api to the gateway that A6 adds.
   Before that call, koinon-api sets the status of the row to `revoked`. Taking the refresh lease and the final
   refresh write both require status `active` (A1.6), so from then on no refresh starts, and a refresh in flight
   cannot store its tokens: it revokes them itself. The gateway does not take the lease. It reads the stored
   tokens and sends an RFC 7009 revocation request for the refresh token, then for the access token, to the AS's
   `revocation_endpoint`. A copy does not send a token of a `revoked` row upstream. When the gateway cannot be
   reached, a refresh in flight still revokes the tokens it got, and the stored tokens are not revoked (item 3).
   A sign-in that completes during the revocation cannot store its tokens either. The store function refuses to
   overwrite a row in status `revoked` (A1.4). The new sign-in fails with a clear error, and the gateway revokes
   the new tokens. The person signs in again after the delete. The same rule holds later for the per-user
   sign-ins of a user who is removed from the org.
2. **Koinon's copy is always deleted.** koinon-api deletes the sign-in row whatever the result of the
   revocation. The "revoke all sign-ins" step of the compromise runbook (section 4) does items 1 to 3 for each
   sign-in.
3. **A failed revocation is recorded and shown.** It fails when the AS metadata has no `revocation_endpoint`,
   when the AS does not answer or answers with an error, or when the gateway cannot be reached. Koinon then:
   - writes an audit event (the org's chain, ADR 0023) `mcp_sign_in.revocation_failed` with the server, the issuer and the reason
     class (`no_endpoint`, `unreachable`, `error_response`, `gateway_unavailable`), never a token;
   - shows the operator a warning that names the provider, in the answer to the delete and on the Servers page
     until an admin dismisses it: "Koinon deleted its copy of this sign-in, but {issuer} did not confirm the
     revocation. Revoke Koinon's access at {issuer} by hand."
   - Koinon does not retry: no token is left to send.
4. Docker MCP Gateway keeps the local token after a failed revocation so the user can retry (A8). Koinon does
   not: a kept token is a live credential for a server that an admin removed. The access token expires soon,
   and the person who signed in can revoke the refresh token at the provider.

_(Changed: the call, the result classes, the warning table and the "revoke all sign-ins" command are fixed in the
[amendment of 2026-12-14 for #1803](#amendment-2026-12-14-revocation-and-delete-1803) below.)_

### A5. Corrections: what main and the specification have overtaken

1. **Specification version.** 2026-07-28 is still the newest dated version: the specification repository at
   `8ac6f19d` (main on 2026-12-08) has the folders `2024-11-05` to `2026-07-28` and `draft`. No change.
2. **go-sdk.** `go.mod` has `github.com/modelcontextprotocol/go-sdk` v1.9.0 (this ADR read v1.8.0) and
   `golang.org/x/oauth2` v0.38.0. In v1.9.0, `auth.AuthorizationCodeHandler` still keeps the tokens
   (`tokenSource`) and the DCR registrations (`registrations`, per issuer) in one process's memory, so the
   decision in section 3 ("Library") holds; it is now read, not inferred. `oauthex` turns off its own checks of
   private addresses when the caller brings its own dialer, and follows up to 10 redirects unless the caller sets
   `CheckRedirect` (`oauthex/oauth2.go`, `newDiscoveryClient`). So Koinon passes its own HTTP client to every
   `oauthex` and `x/oauth2` call: the dialer of the URL policy and a `CheckRedirect` that refuses every redirect.
   `oauthex` reads `revocation_endpoint` but sends no revocation; Koinon sends the RFC 7009 request itself.
3. **Discovery and SSRF.** `catalog.URLPolicy.DialContext` checks each address at dial time, which closes the
   DNS rebinding window (`internal/catalog/urlpolicy.go:466-470`), and the server check refuses redirects
   (`internal/mcpservers/diagnose.go:76`). Every OAuth request uses a client built the same way: protected
   resource metadata, AS metadata, DCR, token, refresh and revocation, in koinon-api and in the gateway. ADR 0136 (Proposed) widens the
   address blocks the policy refuses.
4. **Client ID Metadata Document hosting.** The "public UI URL" is the chart value `publicUrl`
   (`charts/koinon/values.yaml`), and it may be `http://` in a lab. The specification requires an HTTPS
   `client_id` URL with a path, and redirect URIs that are HTTPS or `localhost` (A9). So Koinon offers CIMD only
   when the document URL is HTTPS (`publicUrl`, or the public document URL of section 3). The callback must be
   HTTPS or `localhost` for every client identity, so an install that serves only `http://` on another host
   cannot sign in, and the Servers page says why. A private HTTPS hostname is still the open point for
   Cloudflare in the table above.
5. **Milestone.** Koinon's MCP path shipped in v0.1 and is the only MCP path (ADR 0132); agentgateway is gone.
   The facts about agentgateway in the Context are history. The sign-in build stays in v0.2 (issue #1774 is in
   v0.2).
6. **Leak guard.** The strip of section 4 is now the gateway's credential scrub (ADR 0097 12.5, "Kinds"):
   `credkind.MCPSignIn` (`signin`) is scrubbed by value (`internal/gateway/credkind/credkind.go:39-40`, `:92`)
   in the texts of the sign-in's org. The gateway records the access token and the refresh token each time it
   opens them. Sink classes do not change (ADR 0091).
7. **Static credentials.** The Context and section 4 say that a static credential is a file in the gateway-only
   Secret (ADR 0057 item 5). Since ADR 0097 slice 5 (PR #1766), a static credential is an envelope v2 sealed to
   the gateway key, stored in Postgres in `mcp_servers.credential`. The reconciler copies the envelope unchanged
   into an `mcpv2-` file (`internal/reconciler/mcp.go`, `internal/mcpcredfile/mcpcredfile.go`). The gateway
   opens only such files and reads no plaintext credential (`internal/mcpgateway/credential.go`). Sign-ins still
   never go into a Secret (A1.5).

### A6. The gateway redeems the authorization code (maintainer decision 2026-12-09)

1. **koinon-api runs the browser part.** It starts the sign-in and keeps the pending flow row. The row holds the
   `state`, the person, the server, the recorded issuer, the resource, the redirect URI and the scopes. It also
   holds the PKCE verifier under the KEK. The row lives about 10 minutes. koinon-api receives the callback. It
   checks `state` against the person's Koinon session and `iss` against the recorded issuer (the table of the
   specification, A9). Only then does it hand the code and the verifier to the gateway, with the ID of the
   pending flow.
2. **The gateway redeems the code.** The call carries only the ID of the pending flow, the code and the verifier.
   The gateway reads the other inputs of the token request from the pending row: the issuer, the resource, the
   redirect URI and the scopes. It uses its SELECT on the non-secret columns of the pending flow table (A1.4). It
   takes the token endpoint only from the AS metadata of that issuer, never from the caller or the MCP server. It
   reads and checks that metadata itself (the issuer match of section 3, through the URL policy client of A5.3).
   It reads the client identity of the issuer. A confidential client's secret opens only in the gateway. The
   gateway sends the token request with the code, the verifier, the redirect URI and `resource`. It seals the
   tokens to its own key and stores them through the function of A1.4. That function takes the org, the owner,
   the server and the issuer from the pending row. So the caller cannot name another org or server.
   _(Changed: the gateway also chooses the client again, and the store function takes the ID of the sign-in
   that the tokens are sealed for. See the [amendment of 2026-12-10 for #1799](#amendment-2026-12-10-the-sign-in-flow-1799) below.)_
3. **koinon-api never sees a token and never opens a client secret.** A confidential client secret is sealed
   to the gateway key. An admin-entered secret passes through koinon-api only in the request that saves it, and
   koinon-api seals it there, as it does for a static MCP credential. A DCR registration runs in the gateway. The
   AS can return a `client_secret` and a `registration_access_token` (RFC 7591, RFC 7592). The
   gateway seals both to its own key, in the client registration table, with the same column rules as the
   client secret (A1.4). Neither reaches koinon-api. The first slices do not use the registration access token;
   it is kept so that a later change can read, update or delete the registration (RFC 7592). A refresh and a
   revocation already need the secret in the gateway. No process logs a token, an authorization code, a PKCE
   verifier, a client secret or a registration access token (section 5).
4. **The channel.** No call from koinon-api to the gateway fits today. The existing calls go the other way: the
   gateway calls koinon-api's internal listener (`GatewayStateService`, `GatewayCredentialService`,
   `GatewayApprovalService`, `GatewayEnvironmentService` in `api/proto/koinon/gateway/v1alpha1/`), with the
   projected ServiceAccount token of a gateway pod. koinon-api reaches the gateway only on its MCP endpoint
   (`KOINON_GATEWAY_MCP_URL`, `KOINON_GATEWAY_MCP_CHECK_URL`), which serves MCP calls, not sign-in work. So a new
   internal call is needed; slice 3a adds it (A10). The gateway accepts it only from koinon-api: an authenticated
   caller, and a NetworkPolicy that admits ingress to that listener from koinon-api pods only. koinon-api checks
   the gateway's calls with TokenReview, but the gateway has no Kubernetes API access (ADR 0097 12.3), so slice 3a
   chooses a check that keeps it so (open point below). A redemption names a pending flow row, and the store
   function takes the org, the owner and the server from that row, so a caller cannot store a token for a sign-in
   that no person started. The revocation of A4 and the DCR registration use the same call.
   _(Changed: slice 3a chose the check. koinon-api sends a sign-in key that only it holds; the gateway holds only
   the hash of the key, on a sign-in listener of its own port. See the [amendment of 2026-12-10](#amendment-2026-12-10-the-caller-check-of-the-sign-in-call-1798)
   below.)_
5. **Why.** A1 seals every sign-in token to the gateway key. If koinon-api redeemed the code, it would hold the
   tokens in clear between the token response and the seal, and it would need the client secret in clear, so
   the secret would be stored twice (under the KEK and to the gateway key). With the gateway as the redeemer,
   koinon-api holds no token in clear at any time, and every stored token and client secret opens only in the
   gateway. The PKCE verifier of a pending flow stays under the KEK in koinon-api (item 1).
   **Client authentication in the first slices.** The code exchange, the refresh and the revocation run in the
   gateway, but the ADR 0073 issuer key, which would sign a `private_key_jwt` client assertion, is in koinon-api.
   So the first slices use only `none` with PKCE (a public client, by CIMD or DCR) and, for a confidential
   client (admin-entered or DCR), its client secret (`client_secret_basic`, or `client_secret_post` when the AS
   lists only that). `private_key_jwt` comes later, in its own issue, which decides where the gateway gets the
   assertion signed (for example by a call to koinon-api over the existing gateway-to-api listener). An AS that
   accepts none of these methods cannot be signed in to until then, and the Servers page says why.
   _(Changed 2026-12-10: the ADR 0073 issuer key is no longer planned in koinon-api. koinon-gateway makes,
   holds and uses the passport signing keys ([ADR 0073 amendment of 2026-12-10](0073-agent-passport.md#amendment-2026-12-10-the-issuer-the-signing-keys-and-the-token-service-1746), P1), so the reason above
   for waiting goes away. Whether a `private_key_jwt` assertion uses that key or a key of its own stays the
   decision of its own issue.)_
   _(Changed 2026-12-14: `private_key_jwt` is a fourth method, with client-assertion keys of their own purpose in the
   passport key machinery. See the [amendment of 2026-12-14 for #1806](#amendment-2026-12-14-client-authentication-with-private_key_jwt-1806)
   below.)_
6. **What stays.** A compromised koinon-api sees the codes and verifiers of sign-ins in progress. For a public
   client (`none`, CIMD with PKCE) it could redeem such a code itself within its short life. It cannot read a
   stored token or a confidential client's secret (on a KMS backend). By design, koinon-api chooses the resource
   and the server URL of a new sign-in, and for a confidential client the gateway then redeems the code and sends
   the token to that host; the store check of the slice 1 amendment (item 4) protects only a sign-in that is
   already stored.

### A7. Threat model

| Threat | How it applies to Koinon | Mitigation | Required by |
|---|---|---|---|
| Confused deputy | An agent, or a prompt-injected agent, uses an org sign-in for data that the person who started its task may not see; an approved call that koinon-api executes uses another run's sign-in. | Grants per agent (`mcpAuthorization`); an executor call uses the sign-in of the run that asked; the UI names the signer (A2); per-user sign-in with `on_behalf_of` later. Koinon is not an MCP proxy with a static client ID in front of a third-party AS, so the consent rule for DCR does not apply as written. | MCP security considerations, "Confused Deputy Problem" |
| Token passthrough | The gateway sends the agent's gateway key upstream, or sends one server's token to another server. | The sandbox holds only its gateway key placeholder; the gateway attaches a sign-in token only to the upstream request of its own target. | MCP authorization, "Token Handling" ("MUST NOT send tokens ... other than ones issued by the MCP server's authorization server"); MCP security best practices, "Token Passthrough" |
| Redirect and callback attacks (code injection, login CSRF) | An attacker sends a person a callback URL with the attacker's code, so the org's agents use the attacker's account; the callback can land on any koinon-api copy. | PKCE S256, and refuse an AS that lists no `code_challenge_methods_supported`; `state` bound to the person's Koinon session and to a pending Postgres row of about 10 minutes; koinon-api checks `state` and `iss` before it hands the code to the gateway (A6); exact redirect URIs in the CIMD document; HTTPS callback (A5.4). | MCP security considerations: PKCE, redirect URIs, `state` (A9) |
| Mix-up | Two ASes in one org, one malicious: a code issued by one AS is sent to the token endpoint of the other. | Record the issuer with the PKCE verifier; check `iss` by the table of the specification before the token request; client state kept per issuer. | RFC 9207 section 2.4; MCP authorization, "Authorization Response Validation"; MCP security considerations, "Mix-Up Attacks" |
| Metadata spoofing | AS metadata at an attacker's URL claims an honest issuer. | Require `issuer` to equal the issuer the well-known URL was built from. | RFC 8414 section 3.3; MCP authorization server discovery |
| Malicious `authorization_endpoint` | A malicious MCP server or AS sends the person's browser to a phishing page, or names a `javascript:` (or `data:`, `file:`) URL that runs in the Koinon UI's origin. | HTTPS only for the authorization URL, every other scheme refused; the endpoint is taken only from the metadata of the validated issuer (the issuer match above), never from the MCP server's response; the UI shows the issuer host before the redirect ("You are signing in at {issuer host}"). | MCP security best practices, "OAuth Authorization URL Validation" ("MUST validate authorization URLs and reject dangerous schemes") |
| Spoofed caller of the gateway's sign-in call | A process other than koinon-api (a sandbox, another pod) calls the new internal call to redeem a code, store a token for another server, or ask for a revocation. | An authenticated caller (slice 3a); a NetworkPolicy that admits ingress to that listener from koinon-api only; a redemption is bound to a pending flow row, and the store function takes org, owner and server from it (A6.4). | Koinon's own boundary (ADR 0097 12.3) |
| SSRF through discovery | A malicious MCP server sets `resource_metadata`, `authorization_servers` or the endpoints to an internal or cloud metadata address; koinon-api fetches them for discovery only; the gateway fetches them for DCR, the code exchange, refresh and revocation (A6). | The URL policy's dial-time check on every OAuth request; no redirects; the egress NetworkPolicy; ADR 0136 widens the refused blocks (A5.2, A5.3). | MCP security best practices, "Server-Side Request Forgery (SSRF)" ("MCP clients deployed to a server MUST consider SSRF risks") |
| Refresh token reuse | Two gateway copies redeem the same rotated refresh token; the AS sees a reuse and revokes the grant. | A lease per sign-in; the rotated token is written before use; `invalid_grant` makes the sign-in `needs_sign_in` (A1.6). | OAuth 2.1 section 4.3.1 (refresh token rotation); MCP security considerations (rotation for public clients) |
| Cross-org token use | A run of org B gets the token of org A's sign-in to the same server URL, a row is copied into another org, or a redeemed code is stored for another org. | The sign-in is keyed by `(org_id, id)` and looked up by the caller's org; the HPKE binding names the org, table, row and column, so a copied envelope does not open; the pending row belongs to the org of the person's session, and the store function takes the org and the server from that row, not from the call (A6). | MCP authorization, "Token Handling"; MCP security considerations, "Token Audience Binding and Validation" (RFC 8707) |
| Repointed target | An admin edit, or a compromised koinon-api, changes `mcp_servers.url` of a server with a sign-in, so the gateway would send the token to a new host. | The gateway attaches a sign-in token only while the target's canonical URL equals the sign-in's stored `resource`; on a mismatch it sends no token and sets the sign-in `needs_sign_in`, and a person must sign in again; koinon-api cannot write `resource` (A1.4, A1.5). | MCP authorization, "Token Handling"; MCP security considerations, "Token Audience Binding and Validation" (RFC 8707) |
| Token in a shared header on fan-out | `tools/list` and other `*/list` calls fan out to every server of the org, so a header set once for the call would send one server's token to all of them. | No shared header: the token goes only on its own target's upstream client; the check "each server gets only its own token on fan-out" (above). | MCP authorization, "Token Handling" |
| Token leak into tool results | A server echoes the `Authorization` header into a result or an error, which then reaches the model. | The credential scrub removes the access and refresh tokens by value from results, errors, logs and spans of the org (A5.6); no token in audit, logs or traces (section 5). | MCP security considerations, "Token Theft" and secure token storage |
| Token theft at rest and in koinon-api | A database dump, a backup, or a compromised koinon-api, which is the internet-facing process. | Envelope v2 to the gateway key; on a KMS backend koinon-api cannot open it (A1). The gateway redeems the code, so koinon-api never holds a token or a confidential client secret in clear; it still sees a code and verifier in progress, which a public client's AS would redeem for it (A6.6). | MCP security considerations ("MUST implement secure token storage") |
| Scope step-up loop | A server keeps answering `403 insufficient_scope`; an unattended run cannot step up. | The union of scopes, a retry limit, step-up only by a person, and the run parks (decision 2.2). | MCP authorization, "Scope Challenge Handling" |

_(Changed: in the row "Spoofed caller of the gateway's sign-in call", the authenticated caller is a caller with the
sign-in key, and the listener has its own port. See the [amendment of 2026-12-10](#amendment-2026-12-10-the-caller-check-of-the-sign-in-call-1798) below.)_

_(Changed: the checks of the authorization URL, of `state` and of `iss` are fixed in the [amendment of
2026-12-10 for #1799](#amendment-2026-12-10-the-sign-in-flow-1799) below.)_

### A8. Prior art

Read on 2026-12-09 at the commits named in the links.

- **LibreChat** ([`packages/api/src/mcp/oauth/tokens.ts`](https://github.com/danny-avila/LibreChat/blob/7b580c48848bfefd26d5777eb8cd1ca87f8ac9d9/packages/api/src/mcp/oauth/tokens.ts),
  [`unattended.ts`](https://github.com/danny-avila/LibreChat/blob/7b580c48848bfefd26d5777eb8cd1ca87f8ac9d9/packages/api/src/mcp/oauth/unattended.ts),
  [`hardenedFetch.ts`](https://github.com/danny-avila/LibreChat/blob/7b580c48848bfefd26d5777eb8cd1ca87f8ac9d9/packages/api/src/mcp/oauth/hardenedFetch.ts),
  [`agents/authority/preflight.ts`](https://github.com/danny-avila/LibreChat/blob/7b580c48848bfefd26d5777eb8cd1ca87f8ac9d9/packages/api/src/agents/authority/preflight.ts)).
  It stores MCP OAuth tokens per tenant, user and server, encrypted with one install key (AES-CBC). It
  serializes refresh across replicas with a lease, because RFC 9700 servers treat a replayed refresh token as
  theft. A caller with no person refreshes silently but never gets a sign-in prompt, and a scheduled run's
  servers are checked first and recorded as `mcp_reauth_required`. Every OAuth fetch goes through an SSRF-safe
  dialer with `redirect: 'error'`. Koinon takes the lease, the check before the run and the hardened fetch.
- **MCP TypeScript SDK** ([`packages/client/src/client/auth.ts`](https://github.com/modelcontextprotocol/typescript-sdk/blob/afbf9de8303246c7af7a60fa5baa5c85fe6e20db/packages/client/src/client/auth.ts)).
  It uses CIMD when the AS advertises it and the client has a document URL, else DCR, and it stores the client
  information with the issuer. It drops stored tokens on `invalid_grant`. It sends `resource` only when protected
  resource metadata exists; the specification asks for it always, and Koinon follows the specification.
- **Cloudflare Agents** ([`packages/agents/src/mcp/client/do-oauth-client-provider.ts`](https://github.com/cloudflare/agents/blob/52a08792e9cf29ce1771f9197b2a96142dcf4471/packages/agents/src/mcp/client/do-oauth-client-provider.ts)).
  It keeps MCP OAuth state in each agent's Durable Object storage, keyed by client name, server and client ID:
  one agent instance, not one user. It uses CIMD when the AS supports it, else DCR, and its `state` carries a
  nonce and the server ID.
- **Docker MCP Gateway** ([`pkg/oauth/revoke.go`](https://github.com/docker/mcp-gateway/blob/4b5180c5ba8e1b456c53b36b7f90f17964131a16/pkg/oauth/revoke.go),
  [`pkg/oauth/endpoint_validation.go`](https://github.com/docker/mcp-gateway/blob/4b5180c5ba8e1b456c53b36b7f90f17964131a16/pkg/oauth/endpoint_validation.go)).
  A single-user desktop gateway. It keeps tokens in the OS credential helper, registers public DCR clients,
  revokes at the provider (RFC 7009) before it deletes locally and keeps the local token when that fails, and
  never follows redirects with credentials. Koinon deletes its copy also when the revocation fails (A4).
- **agentgateway** ([`crates/agentgateway/src/http/auth/mod.rs`](https://github.com/agentgateway/agentgateway/blob/bfcb7f63ab8a4d6e6fb55c64633df8e536ee0df2/crates/agentgateway/src/http/auth/mod.rs)).
  It has no upstream authorization-code client. Its backend auth kinds are passthrough, a static key, cloud
  identities, JWT signing, RFC 8693 token exchange and Cross App Access (ID-JAG). These fit a machine identity,
  not a person's browser sign-in.
- **"Run now" on a held job** (A3.6). LibreChat stops a run that needs a new sign-in before it starts and offers
  a reconnect action. GitHub Actions refuses `workflow_dispatch` to a disabled workflow (a secondary source).
  Zapier and Airflow hold or queue the run instead. No product we read releases a hold on the press alone.
  Not settled: whether LibreChat's check also gates its manual run.

### A9. The specification points this amendment rests on

From the MCP specification, version 2026-07-28, read in its source repository at commit `8ac6f19d`, because
the published pages could not be fetched when this amendment was written. The file names below are in
[`docs/specification/2026-07-28/basic/authorization`](https://github.com/modelcontextprotocol/modelcontextprotocol/tree/8ac6f19d8ba53dde4860021ab9e7f3e1187f120f/docs/specification/2026-07-28/basic/authorization).

- Discovery (`authorization-server-discovery.mdx`, line 47): "MCP clients **MUST** support both discovery
  mechanisms and use the resource metadata URL from the parsed `WWW-Authenticate` headers when present;
  otherwise, they **MUST** fall back to constructing and requesting the well-known URIs in the order listed
  above."
- Issuer match (same file, line 94): "the `issuer` value in the document **MUST** be identical to the issuer
  identifier used to construct the well-known URL. If they differ, the client **MUST NOT** use the metadata."
- Client identity order (`client-registration.mdx`, lines 15-18): "1. Use pre-registered client information
  ... 2. Use Client ID Metadata Documents if the Authorization Server indicates that it supports them ... 3. Use
  Dynamic Client Registration as a fallback ... 4. Prompt the user to enter the client information if no other
  option is available". Line 141: "**Deprecated**: Dynamic Client Registration is deprecated as of protocol
  version `2026-07-28`".
- CIMD URL (`client-registration.mdx`, lines 38-39): "Clients **MUST** host their metadata document at an HTTPS
  URL" and "The `client_id` URL **MUST** use the "https" scheme and contain a path component".
- PKCE (`security-considerations.mdx`, lines 53 and 57): "MCP clients **MUST** use the `S256` code challenge
  method when technically capable" and "If `code_challenge_methods_supported` is absent, the authorization
  server does not support PKCE and MCP clients **MUST** refuse to proceed."
- Redirects and state (`security-considerations.mdx`, lines 43, 73 and 75): "All redirect URIs **MUST** be
  either `localhost` or use HTTPS."; "Authorization servers **MUST** validate exact redirect URIs against
  pre-registered values"; "MCP clients **SHOULD** use and verify state parameters".
- `iss` (`index.mdx`, lines 192 and 196): "the client **MUST** record the `issuer` value ... and associate it
  with the same per-request record used to store the PKCE code verifier"; "MCP clients **MUST** apply the
  validation in RFC9207 Section 2.4 before transmitting the authorization code to any token endpoint".
- Resource (`index.mdx`, line 252): "MCP clients **MUST** send this parameter regardless of whether
  authorization servers support it."
- Token handling (`index.mdx`, line 312): "MCP clients **MUST NOT** send tokens to the MCP server other than
  ones issued by the MCP server's authorization server."
- Refresh tokens (`index.mdx`, lines 326 and 329): "**MUST** keep refresh tokens confidential in transit and
  storage" and "**MUST NOT** assume refresh tokens will be issued; the AS retains discretion".
- Step-up (`index.mdx`, line 421): "Clients **SHOULD** implement retry limits and **SHOULD** track scope
  upgrade attempts".
- Storage and rotation (`security-considerations.mdx`, lines 30 and 34): "Clients and servers **MUST** implement
  secure token storage" and "For public clients, authorization servers **MUST** rotate refresh tokens".
- SSRF ([security best practices](https://github.com/modelcontextprotocol/modelcontextprotocol/blob/8ac6f19d8ba53dde4860021ab9e7f3e1187f120f/docs/docs/2026-07-28/tutorials/security/security_best_practices.mdx),
  lines 421, 462 and 487): "MCP clients deployed to a server **MUST** consider SSRF risks"; "Do not blindly
  follow redirects to internal resources"; "Consider pinning DNS resolution results between check and use".
- Authorization URL (security best practices, "OAuth Authorization URL Validation", lines 720-726): "MCP clients
  **MUST** validate authorization URLs and reject dangerous schemes"; "authorization servers in production
  **MUST** use `https://`"; "**MUST** reject `javascript:`, `data:`, `file:`, `vbscript:`, and other potentially
  dangerous schemes".
- Token passthrough (security best practices, "Token Passthrough", lines 286-289): "\"Token passthrough\" is an
  anti-pattern where an MCP server accepts tokens from an MCP client without validating that the tokens were
  properly issued _to the MCP server_ and passes them through to the downstream API." Koinon's gateway sits in
  that position: it takes the agent's gateway key and sends a different, upstream token.

Refresh token reuse, from OAuth 2.1 (draft 13, section 4.3.1, the section the MCP specification cites; read in
the working group's repository at tag `draft-ietf-oauth-v2-1-13`): "If a refresh token is compromised and
subsequently used by both the attacker and the legitimate client, one of them will present an invalidated
refresh token, which will inform the authorization server of the breach. The authorization server cannot
determine which party submitted the invalid refresh token, but it will revoke the active refresh token as well
as the access authorization grant associated with it." The working group's current text (main at `3c98321f`)
adds, in section 4.3.3 ("Refresh Token Recommendations"): "When refresh token rotation is used, a failure to
deliver the refresh token response (e.g., due to a network error) can leave the client holding only an
invalidated refresh token, forcing a new authorization flow."

### A10. Sub-issues to file

Code slices, in this order, each one lane and one PR:

- **Slice 1.** Schema and grants: the sign-in table (with the refresh version and the refresh lease columns), the
  pending flow table, the client registration table (with the sealed client secret and registration access token
  columns), the park reason `authorization_required`; the grants of A1.4, among them the gateway's SELECT on the
  non-secret columns of the pending flow table, the store function (which clears the lease and increases the
  refresh version) and the status trigger (a gateway write sets only `needs_sign_in` or `lost`, a koinon-api write
  only `revoked`); a key-check trigger on the sign-in table and one on the client registration table, and
  `gateway_recipient_key_in_use` counting token envelopes, client secrets and registration access tokens; the
  registry entries of ADR 0131; specs for each grant, and a spec that the store function refuses to overwrite a
  row in status `revoked`.
- **Slice 2.** Discovery and client identity in koinon-api: discovery through the URL policy client with no
  redirects, the issuer match, the CIMD document at `publicUrl` (HTTPS only), and admin-entered clients kept per
  issuer with the secret sealed to the gateway key at entry. Client authentication `none` and the client secret
  only (A6.5). The refusal in `diagnose.go` stays.
  _(Changed: the points that this slice left open are settled in the [amendment of 2026-12-10 for #1797](#amendment-2026-12-10-discovery-and-client-identity-1797)
  below.)_
- **Slice 3a.** The internal call from koinon-api to koinon-gateway and its authentication: the listener, the
  check of the caller without Kubernetes API access (the open point above), the NetworkPolicy, and tests that
  refuse any other caller.
  _(Changed: the check is the sign-in key; see the [amendment of 2026-12-10](#amendment-2026-12-10-the-caller-check-of-the-sign-in-call-1798) below.)_
- **Slice 3b.** The sign-in flow: start, the pending row, the callback (`state`, session, `iss`) in koinon-api;
  the code and verifier handed to the gateway over the call of 3a; the code exchange in the gateway, with the
  inputs from the pending row and the token endpoint from the checked AS metadata of its issuer (A6.2), the seal
  to its key and the store function of A1.4; DCR in the gateway, with the client secret and the registration
  access token sealed to its key (A6.3); the authorization URL checks of A7; the A2 UI
  text; audit.
  _(Changed: the points that this slice left open are settled in the [amendment of 2026-12-10 for #1799](#amendment-2026-12-10-the-sign-in-flow-1799)
  below.)_
- **Slice 4.** Delivery and refresh in koinon-gateway: read the sign-in per upstream call with the refresh version
  check of A1.5, attach it to its own target only, refresh under the lease (status `active` only), write before
  use, the revocation of new tokens by a refresher whose write matches no row (A1.6), `invalid_grant` to
  `needs_sign_in`, the re-read on a 401, the scrub of both tokens, metrics with fixed labels; checks 1, 2 and 4
  for Koinon's MCP path, and for check 3 the clean error (not a 500) on a dead sign-in; the tests of the open
  point on the lease; a test that after a change of the server URL the gateway sends no token and the sign-in
  becomes `needs_sign_in` (A1.5).
- **Slice 5.** Park: the check before the sandbox, the park on a dead sign-in and mid-run (401 after the re-read
  and a refresh, `403 insufficient_scope`), the "Sign in again" item, and the resume on a sign-in; check 3 for
  Koinon's MCP path (the run parks with `authorization_required` on the clean error of slice 4).
- **Slice 6.** Trigger hold: the hold table, the hold check and the skip count in `services.CreateTriggeredTask`,
  inside the dedupe claim of the due time (A3.2), a test that a restart after a release does not fire a skipped
  due time, the release, and their audit events (A3); "Run now" on a held trigger (A3.6), with a test that it is
  refused while the sign-in is dead and that it releases the hold and fires once the sign-in is `active`.
- **Slice 7.** Revocation and delete: the status `revoked` set by koinon-api before the call, the RFC 7009 request
  in the gateway over the call of 3a, a test that a refresh in flight revokes its own tokens, a test that a sign-in
  that completes during the revocation fails and leaves no stored token, the delete in every case, the audit
  event and the warning of A4, the flag for a signer who left the org, and the "revoke all sign-ins" command for
  the compromise runbook.
- **Slice 8.** Keys: the re-seal Job covers sign-in rows, client secrets and registration access tokens, `lost`
  for a sign-in under a lost gateway key, sign-in counts in `koinon-gateway keys status` and `koinon-api keys
  verify`, and the KEK commands for pending flows.
- **Slice 9.** Stage A e2e and turn-on: a fake authorization server and the `/oauth-mcp` case of
  `cmd/koinon-fakemcp/main.go` extended into a fake OAuth MCP server; the kind e2e below; the Servers page "needs
  sign-in" instead of the refusal in `diagnose.go`; the quickstart step that replaces 6b.
- **Slice 10.** Docs: the GLOSSARY, the secret-keys runbook (the compromise step), and ADR 0057 items 2 and 5
  marked when the build lands.

Not in these slices: `private_key_jwt` client authentication (A6.5), a follow-up issue.

Until slice 9 merges, an OAuth MCP server is still refused, so no agent uses a sign-in before the stage A e2e
is green.
The stage A e2e in kind covers the 401 discovery, PKCE, the refresh (rotation, and one refresh for concurrent
calls), the `403 insufficient_scope` step-up, an `iss` mismatch that is refused, and an audience that the fake
server refuses (a token for another `resource`). It is the merge gate of decision 2.4: the slice that lifts the
refusal and turns the feature on (slice 9) does not merge without it green.

## Amendment 2026-12-10: the caller check of the sign-in call (#1798)

Issue #1798, slice 3a of #237. It closes the last row of [Open, unverified points](#open-unverified-points), and
it changes A6.4 and the row "Spoofed caller of the gateway's sign-in call" of A7 (the markers there point here).

**The problem.** koinon-api calls koinon-gateway to redeem a code, to register a client and to revoke tokens (A6).
The gateway must accept these calls only from koinon-api. koinon-api checks the gateway's own calls with
TokenReview, but the gateway has no Kubernetes API access (ADR 0097 12.3), and this amendment keeps it so.

**The decision.**

1. **A sign-in key.** The ensure-secrets hook Job makes the Secret `<fullname>-signin-key` as a `hashed-token`:
   key `token`, a random 256-bit key, and key `token.sha256`, its hash. The chart value
   `gateway.mcp.koinon.signIn.key.existingSecret` names a Secret of the operator instead; it must have both keys.
   koinon-api mounts only `token`. koinon-gateway mounts only `token.sha256`, so the gateway never holds the key.
   koinon-api sends the key as `Authorization: Bearer`. The gateway compares the SHA-256 of the presented key with
   the hash in constant time. Both sides read their file on each call, so a new key needs no restart. To rotate
   the key, an operator writes a new `token` and its `token.sha256` together.
2. **Its own key.** The sign-in key is not the egress probe key of ADR 0097 (amendment of 2026-12-09, #1787). Each
   internal route of the gateway has its own key, so a key for one route opens no other route. The check is
   shared code (package `platformkey`).
3. **A listener of its own.** koinon-gateway serves the sign-in calls on the sign-in listener
   (`--signin-addr`, `--signin-key-hash-file`), on its own port (`gateway.mcp.koinon.signIn.port`, 8082 by
   default), with the Service port `signin`. The chart refuses a port that another listener of the gateway has.
   The calls are `POST /sign-in/redeem`, `/sign-in/register` and `/sign-in/revoke`. koinon-api gets
   `--gateway-signin-url` and `--gateway-signin-key-file`. A missing or bad key file stops the start of either side.
4. **A NetworkPolicy rule.** The NetworkPolicy of koinon-gateway admits ingress to the `signin` port from koinon-api
   pods only (the pod selector of the `api` component). No sandbox, no atenet-egress and no other pod of Koinon
   reaches the port. The reconciler builds the sandboxes' network rules from the gateway URLs that the chart gives
   it in `templates/config.yaml` (`modelUrl`, `mcpUrl` and `egressUrl`); none of them names the sign-in port. The
   chart refuses one Secret for the sign-in key and the egress probe key.
5. **The order of the checks.** The key check comes first, on every path and method. A caller without the key gets
   401 and learns nothing else: not whether the install is held, not which calls exist, and its body is not read.
   Then a held install answers 503 `held` and a draining gateway 503 `draining`, as on the other internal routes.
   Then an unknown path gets 404, a method other than POST 405, and a body over 16 KiB 413.
6. **This slice has no call behind the check.** The code exchange and the registration (slice 3b) and the
   revocation (slice 7) come later. Until then a call with the key gets 501 `not_implemented`.

**Why.** Every identity scheme we read that attests a pod roots its trust in the Kubernetes API: SPIRE and Vault
call TokenReview, and the CA of Linkerd and of Istio checks the ServiceAccount token of the pod before it signs a
certificate. The gateway cannot call that API, so it can only check a credential that something else issued.
mTLS with a certificate from a Koinon CA would also work without the API. But the certificate and its private key
would be a mounted Secret, the same as the key, and the CA, the certificates and their rotation are more parts
for the same property. A short-lived certificate from a mesh would be stronger, but Koinon does not require a
mesh. So the key, with the NetworkPolicy as the second fence, is the check for now. A later change can replace it
with mTLS when Koinon has a workload identity that the gateway can check without the API.

**What stays.** The key is static until an operator rotates it, as the egress probe key is. It travels in clear on
the pod network, as the probe key and the gateway's State stream token do. A redemption is still bound to a
pending flow row, and the store function takes the org, the owner and the server from that row (A6.4), so the
key alone does not let a caller store a token for a sign-in that no person started. Many network plugins do not
apply a NetworkPolicy to traffic from the node itself (the kubelet, pods with `hostNetwork`), so for those callers
the key is the only fence.

**Prior art.** Read on 2026-12-10 at the commits named here.

- SPIRE, node attestor `k8s_psat`
  ([`doc/plugin_server_nodeattestor_k8s_psat.md`](https://github.com/spiffe/spire/blob/08cc5fe69574c3d898b04534eb129e1c8c036389/doc/plugin_server_nodeattestor_k8s_psat.md)):
  the server validates the projected ServiceAccount token of the agent, and "This validation is performed using
  Kubernetes Token Review API".
- Vault Kubernetes auth
  ([`token_review.go`](https://github.com/hashicorp/vault-plugin-auth-kubernetes/blob/0bd08bc9632312c275ca80605da57c388a4ba7df/token_review.go)):
  each login posts the token to `/apis/authentication.k8s.io/v1/tokenreviews`.
- Linkerd
  ([automatic mTLS](https://github.com/linkerd/website/blob/9fae165a6ea493b2b4378ef3cd993a70ac3d7292/linkerd.io/content/2-edge/features/automatic-mtls.md)):
  the control plane CA "issues TLS certificates to each Linkerd data plane proxy", each "bound to the Kubernetes
  ServiceAccount", and the CSR carries "the actual service account token, so that `identity` can validate that
  the CSR is valid". Istio does the same: the CA in istiod "validates the credentials carried in the CSR"
  ([security concepts](https://github.com/istio/istio.io/blob/79271d3eb31a6c11163babdc1a6a8f2e4612a56d/content/en/docs/concepts/security/index.md)).
  That both CAs check the token with TokenReview is inferred, not read.
- Prometheus: the client reads `credentials_file` on each request (`FileSecret` in
  [`config/http_config.go`](https://github.com/prometheus/common/blob/ea2767a2e338ad072e3c7c5ff4b09ef39d337707/config/http_config.go)),
  and the server side of the exporter toolkit holds only bcrypt hashes of its basic-auth passwords and reads its
  web config "upon every http request"
  ([`docs/web-configuration.md`](https://github.com/prometheus/exporter-toolkit/blob/6f29bfddc154eba6a124503d82525d03aaf6d7ee/docs/web-configuration.md)).

What Koinon borrows: from Prometheus, the shared secret read from a file on each request, and a server that holds
only a hash. What differs: the hash is SHA-256, not bcrypt, because the key is a random 256-bit value, not a
password; a slow hash adds nothing to it. The pod identity of SPIRE, Vault, Linkerd and Istio needs the Kubernetes
API or a mesh, which the gateway does not have.

## Amendment 2026-12-10: the schema of slice 1 (#1796)

Slice 1 (migrations 00134 and 00135) settles these points that A1 and A6 left open. None changes a decision of
the amendment of 2026-12-09.

1. **Names.** The sign-in table is `mcp_sign_ins`, the pending flow table is `mcp_sign_in_flows`, and the client
   registration table is `mcp_oauth_clients`. The owner package of their sealed columns is `internal/mcpsignin`.
2. **The owner of an org sign-in.** The owner ID of an `org` sign-in is the org ID. A unique constraint on the org,
   the server, the owner kind and the owner ID keeps one sign-in per owner and server.
3. **Tokens.** The two token columns can be NULL, so a row that is not `active` can hold no token. A row in status
   `active` always holds an access token.
4. **The store function** is `mcp_sign_in_store(flow, org, server, issuer, resource, access token, refresh token,
   expiry, scopes)`. It finds the pending flow by its ID alone, so a flow ID is unique across orgs. The gateway
   passes the org, the server, the issuer and the resource that it read from the flow and used for the token
   request. The function refuses a flow row that does not have these values (SQLSTATE `22023`). It also refuses a
   flow that does not exist or has expired (SQLSTATE `P0002`), and a sign-in in status `revoked` (SQLSTATE
   `55000`). On a refusal the flow stays.
   _(Changed: migration 00138 adds the ID of the sign-in as the first argument, and refuses another ID than the
   one of the server's sign-in with SQLSTATE `40001`. See the [amendment of 2026-12-10 for #1799](#amendment-2026-12-10-the-sign-in-flow-1799)
   below.)_
   _(Changed: the function takes the client ID of the token request as its last argument and stores it. See the
   [amendment of 2026-12-14 for #1800](#amendment-2026-12-14-delivery-and-refresh-in-the-gateway-1800) below.)_
   **Design rule:** the stored `resource` of a sign-in is the resource that the gateway sent to the AS. A1.5 relies
   on this check: koinon-api writes the flow rows, so the store function does not trust a flow row that changed
   after the gateway read it. The check does not cover the signer, or the scopes when the gateway passes NULL (the
   AS named none): the function takes them from the flow row, as koinon-api wrote it. The gateway does not use
   them to choose where a token goes.
5. **The pending flow.** koinon-api adds, reads and deletes a flow. Of a flow it updates only the PKCE verifier and
   the expiry (the key commands rewrap a verifier, and `keys forget` expires the flow of a lost verifier). It
   cannot change the org, the server, the issuer or the resource of a flow. The gateway reads the org, ID, server,
   issuer, resource, redirect URI, scopes and expiry of a flow. It does not read the PKCE verifier, the `state` or
   the person.
6. **The client registration table** has one client for each org and issuer, and a source column: `admin` (written
   by koinon-api) or `dcr` (written by the gateway). A trigger refuses a gateway write to an `admin` row and a
   koinon-api write to a `dcr` row. koinon-api can delete either kind. The gateway cannot delete a client.
7. **The status trigger** does more than limit the status. No role but the table owner changes a `revoked` row:
   not the gateway and not the re-seal Job. koinon-api can only set `revoked` again. So a revoked sign-in takes no
   new tokens. A gateway write of new tokens must increase the refresh version, and no
   gateway write lowers it (A1.5).
8. **Which role writes.** The triggers tell the roles apart by membership of `koinon_gateway` and `koinon_app`. The
   table owner (the migrations and the store function) is not limited by the triggers. Another role (the re-seal
   role) is limited only on a `revoked` row. A role in both groups counts as the gateway. With one shared database
   role, the grants and the triggers do not hold, as for the gateway keys (ADR 0097 12.3).
   Only `koinon-api migrate` sets the grants of `koinon_app` (`migrations.GrantGatewayKeyRoles`), after the
   migrations and on each run, because default privileges give that role DML on each new table. Migration 00135
   grants that role nothing, so the grants have one source.
9. **The registry.** A column sealed to the gateway key that koinon-api cannot read is a `GatewayOnly` column of
   the registry (ADR 0131, amendment of 2026-12-10).

## Amendment 2026-12-10: discovery and client identity (#1797)

Slice 2 (issue #1797) builds discovery and the client identity in koinon-api. It settles these points that
section 3, A5 and A6 left open. None changes a decision above. An OAuth MCP server is still refused when it is
added (`internal/mcpservers/diagnose.go`), until slice 9.

1. **The package.** The code and its specs are in `internal/mcpsignin`, the owner package of the sign-in tables
   (amendment for #1796, item 1), not in `internal/mcpservers`.
2. **One HTTP client.** `mcpsignin.NewHTTPClient` builds the client of every OAuth request (A5.3): the dialer of
   the URL policy, no proxy, and a `CheckRedirect` that refuses every redirect. The same
   constructor must be used for the OAuth requests of the gateway.
3. **HTTPS only.** Discovery reads metadata only from `https` URLs. The server URL, the issuer, the authorization
   endpoint, the token endpoint, and a registration or revocation endpoint that the metadata names must be
   `https` URLs. So an MCP server at an `http` URL cannot be signed in to. RFC 8414 section 2 requires an `https`
   issuer.
4. **Protected resource metadata.** When the 401 names a `resource_metadata` URL, discovery reads only that URL,
   and the `resource` of the document must equal the server URL. Without it, discovery reads the URL at the path
   of the server, then the URL at the root. The first must name the server URL, the second the origin of the
   server URL (RFC 9728 section 3.3). A failed read of one URL moves on to the next. A document that names
   another resource stops discovery: no other URL is read. Discovery uses the first
   issuer of `authorization_servers`; RFC 9728 section 7.6 leaves the choice to the client.
5. **The issuer match.** The `issuer` of the AS metadata must be identical to the issuer that discovery read it
   for, with no normalisation, also not of a trailing slash. The well-known URLs are tried in the order of the
   MCP specification. On a mismatch, discovery stops and reads no other URL.
6. **What the metadata must offer.** `code_challenge_methods_supported` must list `S256` (A7, row "Redirect and
   callback attacks"). Discovery checks it, so a later slice gets only metadata that a sign-in can use.
7. **Error texts.** A failed discovery gives a fixed reason. It does not quote what a server sent.
8. **CIMD.** koinon-api serves the document on `GET /oauth/client-metadata.json` under the origin of `publicUrl`,
   outside the session. It holds no secret, and it is cached for 5 minutes. The `client_id` is the URL of the
   document. The only redirect URI is `/oauth/callback` under the same origin; slice 3b serves it. The client is
   public (`token_endpoint_auth_method` `none`), with the grant types `authorization_code` and `refresh_token`.
   When `publicUrl` is not an `https` URL, the path answers 404, not the web UI, and the install has no CIMD
   client. This slice does not add the public document URL of section 3 (a chart value for an install that the
   AS cannot reach).
9. **The choice of the client identity** (`mcpsignin.ChooseClient`), in the order of the MCP specification: an
   admin-entered client of the issuer; then CIMD, when the AS sets `client_id_metadata_document_supported` and
   the install has a CIMD client; then a client that the gateway registered by DCR; then a new DCR registration
   by the gateway, when the AS has a `registration_endpoint`. Else the sign-in is refused, and an admin can enter
   a client. A stored client of another issuer is refused.
10. **Client authentication** (A6.5). A public client uses `none`. A confidential client uses
    `client_secret_basic`, or `client_secret_post` when the AS lists only that. An AS that lists none of these
    methods, for example only `private_key_jwt`, is refused. An AS that lists no methods limits nothing: its token
    endpoint refuses a method that it does not take.
    _(Changed: a confidential client first uses the method that the admin chose, when the AS accepts it; see the
    [amendment of 2026-12-10 for #1827](#amendment-2026-12-10-the-oauth-client-api-1827) below.)_
11. **Admin-entered clients.** `mcpsignin.Clients` stores them with source `admin`: the issuer, the client ID and
    an optional client secret. The issuer must be an `https` URL with no query and no fragment, written exactly as
    the AS metadata names it. koinon-api seals the secret to the active gateway key at entry. The binding names
    the org, the table, the row and the column. With no active key, nothing is stored. The stored method is
    `none` without a secret and `client_secret_basic` with one; item 10 decides the method of each request. The
    store reads only the columns that the role of koinon-api may read, so it never reads a secret back. A second
    client for the same org and issuer is a conflict. The audit events are `mcp_oauth_client.create` and
    `mcp_oauth_client.delete`; they name no secret.
    _(Changed: the admin chooses the method, and a replace is audited too; see the [amendment of 2026-12-10 for
    #1827](#amendment-2026-12-10-the-oauth-client-api-1827) below.)_
12. **No API yet.** This slice adds no Connect call, admin REST route or UI for admin-entered clients. A later
    change adds them.
    _(Changed: #1827 adds the Connect calls and the UI; see the [amendment of 2026-12-10 for
    #1827](#amendment-2026-12-10-the-oauth-client-api-1827) below.)_

**Prior art.** Read on 2026-12-10 at the commits named in "Upstream verification".

- go-sdk v1.9.0: `oauthex.GetAuthServerMeta` compares the issuer with a trailing `/` removed from both sides
  (`internal/authutil.IssuersEqual`), and `GetProtectedResourceMetadata` requires `resource` to equal the URL it
  was given. Its `auth` package tries the root resource metadata with the origin as the resource. Its handler
  prefers CIMD to a pre-registered client, and `client_secret_post` to `client_secret_basic`.
- MCP TypeScript SDK: it compares the issuer exactly, with one tolerance for a trailing `/` that the SDK adds
  itself. It moves on to the next well-known URL on a 4xx, a 502 or a redirect that it did not follow. It uses
  CIMD only for an HTTPS client metadata URL with a path.
- LibreChat: every OAuth fetch goes through an SSRF-safe dialer with `redirect: 'error'`.

What Koinon does differently: the issuer match has no tolerance, because Koinon never builds an issuer itself;
the order of the client identity is the order of the specification; and the client authentication follows
A6.5.

## Amendment 2026-12-10: the keys of the sign-in rows (#1804)

Slice 8 (issue #1804) settles these points that A1.7 left open. None changes a decision of the amendment of
2026-12-09 or of the amendment for #1796.

1. **The re-seal.** The re-seal Job (`koinon-gateway keys reseal`, ADR 0097 12.4) walks `mcp_servers.credential`
   and then each `GatewayOnly` column of the registry (ADR 0131): the two tokens of `mcp_sign_ins`, and the client
   secret and registration access token of `mcp_oauth_clients`. Each value is one compare-and-swap on the bytes
   that it read, as for a static credential. The binding is the one that the column declares (the org, the table,
   the row and the column). The report counts the values by column.
2. **The re-seal and the refresh version.** The re-seal writes the same token under another key. It does not
   change the refresh version, so a gateway copy keeps the token that it opened (A1.5). A refresh between the read
   and the write changes the bytes, the compare-and-swap matches no row, and the next run takes the new value.
3. **A revoked sign-in.** The status trigger refuses any write to a `revoked` row by the re-seal role (the
   amendment for #1796, item 7), and that role has no read of the status. So the Job tries the write, takes the
   refusal of that trigger as "revoked", skips the value and counts it apart. It is not a failure. Such a token
   keeps the old key in use until koinon-api deletes the row (A4). A dry run writes nothing, so it counts such a
   token as a value that would move.
4. **Who marks a sign-in `lost`, and when.** Each gateway copy does it in its key loop, after each load of its
   keys (every 30 seconds), as its own role, in one UPDATE. The re-seal Job does not: its role may not write a
   status. The test is on the table only, as A1.7 says: a token that names a key that is `retired` or not listed.
   **Limit:** no command makes that state today. A key retires only when no value names it (ADR 0097 12.4, the
   in-use count and the key-check trigger), and a key row is never deleted. So a sign-in becomes `lost` only when
   its key is retired, and no command retires a key while a sealed row names it. A key whose private key is really
   gone (its Secret entry or its KMS key) stays `active` or `retiring`: the gateway copies are not ready (ADR 0097
   12.6), and its sign-ins stay as they are, as the static MCP credentials do. A command that gives up a lost
   gateway key (as `keys forget` does for a KEK) must also say what happens to the static credentials and the
   State envelopes under that key. That is a decision beyond ADR 0097. Issue #1829 plans that command and its ADR
   0097 rule; until it lands, a lost gateway key needs a manual fix in the database. The sweep is the guard for the
   day such a command exists, and for a row that only the table owner can write. The update changes only a sign-in
   in status `active` or `needs_sign_in`: a `revoked` row takes no gateway write, and a `lost` row is done. It clears both tokens and the
   refresh lease, increases the refresh version and sets the last error. A token that can never open again has no
   use, and a copy that opened a token of the row drops it at once (A1.5). An error of this update is logged. It
   does not change the readiness of the copy, which depends on its keys only.
   _(Changed by #1829: the `forget` action of the gateway key-admin Job retires a lost key while rows name
   it, and marks its sign-ins `lost` itself; see the [ADR 0097 amendment of 2026-12-17](0097-koinon-owned-gateway.md#amendment-2026-12-17-a-lost-gateway-key-1829).)_
5. **An OAuth client under a lost key.** A1.7 does not say. The smaller safe option: nothing writes the client.
   The gateway cannot open its secret, so it cannot authenticate as that client and sends no token request (fail
   closed). An org admin enters the secret again or deletes the client. A write would need a new rule for
   admin-entered clients, which the gateway may not change (the amendment for #1796, item 6).
   _(Changed by #1829: after that action, the client secret of an admin-entered client is cleared and
   `secret_lost_at` is set; a DCR client is deleted. See the same ADR 0097 amendment, item 6.)_
6. **Counts.** `koinon-gateway keys status` runs as the key-admin role, which reads no sealed column and no
   sign-in table. A new function `gateway_recipient_key_usage(key)` (migration 00136, `SECURITY DEFINER`, EXECUTE
   for the key-admin role only) returns, for one key, the counts of MCP credentials, State envelopes, sign-ins
   (once for the two tokens), revoked sign-ins among them, and OAuth clients. It returns counts only.
   `koinon-api keys verify` counts the sign-ins by status, and the flows: pending, expired, and those whose PKCE
   verifier `keys forget` cleared. It opens each verifier with the KEK, and no sign-in token. A database error of
   these counts is a failure of the kind `database`; a database without the tables prints no counts.
7. **The KEK commands.** The registry entry of the PKCE verifier (amendment for #1796) already gives `keys
   rewrap`, `keys reencrypt` and `keys forget` the flows: forget clears the verifier and sets the expiry of the flow
   to now. Slice 8 adds a spec for each of the three and changes no code there.

## Amendment 2026-12-10: the OAuth client API (#1827)

Issue #1827 adds the API and the form for the OAuth clients that an org admin enters (item 11 of the amendment
for #1797). It settles these points. None changes a decision of A6. An OAuth MCP server is still refused when
it is added, until slice 9.

1. **The calls.** `McpOAuthClientService` (`api/proto/koinon/mcpserver/v1alpha1/oauth_client.proto`) has
   `ListOAuthClients`, `CreateOAuthClient`, `ReplaceOAuthClient`, `DeleteOAuthClient` and
   `DiscoverOAuthClient`. Each call needs the org admin role; a member gets `PERMISSION_DENIED`. There is no
   admin REST route.
2. **The client authentication.** The admin chooses `none`, `client_secret_basic` or `client_secret_post`
   (A6.5), and the store keeps that method. `none` takes no secret, and a client secret method needs one. A
   create without a method gets `client_secret_basic` with a secret and `none` without one, as before. A
   confidential client uses its stored method when the authorization server accepts it. Else item 10 of the
   amendment for #1797 applies. Why: an authorization server that lists no methods limits nothing (item 10), so
   only the admin can say that its token endpoint takes only `client_secret_post`.
3. **Replace.** A replace changes the client ID, the method and the secret. The issuer stays: a client of
   another issuer is a new client. A new secret is sealed to the active gateway key at entry, as in item 11. An
   empty secret keeps the stored envelope of a confidential client; koinon-api cannot read the column, so it does
   not write it. `none` removes the secret. A client that the gateway registered by DCR cannot be replaced, only
   deleted. The audit event is `mcp_oauth_client.replace`, with the summary before and after and
   `credentialChanged`; it names no secret.
4. **What a client shows.** A client shows `secret_set`, never the secret or a part of it. koinon-api reads it
   from the method: the column check keeps a `none` client without a secret, and a confidential client always has
   one.
5. **When an admin must enter a client.** `DiscoverOAuthClient` first sends the server one anonymous MCP
   initialize request, with no credential, through the same client as discovery (the URL policy dialer, no proxy,
   no redirect, the same limits). It passes the `WWW-Authenticate` headers of a 401 answer to the discovery of
   item 4 of the amendment for #1797, so a resource metadata URL that the server names only in its 401 is read.
   Without a 401, discovery reads the well-known URLs. It then applies `mcpsignin.ChooseClient` to the org's
   client of that issuer. It answers
   `ENTERED`, `CIMD`, `DCR`, `NEEDS_CLIENT` (no CIMD that the install can use and no DCR) or `NO_CLIENT_AUTH`, and
   `UNKNOWN` with the fixed reason of a failed discovery. It changes nothing, and a restore hold refuses it. When
   the Servers page refuses a server that asks each user to sign in, it calls it, says when an admin must enter
   a client, and links to the form with the issuer filled in.
   _(Changed 2026-12-18, #1857: the call shares the per-org limit of outward probes with the add-time check of a
   server, and each call that sends a request is audited; see the
   [amendment of 2026-12-18 for #1857](#amendment-2026-12-18-a-per-org-limit-on-outward-probes-1857).)_

**Prior art.** Read on 2026-12-10 at the commits named in "Upstream verification".

- LibreChat: the MCP server config takes `client_id` and `client_secret`. The admin config API stores the secret
  encrypted with a masked `client_secretPreview`, and the server view removes both before it sends the config.
- Grafana: the SSO settings API returns a stored `client_secret` as a fixed placeholder and keeps the stored
  value when the placeholder comes back. Its `SecretInput` shows "configured" with a "Reset" button in place of
  the value.

What Koinon does differently: it shows no preview and no placeholder, only that a secret is set; an empty field
keeps the secret; and the secret is sealed to the gateway key, so koinon-api cannot read it back at all.

## Amendment 2026-12-10: the sign-in flow (#1799)

Slice 3b (issue #1799) builds the sign-in flow in koinon-api, and the code exchange and DCR in koinon-gateway. It
settles these points that A2, A6, A7 and the amendment for #1796 left open. None changes a decision above. An
OAuth MCP server is still refused when it is added (`internal/mcpservers/diagnose.go`), until slice 9. So no
person can start a sign-in from the UI yet, and no agent uses one. `StartSignIn` is refused too, with the same
`INVALID_ARGUMENT` and text, and the callback answers `failed`. One setting of koinon-api controls the add and the
sign-in (`apiassembly.Settings.MCPSignIn`, off); slice 9 turns it on.

1. **The store function takes the ID of the sign-in.** The gateway seals each token with the binding of its row
   (A1.1), so it must know the row ID before the store. Migration 00138 replaces the function of the amendment
   for #1796 (item 4) with `mcp_sign_in_store(sign-in ID, flow, org, server, issuer, resource, access token,
   refresh token, expiry, scopes)`. For a server with no sign-in, the gateway uses a new UUIDv7. For a server
   with a sign-in, it reads the ID of that row (`GetMCPSignInIDOfServer`) and replaces its tokens. When the ID
   is not the ID of the row of the server, the function refuses with SQLSTATE `40001`, and the flow and the
   sign-in stay. The gateway then reads the ID again and tries once more. The other refusals are as before.
2. **The callback knows if `iss` is required.** RFC 9207 section 2.4 needs the metadata of the AS at the
   callback. koinon-api records `authorization_response_iss_parameter_supported` in the flow row
   (`iss_required`) when it starts the sign-in. A callback with no `iss` is refused when the flag is set. An `iss`
   that is present must equal the recorded issuer, also when the AS did not advertise it.
3. **The `state` and the claim.** The `state` is the org ID, a dot and 32 random bytes in base64url. The org
   part tells the callback where to look; the random part is the secret. The callback claims the flow in one
   UPDATE: it sets `claimed_at` on the unclaimed flow of that `state` and of the person of the session, and
   returns the row. Of two callbacks with the same `state`, only one gets the flow, so the gateway gets a code at
   most once from koinon-api. The flow of another person is not claimed, and it stays theirs. After the claim,
   every result deletes the flow: a refusal, a failure and a lost answer of the gateway (item 11). A successful
   store deletes it in the store function, which takes only a claimed flow (issue #1861). The claim is a column
   of its own (migration 00138), not a NULL `code_verifier`: a NULL verifier means that `keys forget` cleared
   it, and `keys verify` counts such flows (amendment for #1804, item 6). A claimed flow that is not deleted
   (koinon-api stopped) is never redeemed again; it expires and is deleted with the other expired flows. `keys
   verify` counts a flow as pending only when it is not expired and not claimed, and counts the claimed flows on
   their own.
4. **The callback.** koinon-api serves `GET /oauth/callback` outside the session middleware. It finds the person
   from the session cookie, checks that the person is still an admin of the org, claims the flow (item 3),
   checks the expiry and `iss`, then opens the PKCE verifier and hands the flow ID, the code and the verifier to
   the gateway. It
   sends the browser to `/mcp-servers?mcp_sign_in=<result>`. The results are `signed_in`, `signin`, `expired`,
   `denied`, `issuer_mismatch`, `revoked`, `refused` and `failed`. A result never quotes what the AS sent.
5. **The gateway chooses the client again.** The redeem call names only the flow. The gateway reads the AS
   metadata and its stored clients and runs `ChooseClient` itself. It takes the CIMD client ID from the redirect
   URI of the flow, so koinon-api and the gateway choose the same client.
6. **DCR.** The gateway sends its own RFC 7591 request, not `oauthex.RegisterClient` of go-sdk: that function
   drops the registration access token and quotes the response body, with the secret, in its errors. The
   request asks for `none` when the AS lists it, else `client_secret_basic`, else `client_secret_post`. The AS
   may answer with another of these three methods (RFC 7591 section 3.2.1), and the gateway keeps it. It refuses
   another method, and a secret that does not fit the method (a secret for `none`, no secret for the others):
   it never changes the method of a client by itself. The gateway stores the client with source `dcr`, through
   the function `mcp_oauth_client_store_dcr` only: koinon-api records the pending flow before it asks for a
   client, and the function stores a client only while that flow exists. When another copy stored a client for
   the issuer first, the gateway uses that one. koinon-api audits `mcp_oauth_client.register` (item 11).
7. **Tokens that are not stored are revoked.** When the store refuses the tokens (for example, the sign-in was
   revoked during the sign-in, or koinon-api deleted the flow after a lost answer), the gateway sends an RFC 7009 request for the refresh token and the access token
   when the AS has a revocation endpoint. A failed revocation is only logged, and the refusal stays as it is.
   Slice 7 still owns the revocation of a stored sign-in.
8. **What koinon-api sees.** A generated column `has_refresh_token` tells koinon-api whether the gateway holds a
   refresh token, without the token. The UI uses it for the park note of A2.2. The audit summary calls it
   `renewable`. `ListSignIns` returns the issuer, the person, the time, the expiry, the scopes, the status and
   this flag; never a token.
9. **The authorization URL** (A7). koinon-api builds it from the `authorization_endpoint` of the checked metadata
   only. It must be an `https` URL with a host, and no user information, fragment, space or backslash. The
   endpoint must not already hold one of the parameters that Koinon sets. The AS must list `code` in
   `response_types_supported`; a metadata document without that list is refused too, because RFC 8414 section
   2 requires it. A refused URL stores no flow. `StartSignIn` returns the issuer host with the URL,
   for the text "You are signing in at {issuer host}" before the redirect. The UI that starts a sign-in comes
   with slice 9.
10. **The UI text** (A2.2) is in the server list of each agent. The Servers page shows the result of the
    callback.
11. **Audit.** `mcp_sign_in.create` for a first sign-in to a server, `mcp_sign_in.replace` for a new sign-in
    that replaces one, and `mcp_oauth_client.register` for a DCR client. No event names a token, a code, a
    verifier, a client secret or a registration access token. The actor is the person who started the flow.
    The gateway stores and koinon-api audits, and the answer of the gateway can be lost after a store. So each
    store function writes the audit event of its row to `mcp_sign_in_pending_audits` (migration 00138), in the
    transaction of the store, with the flow ID, the person and the summaries before and after. koinon-api writes
    the event and deletes that row in one transaction, so each stored sign-in and each stored DCR client gets
    exactly one event. It finds the event of its own call by the flow ID, never by the server or the issuer, so
    it cannot take the sign-in of another person for its own.
    - After a success, koinon-api writes the event of the flow.
    - After a refusal with one of the fixed reasons of the gateway, nothing was stored, and koinon-api writes
      nothing.
    - After a lost answer (no answer, an answer that cannot be read, or the reason `failed`), koinon-api first
      deletes the flow. Each store function locks the flow row to its commit, so the delete waits for a store
      that is running, and a store after the delete finds no flow. The gateway then revokes the new tokens (item
      7) or leaves the new client unused at the AS. After the delete, koinon-api writes the event of the flow
      when there is one, and shows `signed_in` for a sign-in. Else it shows `failed`, and a failed start returns
      the refusal of the gateway.
    - An event that koinon-api did not write (it stopped, or the write failed) stays in the table. A periodic
      sweep of koinon-api writes these events, as the other sweepers do (the approval sweeper is the pattern),
      at the same interval (issue #1861). Each pass writes the events of every org that are older than two
      minutes, at most 100 for each org, each org in its own transaction. The database computes the age. An
      error in one org is logged, and the sweep goes on with the next org. Two sweeps at one time (more than
      one replica) write each event once. The sweep does not run in restore-hold. A start, a callback and a
      list write no left event. The delete of the flow and the audit write after a call to the gateway each
      have their own time limit, longer than the time limit of a store.
    From the token request (or the registration request) on, the gateway's work does not depend on the call of
    koinon-api, and the audit write does not depend on the browser.
12. **The token type.** The gateway takes only an answer whose `token_type` is `Bearer` (RFC 6749 section 5.1
    requires it). A missing `token_type` is refused; it is not taken as `Bearer`.
13. **The wiring.** koinon-gateway serves the redeem and register calls only when it has its database login
    and its keys; else they answer 501. koinon-api refuses a start with `UNAVAILABLE` when it has no sign-in
    call to the gateway, no KEK, or no active gateway key (A1.1: the gateway could not seal the tokens).

**Prior art.** Read on 2026-12-10 at the commits named in "Upstream verification".

- MCP TypeScript SDK (`packages/client/src/client/auth.ts`): `validateAuthorizationResponseIssuer` follows the
  table of RFC 9207. `startAuthorization` builds the URL from the metadata with `resource`, and
  `exchangeAuthorization` sends the code, the verifier, the redirect URI and `resource`. Koinon took these
  rules. Its `registerClient` puts the response body in its error; Koinon does not.
- go-sdk v1.9.0 (`auth/authorization_code.go`, `oauthex/dcr.go`): by default it refuses an `iss` that matches but
  that the AS did not advertise. Koinon accepts it, as the specification table does. It keeps registrations
  in memory and prefers `client_secret_post`. Koinon stores them, sealed, and follows A6.5.
- LibreChat (`packages/api/src/mcp/oauth/callback.ts`, `handler.ts`): the flow is bound to the user, and the
  callback claims it once. Koinon binds the flow to the person's session and claims it in one UPDATE.

What Koinon does differently: the browser part and the token part run in two processes. koinon-api never holds
a token, a client secret or a registration access token; the gateway gets the flow ID, the code and the
verifier, and reads every other input itself.

## Amendment 2026-12-14: delivery and refresh in the gateway (#1800)

Slice 4 (issue #1800) builds the delivery and the refresh of sign-in tokens in koinon-gateway (A1.5, A1.6). It
settles these points that A1.5, A1.6 and A10 left open. It adds to A1.5 (the State names the server of a target)
and to the store function of the amendment for #1796, item 4 (a last argument, the client ID); the markers there
point here. It changes no other decision above. An OAuth MCP server is still refused when it is added
(`internal/mcpservers/diagnose.go`), until slice 9, so no agent uses a sign-in yet.

1. **How the gateway finds the sign-in of a target.** The State names the org and the server of an org's target
   (`MCPTarget.org_id` and `server_id`, two UUIDs, no secret). A target with these IDs and no static credential
   gets the token of the server's sign-in (`mcpgateway.SignInCredentials`, `mcpsignin.Delivery`). A server with no
   sign-in gets no credential, as before. A platform, ask or built-in target has no IDs and never gets a sign-in
   token. The sign-in still does not go through the State (A1.5): only the IDs do.
2. **The client of a refresh.** The authorization server checks that a refresh token was issued to the client that
   sends it (RFC 6749 section 6). The pending flow names the CIMD client by its redirect URI, and the flow is gone
   after the store. So the sign-in row records the client ID of the token request (`mcp_sign_ins.client_id`, not a
   secret), and `mcp_sign_in_store` takes it as its last argument. A refresh uses the org's client of the issuer
   when it has that client ID, with its method and its secret; else, for a CIMD client ID of an install, a public
   client (`none`). Another client ID (an admin replaced the client) makes the sign-in `needs_sign_in`.
3. **When the gateway refreshes.** When less than 5 minutes remain before `expires_at` (section 3). A sign-in with
   no expiry is not refreshed before a 401. While another copy holds the lease, a copy serves its current token if
   that token has not expired, and else waits for the lease: it reads the row every 250 ms, at most for the lease
   and the token request (30 s and 10 s). The lease keeps the refresh to one across all copies. Inside one copy, the
   requests of a sign-in also share one refresh, which saves reads of the row; a refresh after a 401 does not share a
   refresh that may serve the current token.
   **What the lease covers.** The copy reads the metadata of the AS and the client before it takes the lease, so the
   lease covers only the token request and the write. The token request has a time limit of 10 s and less than
   three quarters of the lease. The lease UPDATE matches only the refresh version whose refresh token the copy
   opened, so a copy never sends the refresh token of a newer sign-in.
   **The resource of each row.** Every token that the delivery gives comes from a row whose stored `resource` is
   the URL of the target of the call. The check runs on each row that the delivery reads: the first read, the
   tokens that it opens, the rows that it reads again after the metadata, the client and the lease wait, and the
   row after a refresh that was not stored. A row with another `resource` gives the clean error and no token. A
   refresh in this copy serves only the calls for the URL that its row was read for.
4. **The refresh request** goes through the client of `mcpsignin.NewHTTPClient` (the URL policy, no proxy, no
   redirect), to the token endpoint of the checked metadata of the stored issuer, with `resource` (RFC 8707). A new
   refresh token replaces the stored one; an answer without one keeps it. An answer without `expires_in` stores no
   expiry: the expiry of the old token is not kept, and the new token is renewed on a 401 (item 7), as golang/oauth2
   and Spring Security treat a token with no expiry. Only a `Bearer` answer is taken. No error
   or log line quotes the answer.
5. **What ends a sign-in.** `invalid_grant`, a changed server URL, a changed client, and an expired access token
   with no refresh token set the sign-in `needs_sign_in`, with a fixed last error. The tokens stay in the row until a
   sign-in again replaces them or koinon-api deletes the row (A4). A network error or another error answer of the
   AS does not change the status: the copy gives the lease back, serves a token that has not expired, and else gives
   the clean error.
6. **The clean error** (check 3). A sign-in that cannot be used gives the agent a tool error whose text starts with
   `authorization_required:` and a fixed detail. Nothing goes upstream. The audit row has the outcome
   `upstream_error` and the verdict `authorization_required`; slice 5 parks the run on it.
7. **A 401.** The copy reads the row again. A newer token that another copy stored is used for one retry. Else the
   copy refreshes under the lease and retries once. A 401 to the retry gives the clean error, with no third request.
   The retry sends the same request body again, so it is sent only when the request can be read again.
   _(Changed: a 401 to the retry also makes the sign-in `needs_sign_in`, and a 403 `insufficient_scope` gives the
   clean error with no retry. See the [amendment of 2026-12-14 for #1801](#amendment-2026-12-14-park-a-run-on-a-sign-in-and-resume-it-1801).)_
8. **Cost.** Each upstream request to an org's server with no static credential reads the small state of its
   sign-in from Postgres, also for a server with no sign-in (A1.5). The guard of an org target already needs the
   database, so an outage of the database already stops these calls.
9. **Scrub and metrics.** The scrub records the access token and the refresh token each time a copy opens or
   refreshes them, in the texts of the org (A5.6). The counter `koinon_gateway_mcp_sign_in_refreshes_total` has one
   label, `outcome`: `ok`, `invalid_grant`, `error`, `not_stored` or `client_changed` (ADR 0023).
10. **The lease holder** is the pod name and a random boot nonce, so a restarted pod does not take the lease of its
   earlier run for its own.

**Prior art.** Read on 2026-12-14 in the source repositories.

- LibreChat (`packages/api/src/mcp/oauth/tokens.ts` at `e431522`): an in-process map of refreshes in flight, and a
  lease across replicas of twice the 60 s limit of the request, with no heartbeat. A copy that waits reads the row
  every 250 ms, for 15 s by default, and takes the token of the other copy. The refresh uses the client stored
  with the token. On `invalid_grant` it asks for a new sign-in; a refresh that it cannot store is dropped, not
  revoked.
- MCP TypeScript SDK (`packages/client/src/client/auth.ts`, `streamableHttp.ts` at `afbf9de`) and go-sdk v1.9.1
  (`mcp/streamable.go`): on a 401 they authorize again and retry once; a second 401 is an error.
- `golang.org/x/oauth2` (`token.go`, `oauth2.go` at `0f01e82`): a refresh 10 s before the expiry, one lock in one
  process, and no refresh for a token without an expiry. Spring Security (`RefreshTokenOAuth2AuthorizedClientProvider`
  at `2d74e6b`): 60 s before the expiry, with the client registration stored with the token; `invalid_grant`
  removes the authorized client.

What Koinon does differently: it refreshes 5 minutes before the expiry (section 3), the lease is in Postgres so
every copy shares it, and new tokens that a copy cannot store are revoked (A1.6).

## Amendment 2026-12-14: revocation and delete (#1803)

Slice 7 (issue #1803) builds A4 and the flag of a signer who left the org (section 4). It settles these points that
A4 left open. It changes no decision above. An OAuth MCP server is still refused when it is added, until slice 9.

1. **The call.** koinon-api sets the row `revoked`, then sends `POST /sign-in/revoke` (the sign-in listener of slice
   3a) with the org and the ID of the sign-in. The gateway revokes only a row in status `revoked`. It does not take
   the lease. It opens the stored tokens and sends an RFC 7009 request for the refresh token, then for the access
   token, each with `token_type_hint`, as the client that the sign-in stored (the amendment for #1800, item 2), to
   the `revocation_endpoint` of the checked metadata of the stored issuer. The request goes through the client of
   `mcpsignin.NewHTTPClient`. It sends both requests also after a failure, because Koinon does not try again. It
   deletes nothing. It refuses a row that is not `revoked` (409), a sign-in that does not exist (404), and a call
   that names no sign-in (400).
2. **The result** is one of `revoked`, `no_endpoint`, `unreachable` or `error_response`, never a token or a text of
   the AS. `revoked` means that the AS answered 200 to each request, or that the row held no token; else the
   result is the class of the first failure. A token that does not open, or a client that cannot be found, is `unreachable`. When
   koinon-api gets no answer of the gateway within 90 s, or it has no sign-in listener, the result is
   `gateway_unavailable` (A4.3). The client of the revocation call has the same 90 s limit; the other sign-in calls
   keep theirs.
3. **The delete.** In one transaction, koinon-api deletes the row and writes the audit event
   `mcp_sign_in.revoke`, with the summary of the sign-in before and the result after. When the result is not
   `revoked`, the same transaction writes `mcp_sign_in.revocation_failed` (the server, the issuer and the reason
   class) and a warning row. When another revocation deleted the row first, this one writes nothing.
4. **The warning.** A table `mcp_sign_in_revocation_warnings` keeps the server ID and name, the issuer, the reason
   class, who removed the sign-in and when; no token. `ListSignIns` returns the warnings with the text of A4.3, and
   `RevokeSignIn` and `DeleteServer` return the warning of their own revocation. The Servers page shows each
   warning until an admin dismisses it (`DismissRevocationWarning`, audit event
   `mcp_sign_in.revocation_warning.dismiss`).
5. **Who removes a sign-in.** An org admin with `RevokeSignIn`, from the sign-in section of the server page. A row
   in status `revoked` that koinon-api did not delete (it stopped) shows there too, and a second revoke removes it.
   `DeleteServer` first checks that the server can be deleted, then revokes its sign-in, because the delete of the
   server removes the row with it. The command `koinon-api keys revoke-sign-ins` (all orgs, or `--org`) is the
   "revoke all sign-ins" step of the compromise runbook. It needs the database and the sign-in listener of
   koinon-gateway. Before it changes a sign-in, it sends one call that names no sign-in and stops unless the
   listener refuses it with 400: so a wrong URL or key changes no sign-in. It prints the provider to revoke at by
   hand after each failure.
6. **A signer who left the org.** `ListSignIns` sets `signer_left` when the person who signed in is no longer a
   member of the org, or their user is gone. The Servers page and the server page flag it. The sign-in is not
   revoked: an admin decides.
7. **The races** (A4.1). A refresh in flight cannot store its tokens after the row is `revoked`, and it revokes them
   (A1.6). A sign-in that completes during the revocation is refused by the store function, and the gateway revokes
   its new tokens (the amendment for #1799, item 7). In both cases no token is left stored once the row is deleted.

**Prior art.** Read on 2026-12-14 in the source repositories.

- Docker MCP Gateway (`pkg/oauth/revoke.go`, `pkg/oauth/manager.go` at `4b5180c`): RFC 7009 for the refresh token,
  then the access token, with `token_type_hint`; it stops at the first failure and keeps the local token so that the
  user can try again.
- LibreChat (`packages/api/src/mcp/oauth/cleanup.ts` at `e431522`): it revokes the access token, then the refresh
  token, always clears the local state, and logs a failure. Its strict mode reports the grants that may still be
  valid. A server delete cleans up the tokens of every user of that server.
- Mattermost Agents plugin (`mcp/oauth_revoke.go` at `f30bb00`): it revokes the refresh token only (RFC 7009
  section 2.1 lets that end the access tokens), always deletes the local grant, and logs a warning.

What Koinon does differently: the local copy is always deleted, as LibreChat and Mattermost do; a failed revocation
is a durable audit event and a warning that stays on the Servers page until an admin dismisses it, where the other
products write only a log line.

## Amendment 2026-12-14: client authentication with private_key_jwt (#1806)

Issue #1806 adds `private_key_jwt` (RFC 7523, OpenID Connect Core section 9) as a client authentication method of
the token, refresh and revocation requests of the gateway. The maintainer decided items 1, 2 and 4 on 2026-12-14. It
changes section 3 ("Client identity", item 2: the install's JWKS) and A6.5 (markers there). An OAuth MCP server is
still refused when it is added, until slice 9.

1. **Which clients.** An admin-entered client whose method is `private_key_jwt`, and a client that the gateway
   registers by DCR when it asks for `private_key_jwt` (item 5). The client metadata document stays a public client
   (`token_endpoint_auth_method: none`): a CIMD sign-in does not change.
2. **The keys.** The client assertions are signed with keys of the passport key machinery of ADR 0073 P1: the same
   table, the sealing to the gateway key, the states and the rotation, with a `purpose` column (`passport` or
   `client_assertion`). Each purpose has its own `current` and `next` key and its own rotation; a key never changes
   its purpose and never signs a token of the other purpose (RFC 8725 section 3.12). The passport key source and the
   JWK set at `/.well-known/jwks.json` read only `passport` keys. The emergency rotation (ADR 0073 P1.9) revokes the
   published keys of both purposes, because a leaked gateway key opens both.
3. **Where the public keys are.** Not in `/.well-known/jwks.json`. koinon-api serves the published client-assertion
   keys (`next`, `current` and `previous`) at `/oauth/client-jwks.json` under the origin of `publicUrl`, without a
   session, only when that origin is `https`. A DCR registration names that URL as its `jwks_uri`. The OAuth clients
   page shows the URL for an admin-entered client. For an AS that takes only an inline `jwks`, an admin copies the set
   from that URL, and must copy it again after a rotation.
4. **The assertion.** A compact JWS signed with ES256, with the claims `iss` and `sub` (the client ID), `aud`, `jti`
   (128 random bits), `iat` and `exp` (60 s after `iat`). The builder takes the audience, the `typ` and the algorithm
   as inputs.
   - **The audience.** A DCR client sends the issuer of the AS as `aud`, one string, with the header
     `typ: client-authentication+jwt` (RFC 10070, OpenID Connect Core, FAPI 2.0). An admin-entered client has one
     stored setting, `mcp_oauth_clients.assertion_audience`: `issuer` (the default, as for DCR) or `token_endpoint`,
     for servers that want the token endpoint URL. With `token_endpoint`, `aud` is the token endpoint URL, the header
     has no `typ`, and the gateway sends no request when the token endpoint does not have the origin (scheme, host
     and port) of the issuer. `aud` is never an array: some servers refuse one.
   - **The algorithm.** ES256 only; the algorithm check of the key table stays. When the AS lists
     `token_endpoint_auth_signing_alg_values_supported` and ES256 is not in the list, the sign-in does not start and a
     request of a stored client is not sent, with a message that names the cause. An RSA algorithm is #1931.
     _(Changed 2026-12-15, #1931: an admin-entered client can sign with an RSA key, PS256 or RS256. See the
     [amendment of 2026-12-15 for #1931](#amendment-2026-12-15-rsa-client-assertion-keys-1931).)_
5. **DCR.** The gateway asks for `none` when the AS lists it, else `private_key_jwt` when the AS lists it and the
   install has an `https` `publicUrl` (the `jwks_uri` of item 3), else `client_secret_basic`, else
   `client_secret_post`. A key-based method comes before a shared secret: no secret is stored.
6. **The requests.** The token request, the refresh and the RFC 7009 revocation send `client_id`,
   `client_assertion_type` (`urn:ietf:params:oauth:client-assertion-type:jwt-bearer`) and a new assertion for each
   request. With no `current` client-assertion key, the gateway sends no request for such a client and the sign-in
   step fails with the fixed reason `no_client`, as it does for a token endpoint on another origin and a server
   without ES256: no request went out, so the reason does not name the AS. A refresh or a revocation checks again
   that the AS lists `private_key_jwt`. The revocation request uses the audience and the algorithm checks of the
   token request; Koinon does not read the `revocation_endpoint_auth_*` lists of RFC 8414. A DCR answer for
   `private_key_jwt` that names a signing algorithm other than ES256 is refused. `golang.org/x/oauth2` has no
   `private_key_jwt`, so the gateway adds `client_assertion_type` and `client_assertion` to the form itself.
7. **One org for each client (maintainer decision 2026-12-15).** An OAuth client's issuer and client ID belong to one
   org. A client registration is one org's: the authorization server gave the client ID to that org, and a sign-in
   with it acts for that org. The constraint `mcp_oauth_clients_issuer_client_id` is unique over the issuer and the
   client ID, for every source. An admin of another org cannot enter or replace a client with that pair: the API
   answers `AlreadyExists` with the rule, and the OAuth clients page shows it. An org replaces its own client as
   before. The gateway does not store a DCR client whose pair another org holds, and the sign-in step fails. The
   client-assertion key stays one key of the install (item 2).

**Prior art.** Read on 2026-12-14 in the source repositories and the specifications.

- MCP TypeScript SDK (`packages/client/src/client/auth.ts` at `afbf9de`): `private_key_jwt` with an audience that each
  client sets, the issuer by default.
- oauth4webapi, Spring Security (`NimbusJwtClientAuthenticationParametersConverter`) and Authlib
  (`PrivateKeyJWT`): the token endpoint URL as the audience.
- Keycloak (the identity broker): one setting for each provider that chooses the audience of its client assertions.

What Koinon does differently: the issuer is the default and the only audience of a DCR client, as RFC 10070 asks;
the token endpoint is a setting of an admin-entered client, and only on the origin of the issuer.

## Amendment 2026-12-14: park a run on a sign-in, and resume it (#1801)

Slice 5 (issue #1801) builds the park of A3.1 and check 3 for Koinon's MCP path. It settles these points that A3.1
left open; it changes the 401 rule of the amendment for #1800, item 7 (a marker there), and ADR 0030 (the
transition starting to parked; a marker there). The trigger hold of A3.2 is slice 6. An OAuth MCP server is still
refused when it is added, until slice 9.

1. **Which sign-in parks a run.** An org sign-in row that exists and is not `active` (`needs_sign_in`, `lost` or
   `revoked`), of a server that the agent may use (`agent_mcp_servers`) and that an admin did not disable. A server
   with no sign-in row does not park a run yet: nothing in the schema says that a server needs a sign-in. It parks
   once slice 9 adds that mark (maintainer decision 2026-12-14).
   _(Changed: slice 9 adds the mark `mcp_servers.sign_in_required`, and a marked server with no org sign-in parks a
   run. See the [amendment of 2026-12-15 for #1805](#amendment-2026-12-15-stage-a-e2e-and-turn-on-1805), item 3.)_
2. **Before the sandbox.** koinon-agentd checks the sign-ins after the check of the code-host credential and before
   the waits for the model and the sandbox. The run parks from `starting`; `runs_check_transition` allows starting
   to parked.
3. **During the run.** The MCP path does not know the run of a call made with an agent key, so the gateway does not
   park the run itself. It makes the sign-in `needs_sign_in` when the server refuses the token for good: a 401 to
   the token after the re-read and a refresh (item 7 of the amendment for #1800), or a 403 with the bearer error
   `insufficient_scope` (RFC 6750 section 3.1; no retry, the fixed detail "the MCP server asked for more scope than
   the sign-in has"). It changes only the sign-in row, refresh version and resource of the refused token, so a newer
   sign-in, or a sign-in made again after a delete, stays `active`. koinon-agentd marks a turn in which a tool update holds the clean error
   (`authorization_required: `). At the end of that turn, under the run's row lock, the run parks when a stored
   sign-in of item 1 is not `active`. Both parks read the sign-ins again in the transaction of the park, with their
   rows locked `FOR SHARE`: a sign-in that the gateway stores at the same time waits for the park, and its resume
   (item 6) sees the run. When the sign-in was renewed between the check and the park, a starting run goes back to
   the queue instead. The text is only a hint: the park follows the stored state, so a server that
   sends that text does not park a run. An open approval or question parks the run first; the run meets the sign-in
   again after it resumes.
4. **What the park records.** `runs.park_mcp_server_id` names the server (its delete sets it NULL). The run event
   `run.parked` and the task event name the server and the status of the sign-in. The task moves to input-required.
   The park expires after 7 days, as an approval park: the approvals sweep cancels the run with the reason
   `sign_in_expired` and moves the task back to To do.
5. **"Sign in again".** The org's owners and admins get the notification `mcp.sign_in_required`, once for each
   failure of a sign-in (deduped on the sign-in and its refresh version). `ListSignIns` gives the servers that parked
   runs wait for, from the runs (`ListSignInsResponse.waits`: the number of runs and since when), so a server whose
   sign-in a revoke deleted is still named; the inbox shows admins a "Sign in again" item for each, with a link to
   the server page. The person who created the task sees the task
   waiting, as for an approval.
6. **Resume.** When koinon-api writes the audit event of a stored sign-in (also for an event that a lost answer left,
   in the periodic sweep), it resolves the runs parked on its server in the same transaction, while the sign-in is `active`.
   The delete of the server resolves them too. The approvals sweep also resolves a run whose server has an `active`
   sign-in, or that an admin disabled, its Secret removed or a delete took: a resume is not lost when koinon-api
   stopped before the audit event. A run that parked before its first prompt gets the task as its
   prompt; a run that parked during a turn gets a note that names the server and asks the agent to call its tools
   again. A run whose sign-in still cannot be used parks again at the check before the sandbox.
7. **Not in this slice.** A run parked on a server that the agent then loses its grant to waits until a sign-in, the
   delete of the server or its expiry. _(Changed: the sweep also resumes it. See the
   [amendment of 2026-12-14 for #1802](#amendment-2026-12-14-hold-a-trigger-whose-run-parked-on-a-sign-in-1802),
   item 4.)_ A turn whose calls were refused for several servers parks on the first of them
   by name; the run meets the others when it resumes. The hold of the trigger that started a parked run is slice 6.

**Prior art.** Read on 2026-12-14.

- LibreChat (the MCP documentation, `oauthPrompt`): on a token that the server refuses during a session it refreshes
  and reconnects once, then asks the person to sign in, at the start of a turn (`on_start`) or at the first call of
  a tool of the server (`on_use`).
- The MCP specification (2026-07-28, "Scope challenge handling") and the step-up write-ups of WunderGraph and Clerk:
  a 403 `insufficient_scope` asks the client to authorize again with more scope; the token itself stays good.
- Temporal ("Authentication is a long-running Workflow" and the human-in-the-loop cookbook): a step that waits for a
  person is durable state with a time limit, not a failure, and a signal resumes it.

What Koinon does differently: no person is in the chat of an unattended run, so the run parks with a time limit and
the org's admins sign in; a sign-in or the delete of the server resumes it.

## Amendment 2026-12-14: hold a trigger whose run parked on a sign-in (#1802)

Slice 6 (issue #1802) builds the hold of A3.2, the releases of A3.3, the audit events of A3.5 and "Run now" of A3.6.
It settles these points that A3 left open. It changes item 7 of the amendment for #1801 (a marker there); ADR 0066
and ADR 0072 have markers from the amendment of 2026-12-09.

1. **What holds a trigger.** A run that parks on a sign-in (both parks of the amendment for #1801) holds its trigger
   in the transaction of the park, when the run's origin is `scheduled` and a trigger created its task
   (`tasks.created_by_trigger_id`). "Run now" also starts a run of origin `scheduled`, so its park holds the trigger
   too. A direct message is an interactive run and holds nothing (A3.4). The hold row
   (`trigger_sign_in_holds`) names the org, the trigger (`triggers.UUID` of the agent and the trigger ID), the agent,
   the server, when the hold began and the number of skipped due times. The org and the trigger are its key: the
   first park holds the trigger, and a later park keeps that hold. The audit event `agent.trigger.hold` names the
   trigger and the server.
2. **A held due time.** `services.CreateTriggeredTask` reads the hold `FOR UPDATE` inside the `durable.Once` claim of
   the due time. For a held trigger it adds one to the count and records the effect `held`; it creates no task and
   no run, and returns `ErrTriggerHeld`. The fire of the schedule treats that as a permanent skip. A replay of the
   due time finds the effect `held` again, also after a release, so a release fires nothing that the hold skipped.
3. **Run now.** For a manual fire, `CreateTriggeredTask` reads the hold before the claim. The hold ends when the
   sweep of item 4 would end it: the org sign-in of the server is `active`, the server is disabled or removed, or
   the agent may not use it. Then "Run now" fires, and the audit event names the person and the reason `run_now`.
   Otherwise "Run now" is refused with `FailedPrecondition` and creates no task, and the hold stays. The error
   carries the refusal reason `AUTHORIZATION_REQUIRED` (a new value of `koinon.refusal.v1.Reason`, add-only) and a
   `google.rpc.ResourceInfo` with the server's ID and name, so the UI links to the server's page ("Sign in again").
   The REST API gives 409 with the same reason. The workflow of "Run now" carries the server as data.
4. **Releases.** Each release writes the audit event `agent.trigger.hold_release`, with the trigger, the server, the
   skipped count and the reason:
   - `sign_in`: a stored sign-in to the server (the resume of the amendment for #1801, item 6).
   - `server_deleted`: the delete of the server. The foreign key also deletes the row.
   - `sweep`: the approvals sweep, when the sign-in is `active`, the server is disabled or removed, or the agent lost
     its grant (`agent_mcp_servers`). The sweep also resumes a run parked on a server that the agent lost its grant
     to.
   - `left_version`: the activation of a version releases the holds of the agent's triggers that are not in it, in
     its transaction. The archive of the agent releases all of its holds. The sweep does the same check as a
     backstop. An active version whose config does not parse releases nothing. An agent that goes back to draft
     keeps its holds; the next activation checks them.
   - `by_hand`: `ReleaseAgentTriggerHold`, admins and owners. The next due time fires, and its run checks the
     sign-in again.
   - `run_now`: item 3.
5. **What people see.** `ListAgentTriggerHolds` (admins and owners) gives the held triggers of the agent's active
   version with the server and the skipped count; the trigger list shows each hold with a link to the server and a
   "Release hold" button. `ListSignInsResponse.waits` also gives the servers that held triggers wait for, with the
   agent, the trigger and the skipped count (`SignInWait.held_triggers`). The "Sign in again" item names them, also
   when no run waits.
6. **Not in this slice.** Event triggers do not ship yet (A3.4). The REST API has no call to release a hold. The
   workflow ID of "Run now" names the trigger and the second, so a second press in the same second gets the result
   of the first, also a refusal.

**Prior art.** Read on 2026-12-14.

- Kubernetes CronJob (`.spec.suspend`): a suspended CronJob starts no Jobs, and the runs it skips count as missed.
  On resume without `startingDeadlineSeconds`, the missed runs start at once.
- Temporal Schedules (pause, `catchupWindow`): a paused schedule takes no actions, but a person can still trigger
  one by hand; missed actions inside the catch-up window can run late.
- Apache Airflow (a paused DAG, `catchup`): with `catchup=False`, a DAG that is enabled again does not backfill the
  missed runs, but it creates one run for the latest interval.

What Koinon does differently: a hold is not a pause that a person sets. It begins when a run parks and ends with the
sign-in, so the skipped due times never run late; the count tells a person what did not run. "Run now" checks the
sign-in first, so a manual fire does not park another run.

## Amendment 2026-12-15: stage A e2e and turn-on (#1805)

Slices 9 and 10 (issue #1805) turn MCP sign-in on for an install that asks for it, and add the stage A e2e of A10,
the merge gate of decision 2.4. They settle these points. Item 3 changes item 1 of the amendment for #1801 (a
marker there); ADR 0057 items 2 and 5 have markers.

1. **The switch.** MCP sign-in is off by default (maintainer decision 2026-12-15). The chart value
   `api.mcpSignIn.enabled` sets `--mcp-signin` on koinon-api (`apiassembly.Settings.MCPSignIn`), the one switch of
   the add of a server that asks for a sign-in and of the start and the callback of a sign-in. The render fails
   without an https public URL (the callback is `<publicUrl>/oauth/callback`), and koinon-api refuses
   `--mcp-signin` without the sign-in listener of koinon-gateway. While it is off, such a server is refused when it
   is added, and the text names the chart value. A later slice can change the default.
2. **The trust of the authorization servers.** `api.mcpSignIn.caBundle` is a PEM bundle in a ConfigMap. koinon-api
   (`--mcp-signin-ca-file`) and koinon-gateway (`--signin-ca-file`) add it to the system roots of their calls to
   authorization servers: discovery in koinon-api; the code exchange, the registration, the refresh and the
   revocation in koinon-gateway. Public certificates only. The CA bundle of an MCP server stays the trust of that
   server only (ADR 0057). A file without a certificate stops the start, and the render fails first.
3. **The mark of a server that asks for a sign-in.** The add-time check (`mcpservers.OAuthInspect`) stores
   `sign_in_required` when the server answers 401 with the protected resource metadata (RFC 9728), and checks it
   again when the URL, transport or TLS trust changes. `Server.sign_in_required` gives it to the UI. A run of an
   agent that may use a marked server with no org sign-in parks before its sandbox, as on a sign-in that is not
   active: the status in the run event is `missing`, and the notification is sent once for the server. The query
   locks the server rows `FOR SHARE`; a sign-in that is stored at the same time is a new row, so its resume can
   miss the park, and the approvals sweep then resumes the run (the server has an active sign-in). A server that a
   Secret declares is not marked: the add-time check does not run for it.
4. **The UI.** The Servers page shows "Needs sign-in" for a marked server whose org sign-in is not active. The
   server page has "Sign in" (or "Sign in again"): it calls `StartSignIn`, says "You are signing in at {issuer
   host}" (A2.2), and links to the authorization URL. The browser comes back to the callback, which sends it on to
   the Servers page with the result.
5. **The stage A e2e** (`test/e2e/mcp_signin_test.go`, after the quickstart's time check, label `mcp-sign-in`).
   The fake MCP server (`cmd/koinon-fakemcp`) serves `/oauth-mcp` behind the bearer tokens of a fake authorization
   server at `/as` of the same host (`internal/testing/fakeoauth`), on the run CA, which the kind values give to
   `api.mcpSignIn.caBundle` with an https public URL. The driver follows the authorization server as a browser
   would and calls the callback with the session of the admin. It covers the 401 discovery at add time, a refused
   callback with another `iss`, DCR and S256 PKCE, the code exchange in koinon-gateway, the token on the calls of
   the prober and the agent, a refresh with rotation that runs once for five concurrent calls after the access
   tokens end, the 403 `insufficient_scope` (the clean error, `needs_sign_in`, and a new sign-in with the larger
   scope), and a token for another resource that the server refuses (the clean error after one refresh). The
   delete of the server revokes the sign-in at the authorization server.
6. **Not in this slice.** The secret-keys runbook (the compromise step, `koinon-api keys revoke-sign-ins`) and the
   quickstart page are in the docs site (ADR 0108). During a run, a marked server with no sign-in gets no token,
   and its 401 reaches the agent as an error of the server, not as the clean error: the check before the sandbox
   parks such a run first.

**Prior art.** Read on 2026-12-15.

- Claude connectors (help center, "custom connectors"): an Owner adds a remote MCP server for the organization,
  and each member clicks "Connect" to sign in through the OAuth flow of the server before they use it.
- LibreChat (MCP documentation): a server that needs OAuth is saved disconnected and shows so until a person
  authenticates once from the chat or the server panel.
- VS Code (MCP documentation and issues): a 401 from the server starts dynamic client registration, and the
  person is asked to authenticate and to open the URL of the authorization server.

What Koinon does differently: the sign-in is for the org, not for each user, so an admin signs in once on the
server page; until then the server shows "Needs sign-in", and the runs of agents that use it wait instead of
failing.

## Amendment 2026-12-15: RSA client-assertion keys (#1931)

Issue #1931 lets an admin-entered `private_key_jwt` client sign its client assertions with an RSA key, for
authorization servers that accept no EC key, such as Auth0 and Microsoft Entra ID. It changes item 4 of the
[amendment of 2026-12-14 for #1806](#amendment-2026-12-14-client-authentication-with-private_key_jwt-1806) (marker
there). Keys that an admin brings from outside are not in scope.

1. **The keys.** The gateway makes RSA keys of 2048 bits in the passport key machinery of ADR 0073 P1, with the
   purpose `client_assertion`: the same table, the sealing to the gateway key, the states and the rotation. Each pair
   of purpose and algorithm has its own `current` and `next` key and its own rotation, so there are three
   client-assertion keys: ES256, PS256 and RS256. One key signs with exactly one algorithm (RFC 8725 section 3.1), so
   the PS256 key and the RS256 key are different keys. The private key never leaves the gateway.
2. **The key check.** A new migration replaces the algorithm check of the key table: a `passport` key is ES256; a
   `client_assertion` key is ES256, PS256 or RS256. The public JWK of an RSA key has `kty: RSA`, its `alg`, `use: sig`
   and a modulus of at least 2048 bits (RFC 7518 sections 3.3 and 3.5). The gateway code checks the purpose and the
   algorithm again before it makes or opens a key: a passport key is never an RSA key.
3. **The certificate.** When the gateway makes an RSA key, it also makes a self-signed X.509 certificate for that
   key, because only the gateway holds the private key. The certificate has the subject `O=Koinon, CN=<kid>`, is valid
   for 365 days, has the key usage `digitalSignature` and the extended key usage `clientAuth`, and is not a CA. It is
   signed with the algorithm of the key (RSASSA-PSS with SHA-256 for PS256, PKCS #1 v1.5 with SHA-256 for RS256). The
   certificate is public, is stored with the key and never changes. A key rotates every 30 days, before its
   certificate expires.
4. **The admin's choice.** An admin-entered client has one stored setting, `mcp_oauth_clients.assertion_key`: `ec`
   (the default) or `rsa`; `rsa` is only for the method `private_key_jwt`. A DCR client always uses the EC key.
5. **The algorithm.** For an `rsa` client the gateway signs with PS256. It signs with RS256 only when the AS lists
   `token_endpoint_auth_signing_alg_values_supported` with RS256 and without PS256. When the AS lists no algorithms,
   it signs with PS256. When the list has neither, the sign-in does not start and a request of a stored client is not
   sent, with a message that names the cause, as for an `ec` client without ES256.
6. **The assertion.** The claims of item 4 of #1806 do not change. The header of an RSA assertion has `alg`, the `typ`
   of item 4, and `x5t#S256`: the base64url SHA-256 thumbprint of the DER certificate (RFC 7515 section 4.1.8). It has
   no `kid`, because Auth0 makes its own key ID for an uploaded credential.
7. **Where the public keys are.** Not in `/oauth/client-jwks.json`, which keeps the EC keys only. The OAuth clients
   page lists the published RSA keys (`next`, `current` and `previous`) and the admin downloads each as a PEM public
   key (for Auth0) or as the certificate (for Entra ID). The admin uploads the key again after a rotation, and in
   Auth0 chooses PS256 as the algorithm of the credential.
   _(Changed 2026-12-17, #1964: the page shows when each key was made and when the next key becomes current, and tells
   the admin to upload the next key. See the
   [amendment of 2026-12-17 for #1964](#amendment-2026-12-17-the-upload-of-the-next-rsa-key-1964).)_

**Prior art.** Read on 2026-12-15 at the commits named in "Upstream verification".

- Microsoft Entra ID (`certificate-credentials.md`): the client assertion header has `alg` ("Should be PS256"),
  `typ` and `x5t#S256`, with PSS padding. `howto-create-self-signed-certificate.md`: Entra ID supports only RSA keys,
  2048 bits are recommended, and a self-signed certificate is valid for one year.
- Auth0 (the Terraform provider, `resource_credentials_schema.go`): a credential is a PEM (a public key or an X.509
  certificate) with one algorithm, RS256, RS384 or PS256 (RS256 by default), and a key ID that Auth0 makes.
- Spring Security (`NimbusJwtClientAuthenticationParametersConverter`): the algorithm comes from the `alg` of the
  JWK, else RS256 for an RSA key and ES256 for an EC key. oauth4webapi (`PrivateKeyJwt`): the algorithm comes from the
  key (RSA-PSS gives PS256, RSASSA-PKCS1-v1_5 gives RS256).

What Koinon does differently: the libraries take one key and its one algorithm. Koinon holds a PS256 key and an RS256
key and picks one for each AS from its algorithm list, PS256 first, because Entra ID asks for PS256.

## Amendment 2026-12-16: the delete of a DCR client (#1856)

Issue #1856 lets an org admin remove a DCR client that the authorization server no longer takes, for example
because the server expired or deleted it, or because the public URL of Koinon and with it the redirect URI changed.
It adds to item 1 of the [amendment of 2026-12-10 for #1827](#amendment-2026-12-10-the-oauth-client-api-1827):
`DeleteOAuthClient` already deletes a client of either source. A new registration that the authorization server
asks for by itself is not in scope.

1. **A new registration.** The next sign-in at the issuer of a deleted DCR client registers a new client by DCR, as a
   first sign-in does. There is no other call to force a new registration: the admin deletes the client.
2. **The delete at the authorization server.** Before koinon-api deletes a DCR client, it asks the gateway to delete
   the client at its authorization server (RFC 7592 section 2.3), through a new call of the sign-in listener,
   `/sign-in/deregister`, with the org and the row ID. Only the gateway opens the registration access token. The
   gateway reads the row, refuses a client that an admin entered, and sends a `DELETE` to the client configuration
   endpoint with the registration access token as a bearer token. It sends nothing when the server gave no
   registration access token or no `https` client configuration endpoint at the registration. The request uses the
   URL policy client of the other OAuth requests and the time limit of a token request.
3. **The result.** The gateway answers a result class, never a token or a text of the AS: `deleted` (204 or 200),
   `not_offered`, `unreachable` or `error_response`. koinon-api uses `gateway_unavailable` when it gets no result.
   koinon-api deletes its row whatever the result, as a revocation does (A4.2), so a client that the AS no longer
   takes never blocks a new sign-in.
4. **The answer and the audit.** `DeleteOAuthClientResponse.deregistration` says `DELETED`, `NOT_OFFERED` or
   `FAILED` for a DCR client, and `UNSPECIFIED` for a client that an admin entered. The audit event
   `mcp_oauth_client.delete` keeps the summary of the client (the org, the issuer and the client ID) and the actor,
   and for a DCR client its `after` names the result class. The call needs the org admin role and finds only the
   clients of the caller's org, as before.

**Prior art.** RFC 7592 section 2.3: the client sends `DELETE` to the client configuration endpoint with the
registration access token; the server answers 204 and makes the client ID, the client secret and the registration
access token invalid. A revocation (A4) is the pattern in Koinon: the gateway calls the AS and answers a class, and
koinon-api deletes its copy in every case.

What Koinon does differently: the RFC does not say what a client does when the delete fails. Koinon deletes its row
in every case and tells the admin to delete the client at the server by hand.

## Amendment 2026-12-17: the upload of the next RSA key (#1964)

Issue #1964 makes sure that an admin uploads the next RSA client-assertion key before it signs. An authorization
server that takes only an uploaded key (Auth0, Microsoft Entra ID) refuses the client assertions of a key that it does
not have, so the sign-ins and the token refreshes of the client fail until the admin uploads it. It adds to item 7 of
the [amendment of 2026-12-15 for #1931](#amendment-2026-12-15-rsa-client-assertion-keys-1931) (marker there). The
rotation of ADR 0073 P1.7 and P1.9 does not change.

1. **When the next key becomes current.** A new database function, `passport_signing_key_next_due(purpose, alg)`,
   gives the earliest time at which the next key of the purpose and the algorithm becomes current, by the rule of the
   rotate function: when no key is current, the time at which the next key was made; when the current key is sealed to
   a gateway key that is not the active one, 24 hours after the next key was made; else the later of 24 hours after
   the next key was made and 30 days after the current key became current. A next key that the rotation replaces
   (sealed to a gateway key that is not the active one) has no time. The rotation makes the key current at its first
   run at or after that time. The function is `SECURITY DEFINER`, because the rule reads which gateway key each
   envelope is sealed to, and koinon_app may not read that column (ADR 0073 P1.3); it gives a time and nothing of the
   envelope. koinon_app may run it.
2. **The times on the page.** `ListOAuthClients` gives each published RSA key its `created_at`, and the next key its
   `earliest_current_at`. Both are times of the database, never of the browser. The OAuth clients page shows them.
3. **The notice.** While at least one client of the org has the RSA key type and a next RSA key exists, the page
   shows a notice: upload the next key, named by its algorithm and its `x5t#S256`, to the authorization server of each
   such client before its `earliest_current_at`. An emergency rotation (P1.9) makes a key current at once, so no
   notice can come before it; the page then lists the new current key.
4. **A refused key.** When the token endpoint answers a token request of a client with an RSA key with
   `invalid_client` (RFC 6749 section 5.2), the gateway refuses the redeem call with the reason
   `client_key_refused` and the `x5t#S256` of the key that signed. The callback shows the result `key_refused` with
   that thumbprint, which is public, and a link to the OAuth clients page. The page shows only a value in the form of
   an `x5t#S256`. A refresh that the server refuses has no person to show it to: the gateway log names the key.
5. **The admin documentation.** The pages for Auth0 and Entra ID (koinon-docs, ADR 0108) say to upload the next key
   before the time on the page, and to keep the current key at the server until the next key is current. Auth0 keeps
   at most two credentials for a client, so there the admin removes the previous key first.

**Prior art.** Read on 2026-12-17 on the main branch of each repository. RFC 6749 section 5.2: `invalid_client` means
that the client authentication failed. RFC 7515 section 4.1.8: `x5t#S256` names a certificate by its SHA-256
thumbprint. Microsoft Entra ID (MicrosoftDocs/entra-docs, `certificate-credentials.md`): the assertion header names the
certificate by `x5t#S256`, and `keyCredentials` takes more than one certificate, so an admin can add the next one
before the rotation. Auth0 (auth0/terraform-provider-auth0, `resource_credentials_schema.go`): a `private_key_jwt`
client has at most two credentials, each with its own key ID.

What Koinon does differently: the servers expect the owner of the key to rotate it by hand. Koinon rotates the key
itself, so it tells the admin which key to upload and by when.

## Amendment 2026-12-18: a per-org limit on outward probes (#1857)

Two calls of an org admin make koinon-api send requests to hosts outside Koinon: the add-time check of a remote MCP
server (`internal/mcpservers/diagnose.go`, one request, on a create and on an update that changes the connection) and
`DiscoverOAuthClient` (item 5 of the [amendment for #1827](#amendment-2026-12-10-the-oauth-client-api-1827), up to six
requests). Both go only to hosts that the URL policy allows. This amendment puts a bound on how many such calls one org
can make. The URL policy and the dialer do not change.

1. **One limit per org.** The add-time check and `DiscoverOAuthClient` share one limit: at most N calls of one org in
   the last minute. N is the koinon-api setting `--outward-probe-limit` (`KOINON_OUTWARD_PROBE_LIMIT`), 1 to 1000,
   default 20, recorded with the other platform settings (ADR 0100 decision 3). The limit covers every way in to the
   check: the Connect API, the admin API and the UI. A declared server (a Secret) runs no check and does not count.
2. **The count is the audit log.** Before a call sends a request, koinon-api writes an org audit event
   `outward.probe`: the actor, the target kind `host`, the host of the URL that the admin entered (with its port when
   the URL names one), and the call (`CreateMcpServer`, `UpdateMcpServer` or `DiscoverOAuthClient`) in the summary. A
   discovery can then also read the resource metadata and the authorization server that the server names; the event
   does not name those hosts. The limit counts these events of the
   org in the last minute, by the database clock. The count and the write happen in one transaction under an advisory
   lock of the org, so the limit holds across replicas and for calls at the same time. The event commits in its own
   transaction, so a check that refuses the server, or a change that fails after the check, still counts: its request
   went out.
3. **The refusal.** A call over the limit sends no request, makes no name lookup of the host, and writes no event.
   The lookup of the host is part of the check, so a host whose name does not resolve counts too. The Connect API answers
   `RESOURCE_EXHAUSTED`, and the admin API answers HTTP 429 with the code `resource_exhausted`. The text is the same
   for each refusal. A restore hold refuses first, and a hold refusal does not count.
4. **What does not count.** A `DiscoverOAuthClient` call whose URL is not an https URL with a host and no user
   information (`mcpsignin.HTTPSURL`, the test of discovery itself) gets the fixed reason of `mcpsignin.ErrNotHTTPS`
   at once and sends nothing. An update that does not change the connection runs no check.
5. **The check of an update runs outside the write.** An update reads the server, runs the limit and the check of the
   new connection, and then writes in its own transaction. The limiter writes in a transaction of its own, so a check
   inside the write would hold one connection of the pool and wait for a second one. The write reads the server
   again: when another update changed the connection in between, it starts over, and after three tries it refuses
   with a conflict (`ABORTED`, HTTP 409).

**Prior art.** Read on 2026-12-18 on the default branch of each project.

- GitLab (`app/controllers/projects/hooks_controller.rb`, `app/controllers/concerns/check_rate_limit.rb`,
  `doc/administration/settings/rate_limits_on_webhooks.md`): the test of a webhook sends a real request, and
  `check_rate_limit!(:web_hook_test, scope: [project, user])` refuses it before the request: 5 a minute, HTTP 429,
  set by an instance admin.
- Sentry (`src/sentry/ratelimits/`, `src/sentry/middleware/ratelimit.py`): an endpoint sets a limit per category
  (IP, user, organization) in fixed windows in Redis, and answers HTTP 429.
- Discourse (`lib/oneboxer.rb`, `lib/inline_oneboxer.rb`): one link preview at a time per user, a Redis key with a
  one-minute expiry, HTTP 429 for a second one.

Koinon takes from GitLab the check before the request, the 429, and a setting with a safe default. It differs in
three points: the limit is per org, because the org is the unit whose admins choose the hosts; the count is the audit
log in Postgres, which Koinon has and which records each probe anyway, so the record and the count cannot differ and no
other store is needed; and every probe is audited, not only a refusal.

## Upstream verification

- 2026-11-06: MCP authorization specification 2026-07-28 (authorization, client registration,
  authorization server discovery) read by the research sweeps.
- 2026-11-06: Cloudflare's protected-resource and AS metadata fetched live; 401 probed with curl.
- 2026-11-06: agentgateway main `5f93d44`: `http/auth/oauth/mod.rs`, `oauth/cache.rs`,
  `mcp/guardrails/client.rs` (header mutation for all backends), `mcp/auth.rs`. Not checked at v1.7.0.
- 2026-11-06: go-sdk v1.8.0 module cache (`auth/authorization_code.go`, `oauthex`).
- 2026-11-06: Pocket ID docs and releases v2.13.0 (CIMD) and v2.14.0 (RFC 8414); `resource` unverified.
- 2026-12-09 (amendment): the MCP specification repository at `8ac6f19d` (main, 2026-12-08): the 2026-07-28
  authorization pages (`index.mdx`, `client-registration.mdx`, `authorization-server-discovery.mdx`,
  `security-considerations.mdx`) and the security best practices page; the quotes of A9 were matched to those
  lines. The published pages on modelcontextprotocol.io could not be fetched when this amendment was
  written (network policy); that they match the repository text is inferred.
- 2026-12-09: OAuth 2.1 draft at tag `draft-ietf-oauth-v2-1-13` (section 4.3.1) and the working group's main
  branch at `3c98321f` (`oauth-wg/oauth-v2-1`, sections 4.3.1 and 4.3.3). RFC 9700, RFC 7009 and RFC 9207 were not
  fetched (network policy); they are cited, not quoted.
- 2026-12-09: go-sdk v1.9.0 and v1.8.0 module caches (`auth/authorization_code.go`, `oauthex/oauth2.go`,
  `oauthex/auth_meta.go`); `go.mod` at `24782c290`.
- 2026-12-09: LibreChat `7b580c4`, MCP TypeScript SDK `afbf9de`, Cloudflare Agents `52a0879`, Docker MCP
  Gateway `4b5180c`, agentgateway `bfcb7f6`: the files linked in A8.
- 2026-12-09: Koinon at `24782c290`: the files and lines cited in the amendment.
- 2026-12-10 (amendment for #1798): SPIRE `08cc5fe`, vault-plugin-auth-kubernetes `0bd08bc`, the Linkerd website
  `9fae165`, istio.io `79271d3`, prometheus/common `ea2767a` and prometheus/exporter-toolkit `6f29bfd`: the files
  linked in the amendment, read in their repositories. The vendor documentation sites could not be fetched
  (network policy).
- 2026-12-10 (amendment for #1797): the MCP specification repository at `8ac6f19d`
  (`authorization-server-discovery.mdx`, `client-registration.mdx`); go-sdk v1.9.0 module cache
  (`oauthex/auth_meta.go`, `oauthex/resource_meta.go`, `oauthex/oauth2.go`, `auth/shared.go`,
  `auth/authorization_code.go`); MCP TypeScript SDK `afbf9de` (`packages/client/src/client/auth.ts`); LibreChat
  `7b580c4` (`packages/api/src/mcp/oauth/hardenedFetch.ts`). The CIMD draft and the RFCs could not be fetched
  (network policy); they are cited through the MCP specification.
- 2026-12-10 (amendment for #1804): the prior art of the re-seal, read in the source repositories, because the
  documentation sites could not be fetched (network policy): kubernetes/website `c0990f45`
  (`content/en/docs/tasks/administer-cluster/encrypt-data.md`), openbao/openbao `46655ee5`
  (`website/content/docs/api/secret/transit.mdx`, "Rewrap data"), rails/rails `6063a32c`
  (`guides/source/active_record_encryption.md`, "Rotating Keys") and aws/aws-sdk-go-v2 `d1ff4f4e`
  (`service/kms/api_op_ReEncrypt.go`).
- 2026-12-10 (amendment for #1827): LibreChat `01941b5` (`packages/data-provider/src/mcp.ts`,
  `packages/api/src/mcp/utils.ts`); Grafana `23b1c82` (`pkg/services/ssosettings/ssosettingsimpl/service.go`,
  `packages/grafana-ui/src/components/SecretInput/SecretInput.tsx`).

- 2026-12-10 (amendment for #1799): MCP TypeScript SDK `afbf9de` (`packages/client/src/client/auth.ts`); go-sdk
  v1.9.0 module cache (`auth/authorization_code.go`, `oauthex/dcr.go`); LibreChat `01941b5`
  (`packages/api/src/mcp/oauth/callback.ts`, `packages/api/src/mcp/oauth/handler.ts`). RFC 9207, RFC 7591 and
  RFC 7009 could not be fetched (network policy); they are cited.
- 2026-12-14 (amendment for #1800): LibreChat `e431522` (`packages/api/src/mcp/oauth/tokens.ts`); MCP TypeScript SDK
  `afbf9de` (`packages/client/src/client/auth.ts`, `streamableHttp.ts`); go-sdk v1.9.1 (`mcp/streamable.go`,
  `auth/authorization_code.go`); golang/oauth2 `0f01e82` (`token.go`, `oauth2.go`, `transport.go`); spring-security
  `2d74e6b` (`RefreshTokenOAuth2AuthorizedClientProvider.java`, `RemoveAuthorizedClientOAuth2AuthorizationFailureHandler.java`).
- 2026-12-14 (amendment for #1803): Docker MCP Gateway `4b5180c` (`pkg/oauth/revoke.go`, `pkg/oauth/manager.go`);
  LibreChat `e431522` (`packages/api/src/mcp/oauth/cleanup.ts`); mattermost-plugin-agents `f30bb00`
  (`mcp/oauth_revoke.go`).
- 2026-12-14 (amendment for #1801): the MCP specification repository at `8ac6f19d` (`authorization.mdx`, scope
  challenge handling); the LibreChat MCP documentation (`oauthPrompt`); the Temporal blog post "Authentication is a
  long-running Workflow" and its human-in-the-loop cookbook. Read as web pages, not in source repositories.
- 2026-12-14 (amendment for #1806): MCP TypeScript SDK `afbf9de` (`packages/client/src/client/auth.ts`); go-sdk
  v1.9.0 module cache (`oauthex/auth_meta.go`, `token_endpoint_auth_signing_alg_values_supported`);
  golang/oauth2 `0f01e82` (`internal/token.go`, no client assertion). The audience and algorithm research of the
  maintainer (RFC 10070, Keycloak, Duende, Cloudflare, Okta, Entra ID, Ory Hydra) is on issue #1806.
- 2026-12-15 (amendment for #1931): MicrosoftDocs/entra-docs `5350fe3`
  (`docs/identity-platform/certificate-credentials.md`, `docs/identity-platform/howto-create-self-signed-certificate.md`);
  auth0/terraform-provider-auth0 `9998899` (`internal/auth0/client/resource_credentials_schema.go`);
  spring-security `2d74e6b` (`NimbusJwtClientAuthenticationParametersConverter.java`); panva/oauth4webapi `e3d6890`
  (`src/index.ts`, `PrivateKeyJwt`, `keyToJws`); RFC 7518 sections 3.3 and 3.5 and RFC 7523 in
  openid-certification/conformance-suite `2757ef4` (`library/specs/ietf`); RFC 8725 section 3.1 in the editors'
  source, yaronf/I-D `783d6d4` (`jwt-bcp/draft-ietf-oauth-jwt-bcp.md`). The vendor sites and rfc-editor.org could
  not be fetched (network policy).

## Links

- Issue #237 and its "Decisions (maintainer, 2026-11-06)" comment
- https://modelcontextprotocol.io/specification/2026-07-28/basic/authorization
- https://datatracker.ietf.org/doc/html/draft-ietf-oauth-client-id-metadata-document-00
- RFC 9728, RFC 8414, RFC 8707, RFC 9207, RFC 7591, RFC 7592, RFC 7009, RFC 8693
- https://claude.com/docs/connectors/building/authentication.md
- https://pocket-id.org/docs/guides/client-id-metadata-documents
- [0005](0005-agent-identity.md), [0057](0057-mcp-servers.md), [0073](0073-agent-passport.md),
  [0056](0056-model-providers-pricing-and-budgets-per-org.md), [0085](0085-upgrade-compatibility-and-recovery-policy.md),
  [0091](0091-leak-guard-by-destination.md), [0065](0065-work-model-tasks-inbox.md)
- Amendment 2026-12-10 (discovery and client identity): issue #1797
- Amendment 2026-12-10 (keys): issue #1804; [0097](0097-koinon-owned-gateway.md) (decision 12.4 and 12.6),
  [0131](0131-sealed-columns-declared-by-owner.md)
- Amendment 2026-12-10 (the OAuth client API): issue #1827
- Amendment 2026-12-14 (delivery and refresh): issue #1800
- Amendment 2026-12-14 (revocation and delete): issue #1803
- Amendment 2026-12-14 (park a run on a sign-in): issue #1801; [0030](0030-run-state-machine.md) (starting to parked)
- Amendment 2026-12-14 (private_key_jwt): issue #1806; RFC 7523, RFC 10070, RFC 8725 section 3.12; an RSA
  algorithm: issue #1931
- Amendment 2026-12-15 (RSA client-assertion keys): issue #1931; RFC 7518 sections 3.3 and 3.5, RFC 7515
  section 4.1.8, RFC 8725 section 3.1
- Amendment 2026-12-10: issue #1798; [0097](0097-koinon-owned-gateway.md) (decision 12.3 and the amendment of
  2026-12-09 for #1787, the egress probe key)
- Amendment 2026-12-09: issue #1774; [0097](0097-koinon-owned-gateway.md) (decision 12),
  [0066](0066-triggers-and-scheduling.md), [0030](0030-run-state-machine.md), [0131](0131-sealed-columns-declared-by-owner.md),
  [0132](0132-remove-previous-gateway-driver.md), [0136](0136-url-policy-refuses-non-global-addresses.md)
- MCP specification 2026-07-28 source:
  https://github.com/modelcontextprotocol/modelcontextprotocol/tree/8ac6f19d8ba53dde4860021ab9e7f3e1187f120f/docs/specification/2026-07-28/basic/authorization
- OAuth 2.1 draft 13, section 4.3.1: https://datatracker.ietf.org/doc/html/draft-ietf-oauth-v2-1-13#section-4.3.1
- RFC 9700: https://datatracker.ietf.org/doc/html/rfc9700
- RFC 7009: https://datatracker.ietf.org/doc/html/rfc7009
- RFC 9207: https://datatracker.ietf.org/doc/html/rfc9207
- https://github.com/modelcontextprotocol/go-sdk (v1.9.0)
