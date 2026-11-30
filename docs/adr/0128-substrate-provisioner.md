---
status: accepted
date: 2026-11-26
area: runtime-sandbox
tags: [sandbox, security, identity, kubernetes]
relates: ["0002", "0075", "0106", "0119", "0120"]
---
# 0128. A provisioner holds the global Substrate role

- Status: Accepted (decided by the maintainer on 2026-11-26)
- Date: 2026-11-26
- Area: runtime-sandbox
- Tags: sandbox, security, identity, kubernetes
- Relates to: [0119](0119-agent-substrate-execution-layer.md) (this ADR sets the principals of its Substrate driver), [0002](0002-namespace-per-org-isolation.md), [0075](0075-isolation-tiers.md), [0106](0106-install-mark-owns-openshell-objects.md), [0120](0120-execution-hardening-defaults.md)
- Issue: #1398

## Context

The Substrate driver of the reconciler has no role in Substrate's API. The first task of the Substrate
kind leg fails with `PermissionDenied: principal "user:system%3Aserviceaccount%3Akoinon%3Akoinon-reconciler"
lacks "can_get" on "atespace:kw-..."`. Every real install has this error.

The cause is in Substrate v1.0.0 (the pin of Koinon):

- Only the global role `owner` can create an atespace (`cmd/ateapi/internal/authz/model.fga:56`,
  `registry.go:167`). No narrower role can, and no scope by name prefix exists.
- Creating an atespace gives the caller no role on it (`controlapi/atespace.go:49-63`).
- The install gives only the default owner `system:serviceaccount:ate-system:ate-client` a role.
- A write of an access policy replaces the whole policy (`authz/policy_manager.go:118-150`).
- A caller with no role gets `PermissionDenied`, not `NotFound`, for an atespace that does not exist.

Koinon makes one atespace for each org (ADR 0002), once, and never deletes it (`internal/execution/names.go`,
`internal/reconciler/reconciler.go`). So the creation is rare. The reconciler needs `editor` in the atespaces of
its orgs. Agentd calls only `Exec` and `Upload`, which read the actor. It never suspends or resumes, so it needs
`viewer` only.

The simple fix gives the reconciler the global `owner` role. Then a compromise of the reconciler (a large
component that reads run state and drives every sandbox) gives full Substrate admin: delete every atespace,
rewrite the global policy, and control the atespaces of another product on a shared Substrate (ADR 0119 D4).

## Prior art

- Substrate's own guide (`docs/guides/authorization.md`) says to give day-to-day principals `owner` in the global
  policy, where it can be revoked, and not to make them bootstrap owners. This ADR follows it.
- Kubernetes splits a privileged task from a large controller by ServiceAccount. A small component that holds the
  right to grant, and takes no untrusted input, is the usual answer when the platform has no scoped create right.
- No upstream work on a scoped create right was found: PR 3527 (an operator role) does not help with creation.
  The research report is `2026-11-26-substrate-authz` of the koinon-research workflow.

## Decision

1. **A provisioner holds the global `owner` role.** It is a small Deployment with its own ServiceAccount
   (`koinon-provisioner`). It does one job: it creates the atespace of an org and writes the access policy of
   that atespace. No other Koinon component holds a global role in Substrate.
2. **The principals.**

   | Component | Principal | Role |
   |---|---|---|
   | provisioner | `system:serviceaccount:<ns>:koinon-provisioner` | `owner` in the global policy |
   | reconciler | `system:serviceaccount:<ns>:koinon-reconciler` | `editor` in each org atespace |
   | agentd | `system:serviceaccount:<ns>:koinon-agentd` | `viewer` in each org atespace |

   The provisioner owns the whole policy of an org atespace, so a full replacement is safe. It writes exactly
   these two bindings and so also removes a member that someone added.
3. **The provisioner is a mode of the reconciler binary** (`koinon-reconciler provision`). It needs no new image,
   no release job and no database credential. It runs in its own pod with its own token, so the reconciler pod
   never holds the provisioner's token. Its code lives in `internal/substrateauthz`.
4. **The interface.** The reconciler asks over HTTP: `POST /v1/atespaces` with `{"name": "kw-<16 hex>"}`.
   - The name must match `kw-` and 16 lower-case hex characters, the form of `execution.WorkspaceName`. The
     provisioner touches no other atespace.
   - The caller sends a projected ServiceAccount token with the audience `koinon-provisioner`. The provisioner
     checks it with a TokenReview and allows only the reconciler's username. A valid token of another component
     gets 403. A NetworkPolicy also admits only the reconciler pods to the port.
   - The call is idempotent: it creates the atespace when it is missing, and it writes the policy when that is
     missing or differs. It repairs drift and adopts an atespace that exists from before the provisioner.
   - Failure: 400 for a bad name, 401 and 403 for the caller, 502 when Substrate refuses or is not reachable.
     The driver fails `EnsureWorkspace` with `ErrUnavailable`, and the reconciler retries on its next pass, as for
     any other prerequisite. The provisioner keeps no state.
5. **When the reconciler asks.** `EnsureWorkspace` reads the atespace first. Only when that returns `NotFound` or
   `PermissionDenied` does the driver ask the provisioner, then read again. A running install thus makes no call
   to the provisioner. With a provisioner set, the driver never calls `CreateAtespace`.
6. **The installer adds the provisioner to the global policy** (`koinon-api substrate install`), as a revocable
   member and never as a bootstrap owner. It reads the policy, adds the member and writes it with the uid and the
   version it read. It keeps every other member. It creates the policy when there is none. A change in between
   fails the write, and the step reads again (up to 5 times). It writes nothing when the grant exists.
7. **Upgrade** runs the same installer step. An upgrade of an existing install thus adds the grant and keeps the
   other members. The atespaces that exist from before get their policy at the next ask of the reconciler: the
   first read as the reconciler gives `PermissionDenied`, and the provisioner then writes the policy.
8. **The kind leg and CI** get the grant from the same installer call. They add no other component to the global
   policy.
9. **The installer's identity.** The installer acts as `ate-client`, the default bootstrap owner of the install:
   it mints a short-lived token for that ServiceAccount (audience `api.ate-system.svc`) and calls ateapi through a
   port-forward to the api server pod. The installer checks the api server's certificate before it sends the token:
   the CA is the ClusterTrustBundle of Substrate's servicedns signer (`servicedns.podcert.ate.dev/identity`, label
   `podcert.ate.dev/canarying=live`), and the name checked is `api.<namespace>.svc`. `--api-ca-file` replaces the
   bundle. No CA is an error: the installer never skips the check. An install whose bootstrap owners are another
   principal passes a token file instead (`--api-token-file`).

## Threat model

- **Who attacks:** a compromised reconciler or agentd pod, or another pod in the cluster.
- **What they reach:** the reconciler can use the provisioner's interface, but only for names of the form
  `kw-<hex>`, which only create an empty atespace with Koinon's policy. Agentd and any other pod are refused
  (403) and cannot reach the port (NetworkPolicy). Neither holds a Substrate global role: they cannot create or
  delete an atespace, change a policy, or touch an atespace of another product.
- **The provisioner's own exposure:** it takes no model traffic and no agent output. Its only input is a name that
  it validates. It holds the global `owner` token, projected for the audience of Substrate's api and mounted only
  in its pod.
- **What is left:** the provisioner can still delete or rewrite anything in Substrate if it is compromised. The
  traffic to the provisioner is plain HTTP inside the cluster: a projected token that is replayed works only
  against the provisioner, for the reconciler's name, and the call only creates an atespace. The installer's
  port-forward verifies the api server certificate. The token that the installer mints lives for ten minutes. A token from `--api-token-file` has the life that its issuer gave it.

## Consequences

- One more pod, ServiceAccount, ClusterRole (TokenReview), Service and NetworkPolicy in the chart.
- The reconciler no longer needs, and no longer gets, a Substrate global role.
- Exit condition: Substrate has no scoped create role and no owner grant for the creator. When a Substrate
  release adds one, check whether the provisioner can drop to it or be removed. The gap is recorded here and in
  #1398. Nobody files it upstream (a human may raise it in their own words).
- Atespace names stay stable for each org and are never reused. If Koinon ever deletes an org atespace, read
  upstream issue 3255 (a re-created name inherits grants) first.

## Amendment (2026-11-28, issue #1548): the install owner is in the atespace name, and the provisioner refuses a foreign policy

The maintainer decided this on 2026-11-28 (option C of the study of issue #1548). It changes decisions 2, 4, 5
and 7 above and the threat model. Items 4 and 6 below, and the rehome failure in item 3, follow maintainer
decisions of 2026-11-29, after a lab proof on two installs and of the delete order.

**Why.** Decision 4 let the provisioner own the whole policy of an org atespace and replace it when it differs.
Two installs on one Substrate that share a database (a restore next to the live install) then rewrote each
other's policy on every pass, and between the rewrites each one drove the other's actors by name. Substrate
v1.0.1 has no label on an atespace, so the install mark of [0106](0106-install-mark-owns-openshell-objects.md)
cannot be a label there.

**Decision.**

1. **The owner is in the name.** An atespace is named `kw-<8 hex of OwnerID>-<16 hex of a hash of the owner and
   the org>`: 28 characters, inside the 63-character label limit. The owner ID is the hash of the install mark
   Secret of [0106](0106-install-mark-owns-openshell-objects.md). The mark is not in Postgres, so a restored
   database gets other names and makes its own atespaces. The Substrate driver, the reconciler and agentd all
   need the mark, and Substrate refuses to start without it. The driver returns `ErrForeign` for any atespace
   whose name is not of its install, on every method (actors, snapshots, exec, upload, egress).
2. **The provisioner refuses a foreign policy.** It still creates an atespace and owns its policy, but it does not
   replace a policy that names a ServiceAccount principal that is not its own reconciler or agentd. It answers
   HTTP 409, and the client maps that to `ErrForeign`. The refusal comes before every write the provisioner makes
   for the atespace, so the actor repoint, template, token and egress writes are blocked too. A policy with other
   members (a person) is still replaced, as before. The provisioner also gets the install mark (the same
   `KOINON_INSTALL_MARK` that the reconciler and agentd get). It accepts only a name in the install-owned form
   (`kw-<8 hex>-<16 hex>`) that starts with its own owner prefix. It refuses a name of another owner with HTTP 403
   (`ErrOwner`) before any call to Substrate. The adopt step (decision 5) does not use this interface and keeps
   its own checks.
3. **The reconciler records the refusal.** An `ErrForeign` answer marks the sandbox with the reason
   `OwnedByAnotherInstall` ([0106](0106-install-mark-owns-openshell-objects.md) decision 3) and acts on nothing
   else in that org. A recorded workspace name that is not of this install is replaced (the sandbox rows are
   rehomed to fresh actors in the new atespace). Only the row of an active agent moves: a draft or archived
   agent gets no provisioner call, and its row waits, untouched, until the agent is active again. The move points
   the restore of the new sandbox at the newest complete checkpoint of the row's home generation that the restore
   can see (the epoch and deleted-repository filters of the restore list), in the same write, because no home gate
   runs for a sandbox of another install; with no checkpoint, the new sandbox starts with no restore. The same
   write releases a restore claim of the old sandbox. A row that this install may not run (its rehome failed, it
   waits for its agent, it still names an atespace of another form, or it has `OwnedByAnotherInstall`) keeps its
   recorded gateway key in the gateway state, so the key is not revoked by omission, but the State carries no actor
   and no forge credential for it: a token or a credential of another install's sandbox never identifies the agent.
   The rehome in the reconciler's prepare phase and a sandbox job handle `ErrForeign` the same way (the key stays;
   the actor and the forge credential go; the row records `OwnedByAnotherInstall`). A sandbox job that finds the
   refusal acts after the State of its pass is published, so the actor goes from the next pass. The prepare phase
   keeps a failure cache per pass: an org whose atespace could not be ensured is not asked again in that pass, and
   after the first answer that the provisioner or Substrate is not reachable, no other org is asked either. Each
   call there has its own timeout (at most 10 seconds). So a provisioner that is down costs one call per pass, not
   one per row.
4. **A re-created atespace is recorded, not refused.** When the atespace UID differs from the recorded one under
   the same name, the atespace was deleted and made again and its actors are gone. A hard refusal would stop a
   legal re-creation (an operator deleted the atespace), so the reconciler goes on and makes the sandboxes again.
   It records the event: a warning in its log that names the org, the counter
   `koinon_reconciler_atespaces_recreated_total` (no labels, [0023](0023-observability-and-audit.md)), and the reason
   `AtespaceRecreated` on the org's sandboxes until each one is ready again.
5. **Takeover is an explicit step.** `koinon-api substrate adopt` runs as the Substrate global owner, lists the
   atespaces with the owner prefix of the install mark and writes this install's policy over each one. It needs
   the old mark Secret, as in 0106. It is never done over HTTP and never by the reconciler. The operator names the
   install it replaces (`--from-namespace`, `--from-release`). Adopt overwrites only a policy whose ServiceAccount
   members are exactly that install's reconciler and agentd. When one policy names any other ServiceAccount, it
   refuses the whole takeover and writes nothing. It first prints the members it will replace. Without `--yes` it
   writes nothing and exits non-zero; it never prompts. The provisioner checks each policy again in the write.
6. **The legacy atespaces are removed when ownership is proven (issue #1563, amendment of 2026-11-29).** An org
   atespace of the old form (`kw-<16 hex>`) is removed by the install of this release, in the background, and
   only under the rules below. The driver still refuses its name, so no other Koinon component touches it.
   - **Interface.** This adds a second path to decision 4: `POST /v1/legacy-atespaces` with
     `{"name": "kw-<16 hex>"}`, with the same token, TokenReview and NetworkPolicy, and only for the reconciler.
     One call is one bounded step. The answer is 200 with `{"step": "<stage>"}`: `actors`, `tags`, `templates` or
     `atespace` while that stage still has an object, `done` when this call deleted the atespace, and `absent` when
     the atespace was not there (never made, or deleted before). The reconciler counts `deleted` only when its own
     run deleted something. The other answers are 400 for a name that is not of the old form, 401 and 403 for the
     caller, 409 for a foreign policy, 422 for an unproven one and 502 when Substrate refuses or is not reachable.
     `POST /v1/atespaces` does not accept the old form, so no Koinon call makes a `kw-<16 hex>` atespace again.
   - **Ownership.** The provisioner removes an atespace only when its access policy names exactly this install's
     reconciler and agentd ServiceAccounts and no other member. A policy with a ServiceAccount of another install
     is `foreign` (HTTP 409, `ErrForeign`). Any other policy is `unproven` (HTTP 422, `ErrUnproven`): no policy, a
     missing member, a person as member, or a tag that is not scoped to the atespace. The reconciler leaves both
     alone. It writes one warning per atespace and counts it in `koinon_reconciler_legacy_atespaces_total` with the
     fixed label `result` (`deleted`, `retained`, `foreign`, `unproven`, `error`; no org or agent ID,
     [0023](0023-observability-and-audit.md)).
   - **Retained homes stay.** An atespace that any sandbox row of the org names stays, whatever the row state and
     the agent status. This includes draft and archived agents, whose rows `rehome` does not move. An atespace that
     the `org_workspaces` row of the org names also stays: a reconciler of an older release reads the name there.
     The reconciler reads these rows before every call, so a row made between two calls stops the clean-up.
   - **Hold (decision of 2026-11-30).** The old actor is the only copy of the home work since the last complete
     checkpoint (ADR 0032). So the reconciler keeps each legacy atespace for a hold period:
     `execution.substrate.legacyCleanup.holdAfter`, 168h by default. The hold starts at the first time the clean-up
     sees no row that names the atespace. The clean-up reads the rows first, so this time is after the move of the
     last row. The reconciler writes this time once to `legacy_atespace_holds` in the database. A new leader or a
     restart reads it and does not start the hold again or skip it. When a row starts or stops to name the atespace,
     the hold ends, and the next time no row names it starts a new full hold. Triggers on `agent_sandboxes` and
     `org_workspaces` (migration `00123`) delete the record in the transaction that changes the row. So a write of
     the reconciler that fails, a row that comes and goes between two visits, a change of leader and a write of an
     older release cannot keep an old start. The reconciler reads the start from the database at every check and
     does not keep it in memory. The triggers fire only when the old or the new name has the legacy form, so other
     writes to these tables cost only that check. A hold of `0s` is allowed, but only when the operator
     sets it. During the hold the reconciler makes no call for the atespace, so the old actor and its home stay as
     they are. To keep work from an old home, an operator finds the atespace and the start of its hold in
     `legacy_atespace_holds`, sets a longer `holdAfter` if it is necessary, and copies the files out of the old
     actor with the Substrate admin access of the operator. Koinon v0.1 has no command that copies a home out of an
     actor, and `kubectl-ate` v1.0.1 can resume an actor and forward a port to it but cannot copy files.
   - **Runs from before the move.** A koinon-agentd of an older release fixes the atespace of a run at the start of
     its turn (`internal/agentd/run.go`) and drains for up to `agentd.drainDeadlineSeconds` (300 s by default) after
     the row moved. So an atespace also stays while the org has a run that is not finished (not `succeeded`,
     `failed` or `canceled`) and that was made before the start of the hold. This applies after the hold too, and
     with a hold of `0s`. The check uses `created_at`, which is not later than the start of the run, so it also
     keeps the atespace for a run that was made before the move and started after it. That is safe: such a run uses
     the new atespace, and it ends.
   - **Trade-off.** After the hold, the reconciler deletes the old actor and its home. Work in it that no complete
     checkpoint holds is then lost. A longer hold keeps the old actors (and the resources they use in Substrate)
     longer. The default of 7 days gives an operator time to see the release note and copy what is necessary.
   - **Order.** Actors first, then tags, then templates, then the atespace, one bounded step per call (50 objects,
     20 s per Substrate call). The provisioner never goes past the actors while one is left, also one in the state
     deleting: Substrate deletes a tag that an actor borrows and the actor loses its home. `DeleteAtespace`
     answers "not empty" while an object is left, so a late object is never lost.
   - **Fence.** No reconciler of an older release may still create an actor in the atespace. Every release takes
     the same Postgres advisory lock as leader, so while this process leads, no other reconciler passes. The
     clean-up runs only inside one lead, starts after a grace and ends with the lead. The chart sets the grace to
     `agentd.drainDeadlineSeconds` plus 60 s (360 s by default); the reconciler's own default is 6 minutes. The
     grace is longer than the heartbeat plus ping timeout of the previous leader (8 s by default) and longer than
     the drain of an old koinon-agentd plus 30 s. It gets the fenced context of the lead and checks
     the fence (issue 635) before every call: a lead whose lock connection is not confirmed within that bound makes
     no call, and its sweep stops. It keeps nothing across leads. The provisioner is
     stateless and does not read the database. A pod of an old release that waits in the rollout only waits for the
     lock; if it takes the lock after this lead ended, the next lead starts the clean-up again.
   - **A re-created name (upstream issue 3255).** Read for Substrate v1.0.1: `DeleteAtespace` deletes the access
     policy row (foreign key `ON DELETE CASCADE`) and the authorization tuples of the atespace object in the same
     Postgres transaction as the atespace (`atepg/atespace.go`, `authz/policy_manager.go`
     `DeleteAtespacePolicies`). Actors, tags and templates have no tuples of their own; their access comes from the
     atespace object. So no grant of the deleted atespace stays. Only the global policy stays, and it never named
     the atespace. Also, no Koinon component makes a name of the old form again (see Interface). A new atespace
     with the same name, made by someone else, thus gets no grant of the old one. Check this again at each
     Substrate update.
   - **Not in the pass.** The clean-up is its own goroutine with bounded calls, a per-org backoff (30 s, doubled, 1 h
     cap) and a state of a few words per org (cap 100,000 orgs). Every call waits at least one second after the
     previous call, also a call for an org that has no legacy atespace, because each call costs the provisioner a
     TokenReview. A new leader with many orgs thus does not burst the Kubernetes API server. A failed call does not
     change the recorded state of the org, so the counter does not count a `retained`, `foreign` or `unproven`
     atespace again after the failure. A pass, a gateway State or the revocation of a
     key never waits for it, and a failure never fails a pass.

   The lab proof found two facts that the clean-up keeps: `DeleteAtespace` answers "not empty" while an actor, a tag
   or a template is left, and Substrate deletes a tag that an actor still borrows.

   **Amendment (2026-11-30, issue #1560): one path deletes tags, and it refuses a borrowed tag.** Only
   `Provisioner.DeleteTags` (`internal/substrateauthz/tags.go`) deletes a Substrate tag in Koinon. An actor borrows a
   tag when its `source_tag` names the tag and it has no snapshot with owner `ACTOR` (it was not suspended since it
   was made). The pinned Substrate (v1.0.1, 20778a6d; `ateapi` `workflow_tag.go` `DeleteTag`, `actor.go`
   `CreateActor`) has no in-use check on a tag delete. So `DeleteTags` lists the actors of the atespace first and
   deletes no tag of the batch when one is borrowed (`ErrBorrowed`). The legacy clean-up answers that as HTTP 409
   with `Koinon-Refusal: borrowed`; the reconciler retries it with its backoff and does not leave the atespace
   alone. An actor made after the listing is not seen, as in Substrate itself; the fence of the reconciler covers
   the legacy path. A guard inside Substrate is not in this amendment.

**Known limits (issue #1558).** One Substrate has one Koinon install for now. The installer (`koinon-api substrate
install`) merges the router allow-list `--ingress-allowed-spiffe-ids`: it keeps every identity in the live flag and adds
the ones of this install, in a stable order, so a second install never drops the live agentd. A stale identity of an
uninstalled install stays in the flag, because the installer never drops a live one by itself. It prints the IDs kept
and added, and the operator removes a stale ID with the repeatable flag `--remove-router-id <spiffe id>`; the installer
refuses to remove the atenet client and the agentd ID of this install. The shared objects stay
single-owner: the WorkerPool, the `ate-workers` Namespace and the ConfigMap `ate-system/koinon-imagecache-ca`. The
chart refuses a second install. The `imagecache-ca` hook Job stamps the ConfigMap with `koinon.dev/install-owner:
<namespace>/<release>` and fails, before it writes anything, when another install owns it; the message names the owner. A
ConfigMap without the stamp (from an earlier chart) is adopted by the first install that runs. Without the image cache,
Helm's own ownership check refuses the Namespace and the WorkerPool of another release. Limits: the refusal needs
`helm install` or `helm upgrade` with hooks, so it does not run under `helm template`, a plain `kubectl apply` or
`--no-hooks`; Argo CD runs hooks, but renders the chart with `helm template`, so it does not get Helm's ownership
check. A copied install mark does not change this. Full multi-install support (per-install pools, namespaces and CA)
is a later issue; until then restore into a separate Substrate.

**Threat model.** A copied install mark is the same owner: two installs with one mark still share names, and the
policy check is then the only guard. The provisioner and a person with the global owner role can still bypass
both layers, as before. The name is a convention. Substrate's access policy is the enforcement. With decision 6,
a compromised reconciler can also make the provisioner delete a legacy atespace (`kw-<16 hex>`) whose policy names
only this install's reconciler and agentd ServiceAccounts, and the actors, tags and templates in it. It cannot
delete an atespace of the new form, one with a foreign or unproven policy, or anything else. The provisioner does
not read the database, so the retained-home and fence checks are the reconciler's, and a compromised reconciler
can skip them for those atespaces only.
