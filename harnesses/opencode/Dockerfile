# syntax=docker/dockerfile:1.19@sha256:b6afd42430b15f2d2a4c5a02b919e98a525b785b1aaff16747d2f623364e39b6
# SPDX-License-Identifier: Apache-2.0
#
# Koinon OpenCode harness (ADR 0035, 0048, 0052): OpenCode driven over ACP by koinon-agentd through
# OpenShell's non-TTY exec. No Koinon binary is in this image (ADR 0049).
#
# Build: make harness-opencode (docker buildx, linux/amd64 and linux/arm64).
# GitHub release downloads use the optional BuildKit secret github_token (--secret id=github_token,
# env=GITHUB_TOKEN; CI passes its token, #145). Without it they are anonymous. It is never an ARG
# or ENV and no layer keeps it.

# The apt base (ADR 0035, amendment 2026-11-30; #1578): plain Ubuntu 24.04 and every apt package of this
# image, installed once from one snapshot.ubuntu.com snapshot into harnesses/base/Dockerfile. It is
# pushed to GHCR only when that Dockerfile changes, signed with cosign, and pinned here by digest. This
# build never calls snapshot.ubuntu.com or any other Ubuntu host. `hack/harness-apt-base.sh pin` writes
# the three lines below together; `hack/harness-apt-base.sh check` fails when they drift from
# harnesses/base/Dockerfile, and `make harness-base-verify` checks the cosign signature.
#   BASE           the runtime target: the packages of this image
#   FETCH_BASE     the same plus curl, for the `dl` stage that downloads release assets (never in the image)
#   BASE_SNAPSHOT  the Ubuntu snapshot both were built from; the build fails if the image says another
#   BASE_SOURCE    the sha256 of harnesses/base/Dockerfile that both were built from; the build fails if the image says another
# PENDING: the all-zero digests are not published yet (hack/harness-apt-base.sh check --strict refuses them).
ARG BASE=ghcr.io/stateracloud/koinon/harness-base@sha256:0000000000000000000000000000000000000000000000000000000000000000
ARG FETCH_BASE=ghcr.io/stateracloud/koinon/harness-base-fetch@sha256:0000000000000000000000000000000000000000000000000000000000000000
ARG BASE_SNAPSHOT=20261027T000000Z
ARG BASE_SOURCE=8df98adcc2faf0554717fe84535d3b937d8165b66475470b5a69fcd72b920da8

# OpenCode 2.2.6 (ADR 0052) is the compiled glibc build that npm's @opencode/cli package installs
# as an optional dependency (@opencode/cli-linux-<arch>). The sha256 values below were computed
# from the registry tarballs after checking them against npm's published sha512 integrity:
#   x64:   sha512-g1NShGt+20y/7nzQvqAnO7bQshC8nZGaz8WC7J8vjgXIOZ1uzoxz5OiLnCbUWertf2CM3Dlh9tzrmZJf0ic9Aw==
#   arm64: sha512-/Hr0ZBwHY4t4NSoakRu6SrR4SZiXIQx5Qbgwrsfn6JoZ1/REvTo8ZhOJ2cJjCzoQLt1oToS1tLJgMJBHAdF4Vg==
# Re-pinning is old issue 54: the entry script and README name workarounds first seen on 2.2.0 (not yet re-measured on 2.2.6: the harness e2e, #422, is the check).
FROM ${BASE} AS fetch-amd64
ADD --checksum=sha256:dfcd69f1d511ae10ed626768b41d84b8100cc4aa64cecb69da38ba7a29d33551 \
    https://registry.npmjs.org/@opencode/cli-linux-x64/-/cli-linux-x64-2.2.6.tgz /tmp/opencode.tgz

FROM ${BASE} AS fetch-arm64
ADD --checksum=sha256:22352e200630ec61a48a65b9f5c2b627328ae5002658d81c067f67c5fb689898 \
    https://registry.npmjs.org/@opencode/cli-linux-arm64/-/cli-linux-arm64-2.2.6.tgz /tmp/opencode.tgz

# hadolint reads a stage name with an ARG suffix as an untagged image; both are stages defined above, which hack/dockerfile-lint.sh accepts
# hadolint ignore=DL3006
FROM fetch-${TARGETARCH} AS fetch
# a failing /opencode prints nothing, so the grep on its output fails and so does the step
# hadolint ignore=DL4006
RUN tar -xzf /tmp/opencode.tgz -C /tmp package/bin/opencode \
 && install -m 0755 /tmp/package/bin/opencode /opencode \
 && /opencode --version | grep -qx 'opencode v2.2.6'

# Data and code tools for the agent (ADR 0052, amendment 2026-10-28): small release binaries, one
# fetch stage per architecture like OpenCode's. Each sha256 is the GitHub release asset's `digest`
# (release API, checked 2026-10-28), and the assets were also hashed locally; yq's value matches
# the SHA-256 column of the release's `checksums` file. fd, ast-grep and DuckDB publish no
# checksum file. Re-pinning means new URLs, new digests and the `--version` checks below.
#   ripgrep 15.2.0    Unlicense OR MIT   static musl build (upstream .sha256 files agree)
#   fd 10.5.0         MIT OR Apache-2.0  static musl build
#   yq 4.54.1         MIT                mikefarah/yq, static Go build
#   ast-grep 0.51.0   MIT                glibc build; `sg` is left out, it would shadow /usr/bin/sg
#   DuckDB CLI 2.0.0  MIT                glibc build; reached through the koinon-duckdb wrapper
# The downloader for the GitHub release assets below (harnesses/common/koinon-fetch): curl with the
# build's optional github_token secret (#145), then a sha256sum check against the pin. The fetch base
# is the apt base plus curl and the CA bundle (harnesses/base/Dockerfile): no apt call and no Ubuntu
# host in this build (#1578). It never reaches the final image.
FROM ${FETCH_BASE} AS dl
# "common" is a named build context (--build-context common=harnesses/common), not a stage
# hadolint ignore=DL3022
COPY --from=common --chmod=0755 koinon-fetch /usr/local/bin/koinon-fetch

FROM dl AS fetch-tools-amd64
RUN --mount=type=secret,id=github_token,required=false \
    koinon-fetch 33e15bcf1624b25cdd2a55813a47a2f95dbe126268203e76aa6a585d1e7b149c \
    https://github.com/BurntSushi/ripgrep/releases/download/15.2.0/ripgrep-15.2.0-x86_64-unknown-linux-musl.tar.gz /tmp/rg.tgz
RUN --mount=type=secret,id=github_token,required=false \
    koinon-fetch 761c72dc8e120d85b22292063be8a796e2eeb20eb3e4f38b8fa2343ccf3514a7 \
    https://github.com/sharkdp/fd/releases/download/v10.5.0/fd-v10.5.0-x86_64-unknown-linux-musl.tar.gz /tmp/fd.tgz
RUN --mount=type=secret,id=github_token,required=false \
    koinon-fetch e68a456f90c577af3fe4960184b3a3cf5c461e0348407c10f107da3a5fec8972 \
    https://github.com/mikefarah/yq/releases/download/v4.54.1/yq_linux_amd64.tar.gz /tmp/yq.tgz
RUN --mount=type=secret,id=github_token,required=false \
    koinon-fetch a7eead5552d3a8daad70f5d50d935da44bd0c138e946b5b0a96b1d38169fa639 \
    https://github.com/ast-grep/ast-grep/releases/download/0.51.0/app-x86_64-unknown-linux-gnu.zip /tmp/ast-grep.zip
RUN --mount=type=secret,id=github_token,required=false \
    koinon-fetch c6507206baf7793c6013dbd82368469a45f20dc0e17a6f92f204602f652ed2bc \
    https://github.com/duckdb/duckdb/releases/download/v2.0.0/duckdb-cli-linux-amd64.tar.gz /tmp/duckdb.tgz

FROM dl AS fetch-tools-arm64
RUN --mount=type=secret,id=github_token,required=false \
    koinon-fetch 800b1e7206afe799dfb5a6901f23147cfaabe0e52210538100f61e86e1740915 \
    https://github.com/BurntSushi/ripgrep/releases/download/15.2.0/ripgrep-15.2.0-aarch64-unknown-linux-musl.tar.gz /tmp/rg.tgz
RUN --mount=type=secret,id=github_token,required=false \
    koinon-fetch d76c4317f7d5dba69f8a2a15856c90c777e7f0dd4e85f0de8c76de6992c374d4 \
    https://github.com/sharkdp/fd/releases/download/v10.5.0/fd-v10.5.0-aarch64-unknown-linux-musl.tar.gz /tmp/fd.tgz
RUN --mount=type=secret,id=github_token,required=false \
    koinon-fetch 8c27f6e7476fb5acefb9352e3d30f6bc2dc93f1956eb92e8da727173fb7ec6d3 \
    https://github.com/mikefarah/yq/releases/download/v4.54.1/yq_linux_arm64.tar.gz /tmp/yq.tgz
RUN --mount=type=secret,id=github_token,required=false \
    koinon-fetch 73af0ebe5958acee012754a5b2826a186580ef83333092408a7a01096fc30b8b \
    https://github.com/ast-grep/ast-grep/releases/download/0.51.0/app-aarch64-unknown-linux-gnu.zip /tmp/ast-grep.zip
RUN --mount=type=secret,id=github_token,required=false \
    koinon-fetch 859e1875d2a9515fbb4bf8871061437a14af82320da68c753f094c4b776348fe \
    https://github.com/duckdb/duckdb/releases/download/v2.0.0/duckdb-cli-linux-arm64.tar.gz /tmp/duckdb.tgz

# The tarballs of yq, ast-grep and DuckDB carry no licence file, so the MIT texts come from the
# tagged sources (sha256 of the files fetched on 2026-10-28). fd's tarball has its own.
#
# OpenCode's npm tarball holds only package.json and the compiled binary (no LICENSE), so its MIT
# text comes from the tagged source too (v2.2.6, checked 2026-11-19). The binary itself is a static
# Bun v1.4.4 build (confirmed by `strings` on the fetched tarball: "Bun v1.4.4 (38afee6c8) Linux x64"
# and JSC::/WebKit symbols), which statically links JavaScriptCore/WebKit under LGPL-2. LGPL-2
# section 6(1) needs the object form plus the means to relink; Bun's own LICENSE.md already names
# both (the oven-sh/webkit fork it builds against and the `bun sync-webkit-source` / `bun run
# build:local` steps to relink), so shipping that file unmodified, alongside the unmodified Bun
# binary OpenCode embeds, passes Bun's own LGPL compliance through rather than duplicating it;
# the build-time check below greps for the fork URL and the word "relink" to catch an upstream
# rewrite that drops either.
FROM scratch AS licenses
ADD --checksum=sha256:697db34dabb21562fe84487a2ccd031fbd45382b89c2cbdec8ef31682c486040 https://raw.githubusercontent.com/mikefarah/yq/v4.54.1/LICENSE /yq
ADD --checksum=sha256:81471889c77b2161a3e4dcdb1b2e6ca382e485766132d92d5fe1d7497e7dd2d9 https://raw.githubusercontent.com/ast-grep/ast-grep/0.51.0/LICENSE /ast-grep
ADD --checksum=sha256:075c33400ffcb0c586dd106a029d3e733e9da3693f8fcb9cebfc651c8a2f14e3 https://raw.githubusercontent.com/duckdb/duckdb/v2.0.0/LICENSE /duckdb
ADD --checksum=sha256:625f0f619133f89bbbb2abe37369613dfa1885eba1e50d02170deb62bb42cb6b https://raw.githubusercontent.com/anomalyco/opencode/v2.2.6/LICENSE /opencode
ADD --checksum=sha256:362fe32c954ec829240bd7429c53d705eef08c6bfa45ffc2d02005f857cba4dd https://raw.githubusercontent.com/oven-sh/bun/bun-v1.4.4/LICENSE.md /bun

# hadolint reads a stage name with an ARG suffix as an untagged image; both are stages defined above, which hack/dockerfile-lint.sh accepts
# hadolint ignore=DL3006
FROM fetch-tools-${TARGETARCH} AS tools
# every pipe ends in the command whose status decides: head/grep read the version a failing tool never printed, so a missing tool still fails the step
# hadolint ignore=DL4006
RUN set -eux; \
    mkdir -p /x/rg /x/fd /x/yq /x/duckdb /out/bin /out/libexec /out/doc/fd /out/doc/rg; \
    tar -xzf /tmp/rg.tgz -C /x/rg --strip-components=1; \
    tar -xzf /tmp/fd.tgz -C /x/fd --strip-components=1; \
    tar -xzf /tmp/yq.tgz -C /x/yq; \
    tar -xzf /tmp/duckdb.tgz -C /x/duckdb; \
    install -m 0755 /x/fd/fd /out/bin/fd; \
    install -m 0644 /x/fd/LICENSE-MIT /x/fd/LICENSE-APACHE /out/doc/fd/; \
    install -m 0755 /x/yq/yq_linux_* /out/bin/yq; \
    install -m 0755 /x/rg/rg /out/bin/rg; \
    install -m 0644 /x/rg/UNLICENSE /x/rg/LICENSE-MIT /x/rg/COPYING /out/doc/rg/; \
    cp /tmp/ast-grep.zip /out/ast-grep.zip; \
    install -m 0755 /x/duckdb/duckdb /out/libexec/duckdb; \
    fd_v=$(/out/bin/fd --version); [ "$fd_v" = 'fd 10.5.0' ] || { echo "fd: $fd_v"; exit 1; }; \
    yq_v=$(/out/bin/yq --version); case $yq_v in *' version v4.54.1') ;; *) echo "yq: $yq_v"; exit 1 ;; esac; \
    rg_v=$(/out/bin/rg --version | head -1); case $rg_v in 'ripgrep 15.2.0'*) ;; *) echo "rg: $rg_v"; exit 1 ;; esac; \
    /out/libexec/duckdb -c 'SELECT version()' | grep -q 'v2\.0\.0'

# The final image starts FROM the apt base: every apt package of the image is already in it, pinned by
# its digest (see the top of this file). No apt step runs here.
FROM ${BASE}
ARG BASE_SNAPSHOT
ARG BASE_SOURCE
# Our own labels (#1182). These replace any label of the base image. The release
# script sets the version, revision and source labels on top (hack/release-harness.sh). The licenses
# label points to the notices: the image holds Apache-2.0 and MIT code, Ubuntu packages under many
# licences (GPL and LGPL among them) and the tools of /usr/share/doc/koinon-tools.
LABEL org.opencontainers.image.title="Koinon OpenCode harness" \
      org.opencontainers.image.vendor="Koinon" \
      org.opencontainers.image.description="OpenCode driven over ACP by koinon-agentd, on Ubuntu 24.04 (Koinon sandbox harness image)." \
      org.opencontainers.image.version="dev" \
      org.opencontainers.image.licenses="LicenseRef-koinon-image-notices"
# The base carries git, jq, sqlite3, poppler-utils, file, tree, unzip, zstd, xz-utils, python3 and
# python-is-python3 at the versions of harnesses/base/Dockerfile, and no pip. The build fails when the
# base was built from another snapshot than the one this file names.
RUN [ "$(cat /etc/koinon/ubuntu-snapshot)" = "$BASE_SNAPSHOT" ] \
 || { echo "the base image was built from snapshot $(cat /etc/koinon/ubuntu-snapshot), but BASE_SNAPSHOT is ${BASE_SNAPSHOT}: re-pin with hack/harness-apt-base.sh pin" >&2; exit 1; } \
 && [ "$(cat /etc/koinon/base-source)" = "$BASE_SOURCE" ] \
 || { echo "the base image was built from harnesses/base/Dockerfile $(cat /etc/koinon/base-source), but BASE_SOURCE is ${BASE_SOURCE}: re-pin with hack/harness-apt-base.sh pin" >&2; exit 1; }
# The commit time (#176): useradd writes it into /etc/shadow instead of the current day. It is
# declared here, after the base: a declared ARG is part of the cache key of every later RUN, so
# declaring it earlier would make a build with another epoch miss the cached layers below.
ARG SOURCE_DATE_EPOCH
# OpenShell runs the sandbox as UID/GID 10001 with the home volume at /sandbox (spike 1, 8).
RUN groupadd --gid 10001 sandbox \
 && useradd --uid 10001 --gid 10001 --home-dir /sandbox --no-create-home --shell /bin/bash sandbox \
 && install -d -o 10001 -g 10001 -m 0750 /sandbox
COPY --from=fetch /opencode /usr/local/bin/opencode
# The data tools (fetch-tools stages above). DuckDB's binary sits out of PATH; /usr/local/bin/duckdb
# is the wrapper that applies /etc/koinon/duckdb/init.sql.
COPY --from=tools /out/bin/ /usr/local/bin/
COPY --from=tools /out/libexec/duckdb /usr/local/libexec/duckdb
COPY --chmod=0755 koinon-duckdb /usr/local/bin/duckdb
COPY --chmod=0644 etc/koinon/duckdb/init.sql /etc/koinon/duckdb/init.sql
COPY --from=tools /out/doc/fd/ /usr/share/doc/koinon-tools/fd/
COPY --from=tools /out/doc/rg/ /usr/share/doc/koinon-tools/ripgrep/
COPY --from=tools /out/ast-grep.zip /tmp/ast-grep.zip
# ast-grep ships as a zip; unzip is the snapshot's pinned one. Its exact version is checked below.
RUN unzip -q -p /tmp/ast-grep.zip ast-grep > /usr/local/bin/ast-grep \
 && chmod 0755 /usr/local/bin/ast-grep \
 && rm /tmp/ast-grep.zip
COPY --from=licenses /yq /usr/share/doc/koinon-tools/yq/LICENSE
COPY --from=licenses /ast-grep /usr/share/doc/koinon-tools/ast-grep/LICENSE
COPY --from=licenses /duckdb /usr/share/doc/koinon-tools/duckdb/LICENSE
COPY --from=licenses /opencode /usr/share/doc/koinon-tools/opencode/LICENSE
COPY --from=licenses /bun /usr/share/doc/koinon-tools/bun/LICENSE.md
# The crate notices of the Rust tools (ripgrep, fd, ast-grep), generated by hack/flavor-rust-notices.sh
# with cargo-about and checked in (#63). A re-pin of one of those tools reruns the script.
COPY --chmod=0644 doc/THIRD_PARTY_NOTICES.md /usr/share/doc/koinon-tools/THIRD_PARTY_NOTICES.md
# GPL/LGPL source offer (#63): git, poppler-utils, bash, coreutils and the base image's C library
# ship unmodified from Ubuntu under the GPL or LGPL, among other licences. Naming only the
# packages Koinon knows are (L)GPL would make the offer under-inclusive if that list is wrong or
# goes stale, so this instead offers the source of every package dpkg reports installed, keyed to
# the one Ubuntu snapshot the image was built from; the check below fails the build if any of the
# packages Koinon knows are (L)GPL stop appearing in that full list.
RUN set -eux; \
    UBUNTU_SNAPSHOT=$(cat /etc/koinon/ubuntu-snapshot); \
    { \
      printf 'This is the written offer Koinon makes, under GPL-2.0 section 3(b) / GPL-3.0 section\n'; \
      printf '6(b) and the equivalent LGPL sections, for the complete corresponding source of every\n'; \
      printf 'package installed in this image from the Ubuntu snapshot named below (GPL and LGPL\n'; \
      printf 'packages include git, poppler-utils, bash, coreutils and others), valid for three\n'; \
      printf 'years from the image build date.\n'; \
      printf '\n'; \
      printf 'Installed packages in this image (dpkg-query -W):\n'; \
      pkgs=$(dpkg-query -W -f='  - ${Package} ${Version}\n'); \
      printf '%s\n' "$pkgs"; \
      printf '\n'; \
      printf 'Exact source: the Ubuntu snapshot this image was built from, snapshot %s\n' "$UBUNTU_SNAPSHOT"; \
      printf '(https://snapshot.ubuntu.com/ubuntu/%s/). Add it to /etc/apt/sources.list.d, then use\n' "$UBUNTU_SNAPSHOT"; \
      printf 'the Debian package manager source-fetch subcommand to get the source for the name and\n'; \
      printf 'version named above.\n'; \
      printf '\n'; \
      printf 'If that snapshot is unreachable, open an issue at\n'; \
      printf 'https://github.com/stateracloud/koinon/issues naming the package, version and image\n'; \
      printf 'tag above. Koinon will provide the source on a medium customarily used for software\n'; \
      printf 'interchange.\n'; \
    } > /usr/share/doc/koinon-tools/GPL-SOURCE-OFFER.txt
# Build-time check, as root: fail the image if the standard library the agent relies on is
# incomplete, if pip came in with a dependency, or if a tool or the DuckDB defaults do not work.
# RUN uses dash, which has no pipefail: `tool | head -1` would pass with the tool missing (head
# exits 0), so unzip and xz run in a command substitution, where `set -e` sees their status (#190).
# the RUN avoids pipes on purpose (see above): a failing left side of a pipe runs inside a command substitution under set -e, or is the last word of the check
# hadolint ignore=DL4006
RUN set -eux; \
    python3 -I -c 'import json, csv, sqlite3, gzip, zipfile, statistics, decimal, datetime, re, subprocess, shutil, tarfile'; \
    ! command -v pip || exit 1; ! command -v pip3 || exit 1; ! command -v ensurepip || exit 1; \
    ! python3 -I -c 'import ensurepip' 2>/dev/null; \
    ! python3 -I -m pip --version 2>/dev/null; \
    ! command -v uv ruff || exit 1; \
    python --version; \
    jq --version; sqlite3 --version; pdftotext -v; pdfinfo -v; file --version; tree --version; \
    unzip_v=$(unzip -v); echo "$unzip_v" | head -1; zstd --version; xz_v=$(xz --version); echo "$xz_v" | head -1; \
    fd --version; yq --version; \
    rg --version | head -1 | grep -q '^ripgrep 15\.2\.0'; test "$(ast-grep --version)" = 'ast-grep 0.51.0'; \
    duckdb -c "SELECT version()"; \
    test "$(duckdb -noheader -list -c "SELECT current_setting('memory_limit')")" = '768.0 MiB'; \
    test "$(duckdb -noheader -list -c "SELECT current_setting('threads')")" = 2; \
    test "$(duckdb -noheader -list -c "SELECT current_setting('autoinstall_known_extensions')")" = false; \
    duckdb -c "COPY (SELECT 1 AS a) TO '/tmp/koinon-check.parquet' (FORMAT parquet); SELECT * FROM '/tmp/koinon-check.parquet'; SELECT '{\"a\":1}'::JSON;"; \
    rm -rf /tmp/koinon-check.parquet /tmp/duckdb; \
    for f in fd/LICENSE-MIT fd/LICENSE-APACHE ripgrep/UNLICENSE ripgrep/LICENSE-MIT ripgrep/COPYING \
             yq/LICENSE ast-grep/LICENSE duckdb/LICENSE opencode/LICENSE bun/LICENSE.md THIRD_PARTY_NOTICES.md GPL-SOURCE-OFFER.txt; do \
      [ -s "/usr/share/doc/koinon-tools/$f" ] || { echo "missing or empty licence notice: $f" >&2; exit 1; }; \
    done; \
    grep -q 'MIT License' /usr/share/doc/koinon-tools/opencode/LICENSE; \
    grep -qi 'JavaScriptCore' /usr/share/doc/koinon-tools/bun/LICENSE.md; \
    grep -qi 'LGPL' /usr/share/doc/koinon-tools/bun/LICENSE.md; \
    grep -qi 'relink' /usr/share/doc/koinon-tools/bun/LICENSE.md; \
    grep -q 'oven-sh/webkit' /usr/share/doc/koinon-tools/bun/LICENSE.md; \
    for t in "ripgrep 15.2.0" "fd 10.5.0" "ast-grep 0.51.0"; do \
      grep -qxF "## $t" /usr/share/doc/koinon-tools/THIRD_PARTY_NOTICES.md || { echo "THIRD_PARTY_NOTICES.md: missing or stale: $t" >&2; exit 1; }; \
    done; \
    for p in bash coreutils git poppler-utils; do \
      grep -q " $p " /usr/share/doc/koinon-tools/GPL-SOURCE-OFFER.txt || { echo "GPL-SOURCE-OFFER.txt: missing $p" >&2; exit 1; }; \
    done
# The entry scripts' shared helpers (harnesses/common, build context "common").
# "common" is a named build context (--build-context common=harnesses/common), not a stage
# hadolint ignore=DL3022
COPY --from=common --chmod=0755 koinon-entry-lib.sh /usr/local/lib/koinon/koinon-entry-lib.sh
COPY --chmod=0755 koinon-opencode /usr/local/bin/koinon-opencode
COPY --chmod=0644 etc/koinon/opencode/opencode.jsonc /etc/koinon/opencode/opencode.jsonc
# koinon.core (ADR 0093), Koinon's one owned OpenCode plugin: only the module, never its tests or
# dev project (harnesses/opencode/plugins/{package.json,pnpm-*,tsconfig*,koinon-core/test/}). Listed
# first in the config's plugin list (README.md, "koinon.core") so it wins an ID clash.
COPY --chmod=0644 plugins/koinon-core/index.ts /usr/local/lib/koinon/opencode/plugins/koinon-core/index.ts
# Koinon's retry policy for OpenCode's model requests, loaded by the config's plugin list
# (README.md, "Model retries"); outside every config root, so nothing else loads it.
COPY --chmod=0644 plugins/koinon-retry/index.js /usr/local/lib/koinon/opencode/plugins/koinon-retry/index.js
# git's GitHub credential helper, shared by every harness (harnesses/common, build context
# "common"): it prints the OpenShell placeholder and stores nothing.
# "common" is a named build context (--build-context common=harnesses/common), not a stage
# hadolint ignore=DL3022
COPY --from=common --chmod=0755 koinon-git-credential /usr/local/bin/koinon-git-credential
# "common" is a named build context (--build-context common=harnesses/common), not a stage
# hadolint ignore=DL3022
COPY --from=common --chmod=0644 etc/koinon/git/config /etc/koinon/git/config
RUN printf '[include]\n\tpath = /etc/koinon/git/config\n\tpath = /sandbox/.koinon/git/config\n' >> /etc/gitconfig
# Koinon's instructions are per run: koinon-agentd writes /sandbox/.koinon/AGENTS.md and the
# config's "instructions" key names it (see README.md).
# /usr/share/doc/koinon-tools is in this list too: the licences stage's ADD (above) fetches each
# file over HTTPS, and a remote-URL ADD with no --chmod defaults the file to 0600, root-only. That
# left the yq, ast-grep, DuckDB, OpenCode and Bun notices unreadable by the sandbox user below,
# until this line also covered them (fd, ripgrep and GPL-SOURCE-OFFER.txt were already 0644).
RUN chmod -R a+rX,go-w /etc/koinon /usr/local/lib/koinon /usr/share/doc/koinon-tools
USER 10001:10001
WORKDIR /sandbox
ENTRYPOINT ["/usr/local/bin/koinon-opencode"]
