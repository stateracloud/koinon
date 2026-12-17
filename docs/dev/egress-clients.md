<!-- SPDX-License-Identifier: Apache-2.0 -->

# Package clients through the gateway's egress listener

- Status: Accepted, with [ADR 0120](../adr/0120-execution-hardening-defaults.md), [amendment of 2026-12-01](../adr/0120-execution-hardening-defaults.md#amendment-2026-12-01-issue-1086-authorization-is-a-second-carrier-of-the-actor-token-on-the-egress-rule) (the reasons; the ADR wins if the two disagree)
- Area: security-audit
- Tags: egress

A Substrate guest holds no token (ADR 0120, issue #1386). A client in the guest sends a public
placeholder, and atenet-egress, outside the guest, replaces it with the actor's JWT on the rule for the
gateway's egress listener. The replacement happens only on a header that the request carries, and only
on that rule. This page says which header each client carries (issue #1086), and which minimum package
age koinon-agentd sets for each client (issue #1748).

| Client | How it sends the placeholder | Header at the gateway | Checked |
| --- | --- | --- | --- |
| git | `http.<base>/egress/.extraHeader` | `Koinon-Actor-Token` | kind e2e (`egressCloneE2E`) |
| curl | `-H "$KOINON_EGRESS_HEADER"` at `$KOINON_EGRESS_URL<host>/...` | `Koinon-Actor-Token` | kind e2e story E11 (nightly and on dispatch with `stories=true`; `test/e2e/environment_story_test.go`): curl 8.5.0 gets HTTP 200 |
| npm | `//<host>/egress/registry.npmjs.org/:_authToken=koinon-actor-placeholder` | `Authorization: Bearer` | `internal/codehost` test with the real npm |
| pip, uv | the placeholder as the password of the index URL (`http://__token__:koinon-actor-placeholder@<host>/egress/<host>/simple/`) | `Authorization: Bearer` (sent as `Basic`) | kind e2e stories E9 (uv 0.13.14) and E10 (pip 26.3.1), nightly and on dispatch with `stories=true`, in `test/e2e/environment_story_test.go`: an install from the fake index with only the placeholder of the index URL, and an allowed line with the agent and run in the gateway log; the URL form and the minimum age: `internal/agentd` specs; the rank of uv's index flags: `internal/agentd/uvindex_test.go` with the real uv (0.9.17 or newer, the first that takes a duration for `UV_EXCLUDE_NEWER`; with an older uv the specs skip); the PEP 691 JSON form of the fake index: `cmd/koinon-fakepublic` specs |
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
egress listener and the registry route. pip and uv need no file: koinon-agentd sets `PIP_INDEX_URL` and
`UV_INDEX_URL` to the index URL with the placeholder as its password, for an agent whose environment
reaches `pypi.org` (the `pypi` registry preset). It also sets `PIP_TRUSTED_HOST` to the gateway host: pip ignores
a plain-http index on a host that is not local unless the host is trusted, and the hop is plain http by design.
A capture with pip 24.0 shows the `Basic` header with the placeholder once the host is trusted. The registry presets give the agent routes for the registry
hosts, so a request with a route is served with the agent's identity. curl has no setting of its own: it
sends `KOINON_EGRESS_HEADER` by hand. Without a route the gateway refuses the request (default deny).

### Which uv setting koinon-agentd uses

koinon-agentd sets `UV_INDEX_URL`, not `UV_DEFAULT_INDEX` (issue #1932). The aim: the gateway's pypi.org
route is the index when the agent gives no index, and an index that the agent gives on the command line
wins. This is what pip does with `PIP_INDEX_URL` and `--index-url`.

| Command | Index with `UV_INDEX_URL` | Index with `UV_DEFAULT_INDEX` |
| --- | --- | --- |
| `uv pip install pkg` | the gateway route | the gateway route |
| `uv pip install --index-url X pkg` | X | the gateway route |
| `uv pip install --default-index X pkg` | X | X |

The reasons, from the uv source at 0.13.14 (`crates/uv-cli/src/lib.rs`, `crates/uv-cli/src/options.rs`,
`crates/uv-settings/src/settings.rs`, `crates/uv-distribution-types/src/index_url.rs`):

- `--default-index` and `UV_DEFAULT_INDEX` fill one setting, and `--index-url` and `UV_INDEX_URL` fill
  another. A flag replaces the variable of its own setting only.
- uv puts the indexes in one list: the default index first, then the extra indexes, then the index URL. It
  uses the first entry that is a default. So `UV_DEFAULT_INDEX` wins over `--index-url`, and
  `--default-index` wins over `UV_INDEX_URL`.

`UV_EXCLUDE_NEWER` is a separate setting, so the minimum age applies with each index. The spec
`internal/agentd/uvindex_test.go` runs the real uv against two fake indexes and checks the three commands
and the minimum age. The CI job `go-test` installs uv (the pin in `hack/versions.env`) and requires uv and
`python3`, so CI runs the spec. On a machine without them, the spec skips.

Other options, and why koinon-agentd does not use them:

- A `uv.toml` with an `[[index]]` entry and `default = true` (in the home, or named by `UV_CONFIG_FILE`):
  both flags win too, but ADR 0129 decision 7 writes nothing to the home. `UV_CONFIG_FILE` also makes uv
  ignore the user's own `uv.toml`, and `UV_NO_CONFIG` turns the file off.
- Keep `UV_DEFAULT_INDEX` and tell the agent to use `--default-index`: `--index-url` fails with no hint.

The costs of `UV_INDEX_URL`:

- uv calls `UV_INDEX_URL` and `--index-url` deprecated in its help text. uv 0.13.14 gives no warning and
  documents both "for compatibility". If uv removes them, change this setting and the spec.
- The variables of the agent environment come after the package manager settings, so they win. An
  agent's own `UV_INDEX_URL` now takes effect, where agentd's `UV_DEFAULT_INDEX` used to override it. An
  agent's own `UV_DEFAULT_INDEX` still wins over the gateway route.
- A project index has a higher rank than `UV_INDEX_URL`. With `UV_DEFAULT_INDEX`, the gateway route
  replaced the default index of a project (`[[tool.uv.index]]` with `default = true` in `pyproject.toml`).
  Now `uv lock` and `uv sync` use the project's default index (checked with uv 0.13.14). uv connects to
  that host directly, and the sandbox reaches no host directly, so the request fails. The agent can give
  the gateway route with `--default-index`. Issue #1974 tracks indexes of a project.

The listener is on by default (`gateway.mcp.koinon.egress.enabled`). It is the only way out of a sandbox on
Agent Substrate. With it off, an agent reaches no host, and `environment_request` refuses a network or
registry request with the reason `no_egress_listener`.

The kind e2e run installs the clients of E9 to E11 in an e2e-only layer on top of the harness overlay
(`test/e2e/kind/clients/Dockerfile`, built by `test/e2e/kind/images.sh clients`). pip and uv are pinned by the
sha256 of their wheels. curl and its libraries come from the pinned `harness-base-fetch` image, built from the
same Ubuntu snapshot as the harness base, so the build makes no apt call. The product image does not get these
clients.

### Scoped npm packages

npm, pnpm and yarn ask the registry for the metadata of a scoped package with one escaped slash in the path
(issue #1996). The gateway accepts this one form, and no other escaped slash:

| Client | Metadata path | Tarball path |
| --- | --- | --- |
| npm 10.9.9 | `/@acme%2fleft-pad` | `/@acme/left-pad/-/left-pad-1.0.0.tgz` |
| pnpm 12.29.0 | `/@acme%2Fleft-pad` | `/@acme/left-pad/-/left-pad-1.0.0.tgz` |
| yarn 1.22.22 | `/@acme%2fleft-pad` | `/@acme/left-pad/-/left-pad-1.0.0.tgz` |

The rule (`npmScopedPath` in `internal/gateway/route`):

- The path is exactly `/@<scope>%2f<name>` or `/@<scope>%2F<name>`, on `registry.npmjs.org` at port 443.
- Scope and name are lower case letters, digits, `-`, `.` and `_`, and do not start with `.` or `_`.
- The gate matches the routes on `/@<scope>/<name>`, the path of the package's tarballs, so a path or a
  deny route of a scope covers the metadata and the tarballs.
- The upstream gets the same bytes as the client sent.
- An escaped slash on another host or port, after the name, or in another segment is refused with
  `bad_request`, as is a dot segment, a backslash or a NUL. The escaped form on another registry host, such
  as an org's own npm mirror, also gets 400: Koinon sets npm up for `registry.npmjs.org` only.

The egress specs in `internal/gateway/egress/npmscope_test.go` install a scoped package with the real npm,
pnpm and yarn through the gateway. Each spec skips when its client is not on `PATH`. yarn 2 and later
was not run.

A command that puts the escaped name in a later segment, such as `npm dist-tag ls` (`/-/package/@s%2fn/dist-tags`),
still gets 400. These are not install paths.

## Minimum package age

As hardening, koinon-agentd sets a minimum package age of three days for each registry that the agent can
reach (ADR 0113 decision 8). The cut-off is taken when the run starts. The variables are in the harness
environment and not in the replay hash of the setup.

| Client | Registry the agent can reach | Variable | Value |
| --- | --- | --- | --- |
| pip | `pypi.org` | `PIP_UPLOADED_PRIOR_TO` | a fixed time, three days before the start (RFC 3339, UTC) |
| uv | `pypi.org` | `UV_EXCLUDE_NEWER` | `P3D`, a span relative to the time of the command |
| npm | `registry.npmjs.org` | `npm_config_before` | a fixed time, three days before the start |

The minimum age is advisory. It is a setting of the client in the guest, so the agent can change it or
clear it. An environment variable has a higher rank than the setting of a project (for example a
`pyproject.toml`, `uv.toml` or `.npmrc` in the repository). Only a package proxy can enforce an age.
To change the setting for an agent, set the variable in the agent environment: a variable of the
environment comes after the minimum age and replaces it.

- pip: an empty or unset `PIP_UPLOADED_PRIOR_TO` clears the setting. pip needs the upload time of each
  file, and only the PEP 691 JSON form of an index gives it. On an index without upload times, pip stops
  with `ERROR: Index <url> does not provide upload-time metadata.` Clear the setting for such an index.
- uv: `UV_EXCLUDE_NEWER=false` clears the setting. uv excludes a file without an upload date, with a
  warning that the file is missing an upload date. A value that is different from the value in `uv.lock`
  makes uv resolve again, so `uv sync --locked` can say that the lock needs an update.
- npm: an empty `npm_config_before` clears the setting.
