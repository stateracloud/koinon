---
status: accepted
date: 2026-10-28
area: tenancy-identity
tags: [identity, mcp, gateway, audit]
amends: ["0006", "0043"]
relates: ["0005", "0019", "0023", "0042", "0057", "0058", "0065", "0096", "0097"]
---
# 0073. Agent passport: a verifiable identity for every agent call

- Status: Accepted (delivery after v0.1.0); amended 2026-12-08 (below); amendment 2026-12-10 accepted (below, #1746); amended 2026-12-11 (below, #1758); amended 2026-12-14 (below, #1747); amended 2026-12-15 (below, #1747)
- Date: 2026-10-28
- Area: tenancy-identity
- Tags: identity, mcp, gateway, audit
- Amended by: [0097](0097-koinon-owned-gateway.md) (decision 6 delivery and the decision 12 delivery spike, in step 2; decision 1 subject and decision 13, #1235), [0132](0132-remove-previous-gateway-driver.md) (decision 7: the clauses that named the previous gateway driver), [0096](0096-mcp-oauth-sign-in.md) (its amendment of 2026-12-15, #1931: P3.1, RSA client-assertion keys)
- Amends: [0006](0006-identity-layers.md), [0043](0043-workload-identity-adapters-and-koinon-issuer.md)
- Relates to: [0005](0005-agent-identity.md), [0019](0019-personal-agents-and-teams.md), [0023](0023-observability-and-audit.md), [0042](0042-ask-tier-park-and-execute.md), [0057](0057-mcp-servers.md), [0058](0058-gateway-modes.md), [0065](0065-work-model-tasks-inbox.md),
  [0096](0096-mcp-oauth-sign-in.md) (amendment 2026-12-10: a marker at A6.5, because the issuer key is no
  longer planned in koinon-api), [0097](0097-koinon-owned-gateway.md) (its own amendment of 2026-12-10 records that decision 12
  covers the passport signing keys, and that in step 2 the gateway signs the claims that the token service builds), [#28](https://github.com/stateracloud/koinon/issues/28)
- Pending verification: the gateway delivery spike (decision 6)

## Context

Agents act as themselves ([0005](0005-agent-identity.md)), and no usable credential lives in the
sandbox ([0006](0006-identity-layers.md)). Inside Koinon both hold. Outside Koinon, a system an agent
calls learns almost nothing it can check.

**What exists.**

- **The gateway key.** Each agent has one long-lived agentgateway key, `kgw_` plus 256 random bits
  (`internal/gateway/gateway.go:216-243`). The sandbox sees it only as an OpenShell placeholder in
  `OPENAI_API_KEY` (`internal/reconciler/render.go:39-44`). The gateway knows the key's ID, agent, org
  and an `internal` flag, which CEL reads as `apiKey.*` (`internal/gateway/kubernetes/render.go:385-395`).
- **The access log.** It records `koinon.key`, `koinon.agent` and `koinon.request` (`gateway.go:624-633`).
  It records no run. The spend ledger attributes a request to a run by time window, with
  `RunGrace = 1m` (`internal/ledger/ledger.go:44-47`).
- **MCP servers.** Each server has at most one static credential per org, which every agent of the
  org shares. The gateway injects it from a gateway-only Secret (`kubernetes/render.go:562-576`;
  [0057](0057-mcp-servers.md) amendment item 5).
- **The agent header.** On every MCP request the gateway also sets `x-koinon-agent: <org>/<agent>`,
  overwriting what the client sent (`kubernetes/render.go:616-618`). The header is not signed.
  Koinon's own tool servers trust it because the chart's NetworkPolicy lets only the gateway reach
  them (`gateway.go:155-159`, `internal/mcpask/mcpask.go:14-19`, `internal/askuser/askuser.go:14-18`).
  A third-party server receives the same header with nothing behind it.
- **Approved ask-tier calls.** After a human approves, koinon-api makes the call through the gateway
  with the org's executor key (`internal/mcpservers/call.go:23`, `:64`). The server therefore sees
  `<org>/mcp-exec`, not the agent that asked, and nothing about who approved.
- **Per-user OAuth servers.** A server that asks each user to sign in with OAuth is refused when it
  is added (`internal/mcpservers/diagnose.go:18-31`). This is planned for v0.2.
- **The audit log.** It records one actor (`user`, `token`, `agent`, `secret` or `system`) and has no
  "on behalf of" field (`internal/audit/audit.go:23-36`).
- **Commits.** Commits carry `Requested-by` and `Approved-by` trailers
  (`internal/approvals/execute.go:26-27`). That is text, not a signature.
- **The issuer, decided but not built.** [0043](0043-workload-identity-adapters-and-koinon-issuer.md)
  already decided on a Koinon-owned OIDC issuer (`sub=koinon:<org>:<agent>`), but only to mint
  cloud credentials. No issuer, JWKS or `IdentityProviderAdapter` exists on main.

**The gaps.**

- **No run, user or approval at the receiver.** An MCP server or an org API cannot tell which run is
  calling, on whose behalf, or under which approval.
- **Per-user MCP access has no input.** It needs to know which user a call is for. The gateway knows
  only the agent.
- **Preview URLs need the same piece.** Authenticated preview URLs ([#28](https://github.com/stateracloud/koinon/issues/28))
  need a short-lived token for a viewer, which is the same issuer with a different audience.

**Prior art.**

- **Vercel Passport** puts apps behind the company IdP. It strips any client-supplied
  `x-vercel-oidc-passport-token` and injects a JWT that backends verify against a public JWKS. Every
  grant is audited as `passport-access-granted` ([Passport](https://vercel.com/docs/passport),
  [token claims](https://vercel.com/docs/passport/token-claims)).
- **Vercel Connect** replaces static secrets with short-lived tokens. The workload proves itself with
  its OIDC token, and Connect exchanges that for a provider token ([Connect](https://vercel.com/docs/connect)).
- **Delegation.** RFC 8693 token exchange records delegation in a nested `act` claim
  ([RFC 8693 §4.1](https://datatracker.ietf.org/doc/html/rfc8693#section-4.1)).
- **The MCP authorization spec.** It requires tokens bound to one server through RFC 8707 resource
  indicators and RFC 9728 metadata, and forbids passing tokens through
  ([security considerations](https://modelcontextprotocol.io/specification/draft/basic/authorization/security-considerations)).
- **Transaction Tokens.** The IETF draft carries per-call context inside one trust domain, which is
  close to this design ([draft-ietf-oauth-transaction-tokens](https://datatracker.ietf.org/doc/draft-ietf-oauth-transaction-tokens/)).

**What agentgateway v1.7.0 offers** (the pinned version; read from its source at tag `v1.7.0`):

- **`jwtSign`.** It signs a fresh JWT per request, but its claims are static JSON from the config
  (`crates/agentgateway/src/http/auth/jwt_sign.rs:75-79`, `:161-184`). It cannot name the calling
  agent, run or user.
- **Per-request credentials.** A `backendAuth` key can be a CEL expression evaluated per request
  (`http/auth/mod.rs:79-86`, `:182-215`). CEL can read ext_authz dynamic metadata (`cel/types.rs:75`),
  and an ext_authz allow response can set request headers (`http/ext_authz.rs:658-667`).
- **Token exchange.** `oauthTokenExchange` does RFC 8693 with an actor token
  ([docs](https://agentgateway.dev/docs/standalone/main/documentation/configuration/security/backend-authn/)).

procoduck decided the open points on 2026-10-28.

## Decision

1. **A Koinon issuer, built now.**
   - It is the issuer of [0043](0043-workload-identity-adapters-and-koinon-issuer.md), with one issuer
     per install: `iss = <public URL>`. The org is a claim, not a separate issuer.
   - koinon-api serves `/.well-known/openid-configuration` and `/.well-known/jwks.json` behind the
     Ingress, without authentication.
   - An operator may also mirror both documents to a public bucket. AWS and Entra federation need
     this when the install is not reachable from the internet.
   - The subject is `koinon:<org>:<agent>`, as in 0043, for Koinon's own tool servers. A server an
     org registered gets a pairwise subject (decision 13). The SPIFFE form of
     [0006](0006-identity-layers.md) stays an alias for a later SPIRE issuer.

2. **Signing keys and rotation.** _(Changed 2026-12-10: koinon-gateway makes, holds and uses the private keys, sealed
   to the gateway key and never in Vault, OpenBao or the KEK store; ES256 only, RS256 not built; a key signs for 30
   days; the first key and the key of an emergency rotation sign at once – see the [amendment of 2026-12-10](#amendment-2026-12-10-the-issuer-the-signing-keys-and-the-token-service-1746)
   below, P1 and P3.)_
   - Tokens are signed ES256, with a `kid`. RS256 is available for receivers that need it (AWS STS).
   - The private key lives in Vault or OpenBao, or in the secret store as the fallback
     ([0056](0056-model-providers-pricing-and-budgets-per-org.md)). It is never in the chart values.
   - A new key is published in the JWKS at least 24 hours before it signs anything. The old key stays
     published for the longest token lifetime plus leeway after its last use.
   - Each rotation is audited. An emergency rotation invalidates every token at once.

3. **The passport's claims.** _(Changed 2026-12-10: the Koinon claims are one object named by the project domain,
   `koinon.dev`, and `agent_version` is the version number – see the [amendment of 2026-12-10](#amendment-2026-12-10-the-issuer-the-signing-keys-and-the-token-service-1746) below, P5.)_
   _(Changed 2026-12-14, #1747: `scope` holds the JSON-RPC method, the claims add `tool` and `approval`, and `act`
   is `{"sub": "mcp-exec"}` – see the [amendment of 2026-12-14](#amendment-2026-12-14-the-passport-on-the-mcp-path-1747), D3 and D4.)_
   - The token type is `typ: koinon-passport+jwt`.
   - Standard claims: `iss`, `sub`, `aud`, `iat`, `exp` and `jti`.
   - Koinon's own claims, prefixed with the project domain from `internal/project`:
     - `org`, `agent`, `agent_version`, `run` and `task`;
     - `requested_by`, with its kind and ID (user, trigger or agent, from the task's `created_by_kind`);
     - `approval` (approver IDs, scope ID, scope kind and expiry), when the call runs under an approval;
     - `scope`: the tools allowed for this audience, or the hash of an approved plan
       ([0067](0067-concierge.md) decision 3);
     - `on_behalf_of`, only for delegated-user connectors and personal agents ([0019](0019-personal-agents-and-teams.md)).
   - **Delegation** uses the RFC 8693 `act` chain:
     - an approved executor call is `sub` = the asking agent, `act` = `mcp-exec`;
     - a personal agent calling a team agent nests the caller.
   - The chain is at most three deep, the [0065](0065-work-model-tasks-inbox.md) decision 12a limit.
   - Claims carry IDs only, with no email or other personal data. A receiver that needs names resolves
     the IDs through an optional introspection endpoint.

4. **One audience per receiver.**
   - `aud` is the MCP server's canonical URL (RFC 8707 style) or a configured audience per connection.
   - A token never names several audiences, and a wildcard audience is refused.

5. **Lifetime.**
   - 5 minutes by default, 15 minutes at most. There is no refresh token.
   - Receivers allow 60 seconds of clock skew.
   - Tokens are cached per (run, audience, scope) and replaced at 75 % of their lifetime.
     _(Changed 2026-12-14, #1747: the key is (org, subject, run, audience, scope, tool, approval) – see the [amendment of 2026-12-14](#amendment-2026-12-14-the-passport-on-the-mcp-path-1747), D4.4.)_

6. **A Koinon token service mints it, and the gateway attaches it.** _(Changed 2026-12-10: the token service in
   koinon-api checks the request and builds the claims; koinon-gateway checks them and signs them with a key that
   only it makes and opens, so the passport never exists in koinon-api – see the [amendment of 2026-12-10](#amendment-2026-12-10-the-issuer-the-signing-keys-and-the-token-service-1746)
   below, P2.)_
   - **Minting.** The service runs in koinon-api and reads the run, task and approval from Postgres.
     It refuses to mint for an archived, paused or over-budget agent, a finished run, or a revoked scope.
   - **Delivery.** The gateway calls the service through ext_authz on the MCP route. A per-target
     `backendAuth` key CEL expression then copies the token for that target's audience into a header.
     The header is `x-koinon-passport`, or `Authorization` when the server has no static credential.
     Plain RFC 8693 `oauthTokenExchange` against the service is the fallback.
     _(Changed 2026-12-14, #1747: koinon-gateway builds each upstream request itself and sends the passport in the
     header `Koinon-Passport`, never in `Authorization` – see the [amendment of 2026-12-14](#amendment-2026-12-14-the-passport-on-the-mcp-path-1747), D1.)_
   - **Spike first.** One `/mcp` request fans out to many targets (`prefixMode: Always`). A spike on
     kind with agentgateway v1.7.0 must show that a different token per target works through ext_authz
     metadata and per-target CEL before anything is built on it. This is not yet tested.
   - **Never in the sandbox.** The token exists only between the gateway and the receiver. The sandbox
     holds only its gateway-key placeholder, so the passport is never visible to the agent or the
     model context. The gateway strips any client-supplied copy of the header.
   - **Never logged.** It does not appear in the gateway access log, the run timeline or audit
     summaries. Only its `jti` is logged.
   - **Escape suite.** The escape suite checks that no JWT is readable in the sandbox's environment,
     files or home ([0025](0025-testing-strategy.md)).

7. **A gateway key per run.** _(Changed: on Agent Substrate the run key is a key of the State that no
   process holds, and the State binds the actor to its run – see the amendment below.)_
   - Each run gets its own short-lived gateway key bound to that run. agentd starts the run with it,
     and the key is revoked when the run ends or parks past its idle timeout.
   - The key's metadata carries the run ID, so `apiKey.run` names the run exactly. That makes the
     passport's `run` claim exact.
   - The access log gains `koinon.run`, and the spend ledger attributes by it instead of the `RunGrace`
     time window.
   - The run key keeps its placeholder. A new key reaches the running process by `provider update`, as
     a rotated key does today (`render.go:49-52`).
   - The agent's budgets stay keyed by agent, not by key ID, so a new run does not start a fresh
     budget window.

8. **Opt-in per receiver.** _(Changed 2026-12-14, #1747: off for every server that an org registers, because the
   record cannot tell a server that the org runs from a third party's – see the [amendment of 2026-12-14](#amendment-2026-12-14-the-passport-on-the-mcp-path-1747), D2.)_
   - The passport is on by default for Koinon's own tool servers and for servers the org runs itself.
   - It is off for third-party and registry servers until an admin turns it on. Sending a run, user
     and approval to someone else's server is a disclosure in itself.
   - The setting is per server and is audited. The Servers page shows it.

9. **Revocation.**
   - The short lifetime is the main control.
   - The token service stops minting for revoked keys, archived agents, ended runs and revoked
     approval scopes.
   - An optional `jti` deny list is published for receivers that want it.
   - Rotating the signing key revokes everything.

10. **Audit.**
    - A mint is recorded with its `jti`, audience and run, as a ledger-style row rather than one audit
      event per call.
    - Receivers are asked to log the `jti`, which joins their log to Koinon's.
    - The audit `Actor` gains `on_behalf_of` and `approved_by`, taken from the same claims.

11. **Koinon becomes an OAuth authorization server for MCP servers in v0.2.**
    - A server that trusts Koinon names it in its RFC 9728 `authorization_servers`.
    - Koinon issues tokens bound to one server through resource indicators, the passport being the
      first token type.
    - Per-user OAuth for MCP comes with it. The user consents once in the UI, and Koinon holds the
      user's tokens outside the sandbox.
    - An agent acting "on behalf of" that user gets a token through RFC 8693 exchange: the passport is
      the subject token, `act` names the agent, and the user's grant caps it.
    - The refusal in `diagnose.go` stays until this ships.

12. **What ships first, after v0.1.0.**
    1. The issuer, the JWKS and discovery endpoints, the keys and rotation, and the token service.
    2. The delivery spike.
    3. Per-run gateway keys, with run attribution in the access log and the ledger.
    4. The passport on Koinon's own tool servers, verified in addition to NetworkPolicy, and on
       org-run servers. _(Changed 2026-12-14, #1747: an org's server, org-run included, gets it when an admin turns
       it on – see the [amendment of 2026-12-14](#amendment-2026-12-14-the-passport-on-the-mcp-path-1747), D2.)_
    5. The executor's `act` chain.

    Then: opt-in for third-party servers, [0043](0043-workload-identity-adapters-and-koinon-issuer.md)
    cloud adapters on the same issuer, the OAuth authorization server with per-user OAuth (v0.2),
    viewer tokens for preview URLs ([#28](https://github.com/stateracloud/koinon/issues/28), v0.3)
    and the external A2A gateway (v1.0).

13. **A server an org registered gets no agent header, and a pairwise subject** (amendment 2026-11-24,
    [#1235](https://github.com/stateracloud/koinon/issues/1235); [0097](0097-koinon-owned-gateway.md)
    decision 5). _(Changed 2026-12-10: how the pairwise values are made, and which claims are pairwise or absent, is
    decided – see the [amendment of 2026-12-10](#amendment-2026-12-10-the-issuer-the-signing-keys-and-the-token-service-1746) below, P4.)_
    - On Koinon's MCP path, the unsigned agent header goes only to Koinon's own tool servers. A server an
      org registered (org-run or third-party) never gets it there, and no setting turns it on. The
      agentgateway fallback still sends it (0097 decision 5, the fallback gateway).
    - Such a server learns the caller only from a credential signed for that one server: this passport
      (decision 4, one audience) or the server's own sign-in token
      ([0096](0096-mcp-oauth-sign-in.md)).
    - In a passport for such a server, `sub` is an opaque ID made for the pair (agent, audience): a
      pairwise subject in the sense of OpenID Connect Core section 8.1. Two servers get different IDs
      for one agent, so they cannot correlate it. Decision 1's `koinon:<org>:<agent>` stays the subject
      for Koinon's own tool servers.
    - Every Koinon claim that carries an internal ID (`org`, `agent`, `run`, `task`, `requested_by`,
      `approval`, `on_behalf_of`) and each subject in the `act` chain follow the same rule in such a
      passport: the design of the token service (step 1 of decision 12)
      makes each one pairwise or leaves it out. Decision 8 (opt-in for third-party servers) is
      unchanged. _(Changed 2026-12-14, #1747: `act.sub` is the fixed name `mcp-exec`, not an internal ID, so it
      stays clear – see the [amendment of 2026-12-14](#amendment-2026-12-14-the-passport-on-the-mcp-path-1747), D3.6.)_

```mermaid
sequenceDiagram
  participant A as Agent (sandbox)
  participant SV as OpenShell supervisor
  participant GW as agentgateway
  participant TS as Koinon token service
  participant M as MCP server / org API
  A->>SV: MCP call, placeholder run key
  SV->>GW: real run key (policy-checked)
  GW->>TS: ext_authz: key metadata, target
  TS-->>GW: passport (aud = target, run, requested_by, approval)
  GW->>M: call + x-koinon-passport (sandbox never sees it)
  M->>M: verify against /.well-known/jwks.json
```

_(Changed 2026-12-14, #1747: koinon-gateway builds the passport and sends it in `Koinon-Passport`, with no ext_authz
– see the [amendment of 2026-12-14](#amendment-2026-12-14-the-passport-on-the-mcp-path-1747), D1.)_

## Consequences

- **Receivers can decide for themselves.** Systems Koinon does not control can check who calls: the
  agent, the run, on whose behalf and under which approval. They need only standard OIDC tooling and
  Koinon's public keys, and no shared secret.
- **Approved calls are attributable.** Their passport names the agent and the approver, not just `mcp-exec`.
- **Spend attribution is exact.** Run keys remove the time-window guess.
- **A leak is small.** The token lasts minutes and names one receiver. This improves on a static
  org-wide credential, although that credential stays where a server cannot verify a JWT.
- **The receiver becomes a second check.** A receiver can refuse what the approval scope did not
  cover _(inferred)_.
- **The issuer key becomes critical.** It is high-value and the token service sits on every MCP call.
  Its availability and latency need a budget and a cache.
- **Tokens can still reach the model.** A malicious server can echo the header into a tool result,
  which puts the passport in the model context. The short lifetime and single audience limit what it
  is worth. Redacting JWT-shaped strings from tool results is a follow-up, not yet tested.
- **More keys.** Per-run keys mean more key churn in the gateway config: one issue and one revoke per
  run. The Kubernetes driver's ConfigMap update path must keep up at run start _(inferred)_.
- **Metrics stay fixed.** Claims never become metric labels ([0023](0023-observability-and-audit.md)).
- **Issues to file:**
  - the executor-key attribution gap (approved calls arrive as `mcp-exec`);
  - the ledger's run attribution by time window.

## Alternatives

- **The passport on every server by default.** It is simpler and gives full attribution everywhere,
  but it tells third parties about runs, users and approvals that the org has not agreed to share.
  Rejected for third-party and registry servers.
- **The token service looks up the agent's active run** instead of per-run keys. There is no key
  churn, and `askuser` does this today (`askuser.go:142`). But it is ambiguous when runs overlap or a
  response arrives after a run ends, and it leaves the ledger's time window in place.
- **The JWKS only in a public bucket,** as [0043](0043-workload-identity-adapters-and-koinon-issuer.md)
  first suggested. Every install would need a bucket, and receivers inside the network would depend
  on the internet. It stays as an optional mirror.
- **A passport header only, without an OAuth authorization server.** Less to build, but MCP servers
  that follow the spec expect an authorization server, and per-user OAuth would still have no way to
  get a token "on behalf of" a user.
- **agentgateway `jwtSign` alone.** No Koinon service is needed, but its claims are static per target
  (`jwt_sign.rs:75-79`), so every agent of an org would present the same token. That proves only "the
  gateway", which the static credential already does.

## Upstream verification

- 2026-10-28, agentgateway at tag `v1.7.0` (the chart pins `v1.7.0`, `charts/koinon/values.yaml:238`):
  - `jwtSign` has static claims, a 300 s default lifetime and `iat` backdated by 10 s (`jwt_sign.rs:15-23`, `:75-91`);
  - `BackendAuthValue::Expression` is evaluated per request (`http/auth/mod.rs:182-215`);
  - CEL can read `extauthz` (`cel/types.rs:75`, `:2319-2321`);
  - an ext_authz OK response can set request headers (`http/ext_authz.rs:658-667`).

  Per-target delivery through these pieces is not yet tested (decision 6).
- 2026-10-28: [Vercel Passport](https://vercel.com/docs/passport), [Vercel Connect](https://vercel.com/docs/connect),
  [Vercel OIDC reference](https://vercel.com/docs/oidc/reference), [RFC 8693](https://datatracker.ietf.org/doc/html/rfc8693),
  [MCP versioning](https://modelcontextprotocol.io/specification/versioning) (current revision 2026-07-28),
  [SPIFFE JWT-SVID](https://spiffe.io/docs/latest/spiffe-specs/jwt-svid/).

## Links

- [0005](0005-agent-identity.md), [0006](0006-identity-layers.md),
  [0043](0043-workload-identity-adapters-and-koinon-issuer.md), [0057](0057-mcp-servers.md),
  [0058](0058-gateway-modes.md), [0065](0065-work-model-tasks-inbox.md), [0067](0067-concierge.md)
- https://datatracker.ietf.org/doc/draft-ietf-oauth-transaction-tokens/
- https://datatracker.ietf.org/doc/draft-ietf-oauth-identity-chaining/

## Amendment 2026-12-08: the run key on Agent Substrate (#1737)

Decision 7 was written for a sandbox that held a gateway key behind an OpenShell placeholder. On Agent
Substrate the guest holds no key: it sends the actor token placeholder, and the egress layer outside the
guest puts the actor's JWT in its place (ADR 0120, amendment of 2026-11-27). The gateway finds the agent of
the JWT in the State. So the run key is delivered through the State, and nothing new enters the sandbox.

1. **The key.** koinon-reconciler issues a key for each run that is starting or running
   (`run_gateway_keys`). The key is in the model half of the State with its run ID
   (`ModelState.run_keys`, `Key.run`), apart from the agent keys (`StateUpdate.keys`), which keep one key
   per agent. A gateway copy that does not know run keys ignores the field: it serves the actor on the
   agent's key and writes records with no run. Its material is not kept: no process presents it, because
   the actor's JWT stands for it. The agent's own key stays, for Koinon's own callers and for an actor
   with no run. When the reconciler cannot issue a run's key, the run holds none in that pass, the actor
   is bound to no run, and the run waits (item 3).
2. **The binding.** The State binds the agent's actor to the run that executes (`EgressActor.run`),
   in the same revision that holds the run's key. The model path charges each request of the actor to
   the key of that run, and the usage record carries the run (`koinon.run`). The key, and so the run,
   is fixed when the request starts: a request in flight when its run ends is charged to that run, and so
   is a request that starts after the run ended but before every gateway copy serves the next binding.
   An actor bound to a run whose key the State does not hold falls back to the agent's key, and its
   record names no run; `koinon_gateway_model_actor_keys_total{key="run_key_missing"}` counts it, and
   koinon-gateway logs a warning that names the agent and the run, never a key.
3. **agentd starts the run on its key.** koinon-agentd starts the harness only when every live gateway
   copy acked the revision that binds the actor to the run (`gateway_agent_forge.run_id`). So the first
   request of the run already uses the run's key. The placeholder in the sandbox does not change, and
   no `provider update` is needed.
4. **Revocation.** A key is revoked when its run ends, and when its run has been parked for the org's
   idle timeout. A parked run that is not executing is not bound to the actor. A resumed run gets a new
   key if its key was revoked.
5. **The ledger.** A usage record that names a run is attributed to that run when the run belongs to the
   record's agent, and to no run when it does not. No time window is used for it. A record with no run
   keeps the `RunGrace` window of [0050](0050-spend-ledger-ingestion-and-net-limits.md) decision 2. Such
   records stay: a request of an actor bound to no run (also the last requests of a canceled run, which
   the window still gives to that run), the fallback of item 2, a request of Koinon's own callers on
   the agent's key, and, during an upgrade, a request that an older gateway copy serves. `RunGrace`
   stays for these records. #1758 decides when and how it goes. _(Changed: the window is gone, and a
   record with no run gets no run – see the [amendment of 2026-12-11](#amendment-2026-12-11-a-record-with-no-run-gets-no-run-1758).)_
6. **Unchanged.** Budgets stay keyed by agent. The passport's `run` claim (decision 3) is not built
   yet; when it is, it reads the run of the key.

## Amendment 2026-12-10: the issuer, the signing keys and the token service (#1746)

- Status: **Accepted** (2026-12-10).
  The code of #1746 waits for that.
- Issue #1746, part of #1354. It decides the five open points of step 1 of decision 12, and the matching
  points of [0097](0097-koinon-owned-gateway.md) step 2 and decision 12
  ([the amendment of 2026-12-10 there](0097-koinon-owned-gateway.md#amendment-2026-12-10-the-passport-signing-keys-1746)).
- The markers at decisions 2, 3, 6 and 13 point here. Decisions 4, 5, 8, 9 and 11 do not change. A marker at
  [0096](0096-mcp-oauth-sign-in.md) A6.5 also points here: its reason to wait for `private_key_jwt` (the issuer key
  in koinon-api) no longer holds.

**What exists on main** (read at `2b85d6682`).

- No issuer, no discovery or JWK set endpoint, no signing key and no token service.
- The passport `typ` and its scrub by shape: `credkind.PassportType` (`internal/gateway/credkind/passport.go`).
- `internal/jws` is the one compact-JWS code. It signs and accepts EdDSA only, with `typ: JWT` or no `typ`.
- koinon-gateway already verifies ES256 tokens of another issuer: the Substrate actor token. It reads the
  discovery document and the JWK set, accepts ES256 on P-256 keys only, and fetches again for an unknown `kid` at
  most once a minute (`internal/gateway/actortoken/substrate.go`).
- koinon-gateway calls koinon-api on the internal listener of the State stream. koinon-api checks the projected
  ServiceAccount token of the gateway pod with TokenReview (`internal/gateway/podauth`). The credential route
  delivers envelopes that only the gateway key opens (`internal/gateway/credentialroute`).
- Only koinon-gateway opens an envelope v2 (0097 decision 12). koinon-api seals v2 with the public key only.
- koinon-api and koinon-reconciler both mount the KEK. koinon-api, koinon-reconciler and koinon-agentd share the
  database role `koinon_app` (`internal/db/migrations/migrations.go`, `AppRole`). So a value under the KEK is open
  to koinon-api and the reconciler, and a table that `koinon_app` can write is open to all three.

### P1. Key custody, the signer and rotation

1. **koinon-gateway makes, holds and uses the private signing keys.** It makes each key pair (P-256) itself and
   seals the private key to its own `active` gateway key (envelope v2, 0097 12.2), as it seals the sign-in tokens
   that it redeems (ADR 0096 A6). No other process of Koinon ever holds a private passport key. On a KMS backend no
   other process can open a stored one (item 4).
2. **Storage.** A new table `passport_signing_keys` holds one row for each key: `kid`, `alg`, the public key (JWK),
   the state, the times, and the private key envelope. The envelope column is a plain `GatewayOnly` column of the
   sealed-column registry (ADR 0131), not a `Platform` column: the registry refuses a column that is both. The
   gateway gives the binding the org `platform` (the value of `sealed.PlatformName`, because a passport key belongs
   to the install, not to an org), the table, the row (the `kid`) and the column. So each envelope opens only in its
   own key row. The key is never in the chart values, a ConfigMap, a
   Kubernetes Secret or a log.
   _(Changed 2026-12-10, #1844: the column is a `GatewayOnly` column of the `Install` kind, because the table has no
   `org_id`; the re-seal skips it – see the [ADR 0131 amendment of 2026-12-10](0131-sealed-columns-declared-by-owner.md#amendment-2026-12-10-columns-sealed-to-the-gateway-key-only-1796),
   item 3.)_
3. **Grants.** The gateway role adds a key and changes the states only through two `SECURITY DEFINER` functions,
   a store function and a rotate function, and it has SELECT on the table. koinon-api's role (`koinon_app`) has
   SELECT on the public columns only, and UPDATE of the state column only. A trigger lets that role set one
   state only, `revoked`. Default privileges give that role DML on each new table, so a grant function revokes
   INSERT, DELETE, TRUNCATE and every other UPDATE from `koinon_app` and grants the columns again. It runs on every
   migrate, as `grantAppMCPSignIns` does for the sign-in tables (`internal/db/migrations/migrations.go:293-356`).
   The migration also revokes EXECUTE on the store and rotate functions from PUBLIC, as migration 00135 does for
   `mcp_sign_in_store` (`internal/db/migrations/00135_mcp_sign_ins.sql:369`), and the grant function revokes it
   from `koinon_app`. Only the gateway role gets EXECUTE. So koinon-api, the reconciler and koinon-agentd (they
   share `koinon_app`) cannot add or change a key. With one shared database role (external mode), the grants do
   not hold, as in 0097 12.3.
4. **Custody level.** It is the custody level of the gateway key (0097 12.3): gateway-only on `openbao` and
   `awskms`, and **none on `local`**. On `local` the Done when item "only the process that the ADR amendment names
   can read it" does not hold, as for the MCP credentials. The custody report of 0097 12.3 covers the passport
   keys too.
5. **The gateway reads its keys** from the table with its own role, at start and then every 10 seconds. It
   opens the envelope, derives the `kid` from the opened key (RFC 7638) and refuses the key when that `kid` is not
   the `kid` of the row. It signs only with the key in state `current`. It drops a key from memory when the key is
   no longer `current` or `previous`.
   _(Added 2026-12-10, #1845: the gateway holds the private key of the `current` key only. Each read of the table
   ends after one read interval (10 s). When the table cannot be read, the gateway keeps that key until 960 s after
   the start of its last successful read (the longest passport lifetime plus the clock skew), and no longer, also
   while a read still hangs: a timer then drops the key and raises the signal of item 9, because by then the key
   may be revoked or retired. `passportkeys.Keeper.Watch` returns that time with the key. The mint of a later
   slice of #1746 caps the `exp` of each passport at that time.)_
   _(Changed 2026-12-14, #1848: the cap is a check, not a change of the payload. koinon-gateway signs the payload
   unchanged (P2.4), so it refuses a payload whose `exp` is after the hold time of its `current` key with
   `key_expiring`. It never changes `exp`.)_
6. **The states.** `next` (published, signs nothing), `current` (published, signs), `previous` (published, signs
   nothing), `retired` and `revoked` (not published, envelope deleted). The JWK set holds the keys in `next`,
   `current` and `previous`. `koinon_app` may update only the state column, so it cannot delete an envelope
   itself. A trigger sets the envelope to NULL when the state becomes `revoked` or `retired`, whichever role
   writes the row. It is the trigger of item 3, which also limits a `koinon_app` write to `revoked`. It finds the
   role that writes as `mcp_sign_in_writer` does (`internal/db/migrations/00135_mcp_sign_ins.sql:47-62`).
7. **Rotation.** The gateway runs it through the rotate function, which locks the key rows, so two gateway copies
   cannot rotate at the same time. All times are database times.
   - A `current` key signs for 30 days. Then the `next` key becomes `current`, but only when it has been in the
     JWK set for at least 24 hours. The gateway adds a new `next` key at once.
   - The old key becomes `previous`. It stays in the JWK set for the longest passport lifetime (900 s) plus the
     clock skew (60 s) after it stopped signing. Then it becomes `retired`, and its envelope is deleted.
   - **A gateway key rotation rotates the passport key; it does not re-seal it.** The re-seal of 0097 12.4 walks
     every `GatewayOnly` column of the sealed-column registry except the `Install` columns. The passport key column
     is an `Install` column, so the re-seal skips it (`internal/gatewaykeys/reseal.go`; ADR 0131, amendment of
     2026-12-10, item 3). When the `active` gateway key changes, the gateway replaces the `next` key with one
     sealed to the new gateway key, and makes it `current` after its 24 hours, before the 30 days end.
     `gateway_recipient_key_in_use` counts the passport envelopes, so the old gateway key cannot retire while a
     passport key sealed to it is still published.
   - **A leaked gateway key also needs an emergency passport rotation.** The scheduled rotation above keeps the
     old passport key: it signs for up to 24 hours more and then stays published for 960 s. A person who has the
     leaked gateway key and the envelope can open that passport key and sign with it in that time. So after a
     leak of a gateway key, the operator also runs `koinon-api keys passport-rotate --emergency` (item 9). The
     operator docs say this where they describe the gateway key rotation.

   _(Added 2026-12-10, #1845: the rotate function (migration 00140) settles these points. A `next` key sealed to a
   gateway key that is no longer `active` becomes `retired`, not `revoked`: it never signed. A unique index keeps
   one `next` key, as one `current` key. When no key is `current`, a key signs at once: see
   [the marker at item 8](#p1-8-no-current). A gateway copy reads the table every 10 s, and each read ends
   after at most 10 s. So, while its reads succeed, it can sign with the old key for up to 30 s after the database
   made it `previous`: the rest of the read that ran at that time (up to 10 s), the wait before the next read
   (10 s), and the next read (up to 10 s). Such a passport expires at most 930 s after that, inside the 960 s for
   which the key stays published: the 60 s of skew covers the 30 s. During a database outage, a copy keeps the key
   for at most 960 s after the start of its last successful read, which came before the key became `previous`,
   and then signs nothing (item 5). Its passports stay inside the 960 s only because the mint of a later slice
   caps their `exp` at that time.)_
8. **Exception to the 24-hour rule (for the maintainer).** The Done when of #1746 says that a new key is in the JWK
   set at least 24 hours before it signs. In two cases a new key becomes `current` and signs at once, with no time
   in the JWK set before: the first key of an install, because no receiver trusts the issuer before it, and the key
   after an emergency rotation, because otherwise no passport could be made for 24 hours. The states of item 6 do
   not change: one key only is `current` at a time. The first key of an install has no key before it. After an
   emergency rotation, every key before it is `revoked` (item 9), so none is `previous`.
   <a id="p1-8-no-current"></a>_(Changed 2026-12-10, #1845, accepted by the maintainer on 2026-12-10: a third
   case. When no key is `current`, a key signs at once. When a published `next` key is usable, it becomes
   `current`, and the event is `passport.key.rotate` with reason `no_current`. When no `next` key is usable (there
   is none, or it is sealed to an older gateway key, so it retires first with reason `gateway_key`), the key that
   the gateway offers is inserted as `current`, and the event is `passport.key.create` with `state: current`. Only
   `previous` keys may be published then, and they never sign again. Only a revoke by hand of some keys, not the
   command of item 9, gives this third case. Otherwise no passport could be made until a `next` key had its 24
   hours, or until the `previous` keys retire.)_
9. **Emergency rotation.** `koinon-api keys passport-rotate --emergency` sets every published key to `revoked`
   and writes one install audit event. It writes nothing else: no State field and no message to the gateway.
   Each gateway copy reads the key table every 10 seconds (item 5). When a copy finds that its `current` key
   changed (the key is now in another state, or another key is `current`), it drops every cached passport
   (P2.5), and it drops every revoked key from memory. With no `current` key, the gateway makes a new key that
   signs at once (item 8), and a new `next` key. The JWK set then holds only the new keys. A scheduled rotation
   also changes the `current` key, so it also clears the cache; this costs one new mint for each cached entry,
   once in 30 days.
   _(Added 2026-12-10, #1845: the signal is the channel that `passportkeys.Keeper.Watch` returns with the `current`
   key, under one lock. It closes when the kid of the `current` key changes, also when no key is `current` any
   more. "About 10 seconds" in the window below is one read interval. While its reads succeed, a gateway copy
   finds the change within 30 s, for the reason of item 7. When a read finds no `current` key and the new key
   cannot be added, the copy holds no key and signs nothing until a later read adds one.)_
   - **The window.** New passports use the new key within about 10 seconds (one read interval), plus the time to
     make the key. A receiver accepts an old passport until it reads the new JWK set: up to 300 s more (the
     `max-age` of P3.5), or at once for a receiver that reads again on each unknown `kid`.
10. **Audit.** The store and rotate functions write one install audit event for the first key and for each
    rotation (`passport.key.create`, `passport.key.rotate`), in the same transaction. The emergency command writes
    `passport.key.rotate_emergency`. An event holds `kid` values, never key material.
    _(Changed 2026-12-10, #1845: each step of a rotation writes its own event. `passport.key.create` is also written
    for each new `next` key, and a third action, `passport.key.retire`, for each key that leaves the JWK set without
    a revoke: a `previous` key after its 960 s, or a `next` key sealed to an older gateway key. The `reason` of
    `passport.key.rotate` is `schedule`, `gateway_key` or `no_current`.)_

**Why.** The passport is a credential for each receiver that trusts it. ADR 0097 moves such credentials out of the
internet-facing koinon-api, and decision 12 already gives koinon-gateway a key that no other process opens. A key
that koinon-api makes, or that a role of `koinon_app` can write, would let koinon-api, the reconciler or koinon-agentd
put their own public key in the JWK set. A key under the KEK would be open to all three. A KMS that signs each
passport would need a new sign call in each KMS backend and has no form on `local`.

**What we borrow.** From Kubernetes' `ExternalJWTSigner`: the signer holds the key and is also the source of the
public keys (`FetchKeys`); the API server builds the claims and asks it to sign. From Vault and SPIRE: a next key
that is published before it signs, and an old key that stays published for a verification time. From ADR 0096 A6:
the gateway seals what it makes, and writes it only through a store function.

**What differs.** Vault rotates every 24 hours by default, and SPIRE prepares the next key at half of the key's
life. Koinon rotates every 30 days, because a passport lives 15 minutes at most and the emergency rotation covers a
leak.

**Residual risks.**

- **koinon-api stays trusted for the claims (for the maintainer to decide).** A compromised koinon-api can still
  make outside receivers accept a forged passport, in two ways. It builds the claims and answers the gateway's
  mint calls (P2), so it can give the gateway false claims, and the gateway signs them. It also serves the
  discovery document (`jwks_uri`) and the JWK set (P3.4, P3.5), so it can publish a key of its own with no write
  to the table. Kubernetes' `ExternalJWTSigner` has the same limit: the signer protects the key, not the claims.
  - What the gateway custody gives is protection from key theft. A compromised koinon-api never holds a private
    passport key, so it cannot take one away. When the compromise ends, the forgery stops, and no key must be
    replaced because of it.
  - Koinon's own verifier reads the key table, not the JWK set of koinon-api (P3.6). So a key that only
    koinon-api publishes fools only outside receivers, not Koinon's own verifier.
  - A JWK set that the gateway serves or signs gives little. The Ingress sends every path to koinon-api only
    (`charts/koinon/templates/ingress.yaml:31`), so koinon-api would still serve the discovery document that
    names the JWK set. Standard receivers do not check a signed key set.
- A database role that owns the table, or a superuser, can add a key. The triggers stop mistakes, not the owner.
- On `local`, and with one shared database role, the custody of item 4 and the grants of item 3 do not hold.

### P2. How the gateway gets a passport

1. **A call to koinon-api, then a signature in the gateway.** koinon-gateway calls `GatewayPassportService.Mint`
   on koinon-api's internal listener, with the projected token of its pod (`podauth`), as the credential route does.
   The request names the org, the agent and the run of the actor (from the State), one audience and one scope.
   _(Changed 2026-12-14, #1747: the org is its UUID from the State, a `tools/call` names its tool, and an executor
   request names the approval and the hash instead of the agent and the run – see the [amendment of 2026-12-14](#amendment-2026-12-14-the-passport-on-the-mcp-path-1747), D3.2 and D4.)_
2. **koinon-api** (the token service) checks the request, writes the mint row and returns the payload of the
   passport (its claims, as bytes) and nothing else. It refuses with a fixed reason: `agent_archived`,
   `agent_paused`, `over_budget`, `run_ended`, `scope_revoked`, `audience_refused`. A refusal gives no payload.
   _(Changed 2026-12-14, #1747: an approval passport adds `approval_refused`, and accepts a run parked for
   `approval` – see the [amendment of 2026-12-14](#amendment-2026-12-14-the-passport-on-the-mcp-path-1747), D3.4 and D3.5.)_
3. **The audience.** koinon-api decides from its own records, not from the gateway's word, which kind of audience it
   is. An audience is an org's server only when it equals the canonical URL of an MCP server of that org. It is
   Koinon's own only when it is in the fixed list of Koinon's own tool server audiences. Any other audience, no
   audience, more than one audience and a wildcard are refused. These audiences use the subject
   `koinon:<org>:<agent>` (P4.3). The list is the URLs that koinon-reconciler gives koinon-gateway for these
   servers, from its settings (`internal/cmd/koinonreconciler/commands.go:270-272`):
   - the GitHub tools server, `github-tools-url` (target `github`, `internal/githubtools`);
   - Koinon's agent tools in koinon-api, `koinon-tools-url` (target `koinon`, the `ask_user` tool,
     `internal/askuser`);
   - the approval-gated proxy of an org's server, `<mcp-ask-url>/<server name>` (`internal/mcpask`). It is
     Koinon's own only for the org of that server.

   koinon-api gets the same three settings. The built-in targets `a2a` and `environment` run in koinon-gateway
   itself, so they get no passport. #1747 delivers the passport to these servers and makes them check it.
4. **koinon-gateway checks the payload, then signs it unchanged** with its `current` key (P1.5). It refuses a
   payload when `iss` is not the install's issuer, `aud` is not the audience it asked for, `exp - iat` is more than
   900 s, or `iat` is more than 60 s from its own clock. With no `current` key it refuses with `no_signing_key`. The
   passport exists only in koinon-gateway and at the receiver. koinon-api never sees it.
   _(Added 2026-12-14, #1848: it also refuses a payload whose `exp` is after the time until which its `current`
   key may sign (P1.5), with `key_expiring`. It never changes `exp`.)_
   _(Added 2026-12-18, #2021: it also refuses a payload with no `sub` (`subject`), a `jti` that is not 22
   characters of base64url (`jti`), or a `scope` or `tool` that is not exactly the one of its request (`scope`,
   `tool`). The verifier refuses a passport with no `sub` or with such a `jti` too (RFC 8725 section 3.8,
   JWT-SVID section 3.1). For each passport that it gives out, the gateway logs one line with the `jti` and the
   `kid`, so the passports of one key can be listed after a rotation (P1.9). The line holds no passport.)_
5. **The cache** (decision 5). koinon-gateway keeps a passport for each (run, audience, scope) in memory and asks
   again at 75 % of its lifetime. A refusal removes the entry at once. A change of the gateway's `current` key,
   which the gateway finds in its read of the key table every 10 seconds, removes every entry (P1.9). When
   koinon-api does not answer, the gateway uses the cached passport until its `exp`, and no longer.
   _(Added 2026-12-18, #2021: the cache keeps and serves from its entries only a passport of the current signing
   key, also when koinon-api does not answer. A Mint call gives the callers that wait for it the passport that it
   signed, with the key that was current when koinon-api answered.)_
   _(Changed 2026-12-14, #1747: the key is (org, subject, run, audience, scope, tool, approval) – see the [amendment of 2026-12-14](#amendment-2026-12-14-the-passport-on-the-mcp-path-1747), D4.4.)_
6. **The mint row.** Each mint writes one row of `passport_mints`: `jti`, org, agent, run, audience, `iat` and
   `exp`. _(Changed 2026-12-18, #2021: the row also has the `scope` and the `tool`, both clear claims; a
   passport with no tool has none in its row.)_ No row, log line or span holds a payload or a passport. Rows are
   kept as `mcp_call_log` rows are (0097 step 2, ADR 0100).

**Why.** ADR 0097 refuses a koinon-api call for each message, and the cache makes it one call for each
(run, audience, scope) and lifetime. The checks of decision 6 need the runs, the tasks, the budgets and the
approvals, which koinon-api reads and the gateway's database role cannot. The listener and the pod check exist.

**What we borrow.** The Kubernetes kubelet asks for a new projected token when 80 % of its life has passed. The
SPIRE agent keeps a JWT-SVID for each subject and audience, gets a new one when it expires soon, and returns the
cached one while it is valid when the server does not answer. Kubernetes' `ExternalJWTSigner` signs a payload that
another process built.

**What differs.** The signer is in the process that sends the passport, not beside the process that builds the
claims, so the passport never travels between Koinon's processes. The signer checks the payload before it signs:
`ExternalJWTSigner` signs what it gets.

### P3. The algorithm, the code and the documents

1. **ES256 only.** Every passport key is a P-256 key with `alg: ES256`. The JWK set publishes ES256 keys only, and
   the verifier accepts ES256 only. RS256 is not built. When the cloud adapters of ADR 0043 need RS256, they add a
   key of their own, with its own `kid`, that never signs a passport.
   _(Changed 2026-12-15, #1931: a client-assertion key of `private_key_jwt` can be an RSA key (PS256 or RS256); a
   passport key stays ES256. See the
   [ADR 0096 amendment of 2026-12-15 for #1931](0096-mcp-oauth-sign-in.md#amendment-2026-12-15-rsa-client-assertion-keys-1931).)_
2. **`internal/jws` stays the one JWS code.** It gets a profile: the algorithm and the `typ` of one token type. The
   profile of today (EdDSA, `typ: JWT` or no `typ`) does not change for the guest API token and the actor token.
   The passport profile is ES256 with `typ: koinon-passport+jwt`, and its verifier requires that exact `typ`. So
   one verifier never accepts a token of the other profile. The passport profile accepts tokens of at most 8 KiB.
3. **The `kid`** is the RFC 7638 JWK thumbprint (SHA-256, base64url) of the public key.
4. **Discovery.** `GET /.well-known/openid-configuration` answers without a session with `issuer` (the origin of
   `--public-url`), `jwks_uri` (`<issuer>/.well-known/jwks.json`), `response_types_supported: ["id_token"]`,
   `subject_types_supported: ["public", "pairwise"]` and `id_token_signing_alg_values_supported: ["ES256"]`.
5. **The JWK set.** `GET /.well-known/jwks.json` answers without a session with the public keys only (`kty`,
   `crv`, `x`, `y`, `kid`, `alg`, `use: sig`) and `Cache-Control: public, max-age=300`.
   _(Changed 2026-12-14, #1806: the key table also holds the client-assertion keys of `private_key_jwt`, with the
   purpose `client_assertion`. The JWK set and the verifier read only the keys of purpose `passport`. See the
   [ADR 0096 amendment of 2026-12-14 for #1806](0096-mcp-oauth-sign-in.md#amendment-2026-12-14-client-authentication-with-private_key_jwt-1806).)_
6. **The verifier** (a package linked into koinon-gateway and koinon-api) accepts a passport only with ES256, the
   passport `typ`, the install's `iss`, exactly the one expected `aud`, a `kid` in the key set, and `exp` and `iat`
   within 60 s of skew. It takes a key only from its key set: it ignores the `jku`, `x5u` and `jwk` header
   parameters, and it uses a JWK only when its `alg` is `ES256` and its `crv` is `P-256`. It reads the keys from
   the key table, with the database role of its process (koinon-api and koinon-gateway both have SELECT on the
   public columns), not from the JWK set that koinon-api serves. For an unknown `kid` it reads again at most once
   a minute, as the actor token verifier does.
   _(Added 2026-12-10, #1843: it also reads again the keys that are older than 300 s, the `max-age` of P3.5, so
   a revoked key stops verifying. When that read fails, it refuses every passport until a read succeeds.)_

**Why.** ADR 0073 chose ES256, and every verifier we read accepts it: Google's ID token validator accepts RS256
and ES256 only, and the SPIFFE JWT-SVID specification and the Kubernetes external signer list both. EdDSA, the
algorithm of `internal/jws` today, is in none of the three lists. One algorithm for each token type follows RFC
8725. A profile in `internal/jws` keeps one place for the format rules, which was the reason for that package
(#1362). A second, narrow signer would make two.

**What we borrow.** From RFC 8725 and RFC 9068, explicit typing, one algorithm, and keys only from a trusted key
set (never from a header of the token). From Kubernetes, the minimal
discovery document (no `authorization_endpoint`) and an algorithm list made from the published keys. From Vault, a
`Cache-Control` header on the key set.

**What differs.** OpenID Connect Discovery asks that `id_token_signing_alg_values_supported` include RS256.
Koinon issues no ID token, and lists only the algorithm that it signs with, as Kubernetes does for an ES256 key.
Kubernetes derives its `kid` from the DER form of the key; Koinon uses the RFC 7638 thumbprint, which a receiver
can compute from the JWK.

### P4. The pairwise subject and the pairwise claim IDs

1. **For an audience of an org's server** (decision 13), each pairwise value is
   `base64url(HMAC-SHA256(secret, lengthPrefixed("koinon/passport/pairwise/v1", claim, audience, org, value)))`.
   `claim` names the claim (`sub`, `org`, `run`, `task`, `requested_by`), so two kinds of ID never give the same
   value. `audience` is the exact `aud`. `lengthPrefixed` is the encoding of `secretstore.Binding`.
   _(Changed 2026-12-14, #1747: the labels add `approval.approvers` and `approval.scope` – see the [amendment of 2026-12-14](#amendment-2026-12-14-the-passport-on-the-mcp-path-1747), last section.)_
2. **In such a passport:** `sub` is the pairwise value of the agent ID. `org`, `run`, `task` and the ID of
   `requested_by` are pairwise. The kind of `requested_by` stays clear. `agent` is absent, because `sub` stands for
   it. `agent_version` is the version number, which is not an internal ID, and stays clear. The `approval` claim
   and the `act` chain follow the same rule when the delivery amendment (#1747) adds them.
3. **For Koinon's own tool servers** (the audiences of P2.3) the claims hold the internal IDs, and `sub` is
   `koinon:<org>:<agent>`.
4. **The secret** is 32 random bytes, one for each install. koinon-api makes it at the first mint, stores it in
   Postgres as an envelope under the KEK (a KEK column of the registry, ADR 0131), and derives the values. It goes
   with the database in a backup and a restore, so subjects stay the same after a restore.
5. **No scheduled rotation (for the maintainer).** The secret does not rotate on a schedule, so subjects do not
   change. What rotates is the KEK that protects it: `keys rewrap` wraps its data key again and does not change the
   value. The label `koinon/passport/pairwise/v1` is the hook for a new secret: a new secret uses the label `v2`.
6. **What a leak gives.** With the secret, anyone can turn back each pairwise value whose input they can guess or
   list: they compute the HMAC for each candidate ID and audience and compare. So a reader who can list agent, org,
   run or task IDs (an org member, a copy of the database) can link and name every pairwise value that they hold.
   The secret does not let anyone sign a passport.
7. **After a leak.** The operator runs `koinon-api keys passport-pairwise-rotate`. It makes a new secret with the
   label `v2`, and writes one install audit event. From the next mint, every pairwise value at every receiver
   changes. The operator docs say that receivers then see new subjects, and that they must map them again.
8. **Other changes of a value.** The exact `aud` is an input, so an edit of a server's canonical URL changes all
   the pairwise values of that server. If an install loses its KEK (`keys forget`), the next mint makes a new
   secret, and every pairwise value changes as after a leak.

**Why.** An HMAC needs no row for each (agent, audience) or for each run, and it gives the same value on each
mint. A leak of its secret undoes the pairing (item 6), but it does not let anyone sign a passport. So the KEK
custody is enough for it, and the token service in koinon-api can derive the values in one place. A stored random
ID for each pair would not turn back after a leak, but it needs a row for each (agent, audience) and each (run,
audience).

**What we borrow.** OpenID Connect Core section 8.1 makes a pairwise subject from the sector identifier, the local
account ID and a salt. Keycloak's pairwise mapper is close: it hashes the sector identifier, the local subject
and a salt with SHA-256, with no length prefix, and returns a UUID made from the hash. Its salt is random, made
once for each client's mapper, and never changes. GitHub Actions moved its default `sub` to immutable IDs, because a subject must never be
reassigned.

**What differs.** Koinon pairs on the exact audience, not on a host (the sector identifier). One audience is one
server (decision 4), and two servers on one host must not correlate an agent. Koinon uses an HMAC under a secret
key, not a hash with a salt, and also makes the claim IDs pairwise, not only `sub`.

### P5. The claim names

1. All Koinon claims are in one JSON object claim. Its name is the project domain, `project.Domain`
   (`koinon.dev`). Inside it the names are `org`, `agent`, `agent_version`, `run`, `task`,
   `requested_by` (an object with `kind` and `id`) and `scope`. The delivery amendment (#1747) adds `approval`
   in the same object. `on_behalf_of` comes with decision 11 (v0.2). `act` is the RFC 8693 claim at the top
   level.
2. The registered claims stay at the top level: `iss`, `sub`, `aud` (one string), `iat`, `exp` and `jti` (128
   random bits, base64url). There is no `nbf`.
3. A claim with no value is left out, never sent as `null` or an empty string.
4. The value of `scope` is a string of at most 1 KiB. What it holds for a tool call is a point of the delivery
   amendment (#1747). _(Changed 2026-12-14, #1747: it holds the JSON-RPC method, and the claims add `tool` and
   `approval` – see the [amendment of 2026-12-14](#amendment-2026-12-14-the-passport-on-the-mcp-path-1747), D3.6 and D4.)_

An example for an org's server (values shortened):

```json
{
  "iss": "https://koinon.example.com",
  "sub": "Zb4c…",
  "aud": "https://mcp.example.com/mcp",
  "iat": 1765360800,
  "exp": 1765361100,
  "jti": "qH3w…",
  "koinon.dev": {
    "org": "u7Kd…",
    "agent_version": 7,
    "run": "c0Pz…",
    "task": "Lm2e…",
    "requested_by": { "kind": "user", "id": "8fTq…" },
    "scope": "…"
  }
}
```

**Why.** One object keeps every Koinon name under the one prefix that `internal/project` defines, as decision 3
asks. A receiver reads one claim to find everything that is Koinon's.

**What we borrow.** Kubernetes puts its private claims in one object named `kubernetes.io`. GitHub Actions and
Vault use flat names with no prefix, and GitHub prefixes a group of claims (`repo_property_`).

**What differs.** A flat name with a domain prefix (`koinon.dev/org`) would also meet decision 3. It gives seven
top-level names in place of one, and no tool we read needs flat names for a passport.

### What stays

- Decision 4 (one audience), decision 5 (300 s by default, 900 s at most, 60 s of skew, the cache), decision 8
  (opt-in), decision 9 (revocation) and decision 11 (v0.2) do not change.
- The scrub by shape of 0097 12.5 matches the `typ` of P3 and needs no change.
- Not in #1746: the delivery on the MCP path, the header, the setting per server, `approval` and `act` (#1747);
  the introspection endpoint, the `jti` deny list and the bucket mirror; the cloud adapters of ADR 0043.

### Prior art

Read on 2026-12-10 at the commits named in the links.

- **Kubernetes ServiceAccount issuer**
  ([`pkg/serviceaccount/openidmetadata.go`](https://github.com/kubernetes/kubernetes/blob/b63bb470f728d1215ebf2aa9c11c91ca3cdcd210/pkg/serviceaccount/openidmetadata.go#L204-L265),
  [`jwt.go`](https://github.com/kubernetes/kubernetes/blob/b63bb470f728d1215ebf2aa9c11c91ca3cdcd210/pkg/serviceaccount/jwt.go#L159-L172),
  [`claims.go`](https://github.com/kubernetes/kubernetes/blob/b63bb470f728d1215ebf2aa9c11c91ca3cdcd210/pkg/serviceaccount/claims.go#L55-L70),
  [`externaljwt/apis/v1/api.proto`](https://github.com/kubernetes/kubernetes/blob/b63bb470f728d1215ebf2aa9c11c91ca3cdcd210/staging/src/k8s.io/externaljwt/apis/v1/api.proto#L28-L112),
  [`pkg/kubelet/token/token_manager.go`](https://github.com/kubernetes/kubernetes/blob/b63bb470f728d1215ebf2aa9c11c91ca3cdcd210/pkg/kubelet/token/token_manager.go#L172-L195)).
  The discovery document has `issuer`, `jwks_uri`, `response_types_supported: ["id_token"]`,
  `subject_types_supported: ["public"]` and the algorithms of the published keys, with no
  `authorization_endpoint`. The `kid` is the base64url SHA-256 of the DER public key. Private claims are one object,
  `kubernetes.io`. An external signer gets the payload from the API server and returns the header and the
  signature. It is also the source of the public keys: the API server calls `FetchKeys` and publishes what it
  returns. The kubelet renews a token after 80 % of its life.
- **Vault identity tokens**
  ([`vault/identity_store_oidc.go`](https://github.com/hashicorp/vault/blob/1dbd3f21bceca24be1b451bdc071e2d8711686a3/vault/identity_store_oidc.go#L213-L224)).
  A named key has `rotation_period` and `verification_ttl`, both 24 hours by default. It makes the next key and
  publishes its public key before it signs (`generateAndSetNextKey`, L1243-L1255). On rotation the old key stays
  for `verification_ttl` (`rotate`, L1745-L1790). The key set has a `Cache-Control` max-age (L1540-L1575).
- **SPIRE**
  ([server `pkg/server/ca/manager/manager.go`](https://github.com/spiffe/spire/blob/08cc5fe69574c3d898b04534eb129e1c8c036389/pkg/server/ca/manager/manager.go#L400-L460),
  [agent `pkg/agent/manager/manager.go`](https://github.com/spiffe/spire/blob/08cc5fe69574c3d898b04534eb129e1c8c036389/pkg/agent/manager/manager.go#L348-L386)).
  The server prepares a JWT key, publishes it in the bundle, and activates it later. The agent caches a JWT-SVID
  for each SPIFFE ID and audience, renews it when it expires soon, and returns the cached one when the renewal
  fails and it is still valid.
- **SPIFFE JWT-SVID**
  ([`standards/JWT-SVID.md`](https://github.com/spiffe/spiffe/blob/14c9d4ff5094a8a6bd1613136bba3d4e46a799f7/standards/JWT-SVID.md)).
  The `alg` must be one of a fixed list (RS256 and ES256 among them), and a validator rejects any other. `typ` is
  `JWT` or `JOSE`. One audience is "strongly recommended", because a token for two audiences can be replayed from
  one to the other.
- **GitHub Actions OIDC**
  ([`content/actions/reference/security/oidc.md`](https://github.com/github/docs/blob/4a89dab00fc8bd801f1bf08fda8dc19756159248/content/actions/reference/security/oidc.md)).
  The token has `iss`, `sub`, `aud`, `exp`, `iat`, `jti`, `nbf` and flat custom claims, and the example lives 300 s.
  For repositories made after 2026-07-15, or that opted in, the default `sub` holds immutable owner and repository
  IDs, because a name can be reused.
- **Keycloak pairwise subject**
  ([`SHA256PairwiseSubMapper.java`](https://github.com/keycloak/keycloak/blob/a29cc9040a923687d4a160cf5d73b79972642222/services/src/main/java/org/keycloak/protocol/oidc/mappers/SHA256PairwiseSubMapper.java#L50-L97)).
  The subject is a UUID made from the SHA-256 of the sector identifier, the local subject and a salt, with no
  length prefix. The salt is made at random once for each client's mapper and stored in it.
- **Google ID tokens**
  ([`idtoken/validate.go`](https://github.com/googleapis/google-api-go-client/blob/110a6572bab74e993dec9ce0958f49219aee49ac/idtoken/validate.go#L142-L178)).
  The validator compares `aud` with one expected value, refuses an expired token, and accepts RS256 and ES256 only,
  each against its own key set.
- **Specifications**, cited from their published text. The sites were not reachable from this session on
  2026-12-10, so they were not read again:
  [OpenID Connect Core 1.0 section 8.1](https://openid.net/specs/openid-connect-core-1_0.html#PairwiseAlg)
  (pairwise identifiers), [OpenID Connect Discovery 1.0](https://openid.net/specs/openid-connect-discovery-1_0.html)
  (provider metadata), [RFC 7638](https://www.rfc-editor.org/rfc/rfc7638) (JWK thumbprint),
  [RFC 8725](https://www.rfc-editor.org/rfc/rfc8725) sections 3.1 and 3.11 (one algorithm, explicit typing) and
  [RFC 9068](https://www.rfc-editor.org/rfc/rfc9068) section 2.1 (`typ: at+jwt`).

## Amendment 2026-12-11: a record with no run gets no run (#1758)

This changes item 5 of the amendment of 2026-12-08. The `RunGrace` window is gone. The maintainer
accepted this on 2026-12-10 (#1758). The full rule is in
[0050, amendment of 2026-12-11](0050-spend-ledger-ingestion-and-net-limits.md#amendment-2026-12-11-a-record-with-no-run-gets-no-run-1758).

- A usage record that names a run is attributed to that run when the run belongs to the record's agent,
  and to no run when it does not. This does not change.
- A usage record that names no run is attributed to no run. The ledger does not match it to a run by
  time. It counts against the agent's and the org's limits, not against the limits or the cost of a run.
  So a run loses the cost of the last requests that its actor makes after the binding ends, for example
  when the run is canceled.
- The fallback of item 2 stays: the request is served on the agent's key, and the counter
  `run_key_missing` and the warning stay. Its record has no run.
- No supported install runs a koinon-gateway older than #1737 next to this koinon-api.
  [0099](0099-no-schema-or-upgrade-promise-before-v0-3.md) gives no N-1 or rolling-upgrade guarantee
  before v0.3, so no supported install depends on an older koinon-gateway next to this koinon-api. The
  latest release, `v0.1.0-rc.41`, does not have #1737 or this change.
- A streamed record with no run is still marked cut when the agent's latest run was canceled at or
  before it, and at most `ledger.InFlightAfterEnd` before it. It keeps no run (the maintainer's decision of 2026-12-11,
  [0056, amendment of 2026-12-11](0056-model-providers-pricing-and-budgets-per-org.md#amendment-2026-12-11-a-streamed-record-with-no-run-is-cut-by-its-agents-cancel-1758)).
- The binding of the actor to its run (decision 7 and item 2), the passport's `run` claim (decision 3)
  and the budgets by agent do not change.

## Amendment 2026-12-14: the passport on the MCP path (#1747)

- Status: **Accepted** (2026-12-14). The maintainer decided D1 to D4 on #1747 after a research run, and D5.2
  and D6 after the review of this amendment.
- Issue #1747, part of #1354. It decides the four open points of #1747 and how koinon-gateway delivers the passport
  that the token service (P2) and the signer (#1848) make. Markers at decisions 3, 5, 6, 8, 12 and 13, and at P2.1,
  P2.2, P2.5, P4.1 and P5, point here.

**What exists before this amendment.** The token service (`internal/passportmint`, `GatewayPassportService.Mint`),
the signer and its client (`internal/gateway/passportroute`), the key table and the keeper (`internal/passportkeys`)
and the verifier (`internal/passport`), from #1746, #1846, #1847 and #1848. Nothing on the MCP path calls the client.
The passport setting of an org's server (D2) and the delivery are #1747 code, and they merge after this amendment.

### D1. The header

1. koinon-gateway sends the passport in the header `Koinon-Passport`, always: next to the static credential or the
   sign-in token of a server, and alone when a server has none. It never puts a passport in `Authorization`. This
   replaces the header rule of decision 6.
2. The gateway builds each upstream request itself, so a header that the agent sends never reaches a server, a
   `Koinon-Passport` header included.
3. No server credential uses the header name `Koinon-Passport` (any case), so a credential never takes the place of
   the passport. koinon-api refuses such a header name when a server is added or changed, and koinon-gateway refuses
   a target with such a credential header when it loads its State.

**Why.** `Authorization` belongs to the server's own sign-in: an MCP server "**MUST** only accept tokens specifically
intended for themselves" in it, and the passport is not a token for the server's own authorization. One header for
every server gives server owners one rule.

**What we borrow.** The OAuth Transaction Tokens draft
([`draft-ietf-oauth-transaction-tokens.md`](https://github.com/oauth-wg/oauth-transaction-tokens/blob/main/draft-ietf-oauth-transaction-tokens.md),
read on 2026-12-14 at its `main` branch; the draft names itself `-latest`). Section "Using Txn-Tokens": "the standard
HTTP `Authorization` header MUST NOT be used because that may be used by the workloads for other purposes". Section
"Txn-Token HTTP Header": the token goes in its own header, and "The value of this header MUST be exactly one
Txn-Token." The MCP specification 2025-11-25, Authorization (`docs/specification/2025-11-25/basic/authorization.mdx`
in modelcontextprotocol/modelcontextprotocol): a server accepts in `Authorization` only tokens meant for itself.
RFC 6648: no `X-` prefix for a new header, as Koinon's `Koinon-Actor-Token`.

**What differs.** The header has its own name, not `Txn-Token`: a passport is not a transaction token (its `aud` is one
server, not a trust domain, and it carries an agent, a run and an approval).

### D2. The setting of an org's server

1. The passport is off for every server that an org registers. An org admin turns it on for one server; each change
   writes the org audit event `mcp_server.passport.set`, and the Servers page shows it.
2. Koinon's own tool servers always get a passport: the GitHub tools, the agent tools (`ask_user`) and the
   approval-gated proxy of an org's server. A built-in target, which runs in the gateway itself, gets none
   (`MCPTarget.WantsPassport`).

**Why.** The server record cannot tell a server that the org runs from a third party's, and a passport names the
agent, the run and who asked for the work.

**What we borrow.** GitHub Actions: an OIDC token is made only for a job that asks for `id-token: write`. Kubernetes:
a projected service account token is a volume that a pod asks for, with an explicit audience.

### D3. The approval passport

1. The executor's call names its approval in `_meta["dev.koinon/approval"]`, as today. The gateway reads that value
   only on a call made with the org's executor key (`<org>/mcp-exec`), and drops it from every other caller.
2. The gateway hashes `mcpask.Canonical(received arguments)` with SHA-256, not the raw bytes: the transport may encode
   the arguments again, and `Canonical` gives the same bytes for the same object. Its Mint request names the org, the
   approval ID and the hex hash. It names no agent, run or approval scope: the token service reads them from the
   approval row.
3. The token service gives an approval passport only for an approval row of the same org whose status is `approved`,
   whose target is the server of the audience, whose tool is the called tool, and whose `args_sha256` equals the
   hash. It refuses one for a row that is `executed`, so a call that already ran gets no new passport. A retry before
   the call was sent finds the row still `approved`. The row's `expires_at` is the time limit for the decision, so
   the token service does not check it again. When the row names an approval scope, the scope check of P2.2 applies
   (`scope_revoked`). A row past its time limit with no decision has the status `expired`, so the status check
   refuses it.
4. The run checks of P2.2 apply to the run of the row, with one change: a run that is `parked` with the park reason
   `approval` is accepted, because the run stays parked while its approved call runs. A run that ended gives
   `run_ended`; an archived or paused agent and a budget that is spent give their reasons of P2.2.
5. Any other mismatch gives the new fixed reason `approval_refused`. The executor treats a refusal with a fixed reason
   as final: it records the call as failed and does not try it again. When the gateway cannot get a passport because
   koinon-api or the signer does not answer, the call was not sent, and the executor tries it again.
6. The passport: `sub` is the asking agent (pairwise for an org's server), `run` is the run of the approval row, and
   `act` is `{"sub": "mcp-exec"}` at the top level (RFC 8693, as decision 3 says). `mcp-exec` is the fixed name of the
   executor, not an internal ID, so it stays clear in every passport. The Koinon claims get `approval`, an object:
   - `decision`: `ask` or `allow`, the decision of the row;
   - `approvers`: the user IDs of the people who approved, left out for `allow`: no person decided that call (an
     approval scope or the Trusted preset did);
   - `scope`: `{id, kind, exp}` of the approval scope the call ran under (`kind` is `task` or `agent`, `exp` the
     scope's expiry in seconds since the epoch), left out when there is none;
   - `args_sha256`: the hex hash of D3.2, as `approval_requests.args_sha256` holds it.

   The approval ID is not a claim, and the server does not get it: koinon-gateway sends no `_meta` of the caller
   upstream. A server owner binds a passport to a call by `args_sha256`. P4 applies to every ID in `approval` (P4.1 labels below).
7. The passport cache key holds the approval ID (D4.4), and an approval passport is not cached.

**Why.** The token service decides from its own records; the caller only names the approval. Only koinon-api uses the
executor key, and the hash binds the passport to the one approved call.

**What we borrow.** Transaction Tokens, section "Txn-Token Request Processing": "The TTS is authoritative for the set
of claims made available in the `rctx` claim". Section "Txn-Token as a `subject_token`", for a replacement token: the
TTS "MUST NOT enable modification to asserted values that expand the scope of permitted actions". RFC 8693: `act` names the party that acts for the subject.

**What differs.** The approval is a claim in the `koinon.dev` object, not an RFC 9396 `authorization_details` entry:
it records a decision that was made, not a request for one.

### D4. `scope`, the tool and the cache

1. `scope` is the JSON-RPC method: `tools/call` for a tool call and `tools/list` for a list. RFC 8693 reads `scope`
   as a list of space-separated values, so no tool name goes inside it.
2. Only these two requests carry a passport. The other messages of the upstream session (`initialize`, notifications,
   `ping`) carry none, and a receiver does not refuse them for that: the gateway pools the session for each target
   and agent, so these messages do not belong to one call or one run.
3. The Koinon claims get `tool`: the exact name of the called tool, on a `tools/call` passport only.
4. The key of the gateway's passport cache holds every claim that can differ between two passports, the org and the
   subject first: (org, subject, run, audience, scope, tool, approval). The gateway reuses a cached passport only for
   a request whose key is equal in all of them, and asks again at 75 % of its lifetime (P2.5).

### D5. Calls with no run

_(Changed 2026-12-15, #1747: an approved executor call re-checks the tool list of its target with the discovery
passport – see the [amendment of 2026-12-15](#amendment-2026-12-15-the-executors-tool-list-recheck-1747).)_

1. **The executor** has no run of its own. Its call gets an approval passport (D3), with the run of the approval row.
   A call with the executor key that names no approval gets no passport, and a target that wants one refuses it.
2. **The prober** (`<org>/mcp-probe-<server>`, `gatewayplan`) lists the tools of a server for discovery, with no agent
   and no run. It gets a discovery passport with the fixed subject `koinon:<org>:mcp-probe` (pairwise for an org's
   server), no `run`, `agent` or `task`, and `scope` `tools/list` only. The token service mints it only for a server
   of the prober's org. A receiver reads a passport with no `run` as discovery.
3. Any other request with no run gets no passport. A call to a target that wants one is refused with a fixed reason,
   and nothing goes upstream.

### D6. The issuer of an install

1. The chart gives koinon-gateway and koinon-api the passport issuer: the origin of `publicUrl` (or of the ingress or
   httpRoute host) when one is set, else the in-cluster URL of koinon-api (`http://<api service>.<namespace>.svc:<port>`).
   So every install can sign passports when the gateway key is on (the default). Without the gateway key there is no
   signer: koinon-gateway logs one error at start and refuses each call to a target that wants a passport
   (`passport_unavailable`). The chart does not refuse such an install; its notes and the admin docs say that the MCP
   path needs the gateway key.
2. Koinon's own tool servers verify a passport against the key table in Postgres (P3.6), so for them the issuer is
   only a string. They always require a passport and never fall back to the agent header alone. A target that wants a
   passport and gets none refuses the call (`passport_unavailable`).
3. An org's server outside the cluster fetches the JWK set from the issuer. In an install with no public URL it cannot
   reach it. The admin docs say so: such an install sets `publicUrl`, or the admin leaves the passport off for that
   server.

**Why.** No install breaks, and no value file changes. A required public URL would also change the session cookie
and the install binding (ADR 0110) of local and test installs.

### What the delivery does

- The State gains the org UUID of each key and actor, next to the slug, as new add-only fields `Key.org_id` and
  `EgressActor.org_id`.
  The Mint request names the org by that UUID: a slug can name a later org after a delete, the UUID never does.
- The run of the actor token or the run key reaches the credential source of each upstream request.
- Each `tools/call` and `tools/list` request to a target that wants a passport carries one for the run of that
  request (D4.2).
- On one `tools/list` that fans out to several targets, each target gets only its own passport, and a target that
  wants none gets none.
- A refusal of the token service or of the signer refuses the call; nothing goes upstream.
- The gateway gets the passport of a call before its other checks that can wait or go upstream (the tool list
  check, the call check that may ask a person), so no person approves a call that cannot run. It asks the cache
  again just before the call, because a wait for a person can outlast a passport.
- A relist that a target asks for (`notifications/tools/list_changed`) has no caller of its own. It gets its
  passport for the last caller of the pooled session.
- When koinon-api does not answer, or the refusal is transient (the bullet on the executor's call below names the
  reasons), the cache serves the passport it holds until its `exp`, and asks again at most every 10 seconds.
- An approval passport is never cached: the token service checks each call of an approval, so a call that already
  ran gets no passport (D3.3). The executor's approved call does not read the tool list again: the approval bound the
  tool's content hash, and koinon-api checks that hash before the call. _(Changed 2026-12-15, #1747: an approved
  executor call re-checks the tool list of its target before it is sent – see the [amendment of 2026-12-15](#amendment-2026-12-15-the-executors-tool-list-recheck-1747).)_
- The executor's call learns a refusal on the passport step as a JSON-RPC error: `-32600` (Invalid Request) for a
  final refusal, and the gateway code `-32003` (not sent) for a transient one, so koinon-api tries the call again
  (D3.5). Each fixed reason has a class. A refusal is transient when koinon-api or the signer did not answer, the
  signer holds no key that may sign now (`no_signing_key`, `key_expiring`), or the key table could not be read or
  does not hold the signing key yet (`unavailable`, `unknown_key`). Every other refusal is final, also a request that
  koinon-api rejects (it names no actor of its records, `invalid_request`).
- The call log holds a refusal on the passport step as `refused_guard`, with the fixed reason as verdict.
- No log line, span, audit row or `mcp_call_log` row holds a passport. They may hold its `jti`.
- Koinon's own tool servers accept a `tools/call` or `tools/list` only with a valid passport for their audience whose
  `agent` is the agent of the agent header.

**Prior art of the retry and cache rule.** The Kubernetes kubelet keeps a token that is still valid when its refresh
fails, and asks again later
([`pkg/kubelet/token/token_manager.go`](https://github.com/kubernetes/kubernetes/blob/b63bb470f728d1215ebf2aa9c11c91ca3cdcd210/pkg/kubelet/token/token_manager.go#L172-L195)).
The cache does the same for a passport after a transient refusal. [AIP-194](https://google.aip.dev/194) retries
`UNAVAILABLE` and not `PERMISSION_DENIED` or `FAILED_PRECONDITION`. The two classes of a refusal follow that split: a
transient refusal is an outage that a later try can pass, and a final refusal is a decision of the token service.

### What changes elsewhere in this ADR

- Decision 3: `scope` holds the method (D4.1), not the allowed tools; `act` is `{"sub": "mcp-exec"}` (D3.6).
- Decision 5 and P2.5: the cache key is (org, subject, run, audience, scope, tool, approval) (D4.4).
- Decision 6 and the diagram: the header is `Koinon-Passport`, and koinon-gateway builds it, not ext_authz (D1).
- Decision 12.4: the passport is on for Koinon's own tool servers. An org's server, org-run included, gets it when an
  admin turns it on (D2).
- Decision 13: `act.sub` is `mcp-exec`, the fixed name, in every passport (D3.6).
- P2.1: the org is its UUID from the State; an executor request names the approval and the hash instead of the agent
  and the run (D3.2); the request names the tool of a `tools/call` (D4.3).
- P2.2: the new reason `approval_refused` (D3.5); a run parked for `approval` passes for an approval passport (D3.4).
- P4.1 and P4.2: the claim labels add `approval.approvers` and `approval.scope`. These IDs are pairwise for an org's
  server. `decision`, `scope.kind`, `scope.exp` and `args_sha256` are not internal IDs and stay clear.
- P5.1 and P5.4: the Koinon claims add `tool` and `approval`; `scope` holds the method (D4.1).

### What stays

- P1, P3, the signer, the keys and the verifier do not change.
- Decision 11 (`on_behalf_of`, v0.2) and the audit actor fields of decision 10 stay out of scope.

## Amendment 2026-12-15: the executor's tool list recheck (#1747)

- Status: **Accepted** (2026-12-15). The maintainer decided it on #1747.
- It replaces D5 of the amendment of 2026-12-14 and its bullet on the executor's tool list. D3 does not change.

### D5. Calls with no run (whole rule)

1. **The executor** has no run of its own. Its call gets an approval passport (D3), with the run of the approval row.
   The gateway gets that passport once for each call and sends it with that call. A call with the executor key that
   names no approval gets no passport, and a target that wants one refuses it.
2. **The executor's tool list recheck.** An approved executor call re-checks the tool list of its target before it is
   sent, as every call does (the tool list check of ADR 0097). A tool whose text is not the approved text is refused,
   and nothing goes upstream. For a target that wants a passport, the list carries the discovery passport of D5.3. A
   recheck that gets no discovery passport ends the call with the refusal of the passport step, and nothing goes
   upstream.
3. **The discovery passport.** The prober (`<org>/mcp-probe-<server>`, `gatewayplan`) lists the tools of a server for
   discovery, and the executor lists them for D5.2, with no agent and no run. They get a discovery passport with the
   fixed subject `koinon:<org>:mcp-probe` (pairwise for an org's server), no `run`, `agent` or `task`, and `scope`
   `tools/list` only. The token service mints it only for an org's server of the caller's org. A receiver reads a
   passport with no `run` as discovery.
4. Any other request with no run gets no passport. A call to a target that wants one is refused with a fixed reason,
   and nothing goes upstream.

**Why.** The tool list check refuses a tool whose text changed after an admin approved it, also between two probes. An
approved call is no exception. A list names no call, so the discovery passport, which names no agent and no approval,
is enough for it; the passport of the call itself stays the only one bound to the approval.

