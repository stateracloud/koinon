# Contributing to Koinon

Thanks for your interest. Koinon is pre-alpha, so expect things to move. Open an issue before large
changes, and read the relevant ADRs in [`docs/adr/`](docs/adr/) first. When you open an issue, the
project can open a new issue with a rewritten body that links to yours. Your issue stays unchanged,
and it closes as a duplicate when the new issue is done
([ADR 0137](docs/adr/0137-outside-contributions.md) decision 3).

## Developer Certificate of Origin

Every commit must be signed off under the [Developer Certificate of Origin](https://developercertificate.org/):

```sh
git commit -s -m "feat(api): add org lookup"
```

The sign-off must match the commit author. CI rejects pull requests with unsigned commits; fix them
with `git rebase --signoff main`. There is no CLA.

### Commit identity

Commit under your GitHub noreply address: `git config user.name "<your name>"` and
`git config user.email "<id>+<username>@users.noreply.github.com"` (the numbers and username are on
<https://github.com/settings/emails>). Author and committer of every commit (merge commits too) must
appear in `hack/git-identities.allowed` (`Name <email>` globs); the noreply addresses are already in it, so
you add nothing. Agents use the project identity (`procoduck`), or the noreply address of the human they
work for. Only a maintainer adds lines to the list. CI checks the pull request's commits against the list
on the pull request's base (`main`), so a pull request cannot widen its own list.

## AI-assisted contributions

You may use AI tools. The rules are the same as for any contribution:

- The human author signs off the commits (DCO above) and is responsible for the change: you must
  understand it, have run it, and be able to answer review questions about it.
- Disclose the tool in the pull request: fill in the "AI use" field of the template (which tool,
  and what it did). That field is the disclosure; no trailer is required. A pull request body you
  write yourself (for example `gh pr create --body-file`) skips the template, so copy the section in.
- You may also add an `Assisted-by:` trailer to a commit, naming the tool (for example
  `Assisted-by: <tool> <version>`). It is optional, and it is the preferred form: `Co-Authored-By:`
  is for people. Never add an AI as `Signed-off-by`: only a
  person can certify the DCO, so only a human signs off.
- Maintainers may close a pull request that shows no understanding of the change, however
  well-formed it looks.

## Requirements

You need nothing from the maintainers' infrastructure: no registry login, no model
key. Everything below runs on your machine with anonymous image pulls. Versions are the ones CI
uses; newer patch releases usually work, but if something differs from CI, match this table first.

| Tool | Version | Used for |
| --- | --- | --- |
| Go | `go.mod` (1.27.5) | build, tests, code generators (pinned as `go tool` entries) |
| Docker | any recent, with buildx | Postgres tests (testcontainers), harness images, kind |
| Node | 24 | web UI |
| pnpm | `web/package.json` `packageManager` (12.18.0) | web UI |
| buf | 1.75.0, pinned as a `go tool` in `hack/tools/buf` and run only through `hack/buf.sh` (CI, `make generate`) | `make lint-proto` |
| golangci-lint | v2.15.0 | `make lint-go` |
| Helm | v4.3.1 | `make chart-check`, admission tests, Tilt |
| kind | v0.33.0 (Kubernetes 1.37.0) | `make dev-kind-up`, `make test-e2e-kind` |
| kubectl | within one minor of 1.37 | kind loop, e2e |
| ko | 0.19 or newer (CI: 0.19.1) | Koinon images for kind and Tilt |
| Tilt | current | `make dev` |
| gitleaks | 8.30.1 | secret scan before you push |
| jq | any | e2e and kind scripts |
| bash | 5 or newer (macOS ships 3.2: `brew install bash`, ADR 0090) | every script in `hack/` and `test/`; they exit 2 on an older bash |

Code generators (protoc-gen-go, protoc-gen-connect-go, sqlc, goose, oapi-codegen) are pinned as Go
tools in `go.mod` and run through `go tool`. `setup-envtest` for the admission tests is fetched by
`make test-admission`.

Tool versions live in `hack/versions.env`: kind, ko, Helm, kubectl, gitleaks, shellcheck, actionlint, zizmor,
goreleaser, cosign, kubeconform and golangci-lint, with the sha256 of each release asset the e2e image
or a workflow downloads (Go stays in `go.mod`). Scripts source the file and workflows load it into the
job environment; the copies that cannot (the `hack/e2e-toolchain/Dockerfile` ARGs, the `version:` input
of `setup-helm` and `golangci-lint-action`, the table above, the uv wheels of
`test/e2e/kind/clients/Dockerfile`) are compared by `go tool depcheck versions`,
which runs in `go tool gates preflight` and in CI. To bump a tool: edit the file (version and checksums, a
release at least 3 days old, ADR 0079), run `go tool depcheck versions`, and update the copies it names.
`go tool depcheck age` dates the new release.

## Make a change

These are the steps for a contribution. You need only git, `gh` and the tools in
[Requirements](#requirements); no other script.

1. Fork the repository and clone your fork once. `gh` sets the remote `origin` to your fork and
   `upstream` to `stateracloud/koinon`. Then turn on the git hooks once per clone:

   ```sh
   gh repo fork stateracloud/koinon --clone && cd koinon
   make hooks      # core.hooksPath=hack/githooks: git push runs gitleaks on what it sends
   make web-deps   # web/node_modules: make generate and make lint need it
   ```

   A maintainer with write access can clone `stateracloud/koinon` itself; then use `origin` where the
   steps below say `upstream`.

2. Make a branch for the change. A second change at the same time can go in its own worktree:

   ```sh
   git fetch upstream
   git switch -c fix/123-short-name upstream/main
   git worktree add ../koinon-feat-124 -b feat/124-other-name upstream/main   # optional
   ```

   A new worktree has no `web/node_modules`: run `make web-deps` in it before `make generate`.
3. Commit with a sign-off (see [Developer Certificate of Origin](#developer-certificate-of-origin)):
   `git commit -s -m "fix(api): short summary"`.
4. Run the checks of your change: `go tool gates preflight` (or `make lint` and `make test`).
5. Push to your fork and open the pull request. The pre-push hook scans the new commits with gitleaks.
   Fill in the template, with "Closes #123" and the "AI use" field: `--fill` and `--body` skip the
   template, so do not use them.

   ```sh
   git push -u origin HEAD
   gh pr create --repo stateracloud/koinon --template pull_request_template.md   # or: gh pr create --web
   ```

   A draft pull request runs no CI: mark it ready (`gh pr ready`) when you want the checks.

`make hooks` sets `core.hooksPath`, which replaces `.git/hooks`. When `core.hooksPath` already has another
value (for example a global one), `make hooks` keeps it, prints it and changes nothing; then `git push`
does not run gitleaks. Run `git config core.hooksPath hack/githooks` yourself if you want the repository's
hooks; the hooks of the other path then stop running in this repository. The pre-push hook
calls a hook of the same name in `.git/hooks`, so a personal pre-push hook still runs. A
machine without gitleaks gets a warning and the push continues; CI scans every commit of a pull request.

## Common tasks

```sh
make web-deps   # install web dependencies (once; run it before make generate and make lint)
make build      # build Go binaries and the web UI
make test       # Go and web unit tests, the same set CI runs (without test/harnesses)
make test-harnesses # build the harness images, then run the harness contract suite (Docker)
make lint       # golangci-lint, oxlint, tsc, buf lint, migration lint
make generate   # regenerate protobuf and sqlc code; commit the result (needs Go and Node with pnpm; buf runs as a pinned `go tool`)
make breaking   # buf breaking against main
make dev-kind-up # local kind cluster with Koinon's prerequisites (once)
make dev        # Tilt on that cluster (docs/dev/loop.md)
make test-escape-substrate # the live Substrate isolation specs (docs/dev/escape-substrate.md)
```

The local development loop is kind: `make dev-kind-up`, then `make dev` (Tilt), and
`make test-e2e-kind` for the quickstart end to end. [docs/dev/loop.md](docs/dev/loop.md) covers it,
including how to point Tilt at a remote cluster of your own.

A new non-Go image (a harness or toolchain image) is a Dockerfile that follows
[docs/dev/images.md](docs/dev/images.md): checksummed per-architecture downloads, the build secret,
snapshot apt with retries, a licences stage and a non-root user.

## Pull requests

- Use [Conventional Commits](https://www.conventionalcommits.org/) for commit messages and PR titles.
- These checks must pass: Go lint and tests, web lint, typecheck and tests, `buf lint` and
  `buf breaking`, generated code up to date, migration lint, DCO, and the gitleaks secret scan. No
  commit may add a file over 5 MiB, also one that a later commit removes (`hack/blob-size-check.sh`,
  in `quick checks`).
  The full list of required checks is `hack/ci-required.txt` (it also covers the docs build, the
  chart smoke test, the dependency age check and the script tests); a check that does not apply to
  your change reports success. `harnesses` is required but runs only in the merge queue and on main (on a pull request its job is skipped, which reports success); `chart smoke` is required and runs the same way, except that a pull request that changes `.github/**` keeps its own run (until ADR 0135 decision 4 is live the maintainer's own workflow pull request may merge with `--break-glass` and skip the queue); `harness-publish` is advisory and push-only. `hack/ci-required-test.sh` keeps
  the list and `ci.yml` in step.
- `main` is protected by a ruleset: changes land only through pull requests, with the checks
  above passing and every review thread resolved; force-pushes and deletion are blocked.
  Organization admins can bypass the ruleset through a pull request only (no direct push). Merge with a merge commit (keeps stacked pull requests intact); squash and rebase merges
  are off. The rulesets require approval only on `.github/**` and on the CODEOWNERS files at the
  root and in `docs/` (their required reviewers: one approval from the `maintainers` team). A pull request from an outside
  contributor also merges only after a maintainer approves it, on every path
  ([ADR 0137](docs/adr/0137-outside-contributions.md)).
- How maintainers merge, release and keep `main` protected: [MAINTAINING.md](MAINTAINING.md).
- Before you start, comment on the issue that you work on it. A pull request names the issue it
  closes with `Closes #N`. The advisory `claim` check names the holder when a maintainer's agent
  already holds the issue. There is no updater bot: merge `main` into
  your branch only when GitHub reports a conflict (the merge queue tests the pull request on main's tip). For a `--break-glass` merge, merge
  `origin/main` and wait for green first.
- ADR numbers are unique and contiguous (`hack/adr-lint.sh`): if yours collides, renumber it. An ADR that
  amends another is named in that one's header, and it puts a one-line marker at each decision it changes
  (ADR 0046 decision 4); the lint checks the links both ways, review checks the markers.
- Dependabot opens one grouped update per ecosystem (Go, web, GitHub Actions, Docker) each Monday
  (see [Dependency updates](#dependency-updates)); security updates arrive as soon as they are
  published.
- Migrations are forward-only: add a new `NNNNN_name.sql` file; never edit a merged one.
- Decisions that change architecture get an ADR (copy `docs/adr/0000-template.md`).
- Scripts in `hack/` that parse data or hold a lot of logic can move to Go
  ([ADR 0118](docs/adr/0118-hack-logic-in-go.md)). To propose a port, open an issue. Name the script,
  list the bugs it has had (issue and pull request numbers, or `git log --oneline -- <script>`), and
  say which part is parsing. Do not start the port before a maintainer agrees. One script per pull
  request: the Go program is in `hack/cmd/<name>`, the script stays as a thin wrapper, and its test
  stays.

## Dependency updates

No dependency version enters Koinon until it has been published for at least 3 days. That covers Go
modules, npm packages (including transitive ones), GitHub Actions, container images, release
binaries, Helm dependencies and the pinned Agent Substrate version, major versions
included. [ADR 0079](docs/adr/0079-dependency-cooldown.md) has the reasoning and the exact rules.

- Dependabot (`cooldown`) and pnpm (`web/pnpm-workspace.yaml`, strict;
  `bootConfig` extends it to the pnpm binary that `packageManager` selects) enforce it for the bot and for
  `pnpm add`. The dependency age steps of the `quick checks` CI job (`go tool depcheck age`) check the rest on every pull
  request. You can run it locally: `go tool depcheck age origin/main`. Publication dates are a guard
  against accidents, not proof of safety.
- Security fixes may skip the wait, with checks: a reviewed advisory names the fix (take the lowest
  fixing version), it is reachable (`govulncheck`) or high, critical or in CISA's KEV list, the
  publication is verified (npm provenance, a signature or upstream checksum, a genuinely new tag for
  an Action), and a human reads the diff and records that in the pull request. A pnpm exemption lists
  one exact version (`pkg@1.2.3`) with a comment naming the advisory and the date.
- Anything else younger than 3 days needs a waiver from the maintainer, recorded in the pull
  request (who decided, why, what was verified), and the `dependency-age-waiver` label. Re-run the
  `quick checks` job after labelling.
