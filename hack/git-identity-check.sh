#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
#
# Git identity guard (koinon#320): every commit of a pull request, merge commits included, carries an
# author and a committer that appear in the allowed identity list, never a personal name picked up from a
# global git config. It also checks the sign-off (Developer Certificate of Origin, ADR 0026; #682 moved it
# here from the old dco workflow): every non-merge commit carries `Signed-off-by: <author>`.
#
#   hack/git-identity-check.sh range <base> <head>
#                                               author and committer of every commit in base..head,
#                                               merge commits included, and the sign-off of every
#                                               non-merge commit (what CI runs on a pull request)
#
# The allowed list is hack/git-identities.allowed: one `Name <email>` glob per line (`#` comments). The
# list is read from the base commit, so a pull request cannot widen its own list; a person commits under
# their GitHub noreply address, which the list already allows; only a maintainer adds a line, and it counts
# from the next pull request on. KOINON_ALLOWED_IDENTITIES is not honoured. Exit 0 when every identity is
# allowed and every sign-off is there, 1 when one is not, 2 on misuse or when the commits cannot be listed
# (fails closed).

# Needs bash 5 (ADR 0090); keep this line above any bash 4+ syntax.
[ "${BASH_VERSINFO:-0}" -ge 5 ] || { echo "Koinon's scripts need bash 5 or newer (this is $BASH_VERSION); on macOS: brew install bash" >&2; exit 2; }

set -uo pipefail

usage() {
	sed -n '4,12p' "${BASH_SOURCE[0]}" | sed 's/^# \{0,1\}//' >&2
	exit 2
}

# patterns: prints the allowed `Name <email>` globs of the range's list, comments and blank lines removed.
patterns() {
	local line
	while IFS= read -r line; do
		line=${line%%#*}
		line=${line#"${line%%[![:space:]]*}"}
		line=${line%"${line##*[![:space:]]}"}
		[[ -n $line ]] && printf '%s\n' "$line"
	done <<<"$range_list"
	return 0
}

# allowed <"Name <email>">: succeeds when the identity matches a pattern.
allowed() {
	local ident=$1 p
	while IFS= read -r p; do
		# shellcheck disable=SC2053 # the right side is a glob on purpose
		[[ $ident == $p ]] && return 0
	done <<<"$pats"
	return 1
}

[[ ${1:-} == range && $# -eq 3 ]] || usage
base=$2 head=$3

# CI: the list comes from the pull request's BASE commit, so a pull request cannot widen the list it
# is checked against (a new contributor's line counts from the next pull request on). The one
# exception: when the base has no list at all and the head adds the file, the head's list is used
# (the pull request that introduces the list). That fallback is only for a base that does not have the file
# (e.g. a release/* cut before #320); a base that has the file always wins.
# KOINON_ALLOWED_IDENTITIES is not honoured here.
if ! commits=$(git rev-list "$base..$head"); then
	echo "::error::git rev-list $base..$head failed (see its error above), cannot check commit identities"
	exit 2
fi
if range_list=$(git show "$base:hack/git-identities.allowed" 2>/dev/null); then
	:
elif ! git cat-file -e "$base:hack/git-identities.allowed" 2>/dev/null &&
	range_list=$(git show "$head:hack/git-identities.allowed" 2>/dev/null); then
	echo "git-identity-check: the base has no hack/git-identities.allowed; using the head's (newly added) list"
else
	echo "::error::hack/git-identities.allowed is missing at both $base and $head, cannot check commit identities"
	exit 2
fi

pats=$(patterns) || exit 2
[[ -n $pats ]] || { echo "git-identity-check: the allowed identity list is empty" >&2; exit 2; }

fail=0 signoff_fail=0
while read -r c; do
	[[ -z $c ]] && continue
	for role in a c; do
		ident=$(git show -s --format="%${role}n <%${role}e>" "$c")
		if ! allowed "$ident"; then
			label=author
			[[ $role == c ]] && label=committer
			echo "::error::commit $(git show -s --format='%h' "$c") has $label '$ident', which is not in hack/git-identities.allowed"
			fail=1
		fi
	done
	# Sign-off: a non-merge commit carries `Signed-off-by: <author>`. Merge commits are exempt, and so is
	# Dependabot (the name dependabot[bot] with a GitHub noreply address).
	parents=$(git show -s --format=%p "$c")
	[[ $parents == *" "* ]] && continue
	name=$(git show -s --format=%an "$c")
	email=$(git show -s --format=%ae "$c")
	[[ $name == "dependabot[bot]" && $email == *@users.noreply.github.com ]] && continue
	if ! git show -s --format='%(trailers:key=Signed-off-by,valueonly)' "$c" | grep -qxF "$name <$email>"; then
		echo "::error::commit $(git show -s --format='%h %s' "$c") lacks 'Signed-off-by: $name <$email>'"
		signoff_fail=1
	fi
done <<<"$commits"
if [[ $fail -ne 0 ]]; then
	echo "Allowed identities (hack/git-identities.allowed):"
	printf '  %s\n' "${pats//$'\n'/$'\n'  }"
	echo "Fix with: set user.name to your name and user.email to your GitHub noreply address (<id>+<username>@users.noreply.github.com), then git commit --amend --reset-author for an unpushed last commit; a pushed commit needs a history rewrite and a force-push: ask your human. Only a maintainer adds lines to hack/git-identities.allowed."
fi
if [[ $signoff_fail -ne 0 ]]; then
	echo "Sign-off fix: git commit --amend -s for an unpushed last commit; a pushed commit needs a force-push or a history rewrite: ask your human. Merge commits are exempt."
	fail=1
fi
exit $fail
