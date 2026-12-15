<!-- SPDX-License-Identifier: Apache-2.0 -->

# Sink catalog: how the list is maintained

Koinon ships reviewed leak guard declarations for the tools of known MCP servers: the sink catalog.
This page is for maintainers: the format, where the hashes come from and how to change an entry.
The decision is [ADR 0092, amendment of 2026-12-14][adr0092]; the declarations themselves are
[ADR 0091](../adr/0091-leak-guard-by-destination.md) decision 2.

[adr0092]: ../adr/0092-leak-guard-judge-model.md#amendment-2026-12-14-1065-a-reviewed-sink-catalog

## What an admin does

An admin links a server to one catalog entry, once. In the console, the page of the server has a
**Sink catalog** section: **Link to catalog entry** offers the entries that apply at the server's URL,
**Change catalog entry** links another one, and **Unlink** removes the link. With the admin API:

```sh
curl -X PUT .../admin/v1/mcp-servers/<server id>/sink-catalog -d '{"entry":"prometheus-mcp-server"}'
```

`GET /admin/v1/sink-catalog` lists the entries of the running release. `DELETE` on the same path
removes the link. The Connect API (`McpServerService`) has the same calls: `GetSinkCatalog`,
`GetServerSinkCatalog`, `LinkServerSinkCatalog` and `UnlinkServerSinkCatalog`. All of them are audited the same
way (`mcp_server.sink_catalog.link` and `.unlink`).

The rules:

- A tool of a linked server matches when the entry names it and its current tool hash (`toolHash`
  in the API) is one of the entry's reviewed hashes. When no admin declared it, it gets the entry's
  declaration (audited as `mcp_tool.declaration.catalog`, `sinkSource: catalog` in the API).
- The entry's result legs only add legs: a leg that an admin set on the server's data class stays.
  A server with both legs (the default) takes the entry's legs as they are. No record says who set a
  data class, so a server where an admin set both legs takes the entry's legs too. An admin who
  wants both result legs on the tools of such a server declares the tools, or does not link the
  server.
- The tool gets the entry's tier only when its declaration came from the catalog, no admin set its
  tier and it does not require two approvers. That approves its current text.
- Any other tool keeps the default: `external-high`, the server's legs, the `ask` tier.
- An admin's declaration (`PUT .../tools/{tool}/sink`) and an admin's tier always win. When an
  admin declares a tool, a tier that the catalog set goes back to `ask` with no approved text, in
  the same transaction as the declaration. A changed tool follows "A text change" below.
- When a tool's text changes, it goes back to the default declaration and to `ask`. The entry
  applies again only to a reviewed hash.
- **A text change.** A tier that the catalog set has the mark `koinon (sink catalog)` in
  `tierSetBy`. When the text of such a tool changes, the tool goes to `ask`. It keeps the mark, the
  time of the mark (`tierSetAt`) and the approved text. It is a changed tool, as one that an admin
  approved: it waits for a new review, and it stays out of the tool list, also on a server that
  shows unreviewed tools. It keeps the mark and the approved text until unlinking or a change of the
  server's URL. A changed tool has an approved text and a current text, and they differ.
  A catalog tier on any other tool that no longer matches goes back to unreviewed: no mark and no
  approved text. An admin who approves the new text owns that approval: the catalog does not take
  it back.
- An admin who approves the text of a tool that has the catalog's `auto` tier keeps the catalog's
  tier. If a later catalog no longer lists that text's hash, the tool goes back to unreviewed and
  needs a new review.
- Unlinking, a change of the server's URL (audited with the reason `url_changed`) and a tool that
  no longer matches put back what the catalog set: the default declaration, and the tool unreviewed
  in the `ask` tier, as before the link.

## The files

- `internal/sinkcatalog/catalog.yaml`: the entries. It is embedded in koinon-api. The package test
  (`go test ./internal/sinkcatalog`) checks the format and that each reviewed hash comes from a
  recorded tool list.
- `internal/sinkcatalog/toollists/<server>-<version>.json`: the `tools/list` response of each
  reviewed release, as the server sent it (the JSON-RPC message). Record it from the release the
  catalog names, run with a config that has no secrets in it. Check that the file holds no local
  path, host name or token.

## Rules for an entry

- Pick a server that a shipped template or a documented story uses, and whose release you can run
  from a pinned source.
- Read each tool's text in the recorded list before you add it. A tool you did not read is not in
  the entry: it keeps the default.
- Give each tool a full declaration, with both result legs. Never derive a class from a tool's
  hints (`readOnlyHint` and the others): the server sets them.
- Suggest `auto` only for a tool that sends at most a small payload in an address or query, which
  the guard bounds: a fixed class `none`, `internal` or `external-low`, or the `fetch` derivation.
  The parser refuses `auto` on other tools.
- Never write a hash by hand. Compute it:

```sh
go run ./hack/cmd/sinkcatalog hash internal/sinkcatalog/toollists/<file>.json
go run ./hack/cmd/sinkcatalog check
```

- Bump `version` (`YYYY-MM-DD.N`) with every change.

## When upstream changes

Record the new release's `tools/list` response and compare it with the entry:

```sh
go run ./hack/cmd/sinkcatalog diff -entry <id> <new list>.json
```

It prints `changed` for a catalogued tool whose hash is not reviewed, `gone` for a catalogued tool
the server no longer lists, and `unlisted` for a tool the entry does not name. It exits 1 on
`changed` or `gone`. Read the new text. If the declaration still holds, add the new release and its
list, and add the new hash next to the old one (orgs that run the old release keep matching). If it
does not, change the declaration or leave the tool out.

### The watch workflow

The workflow `sink-catalog-watch` (`.github/workflows/sink-catalog-watch.yml`) runs every Monday and
on a manual run. Each entry has an `upstream` block: the registry (`npm` or `pypi`), the package, the
command that starts the stdio server and the environment it needs. The package and the command are
names only (no version, no option, no path), and the environment cannot set a runner or toolchain
variable (`PATH`, `HOME`, `NODE_*`, `GITHUB_*` and the like).

The workflow has two jobs:

1. `record` has no token permissions, no secrets and no cache. For each entry it reads the latest
   release from the registry, runs it at that exact version (`npx --yes --package=<pkg>@<version>`
   or `pipx run --no-cache --spec <pkg>==<version>`) with a minimal environment and an empty home
   directory, and records `tools/list`. It writes a report and uploads it as an artifact. An entry
   that it cannot record fails the job.
2. `issue` has `contents: read` and `issues: write`. It does not run upstream code. It downloads the
   artifact into a new directory and reads it with `sinkcatalog issues`, which accepts at most
   64 KiB and 500 lines in a strict format, and only entries and reviewed tools of the catalog. For
   each entry with a change it opens an issue titled `Sink catalog: <id> changed upstream`, or
   comments on the open issue with that title. The text is fixed; a marker of the report stops a
   second comment for the same change.

The report has one block per changed entry:

```text
entry <id> <version> <digest>
changed <tool> <hash>
gone <tool>
```

The digest is the npm integrity or the PyPI wheel `sha256`. Review the change as above; the
issue lists the reviewed hashes and the new ones. The same steps run by hand:

```sh
go run ./hack/cmd/sinkcatalog latest -entry <id>
go run ./hack/cmd/sinkcatalog record -entry <id> -version <version> -out <new list>.json
go run ./hack/cmd/sinkcatalog watch -out report.txt
go run ./hack/cmd/sinkcatalog issues -in report.txt -out <new dir>
```

`record` and `watch` run the upstream package on your machine.
