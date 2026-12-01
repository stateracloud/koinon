#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
#
# Print the docker build arguments that set a harness's base image from HARNESS_BASE (#200), one per
# line: nothing when HARNESS_BASE is unset or empty (the Dockerfile's own `ARG BASE=` default is the
# one source of the public ref and its digest pin), else `--build-arg` and `BASE=<HARNESS_BASE>`.
# Used by the Makefile's harness targets and test/e2e/run.sh.
#
# HARNESS_BASE names the same image elsewhere, for example through a registry mirror on a network
# that cannot reach the public registry. It must carry the digest the Dockerfile pins (a mirror
# serves the identical digest), so the base never changes without a change to the Dockerfile:
# a ref with another digest, or with none, exits 1. No mirror address is in this repository; the
# machine that needs one sets HARNESS_BASE from its own configuration.
#
# HARNESS_FETCH_BASE does the same for the fetch base (ARG FETCH_BASE=, the apt base plus curl, #1578).
#
# Usage: HARNESS_BASE=<ref>@sha256:<digest> [HARNESS_FETCH_BASE=<ref>@sha256:<digest>] hack/harness-base.sh <harness>
# Exit: 0 printed (or nothing to print), 1 HARNESS_BASE refused, 2 usage or no pinned default.

# Needs bash 5 (ADR 0090); keep this line above any bash 4+ syntax.
[ "${BASH_VERSINFO:-0}" -ge 5 ] || { echo "Koinon's scripts need bash 5 or newer (this is $BASH_VERSION); on macOS: brew install bash" >&2; exit 2; }

set -euo pipefail

harness=${1:-}
[ -n "$harness" ] || { echo "usage: harness-base.sh <harness>" >&2; exit 2; }
cd "$(dirname "$0")/.."
dockerfile=harnesses/$harness/Dockerfile
[ -f "$dockerfile" ] || { echo "harness-base.sh: no such harness: $harness" >&2; exit 2; }

base=${HARNESS_BASE:-${FLAVOR_BASE:-}} # FLAVOR_BASE: the earlier name, read until #610 is done
fetch_base=${HARNESS_FETCH_BASE:-}      # the fetch base of the same apt base (ARG FETCH_BASE=, #1578)
[ -n "$base" ] || [ -n "$fetch_base" ] || exit 0

# check_ref <ARG name> <ref>: <ref> is a reference with the digest that the Dockerfile's `ARG <name>=` pins.
check_ref() {
  local arg=$1 ref=$2 default pin=""
  default=$(sed -n "s/^ARG $arg=//p" "$dockerfile" | head -n 1)
  [[ $default =~ @(sha256:[0-9a-f]{64})$ ]] && pin=${BASH_REMATCH[1]}
  [ -n "$pin" ] || { echo "harness-base.sh: $dockerfile has no digest-pinned ARG $arg= default" >&2; exit 2; }

  # The image reference grammar (github.com/distribution/reference, IPv6 hosts left out): an optional
  # registry host[:port]/, lowercase path components, an optional :tag, then @sha256:<64 hex>. Only
  # those characters pass, so the printed arguments are safe to word-split unquoted (the Makefile
  # does): no glob character, space or shell metacharacter can reach a shell (#203 review).
  local dc='[A-Za-z0-9]([A-Za-z0-9-]*[A-Za-z0-9])?'
  local pc='[a-z0-9]+((\.|_|__|-+)[a-z0-9]+)*'
  local ref_re="^(${dc}(\.${dc})*(:[0-9]+)?/)?${pc}(/${pc})*(:[A-Za-z0-9_][A-Za-z0-9_.-]{0,127})?@sha256:[0-9a-f]{64}\$"
  local var=HARNESS_BASE
  [ "$arg" = BASE ] || var=HARNESS_FETCH_BASE
  if ! [[ $ref =~ $ref_re ]]; then
    echo "harness-base.sh: $var is no image reference with a digest ([host[:port]/]path[:tag]@sha256:<64 hex>): $ref" >&2
    exit 1
  fi
  if [[ $ref != *"@$pin" ]]; then
    echo "harness-base.sh: $var must end with the digest $dockerfile pins (@$pin): $ref" >&2
    exit 1
  fi
  printf '%s\n' --build-arg "$arg=$ref"
}
[ -z "$base" ] || check_ref BASE "$base"
[ -z "$fetch_base" ] || check_ref FETCH_BASE "$fetch_base"
