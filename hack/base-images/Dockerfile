# SPDX-License-Identifier: Apache-2.0
#
# The ONE source of the base images of the Go images (#1224, #1579). Nothing builds this file.
# Dependabot (docker ecosystem, weekly, 3 day cooldown) proposes new digests here, and a change to this
# file alone is a complete base image update: no other file carries a copy of a digest.
#   - ko reads it through hack/ko-config.sh, which writes the ko config (defaultBaseImage and
#     baseImageOverrides) for every `ko build` of the repository (hack/ko-base-lib.sh).
#   - goreleaser reads the kos base through KOINON_KOS_BASE_IMAGE (hack/ko-config.sh --kos-base; the
#     release workflow puts the ghcr.io mirror of it there, hack/release-base-mirror.sh).
# hack/ko-config-test.sh checks the form of each line (a registry, a digest) and that no other file
# carries a digest of these images. `go tool depcheck versions` checks that no config or script builds on another base.
#
# Re-pin by hand: crane digest cgr.dev/chainguard/static:latest ; crane digest cgr.dev/chainguard/git:latest ;
# crane digest gcr.io/distroless/static:nonroot
# The digest must be at least 3 days old, or carry the security exception (ADR 0079, `go tool depcheck age`).
# The ko-default pin is the index (amd64, arm64) that cgr.dev built on 2026-12-03T13:06:31Z.

# ko default base (every image without an entry below)
FROM cgr.dev/chainguard/static:latest@sha256:9616212efb30553fb3426d2ce6dc82ff0c0199b209052683a76401331b654b80 AS ko-default
# ko's static base has no git. koinon-fakegitea runs git, so it builds on Chainguard's git image (ko overrides the
# entrypoint). It serves smart HTTP with git upload-pack and git receive-pack, which are built into core git; it
# needs no git-http-backend. Its bare repositories live under TMPDIR, so the pod must mount a writable emptyDir there.
FROM cgr.dev/chainguard/git:latest@sha256:afd883932dfd9fe1c105b854a5bb53e60469137b90a481249fb6633375a1ff1b AS ko-git
# goreleaser kos base (KOINON_KOS_BASE_IMAGE)
FROM gcr.io/distroless/static:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5 AS goreleaser-kos
