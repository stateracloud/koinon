<!-- SPDX-License-Identifier: Apache-2.0 -->

# The Secret read set of koinon-api, the reconciler and koinon-gateway

- Status: Accepted, with [ADR 0097](../adr/0097-koinon-owned-gateway.md) decision 12.3 and its amendment 2026-12-08 (the reasons; the ADR wins if the two disagree)
- Area: security-audit
- Tags: secrets

This page says which Secrets of the release namespace each of the three components can read, and what each
Secret holds, since ADR 0097 decision 12 is done (#1151 slice 5, #1442). The source is
`charts/koinon/templates/rbac.yaml` (the Roles) and the pod environment and volumes of
`charts/koinon/templates/deployments.yaml`, `gateway-koinon-mcp.yaml` and `gateway-koinon-model.yaml`. When those
change, change this page.

## Use this page when

You review who can read a credential, you scope a KMS policy, or you answer an audit question about the
install.

## The read set

A component reads a Secret in two ways: through the Kubernetes API (its Role), or through its pod, where the
kubelet puts a Secret into an environment variable (`secretKeyRef`) or a volume. The pod column is from a render
of the default values (`postgres.mode=cnpg`) and of `postgres.mode=external`; optional Secrets (an OIDC client
secret, a KMS CA or token) are added when their values are set.

| Component | Through the Kubernetes API | Through its pod |
| --- | --- | --- |
| koinon-api | `get`, `list`, `watch` and `create` on Secrets in the namespace; `update` on the KEK Secret by name; `delete` only while `secrets.migrateLegacyConnections` is set. So it can read every Secret in the namespace: RBAC cannot limit `list` and `watch` by label, and koinon-api must import the labelled declarative Secrets, whose names it cannot know. | cnpg: its login Secret (`<release>-db-api`, `PGPASSWORD`) and the cluster CA Secret (`<release>-pg-ca`). External: `postgres.external.secretName` (`DATABASE_URL`). Always: the install mark, the bootstrap admin Secret and the OTLP traces token. |
| koinon-reconciler | `create`, `get`, `update` and `delete` on Secrets, no `list` or `watch`. So it can read each Secret whose name it knows: the KEK Secret, the provider keys Secret, the MCP credentials Secret, the per-agent key Secrets, and any other Secret with a fixed name. The policy `reconciler-secrets` (`kek-guard.yaml`) lets it write only Secrets labelled `koinon.dev/managed-by=koinon-reconciler`. | The KEK Secret (mounted). cnpg: `<release>-db-reconciler` and `<release>-pg-ca`. External: `postgres.external.secretName`. Always: the install mark and the Substrate guest key. |
| koinon-gateway, MCP path (`<release>-mcp-gateway`) | None: no Kubernetes API access. | The MCP credentials Secret and the gateway recipient key Secret (mounted). cnpg: `<release>-db-mcpgateway` (`PGPASSWORD`) and `<release>-pg-ca`. External: `postgres.external.secretName` (mounted, the key `mcpgateway-uri`). |
| koinon-gateway, model path (`<release>-model-gateway`) | None. | The provider keys Secret (mounted). |

## What each Secret holds

| Secret | What it holds | Who can open the values |
| --- | --- | --- |
| `<release>-kek` (or `secrets.kek.existingSecret`) | The KEKs, wrapped on a KMS backend | koinon-api and the reconciler (with the KEK's KMS right). They open the stored provider keys, connection secrets and other v1 envelopes. |
| `<release>-gateway-mcp-keys` (the MCP credentials Secret) | `mcpv2-<org ID>-<server ID>-<8 hex>`: each MCP credential as envelope v2, ciphertext, as the database stores it. `mcpca-<server ID>-<8 hex>`: CA bundles, public. | koinon-gateway only, with the gateway private key. The reconciler copies the bytes and opens nothing. |
| `<release>-gateway-providers` (the provider keys Secret) | The opened LLM provider keys, plaintext (until the follow-up of decision 12, slice 6) | Anyone who can read the Secret: koinon-api, the reconciler and the model path of koinon-gateway. |
| `<release>-gateway-recipient-key` | The gateway private keys, wrapped by a KMS key of their own (decision 12.3). They open the MCP credentials, the MCP sign-in tokens and client secrets, and the private passport signing keys (table `passport_signing_keys`, ADR 0073 P1.4). | On `openbao` and `awskms`: koinon-gateway only, because only its identity may decrypt with that KMS key. On `local`: the key is stored as it is, so koinon-api and the reconciler can read it too ("custody local"). |

No Secret holds an MCP credential in plaintext. Releases before slice 5 also wrote a plaintext file
(`mcp-<server ID>-<8 hex>`) into the provider keys Secret and the MCP credentials Secret. The reconciler removes
it from both, and koinon-gateway refuses any credential file that is not an `mcpv2-` file.

## What this means

- On a KMS backend, only koinon-gateway can open a stored MCP credential. koinon-api can read every Secret,
  but the MCP credentials are ciphertext under a key it has no right on. koinon-api can still replace a
  credential (a write), not read one.
- On `local`, the read set is the same, but the gateway private key is not wrapped: koinon-api and the
  reconciler can open MCP credentials. The install reports this (NOTES and
  `koinon_gateway_recipient_key_custody{custody="local"}`). Use a KMS backend for the gateway-only property.
- The private passport signing keys have the same custody: gateway-only on a KMS backend, none on `local`. They
  are in the database, not in a Secret, sealed to the gateway key. `koinon_app` cannot read their envelope column.
- Provider keys are not in this scope: they stay plaintext in the provider keys Secret until slice 6.

## Related

- [The gateway recipient key](gateway-recipient-key.md): the key lifecycle, the move to v2, backup and restore.
