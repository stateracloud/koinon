# SPDX-License-Identifier: Apache-2.0
#
# Sourced by every script that runs `ko build` (#1579). ko_base_setup writes ko's config from
# hack/base-images/Dockerfile, the one source of the Go base images, into a temporary directory and
# exports KO_CONFIG_PATH to it. There is no committed .ko.yaml: a copy of a digest there would need a
# human change on every Dependabot update of the base.
#
#   . "$root/hack/ko-base-lib.sh"; ko_base_setup
#
# The directory is named after the sha256 of the config (hack/ko-config.sh --setup): calls with the same pins
# share it and write the same bytes (a temporary file, then a rename); a checkout with other pins gets another
# directory, so a build never reads the pins of another checkout. No cleanup and no trap, so the caller's own EXIT
# trap stays; the directories are a few hundred bytes each, one per set of pins.
# A KO_CONFIG_PATH that is already set is kept: the caller chose the config.
# shellcheck shell=bash

ko_base_setup() {
	[[ -z ${KO_CONFIG_PATH:-} ]] || return 0
	local lib_dir dir
	lib_dir=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
	dir=$("$lib_dir/ko-config.sh" --setup) || return 1
	export KO_CONFIG_PATH=$dir
}
