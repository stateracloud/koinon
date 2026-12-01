# connectors

Connector types as data: auth, hosts, scopes, risk tiers and setup guides (ADR 0007, 0021).
v0.1 ships `github/` (ADR 0036, 0049) and `gitea/` (ADR 0062, 0063).

- `<id>/connector.yaml`: one connector type per directory, named after `metadata.id`,
  `apiVersion: connectors.koinon.dev/v1alpha1`, `kind: ConnectorType`.
- `schema/connector.schema.json`: the JSON Schema (2020-12) every connector type must pass.
- `connectors.go`: embeds the types into the binary, validates them (schema plus the rules a schema
  cannot express) and answers what a grant allows: `Decide` (preset × scope tier → allow, ask or
  deny), `Tools` (the MCP tool allowlist agentgateway enforces) and `Permissions` (what a minted
  credential is narrowed to).

## Format

- `spec.auth`: the auth type (`app-credential` for GitHub, `static-token` for Gitea, whose
  `tokenWarnAfter` is the age after which Koinon warns about a token), the provider permissions the app must
  have (and no more), the permissions it must not have, and the credential lifetime.
- `spec.site.selfHosted: true` (Gitea): the connector has no host of its own. `hosts` and `site` hold
  a placeholder on a reserved `.invalid` name, each connection names its base URL, which may carry a
  sub-path (`https://host[:port][/path]`), and the network rules, written for the root of the host, are
  rendered under that path. GitHub's base URL is a host and a port only.
- `spec.site.mcpHosts`: hosts of MCP servers known to act on the default host besides its web and
  API hosts (GitHub: `api.githubcopilot.com`). An MCP server may be linked to a code-host connection
  (ADR 0091) only when its URL names the connection's web or API host or, for a connection on the
  default host, one of these; a connection on its own host (GitHub Enterprise Server, Gitea) accepts
  only that host. Not allowed with `selfHosted`. An org admin can add further hosts to one connection
  (#240; `connections.mcp_hosts`, not part of the connector).
- `spec.hosts`: every host the connector talks to; scope network rules may only name these.
- `spec.targets`: what grants are narrowed to (GitHub: `owner/name` repositories).
- `spec.scopes`: each with a risk tier (ADR 0008), the provider permissions a credential for it is
  narrowed to, and either `network` rules (read tier only: direct access from the actor, enforced
  at the gateway's egress listener, plan item C2) or `tools` (MCP tools behind agentgateway; every write goes
  through tools, ADR 0042).
- `spec.presets`: for `read-only`, `standard` and `trusted`, the decision per tier. `forbidden` is
  always `deny`.
- `spec.setupGuide`: the one source for the connection page and the agent builder (ADR 0021).
  `fields` are the inputs; a field with `secret: true` is a secure input, sealed straight into
  the encrypted secret store (ADR 0056) and never stored in the clear, returned or logged. `steps` are ordered, each
  with Markdown, console links, values to copy, the fields it collects and a `check`: the name of
  a built-in Go check (`internal/connections`) that validates the step. `TestConnection` runs the
  checks in step order and reports each against its step.

Bump `metadata.version` whenever you change a type's content.

## Network rules (plan item C2)

A read-tier scope's `network` rules are what an actor may send to the connector's hosts through the Koinon gateway's
egress listener (ADR 0097, ADR 0120). `{owner}` and `{repo}` are filled from the grant's bound targets; `query`
requires query parameters (every value must match the glob); `deny: true` makes a rule a deny rule, which wins over
every allow rule and may not name a target. `Network` renders them per host.

For a code-host grant bound to repositories, `internal/reconciler/github.go` renders the rules into the agent's forge
routes (`internal/reconciler/egressroutes.go`). The gateway holds the code-host credential: an installation token
narrowed to the bound repositories (GitHub: `contents`, `metadata`, `pull_requests` and `issues` read; cached until 10
minutes before its 1-hour expiry) or the READ token of the Gitea bot. It attaches the credential on those routes only.
The guest never holds it. The actor reaches the gateway with git, whose configuration
(`internal/codehost/sandbox.go`, `EgressPlaceholderGitConfig`) rewrites `https://<host>/` to
`<gateway egress listener>/egress/<host>/` and sends the public actor token placeholder in the `Koinon-Actor-Token`
header. The egress layer outside the guest replaces the placeholder with the actor's short-lived token, and the gateway
checks it again for the agent's route. The egress policy of the actor allows the gateway and nothing else
(`internal/execution/substrate/egresspolicy.go`).

Allowed: `GET /{owner}/{repo}[.git]/info/refs?service=git-upload-pack` and
`POST /{owner}/{repo}[.git]/git-upload-pack` on `github.com` (clone and fetch over smart HTTP),
and `GET /repos/{owner}/{repo}` and `/repos/{owner}/{repo}/**` on `api.github.com`. Denied
explicitly: `git-receive-pack` (push, including its `info/refs` discovery) and `POST`, `PUT`,
`PATCH`, `DELETE` on the REST API. Everything else is denied by default.

### What the rules cannot express

- **Case.** REST path globs are case-sensitive; GitHub owner and repository names are not. Only
  the spelling stored in the binding is allowed (other spellings are denied, which fails closed).
  The binding stores GitHub's spelling: at binding time Koinon reads `full_name` from
  `GET /repos/{owner}/{repo}` with the metadata-read token, so a binding entered as
  `acme/WIDGETS` grants `Acme/Widgets`, the spelling git's remote URLs then need.
- **No GraphQL, search or redirects.** The rules match methods, paths and query parameters, not request
  bodies, so `api.github.com/graphql` cannot be limited to the bound repositories and is not allowed.
  `GET /search/*` takes the repository in free text (`q`) and is not allowed. Redirects to other paths or hosts
  are not followed: renamed repositories (`/repositories/{id}`), tarball and zipball downloads
  (`codeload.github.com`), `raw.githubusercontent.com` and Git LFS fail.
- **Responses.** The gateway checks requests, not responses; the token's own scoping is what keeps a `GET`
  under `/repos/{owner}/{repo}/**` to data the token may read.
- **Hosts per connection (ADR 0062).** A connection stores a `baseUrl` and an optional `caBundle`
  in its non-secret config (both empty for github.com). The type's network rules name the default
  hosts; `Type.Locate` and `Type.NetworkAt` render them at the connection's host, with the REST API
  under `spec.site.apiPath` (`/api/v3` for GitHub Enterprise Server) on that host. The CA bundle
  (public) is the gateway's trust for that host (`mcp.koinon.egress.caBundle`).
- **Capabilities and CI paths are data.** `spec.capabilities` (display name, credential class,
  narrowing, repository limit, CI denial, exact modes), `auth.tokenLifetime` and `spec.ciPaths` (and `spec.ciPathsFoldCase`)
  describe the provider; `codehost.CapabilitiesOf` reads them.
- **Changed bindings.** Changing the bound repositories changes the forge routes; the gateway serves the new
  routes within one reconciler pass, with no sandbox restart.

The Substrate escape suite (`test/escape`, label `substrate`; `docs/dev/escape-substrate.md`) and the egress
spec of the kind e2e (`test/e2e/egress_test.go`) check the routes against a real gateway.
