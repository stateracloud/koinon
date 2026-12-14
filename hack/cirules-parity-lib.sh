#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
#
# Sourced by hack/ci-rules-check-test.sh, hack/dockerfile-lint-test.sh and hack/runner-lint-test.sh: the
# parity of ADR 0118 (group port, #1691). Each test runs its cases against the bash form (hack/<name>.sh)
# and the Go form (`cirules <name>`, hack/cmd/cirules), one run of the test for each, side by side. Every
# call of a form logs its exit code, stdout and stderr; the two logs must agree. CIRULES_FORMS="bash" or
# "go" runs one form only (no parity check then). Both forms run with LC_ALL=C: the bash globs and sorts
# in the locale, the Go form by bytes.
#
# Use: source this file, then `cirules_parity_parent "$0"` before anything else (in the parent run it runs the
# script once for each form and exits), then `cirules_run <name> [args...]` for every call of the form
# under test. It leaves the exit code in $CR_RC and the two streams in $CR_OUT and $CR_ERR (files), and
# their concatenation in $CR_ALL. A call with CIRULES_NOLOG set is not logged (a case of one form only). CIRULES_TMP names the directory that the logs show as <TMP>.

# Needs bash 5 (ADR 0090); keep this line above any bash 4+ syntax.
[ "${BASH_VERSINFO:-0}" -ge 5 ] || { echo "Koinon's scripts need bash 5 or newer (this is $BASH_VERSION); on macOS: brew install bash" >&2; exit 2; }

cirules_here=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
cirules_repo=$(cd "$cirules_here/.." && pwd)
export LC_ALL=C

cirules_parity_parent() { # <the test script>
	[[ -z ${CIRULES_FORM:-} ]] || return 0
	local self=$1 forms f frc rc=0 ptmp
	read -ra forms <<<"${CIRULES_FORMS:-bash go}"
	ptmp=$(mktemp -d "${TMPDIR:-/tmp}/cirules-parity.XXXXXX") || exit 1
	# shellcheck disable=SC2064 # the directory is known now
	trap "rm -rf '$ptmp'" EXIT
	go build -C "$cirules_repo" -o "$ptmp/cirules" ./hack/cmd/cirules || exit 1
	declare -A pid
	for f in "${forms[@]}"; do
		CIRULES_FORM=$f CIRULES_BIN=$ptmp CIRULES_PARITY=$ptmp/parity.$f "$self" >"$ptmp/log.$f" 2>&1 &
		pid[$f]=$!
	done
	for f in "${forms[@]}"; do
		frc=0
		wait "${pid[$f]}" || frc=$?
		sed "s/^/[$f] /" "$ptmp/log.$f"
		((frc == 0)) || rc=1
	done
	if ((${#forms[@]} == 2)); then
		if cmp -s "$ptmp/parity.${forms[0]}" "$ptmp/parity.${forms[1]}"; then
			echo "$(basename "$self"): parity: $(grep -c '^== rc=' "$ptmp/parity.${forms[0]}") calls agree (exit code, stdout, stderr)"
		else
			echo "FAIL: the bash and the Go form differ (- ${forms[0]}, + ${forms[1]}):"
			diff -u "$ptmp/parity.${forms[0]}" "$ptmp/parity.${forms[1]}" | head -80
			rc=1
		fi
	fi
	exit "$rc"
}

cirules_n=0
cirules_run() { # <name> [args...]: one call of the form under test; env assignments before the call pass through
	local name=$1 s
	shift
	: "${CIRULES_FORM:?run without CIRULES_FORM}" "${CIRULES_BIN:?}" "${CIRULES_PARITY:?}" "${CIRULES_TMP:?}"
	CR_OUT=$CIRULES_TMP/cr.out CR_ERR=$CIRULES_TMP/cr.err CR_ALL=$CIRULES_TMP/cr.all CR_RC=0
	case $CIRULES_FORM in
	bash) bash "$cirules_here/$name.sh" "$@" >"$CR_OUT" 2>"$CR_ERR" || CR_RC=$? ;;
	go) (cd "$cirules_repo" && "$CIRULES_BIN/cirules" "$name" "$@") >"$CR_OUT" 2>"$CR_ERR" || CR_RC=$? ;;
	*)
		echo "CIRULES_FORM '$CIRULES_FORM' is not bash or go" >&2
		exit 2
		;;
	esac
	cat "$CR_OUT" "$CR_ERR" >"$CR_ALL"
	[[ -z ${CIRULES_NOLOG:-} ]] || return 0 # a call of one form only: not compared
	cirules_n=$((cirules_n + 1))
	{
		s="== rc=$CR_RC call=$cirules_n $name $*"
		printf '%s\n' "${s//"$CIRULES_TMP"/<TMP>}"
		echo "-- stdout"
		s=$(cat "$CR_OUT")
		printf '%s\n' "${s//"$CIRULES_TMP"/<TMP>}"
		echo "-- stderr"
		s=$(cat "$CR_ERR")
		printf '%s\n' "${s//"$CIRULES_TMP"/<TMP>}"
	} >>"$CIRULES_PARITY"
	return 0
}
