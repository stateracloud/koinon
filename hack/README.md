<!-- SPDX-License-Identifier: Apache-2.0 -->

# hack/

Scripts for building and checking Koinon. Most of them are for everyone: the gates `make`,
`go tool gates preflight` (hack/cmd/gates) and CI run (lint, tests, chart checks, migrations, ADRs). They need nothing beyond
a checkout and the tools in CONTRIBUTING.md.

## Maintainer scripts

The scripts below drive the maintainers' workflow: claims, merging pull requests, and
releases. Most headers say so (`# Maintainer script (hack/README.md): ...`) and name what needs the upstream
project's rights and what still works from a fork; that label is descriptive and no test checks it.
`hack/repo-contract-test.sh` checks that every script in the first column exists, is executable (a `-lib.sh` file
is sourced) and names no org in code. Three scripts are exempt, because they name the org in an image name, a
cosign identity or a Go module path and never choose a repository: `ko-config.sh`, `harness-apt-base.sh` and
`harness-apt-base-test.sh`.

| Script | Needs maintainer rights for |
| --- | --- |
| `claim.sh` | claim refs and assignees on the repository it acts on; `next` needs a board |
| `pr-merge.sh` | the merge queue, `--admin`, `--break-glass` |
| `pr-wait.sh` | nothing: it only reads |
| `pr-threads.sh` | nothing: it only reads |
| `ci-fail.sh` | nothing: it only reads |
| `ci-timing.sh` | nothing: it only reads |
| `e2e-dispatch.sh` | write access to dispatch `e2e-kind.yml` |
| `drill-issue.sh` | the upstream CI's token |
| `ci-rules-check.sh`, `runner-lint.sh`, `dockerfile-lint.sh` | nothing: they only read (CI and preflight run their Go form, `go tool cirules <name>`; the three `-test.sh` scripts compare the two) |
| `go tool releasegate` (`gate`, `route-guard`, `bisect`, `stories-issue`) | `gate` needs nothing, it only reads; the others need the upstream CI's token (they open issues). The release, route-guard and e2e-kind workflows run them; `release-gate-test.sh`, `route-guard-test.sh` and `e2e-bisect-test.sh` test them against a stub `gh` (the old script names: `docs/dev/ci.md`, "Old script names") |
| `ko-config.sh`, `ko-base-lib.sh` | nothing: they write ko's config from `hack/base-images/Dockerfile`, the one source of the Go base images (#1579); every script that runs `ko build` sources the lib |
| `harness-apt-base.sh`, `harness-apt-base-test.sh` | nothing: the hermetic apt base of the harness image (#1578): `check [--strict]`, `publish`, `pin`, `verify` (cosign); the first publish needs the registry and OIDC of CI |
| `release-base-mirror.sh` | the release registry (the release workflow runs it before GoReleaser) |
| `release-drill-wait.sh` | nothing: it only reads (the release workflow runs it) |
| `push-retry-lib.sh` | sourced by the two test-image scripts and `test/e2e/kind/images.sh`: retries a registry push or `ko build` on GHCR's DENIED (#950) or a short registry fault such as a cgr.dev HTTP 500 (#1224), with a bounded backoff |
| `release-test-images.sh` | the release registry (the release workflow runs it; `rt1-fixtures-build.sh` does the fixtures) |
| `release-harness.sh` | the release registry and cosign: it verifies the signature of the pinned harness base first (#1578) |
| `release-harness-substrate.sh` | the release registry (the release workflow runs it after `release-harness.sh`) |
| `build-env-guest.sh` | a local directory (`build/env-guest`): it clones the public Substrate env source and builds two static binaries; no registry, no token |

## Which repository and board

No maintainer script names the org. `hack/repo-lib.sh` is the one shell source of truth, as `internal/project`
is for Go:

| Variable | Default |
| --- | --- |
| `KOINON_UPSTREAM` | the `module github.com/<owner>/<name>` line of `go.mod` |
| `KOINON_REPO` | `GH_REPO`, else the remote gh would pick (`gh repo set-default`, then `upstream`, `github`, `origin`, then any other GitHub remote), else the upstream |
| `KOINON_BOARD` | `1` on the upstream repository, `none` on a fork (`claim.sh next`) |
| `KOINON_BOARD_OWNER` | the owner of `KOINON_REPO` |

A fork cloned alone acts on the fork with no settings: claims and pull requests go to the fork, and
`claim.sh next` has no board. With an `upstream` remote the scripts act on the upstream, as `gh` does; set `KOINON_REPO=<you>/koinon`
to act on the fork instead: the scripts then pass it to every `gh` call as `GH_REPO`.
