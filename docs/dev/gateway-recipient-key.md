<!-- SPDX-License-Identifier: Apache-2.0 -->

# The gateway recipient key

- Status: Accepted, with [ADR 0097](../adr/0097-koinon-owned-gateway.md) decision 12 (the reasons; the ADR wins if the two disagree)
- Area: security-audit
- Tags: secrets

koinon-gateway holds the private half of a key pair. koinon-api seals each stored MCP credential to the
public half (envelope v2), and only the gateway can open it. This page says how an operator runs the
key and what the install reports. It covers issue #1151: the key lifecycle, the move of stored credentials,
and the contract of slice 5 (no component serves a v1 MCP credential or reads a plaintext credential file; only
`koinon-api keys seal-mcp` and the scrub of the trace router still open a v1 credential, with the KEK).

## Use this page when

You install or upgrade koinon-gateway. The key is on by default (`gateway.mcp.koinon.recipientKey.enabled`).

## Upgrade from the previous gateway driver (#1334)

The previous third-party gateway driver is removed in v0.1 (ADR 0132). An install that used `gateway.mode=kubernetes`, `gateway.standalone.*` or a
`gateway.mcp.driver` or `gateway.model.driver` value must remove those values: the values schema refuses them.
After the upgrade:

- koinon-api sends its approved MCP calls (`KOINON_GATEWAY_MCP_URL`) and the live check of an agent's MCP
  tools (`KOINON_GATEWAY_MCP_CHECK_URL`) to koinon-gateway.
- The agents send their MCP calls and model calls to koinon-gateway. koinon-agentd gives the harness
  `KOINON_AGENT_MCP_URL`, and the actor's egress policy allows `/mcp` on koinon-gateway's Service only.
- The gateway recipient key is on. koinon-api seals each new MCP credential to the active key (envelope v2).
  Until the gateway recipient key Job has activated a key, koinon-api refuses a credential as unavailable
  (Connect `Unavailable`, REST 503) and stores nothing: try again when the Job is done. With
  `gateway.mcp.koinon.recipientKey.enabled=false` no key is ever active, and the same refusal stays.
- The reconciler's MCP prober lists tools through koinon-gateway (`gateway.mcpUrl`), so a server with a v2
  credential is probed as agents see it.
- koinon-gateway needs its own database login (`postgres.cnpg.existingSecrets.mcpgateway`, or the key
  `postgres.external.keys.mcpgateway` in external mode) and the key-admin and re-seal logins.
  With a KMS, the gateway key needs its own KMS key (the policies below). With AWS KMS the render fails
  until you set `gateway.mcp.koinon.recipientKey.kms.awskms.keyId`.

## What runs

- The Job `<release>-gateway-key-admin-<hash>` runs `koinon-gateway keys <action>`. Its action is
  `gateway.mcp.koinon.recipientKey.keyAdmin.action`: `init` (the default), `rotate` or `retire`.
  Change `rotationId` to run an action again. Each run is idempotent.
- `init` makes the first key and activates it after every gateway pod loaded it. The pods are ready with
  no key, so the Job and the pods start together. A pod that cannot unwrap a key a row names becomes not
  ready.
- `rotate` adds a pending key. The gateway pods load it and report. The Job then makes it active and
  the old key `retiring`. Credentials sealed to the old key stay readable.
- `retire` retires a `retiring` key after a grace wait, and only when no stored credential names it.
  It then deletes the wrapped private key.
- `koinon-gateway keys status` prints every key and which gateway pods loaded it.

## Where the keys are

- Public keys: the table `gateway_recipient_keys`. Rows are never deleted. The chart's database roles
  decide who can write: the key-admin login (`koinon_gateway_key_admin`) inserts a key and moves its
  state; the gateway login reads the rows and reports its load; koinon-api only reads.
- Private keys, wrapped: the Secret `<release>-gateway-recipient-key`. Only the gateway Deployment mounts
  it. A native ValidatingAdmissionPolicy (`gateway-key-guard`) lets only the key-admin service account
  write it.

## Custody

The wrapping key is a KMS key of its own. It is never the KEK's key. The chart refuses a render where
the two are equal.

| Backend | Who can unwrap | What it means |
|---|---|---|
| `local` | koinon-api and the gateway | The Secret holds the private key as it is. koinon-api can read the Secrets of its namespace. Nothing keeps the key from koinon-api. |
| `openbao`, `awskms` | The gateway only | koinon-api and the reconciler have no right on the wrapping key. |

The install reports the level: the NOTES text, and the metric `koinon_gateway_recipient_key_custody`
with the label `custody` (`kms` or `local`). Do not state that koinon-api cannot decrypt on `local`.

## Move the credentials to v2

koinon-api seals each new credential to the gateway recipient key. It never writes v1. A credential that an earlier
release stored in v1 stays v1 until you move it, and no component of this release serves it: the
reconciler marks that server unhealthy, and its reason names `koinon-api keys seal-mcp`. So the upgrade to this
release has a required stop: move them with a release that still serves v1, before the upgrade.

The stop is `v0.1.0-rc.41`. Any release from `v0.1.0-rc.30` to `v0.1.0-rc.41` also works: it still reads v1, has
`keys seal-mcp` and `gateway_recipient_keys`, and its chart activates a gateway recipient key with the default
values. `keys seal-mcp` needs an active key, so keep `gateway.mcp.koinon.recipientKey.enabled=true` and wait until the
gateway recipient key Job has activated one. With the switch off no key is ever active, and the upgrade is blocked
while a v1 credential remains. At the stop:

1. `koinon-api keys seal-mcp --dry-run` opens each v1 credential that would move and prints the counts.
   It writes nothing. Add `--org <uuid>` to limit it to one org.
2. `koinon-api keys seal-mcp` moves them. It is safe to run again: it skips v2 values, and a row that
   changed while the command ran is skipped and taken by the next run.
3. `koinon-api keys verify` must print 0 MCP credentials in v1. `keys status` shows the v2 count for each key ID.

Then upgrade. An upgrade from `v0.1.0-rc.27` or earlier straight to this release is not supported: those releases
have no `keys seal-mcp` and no `gateway_recipient_keys`.

**After the upgrade**, run `koinon-api keys verify` again with the new release. During the rollout a koinon-api pod
of the earlier release can still store a credential in v1 after the migration Job checked. If it prints more than 0
MCP credentials in v1, run `koinon-api keys seal-mcp` with the new release: it still moves v1 to v2.

The report names counts, orgs and row IDs. It never prints a credential value.

There is no reverse move: no component serves v1, so `--to-v1` is gone (slice 5).

The migration Job refuses an upgrade while a v1 credential remains: `koinon-api migrate` checks it by default
(`--require-mcp-v2`, on by default since slice 5), applies no migration, and the message names the required stop,
`koinon-api keys seal-mcp`, `koinon-api keys verify` and the `recipientKey.enabled` switch. It refuses whether or not
a key is active, and whatever the schema has. The chart passes no flag and has no value to turn the check off.
`--require-mcp-v2=false` on a migration that you run by hand migrates anyway; each server with a v1 credential then
stays unserved until `keys seal-mcp` moves it.

## The plaintext files of an earlier release

Releases before slice 5 also wrote a plaintext credential file (`mcp-<server ID>-<8 hex>`) into the provider
keys Secret and the MCP credentials Secret. Nothing writes or reads it now. The reconciler removes such a
file from both Secrets in each pass after every gateway copy acked the revision, also in a pass that refuses
a server. The gateway refuses any credential file that is not an `mcpv2-` file. What each component can read
in Secrets is in [the Secret read set](secret-read-set.md).

## Re-seal after a rotation

After a rotation the new key is active. Credentials sealed to the old key stay readable, but the old key
cannot retire while one names it. To move them, set
`gateway.mcp.koinon.recipientKey.reseal.enabled=true` and a new `reseal.rotationId`. The chart then runs the
Job `<release>-reseal-<hash>`: `koinon-gateway keys reseal`. It runs as the gateway service account, because
the gateway identity holds the right to unwrap the old private key. (On `local`, koinon-api can read the key Secret too.) Its database login is `koinon_reseal`, which can read the key
table and write only the credential column of `mcp_servers`. It writes with a compare-and-swap, so a row that
changed meanwhile is skipped and the next run takes it. Use `reseal.dryRun=true` to count first, and
`reseal.org` to limit it to one org. When the Job reports no credential left on the old key, run the
`retire` key action.

Run the re-seal in a later upgrade than the rotation. The Job must see the new key as active. If both Jobs
run in one upgrade, the re-seal can find the old key still active, move nothing and end. Then change
`rotationId` to run it again. The Job has no egress except DNS, the database and the KMS.

## Backup and restore

The database holds the public keys and the sealed MCP credentials. Only the Secret
`<release>-gateway-recipient-key` holds the private keys. Back up the Secret with the KEK and the database
dump: without it, no stored MCP credential opens again, and koinon-mcp-gateway does not become ready
after a restore, because the restored rows name keys that it does not have.

The guide's blocks are in `test/e2e/commands/backup-restore.e1`:

1. `backup-gateway-key` writes `koinon-gateway-key-backup.yaml` before `backup-db`. Only its owner can
   read the file. On `local` it holds the private keys as they are; on `openbao` and `awskms` it holds them
   wrapped. Keep it as safe as the KEK backup. Never put it in a log or a ticket.
2. `check-gateway-key`, after `backup-db`, makes sure that the file holds every key that is not retired.
3. `stop` also scales koinon-mcp-gateway to 0: it has a database login and loads the keys.
4. `restore-gateway-key`, after `restore-db`, makes the Secret equal to the backup. The new install's own
   first key goes away, because no restored row names it. The guard lets only the key-admin service
   account write the Secret, so the block writes it as that account (`kubectl --as`). The person who
   restores needs the right to impersonate that service account. That right also lets a person write
   the Secret at any time, so grant it only for the restore and remove it after. The guard stays on.
   `GWADMIN` names the service account when the chart's names differ (for example a `fullnameOverride`).
5. `verify-gateway-key` waits until koinon-mcp-gateway is ready. It is ready only when it holds the private
   key of each key that is not retired and each key matches its public row.

What fails without it:

- Without the Secret: koinon-mcp-gateway stays not ready, and each stored MCP credential is lost. Each
  org must enter its MCP credentials again.
- On `openbao` and `awskms`, the target must use the same wrapping key and the same policies (the sections
  below). With another wrapping key the backup does not open.
- Do not run `rotate` or `retire` between the backup of the Secret and the dump. If `check-gateway-key`
  fails, take both again.

`stop` waits for the key-admin Jobs of a new install to finish: a Job that adds a key during the restore
would leave a key that no restored row names, and the gateway would not become ready.

## OpenBao policy

Use a transit key `gateway.mcp.koinon.recipientKey.kms.openbao.key` (default `koinon-gateway`) that
differs from the KEK's key. Make two Kubernetes auth roles:

- The gateway role (`koinon-gateway`), bound to the service account `<release>-mcp-gateway`: `update` on
  `transit/decrypt/koinon-gateway`.
- The key-admin role (`koinon-gateway-key-admin`), bound to the service account
  `<release>-gateway-key-admin`: `update` on `transit/encrypt/koinon-gateway` and
  `transit/decrypt/koinon-gateway`.

Do not grant `create` on the key path: a mistyped key name would make a new key. The gateway pod mounts
no automatic service account token. It reads a projected token with the audience
`...openbao.audience`. The roles `koinon-api` and `koinon-reconciler` get no policy on this key.

## AWS KMS policy

Use a symmetric key `gateway.mcp.koinon.recipientKey.kms.awskms.keyId` that differs from the KEK's key.

- The gateway role (`roleArns.gateway`, trusted by `<release>-mcp-gateway`): `kms:Decrypt` on it.
- The key-admin role (`roleArns.keyAdmin`, trusted by `<release>-gateway-key-admin`): `kms:Encrypt` and
  `kms:Decrypt` on it.
- No other role of the release gets a statement on this key.

## Database logins

`koinon-api migrate` (and `--grants-only`) grants two group roles: `koinon_gateway_key_admin` and
`koinon_gateway_reseal`. In cnpg mode the chart creates them and the logins `koinon_gwkeyadmin` and
`koinon_reseal`, each a member of its own group role only.

With `postgres.mode=external`, create the same group roles and logins and put each URI in the Secret under
`postgres.external.keys.gwkeyadmin` and `postgres.external.keys.reseal`. If every component shares one
database role, the grants separate nothing: koinon-api could then insert a public key. Use a separate
role for the key-admin login, or accept that the database does not enforce this boundary. The table
triggers only stop mistakes. They do not stop the table owner.
