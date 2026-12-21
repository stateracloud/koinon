# syntax=docker/dockerfile:1.19@sha256:b6afd42430b15f2d2a4c5a02b919e98a525b785b1aaff16747d2f623364e39b6
# SPDX-License-Identifier: Apache-2.0
#
# Koinon harness apt base (ADR 0035, amendment 2026-11-30; ADR 0052; #1578): plain Ubuntu 24.04 plus every
# apt package of the harness images, installed once from one snapshot.ubuntu.com snapshot. It is built and
# pushed to GHCR only when UBUNTU_SNAPSHOT (or a pin below) changes, and signed with cosign
# (hack/harness-apt-base.sh publish). The harness Dockerfiles start FROM its digest, so a harness build,
# a release build and harness-repro never call snapshot.ubuntu.com or any other Ubuntu host. The same
# digest is the same bytes, so the harness images stay reproducible.
#
# Two targets, one build (same layers up to the last step):
#   runtime  the packages of the harness image. The harness Dockerfile's final stage starts FROM it
#            (ghcr.io/stateracloud/koinon/harness-base).
#   fetch    runtime plus curl, for the build stage that downloads release assets
#            (ghcr.io/stateracloud/koinon/harness-base-fetch). It never reaches a harness image.
#
# Build: hack/harness-apt-base.sh build (docker buildx, linux/amd64 and linux/arm64). The harness
# Dockerfile pins the result by digest; hack/harness-apt-base.sh pin writes the pin.

# Plain Ubuntu 24.04 (ADR 0035, amendment 2026-11-20, #1182): the official Docker Hub image, multi-arch
# index digest of the tag noble-20260917 (published 2026-09-17), read from the registry on 2026-11-20.
ARG UBUNTU_BASE=docker.io/library/ubuntu:noble-20260917@sha256:534baea6a22c03a63003dbc8dbe78fe34bc0d7e595d9a9dc9834884ff530eb55

# Every apt package and the bootstrap CA .deb come from one Ubuntu snapshot (snapshot.ubuntu.com), so a
# build on any day gets the same versions. Global, so the stages that need it redeclare it
# (`ARG UBUNTU_SNAPSHOT`). hack/ubuntu-snapshot-bump.sh moves this line, the apt pins and the
# ca-bootstrap checksum together. Bump it on purpose to take security updates. A bump needs a new
# base image: hack/harness-apt-base.sh publish builds it and pin points the harness Dockerfile at it.
ARG UBUNTU_SNAPSHOT=20261218T000000Z

# Plain Ubuntu has no CA bundle, which the snapshot's HTTPS needs (#1577). No apt call reaches the
# live archive: BuildKit's ADD fetches the pinned ca-certificates .deb (arch:all, one file for both
# platforms) from the snapshot with the builder's own CAs and checks its sha256, and dpkg-deb
# unpacks it. The sha256 comes from the Packages index that hack/ubuntu-snapshot-bump.sh verified
# against the signed InRelease, and the script moves it with the snapshot and the pin. The bundle is
# the Mozilla roots the package ships, concatenated. Both targets use it to reach
# the snapshot; the pinned ca-certificates then regenerates it.
FROM ${UBUNTU_BASE} AS ca-bootstrap
ARG UBUNTU_SNAPSHOT
ADD --checksum=sha256:6feae1120bdccd6ed2c8895b965f83868e6d9bbe02ea95a37c1546ac86608364 \
    https://snapshot.ubuntu.com/ubuntu/${UBUNTU_SNAPSHOT}/pool/main/c/ca-certificates/ca-certificates_20261130ubuntu0.24.04.1_all.deb /tmp/ca-certificates.deb
RUN dpkg-deb -x /tmp/ca-certificates.deb /tmp/ca \
 && mkdir -p /out \
 && cat /tmp/ca/usr/share/ca-certificates/mozilla/*.crt > /out/ca-certificates.crt \
 && grep -q 'BEGIN CERTIFICATE' /out/ca-certificates.crt

# The packages of the harness image. Every apt package comes from one Ubuntu snapshot; the base is pinned by digest, and `apt-get upgrade` brings its packages to the snapshot. Bump UBUNTU_SNAPSHOT on purpose to take
# security updates, and the versions below with it (apt-cache policy shows the candidate).
# apt's own --snapshot flag is not used: it leaves the arm64 mirror (ports.ubuntu.com), which has
# no snapshots, unchanged. The snapshot service serves both architectures under /ubuntu/.
FROM ${UBUNTU_BASE} AS runtime
ARG UBUNTU_SNAPSHOT
COPY --from=ca-bootstrap /out/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
# git for the repository the agent works on, ca-certificates for TLS through the OpenShell proxy. The
# data tools: jq, sqlite3, poppler-utils (pdftotext, pdfinfo; GPL, shipped unmodified from Ubuntu
# like git and bash), file, tree, unzip, zstd and xz-utils; python3 is the standard library only
# (python-is-python3 adds `python`). No pip: the packages that carry it (python3-pip,
# python3-venv) are not installed and --no-install-recommends keeps it that way. Components:
# everything is main except tree (universe). Versions are the snapshot's candidates.
RUN rm -f /etc/apt/sources.list.d/ubuntu.sources \
 && printf 'Types: deb\nURIs: https://snapshot.ubuntu.com/ubuntu/%s/\nSuites: noble noble-updates noble-security\nComponents: main universe\nSigned-By: /usr/share/keyrings/ubuntu-archive-keyring.gpg\n' "$UBUNTU_SNAPSHOT" \
      > /etc/apt/sources.list.d/koinon-snapshot.sources \
 && { apt-get -o Acquire::Retries=5 -o Acquire::http::Timeout=30 -o APT::Update::Error-Mode=any update \
      || { echo "package index update from snapshot.ubuntu.com (snapshot ${UBUNTU_SNAPSHOT}) failed after retries: most likely the snapshot mirror is unreachable; otherwise check UBUNTU_SNAPSHOT and the archive keyring" >&2; exit 1; }; } \
 && DEBIAN_FRONTEND=noninteractive apt-get -o Acquire::Retries=5 -o Acquire::http::Timeout=30 upgrade -y \
 && DEBIAN_FRONTEND=noninteractive apt-get -o Acquire::Retries=5 -o Acquire::http::Timeout=30 install -y --no-install-recommends \
      ca-certificates=20261130ubuntu0.24.04.1 \
      git=1:2.43.0-1ubuntu7.5 \
      jq=1.7.1-3ubuntu0.24.04.3 \
      sqlite3=3.45.1-1ubuntu2.12 \
      poppler-utils=24.02.0-1ubuntu9.11 \
      file=1:5.45-3build1 \
      tree=2.1.1-2ubuntu3.24.04.2 \
      unzip=6.0-28ubuntu4.1 \
      zstd=1.5.5+dfsg2-2ubuntu0.1 \
      xz-utils=5.6.1+really5.4.5-1ubuntu0.4 \
      python3=3.12.3-0ubuntu2.1 \
      python-is-python3=3.11.4-1 \
 && rm -rf /var/lib/apt/lists/* \
      /var/log/apt/* /var/log/dpkg.log /var/log/alternatives.log \
      /var/cache/ldconfig/aux-cache /var/cache/debconf/*-old
# The snapshot this base was built from. The harness Dockerfile reads it for the GPL source offer and
# fails its build when it is not the snapshot it pins (ARG BASE_SNAPSHOT), so a digest and its snapshot
# cannot drift. The label is for tools that read the registry.
# BASE_SOURCE is the sha256 of this file. hack/harness-apt-base.sh publish sets it, the harness Dockerfile pins it
# (ARG BASE_SOURCE) and its build fails when the base was built from another version of this file, so a change of
# a package pin cannot stay unpublished.
ARG BASE_SOURCE=unset
RUN mkdir -p /etc/koinon \
 && printf '%s\n' "$UBUNTU_SNAPSHOT" > /etc/koinon/ubuntu-snapshot \
 && printf '%s\n' "$BASE_SOURCE" > /etc/koinon/base-source \
 && chmod 0644 /etc/koinon/ubuntu-snapshot /etc/koinon/base-source
LABEL dev.koinon.ubuntu-snapshot="${UBUNTU_SNAPSHOT}" \
      dev.koinon.base-source="${BASE_SOURCE}"

# The build stage of the harness Dockerfile that downloads release assets needs curl (harnesses/common/koinon-fetch).
# The snapshot's package lists are gone from the runtime layer, so this target fetches them again from the same
# snapshot: it is built once, here, never in a harness build.
FROM runtime AS fetch
ARG UBUNTU_SNAPSHOT
RUN { apt-get -o Acquire::Retries=5 -o Acquire::http::Timeout=30 -o APT::Update::Error-Mode=any update \
      || { echo "package index update from snapshot.ubuntu.com (snapshot ${UBUNTU_SNAPSHOT}) failed after retries: most likely the snapshot mirror is unreachable; otherwise check UBUNTU_SNAPSHOT and the archive keyring" >&2; exit 1; }; } \
 && DEBIAN_FRONTEND=noninteractive apt-get -o Acquire::Retries=5 -o Acquire::http::Timeout=30 install -y --no-install-recommends curl \
 && rm -rf /var/lib/apt/lists/* \
      /var/log/apt/* /var/log/dpkg.log /var/log/alternatives.log \
      /var/cache/ldconfig/aux-cache /var/cache/debconf/*-old

# The default target is the runtime one.
FROM runtime
