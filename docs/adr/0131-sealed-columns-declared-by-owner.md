---
status: proposed
date: 2026-11-30
area: security-audit
tags: [encryption, secrets, database, credentials]
amends: ["0085", "0096"]
relates: ["0074", "0097", "0100"]
---
# 0131. Sealed columns are declared by their owner

- Status: Proposed (issue #700, 3D-1; the maintainer accepts it); amended 2026-12-10 (below)
- Date: 2026-11-30
- Area: security-audit
- Tags: encryption, secrets, database, credentials
- Amends: [0085](0085-upgrade-compatibility-and-recovery-policy.md) (the `keys` tool covers every envelope
  column: the list is now declared by the owners), [0096](0096-mcp-oauth-sign-in.md) (the seam for sealed
  sign-in values: a new sealed column is declared by its owner and listed in one registry)
- Relates to: [0074](0074-run-traces-trace-router.md), [0097](0097-koinon-owned-gateway.md),
  [0100](0100-install-audit-chain.md)

## Context

Koinon stores secrets as envelopes in database columns (ADR 0085). Four readers need the list of these columns:
rotation (`keys rewrap`, `keys reencrypt`, `keys status`, `keys retire`), `keys verify`, `keys forget` and the trace
router (which scrubs the opened values from traces). Each reader kept its own list:

- `keyscli.Columns`, for rotation, verify and the usage count;
- `lostRules` in `keyscli/forget.go`, which says what forget does to each column;
- `secretColumns` in `tracing/router/pg.go`, with the binding and the secret extractor of each column;
- a test that scanned the code for `secretstore.Binding` literals and compared them with `Columns`.

A new sealed column needed edits in all of them. A missed edit is a silent fault: a column outside `Columns`
is never rotated, so `keys retire` can strand its values, and a column outside the router list can leak a secret into
a trace. Tests caught only some of these.

## Decision

1. **The owner declares the column.** The package that writes a sealed column declares it as a `sealed.Column`
   (`internal/sealed`) in a `SealedColumns` function in its own `sealed.go`. The declaration holds the table and column
   name (part of every envelope's AAD), the row key, what `keys forget` does to the column (`Lost`: the SQL mark and the
   audit summary key) and, for a credential, how to list the secret strings in the opened value (`Secrets`). The
   binding of a row is derived from the declaration: the table, the column and the row key.
2. **One registry lists the owners.** `internal/sealed/registry` lists the `SealedColumns` of the owners in one place and
   builds the checked `sealed.Set`. A new owner adds one line there.
3. **The Set has six verbs, and the readers use only these.** `Usage` (envelopes per KEK ID), `Any` (is any value sealed
   under a KEK), `Rewrite` (walk the rows, one transaction and one row lock each, for rewrap and reencrypt), `Read`
   (walk without a lock, for verify), `Orgs` (orgs with a value sealed under a KEK) and `Forget` (mark the values of one
   org lost). The Set never opens or seals: the caller passes the function that does. A failed row is recorded and the
   walk goes on. When the walk cannot list the rows of a column, it records one failure and stops; a row that was deleted or cleared during the walk, and a v2 envelope (ADR 0097), are skipped.
   _(Changed: no verb reads a `GatewayOnly` column; see the amendment of 2026-12-10 below.)_
4. **The checks move from lists to the registry.** `sealed.NewSet` refuses a name that is not a plain SQL identifier, a
   column listed twice, and a column with no `Lost` rule. The registry tests fail for a declared column that is not
   listed, for a `secretstore.Binding` in the code that names an unlisted column, and for an org-owned column other than
   saved work that has no `Secrets`. `sealedtest.ColumnContract` runs the same specs against each declared column in the
   suite of its owner.
5. **Facts that stay.** The behaviour of the key commands, the audit events, the `lost` map of the `keys.forget` event and
   the column order do not change. Saved work has no `Secrets`: it is files, not a credential. The platform trace
   destination is a platform column (one row, no org): the router does not scrub it.
6. **The package is `keyset`.** The key set, its stores, the audit code, the key-admin Job and the key commands (`Tool`,
   with rotation, `verify`, `forget` and `seal-mcp`) are in `internal/keyset`. The package `internal/keyscli` no longer
   exists (#833). One package owns the key set and its rotation. A split would need an import cycle: the key-admin Job
   calls `Tool.Add`, and the commands are methods of `Tool`, which Go cannot spread over two packages.

## Amendment 2026-12-10: columns sealed to the gateway key only (#1796)

The MCP sign-in tokens, the client secrets and the registration access tokens are sealed to the gateway key, and
koinon-api's database role has no read of them (ADR 0096 A1.4). The verbs of a Set run in koinon-api and read
every column, so such a column would make them fail.

1. A `sealed.Column` with `GatewayOnly` set is listed in the registry, and no verb of a Set reads it. It holds no
   KEK value to count, rewrite or forget. Slice 8 of #237 adds the re-seal of these columns after a gateway key
   rotation (ADR 0097 12.4). Until then a gateway key that one of their envelopes names cannot retire, because
   `gateway_recipient_key_in_use` counts them. This fails safe.
2. A `GatewayOnly` column has no `Lost` rule and no `Secrets`. `sealed.NewSet` refuses one that has them, or that
   is a platform column. The trace router leaves it out: only the gateway opens it, and the gateway scrubs its
   values (ADR 0096 A5.6).
3. _(Added 2026-12-10, #1844.)_ **An `Install` column** is a `GatewayOnly` column of a table that belongs to the
   install, not to an org: the passport signing keys (`passport_signing_keys.envelope`, ADR 0073 P1.2). The table has
   no `org_id` and many rows, so it is not a platform column. Its binding names the org `platform`
   (`sealed.PlatformName`) and the row by its `Key` (the kid), so an envelope opens only in its own row. The re-seal
   of a gateway key rotation (ADR 0097 12.4) walks every other `GatewayOnly` column and skips an `Install` column:
   a gateway key rotation replaces the passport key with a new one sealed to the new gateway key, and never
   re-seals it (ADR 0073 P1.7). `sealed.NewSet` refuses an `Install` column that is not `GatewayOnly` or that has
   an `Agent`. `sealedtest.ColumnContract` checks the row key, not `org_id`, for it.

## Alternatives considered

- **Keep the lists and add a test per list.** Cheaper now. Each new column still needs four edits, and the tests find a
  missed edit only when the case is covered. Rejected.
- **Find the columns from the database schema.** A column type does not say that its value is an envelope, and the
  forget rule and the secret extractor are code. Rejected.
- **Declare the columns in the key tool.** This is today's design, and it puts the knowledge far from the writer that
  binds the AAD. Rejected.

## Consequences

- A new sealed column needs one `sealed.Column` in its owner and one line in the registry. The rotation, verify, forget
  and the trace router then cover it.
- A sealed column that an owner declares but does not list is found by a test, not by a production incident.
- `keys forget` and the router read one `Lost` and one `Secrets` per column, so a column cannot have one and miss
  the other by accident (the only column with no `Secrets` is saved work, and a test says so).
- [0096](0096-mcp-oauth-sign-in.md) section 4: the sealed sign-in values join the registry as columns of their owner,
  with a `Lost` rule each. They do not join a list in the key tool.
