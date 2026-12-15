#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
#
# The path rules against ci.yml, the Makefile and the scripts (the old hack/paths-test.sh, #1690): the Go specs of
# hack/internal/pathrules (repo_test.go) and the example change sets of hack/cmd/changes (repo_test.go). A wrapper
# so that the scripts job of ci.yml and the preflight gate `scripts` (a script-check line of hack/paths.rules) run
# the same command. Needs the Go toolchain.

# Needs bash 5 (ADR 0090); keep this line above any bash 4+ syntax.
[ "${BASH_VERSINFO:-0}" -ge 5 ] || { echo "Koinon's scripts need bash 5 or newer (this is $BASH_VERSION); on macOS: brew install bash" >&2; exit 2; }

set -euo pipefail
cd "$(dirname "$0")/.."
exec go test -count=1 ./hack/internal/pathrules/ ./hack/cmd/changes/
