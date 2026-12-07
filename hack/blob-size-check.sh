#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
#
# Blob size check over a pull request's commits: no commit of <base>..<head> may add a blob over the
# limit. Usage: hack/blob-size-check.sh <base> <head>
#
# Every blob that a commit of the range adds counts, also when a later commit of the range removes the
# file again: the blob stays in the history that the merge brings to main. Blobs that are already on
# <base> do not count. The limit is 5 MiB; KOINON_MAX_BLOB_MIB (a whole number of MiB) changes it.
# Exit 0 when every blob is at or under the limit, 1 when one is over it, 2 on misuse or when git
# cannot list the range (fails closed). The quick checks job of CI runs it; hack/blob-size-check-test.sh
# tests it.

# Needs bash 5 (ADR 0090); keep this line above any bash 4+ syntax.
[ "${BASH_VERSINFO:-0}" -ge 5 ] || { echo "Koinon's scripts need bash 5 or newer (this is $BASH_VERSION); on macOS: brew install bash" >&2; exit 2; }

set -uo pipefail

if [[ $# -ne 2 ]]; then
	echo "usage: $0 <base> <head>" >&2
	exit 2
fi
base=$1 head=$2

limit_mib=${KOINON_MAX_BLOB_MIB:-5}
if [[ ! $limit_mib =~ ^[1-9][0-9]*$ ]]; then
	echo "::error::KOINON_MAX_BLOB_MIB must be a whole number of MiB, not '$limit_mib'" >&2
	exit 2
fi
limit=$((limit_mib * 1024 * 1024))

# List the objects first, apart from the size check: a failing rev-list (bad range, missing object) must
# fail the check, not leave an empty list that passes.
if ! objs=$(git rev-list --objects "$base..$head"); then
	echo "::error::git rev-list --objects $base..$head failed (see its error above), cannot check blob sizes" >&2
	exit 2
fi
if ! sizes=$(printf '%s\n' "$objs" | git cat-file --batch-check='%(objecttype) %(objectsize) %(rest)'); then
	echo "::error::git cat-file failed, cannot check blob sizes" >&2
	exit 2
fi

big=$(LC_ALL=C awk -v l="$limit" '$1 == "blob" && $2 > l { s = $2; sub(/^[^ ]+ [^ ]+ /, ""); printf "%s (%.0f bytes, %.1f MiB)\n", $0, s, s / 1048576 }' <<<"$sizes" | sort -u)
if [[ -n $big ]]; then
	while read -r b; do
		echo "::error::blob over the $limit_mib MiB limit in $base..$head: $b"
	done <<<"$big"
	echo "Remove the file from the commits of this branch (rewrite them), and keep large files out of git." >&2
	exit 1
fi
echo "blob sizes: every blob of $base..$head is at most $limit_mib MiB"
