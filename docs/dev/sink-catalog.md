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
variable: a name that starts with `PATH`, `HOME`, `LD`, `DYLD`, `NODE`, `NPM`, `PYTHON`, `UV`, `PIP`, `XDG`,
`GH`, `GITHUB`, `ACTIONS` or `RUNNER` is refused (for example `PYTHONPATH`, `NODE_PATH` and `LD_PRELOAD`).

The workflow has two jobs:

1. `record` has no token permissions, no secrets and no cache. For each entry it reads the latest
   release from the registry and records `tools/list` of exactly that version. The upstream server
   runs in a container as an unprivileged user, with no capabilities, no access to the runner and no
   credential: `docker run` of a Node or Python image pinned by digest, as user `65534`, with
   `--cap-drop ALL`, `no-new-privileges`, a read-only root, small `tmpfs` mounts for `/home` and
   `/tmp`, no volume and only the entry's environment. npm packages run with
   `npx --yes --package=<pkg>@<version>`; PyPI packages are installed with `pip` into a new virtual
   environment in `/tmp`. The server runs in its own process group; on a timeout and at the end the
   group is killed and the container is removed. It writes a report and uploads it as an artifact.
   An entry that it cannot record gets an `error` line, and the other entries are still checked.
2. `issue` has `contents: read` and `issues: write`. It does not run upstream code. It builds
   `sinkcatalog` before it downloads the artifact into a new directory, and reads the report with
   `sinkcatalog issues`, which accepts at most 64 KiB and 500 lines in a strict format, and only
   entries and reviewed tools of the catalog. It runs when `record` fails too (not when the run is
   cancelled): then `sinkcatalog issues -failed` writes one fixed issue,
   `Sink catalog: the scheduled check failed`.

For each entry in the report, `issue` opens an issue or comments on the open issue with the same
title: `Sink catalog: <id> changed upstream` for a change, `Sink catalog: <id> could not be recorded`
for an `error` line. The text is fixed. A marker in the text names the report; the job adds no comment
when the body or a comment of the open issue has the marker. It reads the comments that `gh issue view`
returns (the first 100). An `error` issue and the failed-run issue have a fixed marker, so they get no
second comment while they are open: the open issue already says that the entry cannot be recorded, also when a
run in between recorded it. A person closes it when a later run records the entry again. A closed issue is not reopened: the next change opens a new one.

The report has one block per changed entry and one line per entry that could not be recorded:

```text
entry <id> <version> <digest>
changed <tool> <hash>
gone <tool>
error <id>
```

The digest is the `sha512` npm integrity, or a wheel `sha256` digest that the registry lists for the release, or
`-` when the registry lists none. A digest in another form fails the entry: its issue says that it could not be
recorded.
Review the change as above; the issue lists the reviewed hashes and the new ones. The same steps run
by hand (Docker is necessary for `record` and `watch`):

```sh
go run ./hack/cmd/sinkcatalog latest -entry <id>
go run ./hack/cmd/sinkcatalog record -entry <id> -version <version> -out <new list>.json
go run ./hack/cmd/sinkcatalog watch -out report.txt
go run ./hack/cmd/sinkcatalog issues -in report.txt -out <new dir>
```

To change an image, re-pin it with `docker buildx imagetools inspect <name:tag>` and change
`nodeImage` or `pythonImage` in `hack/cmd/sinkcatalog/upstream.go`.
