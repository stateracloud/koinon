<!-- SPDX-License-Identifier: Apache-2.0 -->

# Images: the Dockerfile pattern for a new non-Go image

- Status: Current
- Area: engineering-process
- Tags: harness, dependencies

Koinon builds its Go images with `ko`. Every other image (a harness image, a toolchain image) is a
Dockerfile, and [`harnesses/opencode/Dockerfile`](../../harnesses/opencode/Dockerfile) is the one to
copy (`flavors/` is a symlink to `harnesses/`, #610). This page lists the five rules that Dockerfile
follows, why each exists and the lines that carry it, so that you can write a new image without
reading the whole file. Railpack was considered and rejected (#174); Dockerfiles stay.

## Use this page when

You add an image that is not built by `ko`: a new harness (`harnesses/<name>/`), a CI toolchain
image (compare `hack/e2e-toolchain/Dockerfile`) or a change to the OpenCode image. For a Go
binary, add it to the ko build instead.

The quotes below are copied from `harnesses/opencode/Dockerfile` and
`harnesses/common/koinon-fetch` as they stand. Line numbers drift, so search for the quoted text.
Versions, digests and the `...` gaps are the only things that change between images.

## At a glance

| Rule | Why | Where in the Dockerfile |
| --- | --- | --- |
| Download per architecture, check a sha256 | Same bytes on `amd64` and `arm64`, on every build | `fetch-amd64`, `fetch-arm64`, `fetch-tools-*` stages |
| Each download is one step, secret mounted there only | A token must not reach a layer, a log or the environment | `RUN --mount=type=secret,...` and `koinon-fetch` |
| apt in a signed base image, pinned by digest | Same packages on any day; no harness build calls `snapshot.ubuntu.com` | `ARG BASE`, `ARG FETCH_BASE`, `harnesses/base/Dockerfile` |
| A licences stage | Redistributed binaries ship their licence texts | `FROM scratch AS licenses` |
| A non-root user | The sandbox runs as UID/GID 10001 | `groupadd` / `useradd`, `USER 10001:10001` |

Pin the base too: the file starts with a `# syntax=` line carrying a digest and takes its base from
`ARG BASE`, which carries a digest. The base is the signed apt base image of section 3
(`harnesses/base/Dockerfile`, which itself starts from plain Ubuntu 24.04, ADR 0035 amendment 2026-11-20,
pinned by the multi-arch index digest of noble-20260917).

```dockerfile
# syntax=docker/dockerfile:1.19@sha256:b6afd42430b15f2d2a4c5a02b919e98a525b785b1aaff16747d2f623364e39b6
ARG BASE=ghcr.io/stateracloud/koinon/harness-base@sha256:...
```

`hack/harness-base.sh` lets a mirror replace the base, but only with the same digest, so the base
never changes without a change to the Dockerfile.

## 1. Per-architecture downloads, each checked against a checksum

**Why.** CI builds the image for `linux/amd64` and `linux/arm64` (`HARNESS_PLATFORMS=linux/amd64,linux/arm64 make harness-opencode`; by default the target builds the host's platform). A
download whose bytes are not pinned changes under you without a diff, and a "latest" URL makes
two builds of one commit differ. Dependencies also pass the three-day cooldown of
[ADR 0079](../adr/0079-dependency-cooldown.md), which only works when the version is pinned in the
tree. A separate stage per architecture, selected by `TARGETARCH`, puts each architecture's URL and
digest next to each other, so a re-pin is one diff and neither platform can take the other's file.

**The lines.** BuildKit's `ADD --checksum` downloads and verifies in one instruction, and the build
fails on a mismatch. The stage is then chosen with `${TARGETARCH}`, and the unpacked binary is
checked with `--version`, so a mislabelled archive fails the build:

```dockerfile
FROM ${BASE} AS fetch-amd64
ADD --checksum=sha256:dfcd69f1d511ae10ed626768b41d84b8100cc4aa64cecb69da38ba7a29d33551 \
    https://registry.npmjs.org/@opencode/cli-linux-x64/-/cli-linux-x64-2.2.6.tgz /tmp/opencode.tgz

FROM ${BASE} AS fetch-arm64
ADD --checksum=sha256:22352e200630ec61a48a65b9f5c2b627328ae5002658d81c067f67c5fb689898 \
    https://registry.npmjs.org/@opencode/cli-linux-arm64/-/cli-linux-arm64-2.2.6.tgz /tmp/opencode.tgz

FROM fetch-${TARGETARCH} AS fetch
RUN tar -xzf /tmp/opencode.tgz -C /tmp package/bin/opencode \
 && install -m 0755 /tmp/package/bin/opencode /opencode \
 && /opencode --version | grep -qx 'opencode v2.2.6'
```

The comment above it records where each digest came from (here: npm's sha512 integrity, checked
before the sha256 was computed). Do the same, so a reviewer can repeat the check. A tool from a
GitHub release gets the same shape, but the download is the next rule's `koinon-fetch`, and the
final image takes only the files it needs:

```dockerfile
FROM fetch-tools-${TARGETARCH} AS tools
RUN set -eux; \
...
    fd_v=$(/out/bin/fd --version); [ "$fd_v" = 'fd 10.5.0' ] || { echo "fd: $fd_v"; exit 1; }; \
    yq_v=$(/out/bin/yq --version); case $yq_v in *' version v4.54.1') ;; *) echo "yq: $yq_v"; exit 1 ;; esac; \
    rg_v=$(/out/bin/rg --version | head -1); case $rg_v in 'ripgrep 15.2.0'*) ;; *) echo "rg: $rg_v"; exit 1 ;; esac; \
    /out/libexec/duckdb -c 'SELECT version()' | grep -q 'v2\.0\.0'
```

## 2. Each download is one step, with the BuildKit secret mounted there only (never an env var)

**Why.** Anonymous GitHub release downloads are rate limited per runner IP and sometimes return a
fixed error body, which fails a pinned checksum (#145). An authenticated request has its own
limit, so CI passes its token. A token in an `ARG` or `ENV` is stored in the image history and
visible in `docker inspect`; a token in a `RUN` environment can leak into a log. This is the
"no secrets in sandboxes" rule of [AGENTS.md](../../AGENTS.md) (credentials never in sandbox env,
images, home volumes or logs; the only exception is [ADR 0044](../adr/0044-in-sandbox-credential-exception.md)),
applied to the build. The secret is optional (`required=false`), so a local or fork build works
anonymously.

**The lines.** The header comment states the contract; each download is one `RUN` that mounts the
secret for that instruction only, and nothing else in the file sees it:

```dockerfile
# GitHub release downloads use the optional BuildKit secret github_token (--secret id=github_token,
# env=GITHUB_TOKEN; CI passes its token, #145). Without it they are anonymous. It is never an ARG
# or ENV and no layer keeps it.
...
FROM dl AS fetch-tools-amd64
RUN --mount=type=secret,id=github_token,required=false \
    koinon-fetch 33e15bcf1624b25cdd2a55813a47a2f95dbe126268203e76aa6a585d1e7b149c \
    https://github.com/BurntSushi/ripgrep/releases/download/15.2.0/ripgrep-15.2.0-x86_64-unknown-linux-musl.tar.gz /tmp/rg.tgz
```

The Makefile passes it from the environment of the build host, never as a build argument:

```make
harness_secret     = $(if $(GITHUB_TOKEN),--secret id=github_token$(comma)env=GITHUB_TOKEN)
```

`harnesses/common/koinon-fetch <sha256> <url> <dest>` (the build context `common`, copied in by
`COPY --from=common --chmod=0755 koinon-fetch /usr/local/bin/koinon-fetch`) is the one downloader.
It reads the secret file, keeps the token out of argv, the environment and the log, and checks the
sha256 last:

```sh
token_file=${KOINON_FETCH_TOKEN_FILE:-/run/secrets/github_token}
...
  printf 'header = "Authorization: Bearer %s"\n' "$token" | curl -fsSL --retry 3 --retry-all-errors -K - "$@"
...
echo "$sha  $dest" | sha256sum -c -
```

Use `koinon-fetch` for every GitHub release asset instead of an `ADD` of a release URL. GitHub
honours a token for release assets only on its REST API, so an `ADD` of the github.com URL cannot
authenticate, and `koinon-fetch` resolves the asset through `api.github.com`. `hack/koinon-fetch-test.sh`
fails a new `ADD` of a release asset, or a token in an `ARG` or `ENV`, in `harnesses/*/Dockerfile` and
`hack/e2e-toolchain/*Dockerfile`. A bare `curl` in a Dockerfile is not checked by any script, so review
catches it; an image outside those paths is not covered by that test at all. Details: [docs/dev/ci.md](ci.md#image-builds-authenticated-downloads-and-layer-cache-145).

## 3. apt from a signed base image, not from the network

**Why.** Every apt package comes from one Ubuntu snapshot at an exact version, so a build on any day gets the
same packages and a security update is a deliberate bump (`go tool snapshotbump`, three days old by
construction, [ADR 0079](../adr/0079-dependency-cooldown.md)). The snapshot service answers 5xx now and then,
so a harness build that calls it fails at random (#149). Since #1578 no harness build calls
`snapshot.ubuntu.com`. A separate build installs the apt layer once, into the base image
`harnesses/base/Dockerfile`, and the harness image starts from that base ([ADR 0035](../adr/0035-v01-flavors.md),
amendment 2026-11-30, [ADR 0052](../adr/0052-opencode-v2-flavor.md)).

**The base image.** `harnesses/base/Dockerfile` holds what the harness `Dockerfile` held before: the
`UBUNTU_SNAPSHOT` ARG, the `ca-bootstrap` stage, the deb822 source, the `name=version` pins and the retry options
on every apt call. `go tool snapshotbump` (`hack/cmd/snapshotbump`) edits this file. `hack/apt-retries-test.sh` checks it. The file
has two published targets:

| Target | Image | Holds |
| --- | --- | --- |
| `runtime` | `ghcr.io/stateracloud/koinon/harness-base` | Ubuntu with every runtime apt package, and `/etc/koinon/ubuntu-snapshot` |
| `fetch` | `ghcr.io/stateracloud/koinon/harness-base-fetch` | `runtime` plus `curl`, for the download stages |

`hack/harness-apt-base.sh publish` builds both targets for `linux/amd64` and `linux/arm64`, pushes them with
`SOURCE_DATE_EPOCH` set to the snapshot date (so the same inputs give the same bytes), and signs each digest with
cosign (keyless, from the `harness-base` workflow on `main`). A snapshot bump publishes first: the
`ubuntu-snapshot` workflow starts `harness-base` on `main` with the new snapshot ID as an input, the workflow applies
the bump on its runner, and builds and signs the base from `main`. Then `hack/harness-apt-base.sh pin` writes both
digests into the harness `Dockerfile` and the workflow opens one pull request with the bump and the digests together
(see [ci.md](ci.md#ubuntu-snapshot-bump-issue-33)). A hand edit of the base also publishes after it merges to `main` (route: [ci.md](ci.md#ubuntu-snapshot-bump-issue-33)). The pin looks like this:

```dockerfile
ARG BASE=ghcr.io/stateracloud/koinon/harness-base@sha256:...
ARG FETCH_BASE=ghcr.io/stateracloud/koinon/harness-base-fetch@sha256:...
ARG BASE_SNAPSHOT=20261027T000000Z
ARG BASE_SOURCE=<sha256 of harnesses/base/Dockerfile>
```

The harness `Dockerfile` has no apt step and no ubuntu.com URL. The final stage checks that `BASE_SOURCE` is the sha256 of the base `Dockerfile` that built the base (so a changed pin cannot stay unpublished), and that `BASE_SNAPSHOT` is the
snapshot that the base image reports, so a base and a pin that disagree fail the build.
`hack/harness-apt-base.sh check` checks these rules. `check --strict` also refuses a pin that is still the
placeholder (all zeros). `hack/harness-apt-base.sh verify` (`make harness-base-verify`) runs `cosign verify` on both
pinned digests against the workflow identity. `HARNESS_BASE` and `HARNESS_FETCH_BASE` set a mirror of the same
digests (`hack/harness-base.sh`).

A step that runs apt through another tool writes an `apt.conf.d` snippet with the same settings instead (see
`hack/e2e-toolchain/web.Dockerfile`). The test `hack/harness-apt-base-test.sh` covers the script.

## 3a. One pin for each Go base image

**Why.** A Go image has one base image, and a file that repeats its digest drifts (#1579). Dependabot could not
update `.ko.yaml`, so the pins fell behind. Now `hack/base-images/Dockerfile` is the only file with these
digests. It is not built. Dependabot (docker ecosystem, weekly, 3 day cooldown) reads its `FROM` lines, so a
change to this file alone is a complete base image update.

`hack/ko-config.sh` writes the ko config from that file, and `hack/ko-base-lib.sh` points `KO_CONFIG_PATH` at it
for every `ko build`. goreleaser reads `KOINON_KOS_BASE_IMAGE` (`hack/ko-config.sh --kos-base`; the release
workflow uses the `ghcr.io` mirror, `hack/release-base-mirror.sh`). There is no `.ko.yaml` in the repository.
`hack/ko-config-test.sh` checks the form of each line and that no other file carries one of these digests.
`go tool depcheck versions` checks that every `ko build` (scripts and the Tiltfile) runs on the generated config and
that the `kos` entry of `.goreleaser.yaml` reads its base from `KOINON_KOS_BASE_IMAGE` (`base_image: {{ .Env.KOINON_KOS_BASE_IMAGE }}`);
a digest copy there, or no `base_image`, fails the check.

## 4. A licences stage

**Why.** An image that redistributes a binary must ship its licence text. Some release archives carry
none (yq, ast-grep and DuckDB here), so the stage fetches the text from the tagged sources, pinned by
checksum like any other download. Licence files that ship in a tarball are installed next to the
tool. A `FROM scratch` stage holds only those files, which the final image copies by name.

**The lines.** The stage, then the `COPY` into the final image under `/usr/share/doc/koinon-tools/`:

```dockerfile
# The tarballs of yq, ast-grep and DuckDB carry no licence file, so the MIT texts come from the
# tagged sources (sha256 of the files fetched on 2026-10-28). fd's tarball has its own.
FROM scratch AS licenses
ADD --checksum=sha256:697db34dabb21562fe84487a2ccd031fbd45382b89c2cbdec8ef31682c486040 https://raw.githubusercontent.com/mikefarah/yq/v4.54.1/LICENSE /yq
ADD --checksum=sha256:81471889c77b2161a3e4dcdb1b2e6ca382e485766132d92d5fe1d7497e7dd2d9 https://raw.githubusercontent.com/ast-grep/ast-grep/0.51.0/LICENSE /ast-grep
ADD --checksum=sha256:075c33400ffcb0c586dd106a029d3e733e9da3693f8fcb9cebfc651c8a2f14e3 https://raw.githubusercontent.com/duckdb/duckdb/v2.0.0/LICENSE /duckdb
...
COPY --from=licenses /yq /usr/share/doc/koinon-tools/yq/LICENSE
COPY --from=licenses /ast-grep /usr/share/doc/koinon-tools/ast-grep/LICENSE
COPY --from=licenses /duckdb /usr/share/doc/koinon-tools/duckdb/LICENSE
```

Licence files that ship in the tarballs are installed in the build stage and copied the same way:

```dockerfile
    install -m 0644 /x/fd/LICENSE-MIT /x/fd/LICENSE-APACHE /out/doc/fd/; \
...
COPY --from=tools /out/doc/fd/ /usr/share/doc/koinon-tools/fd/
COPY --from=tools /out/doc/rg/ /usr/share/doc/koinon-tools/ripgrep/
```

Record the licence of each tool in the image's README (`harnesses/opencode/README.md` has the
table) and note any GPL package that ships unmodified from Ubuntu.

## 5. A non-root user

**Why.** The sandbox runs as UID/GID 10001 (the first driver, OpenShell, set it; the Substrate guest launcher keeps it) with the home volume at `/sandbox` (spike 1, 8;
[ADR 0048](../adr/0048-openshell-spike-results.md); UID/GID 10001 is also recorded in
[docs/spikes/kind.md](../spikes/kind.md) and [ADR 0052](../adr/0052-opencode-v2-flavor.md)), and the
hardening defaults of [ADR 0120](../adr/0120-execution-hardening-defaults.md), which superseded ADR 0045, must not be weakened.
So the image runs as that user, the files are root-owned and not writable by it, and only `/sandbox` belongs to the user.

**The lines.** The user and its home, created with fixed IDs:

```dockerfile
ARG SOURCE_DATE_EPOCH
# The sandbox runs as UID/GID 10001 with the home volume at /sandbox (spike 1, 8).
RUN groupadd --gid 10001 sandbox \
 && useradd --uid 10001 --gid 10001 --home-dir /sandbox --no-create-home --shell /bin/bash sandbox \
 && install -d -o 10001 -g 10001 -m 0750 /sandbox
```

`SOURCE_DATE_EPOCH` is declared after the apt layer on purpose (#176): `useradd` writes it into
`/etc/shadow` instead of the current day, and a declared `ARG` is part of the cache key of every
later `RUN`, so an earlier declaration would make a build with another epoch miss the cached apt
install. The end of the file makes configuration and libraries read-only, drops root and sets the
working directory:

```dockerfile
RUN chmod -R a+rX,go-w /etc/koinon /usr/local/lib/koinon /usr/share/doc/koinon-tools
USER 10001:10001
WORKDIR /sandbox
```

`/usr/share/doc/koinon-tools` is in that list too: a licences stage's `ADD` fetches each notice over
HTTPS, and a remote-URL `ADD` with no `--chmod` defaults the file to 0600, root-only. Without this
line the notices that stage fetches would stay unreadable by the sandbox user. A tarball's own
licence file (installed with `install -m 0644`) and `GPL-SOURCE-OFFER.txt` (written by shell
redirect) are already readable; this line is there for the rest.

## Checklist for a new image

1. Copy `harnesses/opencode/Dockerfile`, keep the `# syntax=` digest and the digest-pinned `ARG BASE`.
2. One fetch stage per architecture, `ADD --checksum` or `koinon-fetch`, a `--version` check, and a
   comment that says how each digest was obtained.
3. Mount `github_token` with `required=false` in the download `RUN` only, never `ARG` or `ENV`.
4. No apt step in the image `Dockerfile`: start from the signed base image (`ARG BASE`, section 3). A package
   you need goes into `harnesses/base/Dockerfile` with an exact `name=version` pin; run `hack/apt-retries-test.sh`.
5. A `licenses` stage and the files copied under `/usr/share/doc/`.
6. UID/GID 10001, root-owned read-only files, `USER 10001:10001`, no Koinon binary in the image
   ([ADR 0049](../adr/0049-v01-scope-decisions.md)). Include `/usr/share/doc/koinon-tools` in the
   `chmod -R a+rX,go-w` line so every licence notice stays readable by that user.
7. A Makefile target like `harness-opencode` that passes `--build-context common=harnesses/common`
   (a toolchain image built from another context inlines the downloader, as
   `hack/e2e-toolchain/Dockerfile` does), an entry in `HARNESSES` in the Makefile and the harness seam described in
   [harnesses/README.md](../../harnesses/README.md), and a run of `make test-harnesses` (Docker).
8. Tell the chart: a sandbox image reference goes through the registry rewrite of
   [ADR 0061](../adr/0061-image-pull-secrets-and-registry-mirrors.md) (`koinon.imageRef`), so do not
   hard-code a registry host in a template.
