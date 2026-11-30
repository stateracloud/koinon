# SPDX-License-Identifier: Apache-2.0
#
# Sourced by every script that runs `ko build` (#1579). ko_base_setup writes ko's config from
# hack/base-images/Dockerfile, the one source of the Go base images, into a temporary directory and
# exports KO_CONFIG_PATH to it. There is no committed .ko.yaml: a copy of a digest there would need a
# human change on every Dependabot update of the base.
#
#   . "$root/hack/ko-base-lib.sh"; ko_base_setup
#
# The directory is fixed per user (no cleanup, no trap, so the caller's own EXIT trap stays); each
# call rewrites the file (a temporary file, then a rename) with the same content.
# A KO_CONFIG_PATH that is already set is kept: the caller chose the config.
# shellcheck shell=bash

ko_base_setup() {
	[[ -z ${KO_CONFIG_PATH:-} ]] || return 0
	local lib_dir dir
	lib_dir=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
	dir="${TMPDIR:-/tmp}/koinon-ko-config-$(id -u)"
	"$lib_dir/ko-config.sh" --dir "$dir" || return 1
	export KO_CONFIG_PATH=$dir
}
