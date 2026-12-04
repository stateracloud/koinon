#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
#
# Parity of the Go port (hack/cmd/changes) with the bash scripts it replaces: hack/ci-changes.sh,
# hack/needs-e2e.sh, hack/ci-skip-heavy.sh and hack/e2e-decide.sh. CI does not run it; it is the proof
# for the switch-over (the bash scripts stay the CI path until then).
#
# How: a scratch copy of the working tree (a git repository of its own) gets a wrapper in place of each
# script. A wrapper runs the original script and the Go subcommand on the same arguments, stdin and
# environment, compares stdout, the exit code and what each wrote to $GITHUB_OUTPUT and
# $GITHUB_STEP_SUMMARY, logs the call as agree or differ, and gives the caller the bash result. Then the
# bash tests of the scripts run unchanged in the copy (hack/ci-changes-test.sh, hack/paths-test.sh,
# hack/needs-e2e-test.sh, hack/ci-skip-heavy-test.sh, hack/e2e-decide-test.sh): every call they make is a
# parity case, with the bash output as the expected value.
#
#   hack/changes-parity-test.sh            fails when a call differs or a bash test fails
#   hack/changes-parity-test.sh --record   also writes the hermetic cases of the Go table test
#                                          (hack/cmd/changes/testdata/) from the bash results
# Known differences (a differing call that matches one is logged as `known`, not `differ`):
#   - e2e-decide on a push: a gh call that fails is "unknown" in Go (it runs the e2e), while the script reads
#     the stdout of a failed `gh api` (an HTTP error body) as the answer. Go marks such a call on stderr with
#     "e2e-decide: gh failed". Safe: it can only add runs.
# Needs bash 5, git, go, jq, tar. Takes some minutes (the bash tests run `go list` many times).

# Needs bash 5 (ADR 0090); keep this line above any bash 4+ syntax.
[ "${BASH_VERSINFO:-0}" -ge 5 ] || { echo "Koinon's scripts need bash 5 or newer (this is $BASH_VERSION); on macOS: brew install bash" >&2; exit 2; }

set -euo pipefail
cd "$(dirname "$0")/.."
src=$PWD
record=0
case ${1:-} in
--record) record=1 ;;
'') ;;
*) echo "usage: hack/changes-parity-test.sh [--record]" >&2; exit 2 ;;
esac

# First, and on its own line so set -e stops the script when mktemp fails (old issue 476).
tmp=$(mktemp -d "${TMPDIR:-/tmp}/changes-parity.XXXXXX")
trap 'rm -rf "$tmp"' EXIT

go build -o "$tmp/changes" ./hack/cmd/changes

# The scratch copy: tracked and untracked files that git does not ignore, committed in a new repository.
tree=$tmp/tree
mkdir "$tree"
# A tracked file deleted in the working tree is still listed by `git ls-files -c`: leave it out, as the
# working tree has it.
while IFS= read -r -d '' f; do
	[[ -e $f || -L $f ]] && printf '%s\0' "$f"
done < <(git ls-files -z -co --exclude-standard) >"$tmp/files"
[[ -s $tmp/files ]] || { echo "FAIL: no files to copy"; exit 1; }
tar --null -T "$tmp/files" -cf - | tar -C "$tree" -xf -
git -C "$tree" init -q -b main
git -C "$tree" add -A
git -C "$tree" -c user.name=parity -c user.email=parity@example.invalid -c commit.gpgsign=false commit -q -m copy

log=$tmp/calls.log
cases=$tmp/cases.jsonl
: >"$log"
: >"$cases"
bash=$BASH # the interpreter that runs this script, bash 5 by the guard above

# The build graphs the tests feed back by environment, computed once by the bash script, so the recorded
# cases can name them by a token instead of repeating hundreds of lines.
"$bash" "$tree/hack/ci-changes.sh" --harnesses-dirs >"$tmp/harnesses.dirs"
"$bash" "$tree/hack/ci-changes.sh" --chartsmoke-dirs >"$tmp/chartsmoke.dirs"
# The e2e build graph, as hack/needs-e2e.sh builds it (binaries and driver; this module only).
mapfile -t bins < <(sed -n 's/^e2e-binary - //p' "$tree/hack/paths.rules")
[[ ${#bins[@]} -gt 0 ]] || { echo "FAIL: hack/paths.rules has no e2e-binary line"; exit 1; }
(cd "$tree" && GOOS=linux CGO_ENABLED=0 go list -deps -f '{{if not .Standard}}{{.Dir}}{{end}}' "${bins[@]}"
	GOOS=linux CGO_ENABLED=0 go list -deps -test -f '{{if not .Standard}}{{.Dir}}{{end}}' ./test/e2e) |
	awk -v r="$(cd "$tree" && pwd -P)/" -v l="$(cd "$tree" && pwd)/" 'index($0, r) == 1 { print substr($0, length(r) + 1) } index($0, l) == 1 { print substr($0, length(l) + 1) }' | sort -u >"$tmp/e2e.dirs"
[[ -s $tmp/e2e.dirs ]] || { echo "FAIL: the e2e build graph is empty"; exit 1; }

wrap() { # <script> <subcommand>
	local s=$1 sub=$2
	mv "$tree/hack/$s.sh" "$tree/hack/$s.orig.sh"
	# A shebang cannot quote a path: the wrapper starts under any bash and moves to this one.
	{
		echo '#!/usr/bin/env bash'
		echo '# Parity wrapper written by hack/changes-parity-test.sh: bash and Go on the same call.'
		printf 'bash=%q\n' "$bash"
		# shellcheck disable=SC2016 # code for the wrapper, expanded there
		echo '[ "${BASH_VERSINFO:-0}" -ge 5 ] || exec "$bash" "$0" "$@"'
		echo 'set -u'
		printf 'orig=%q sub=%q bin=%q root=%q log=%q cases=%q tmp=%q record=%q\n' \
			"$tree/hack/$s.orig.sh" "$sub" "$tmp/changes" "$tree" "$log" "$cases" "$tmp" "$record"
	} >"$tree/hack/$s.sh"
	cat >>"$tree/hack/$s.sh" <<'EOF'
w=$(mktemp -d "$tmp/call.XXXXXX")
here=$(cd "$(dirname "$0")" && pwd)
# The script reads its rules beside itself and (ci) its checkout above itself: say so to both runs.
# CHANGES_PARITY_DEFAULTS=1 leaves both unset, so each side finds them by its own default.
if [[ ${CHANGES_PARITY_DEFAULTS:-} != 1 ]]; then
	export HACK_PATHS_RULES=${HACK_PATHS_RULES:-$here/paths.rules}
	[[ $sub != ci || -n ${CI_CHANGES_ROOT:-} ]] || export CI_CHANGES_ROOT=${here%/*}
fi
reads=0
case $sub in
ci | e2e) for a in "$@"; do [[ $a != --stdin ]] || reads=1; done ;;
skip-heavy) [[ ${1:-} != apply ]] || reads=1 ;;
esac
if [[ $reads == 1 ]]; then cat >"$w/in"; else : >"$w/in"; fi
real_out=${GITHUB_OUTPUT:-} real_sum=${GITHUB_STEP_SUMMARY:-}
one() { # <tag> <command...>
	local t=$1 rc=0
	shift
	: >"$w/$t.ghout"
	: >"$w/$t.ghsum"
	GITHUB_OUTPUT=${real_out:+$w/$t.ghout} GITHUB_STEP_SUMMARY=${real_sum:+$w/$t.ghsum} "$@" <"$w/in" >"$w/$t.out" 2>"$w/$t.err" || rc=$?
	echo "$rc" >"$w/$t.rc"
}
one sh "$bash" "$orig" "$@"
if [[ ${CHANGES_PARITY_DEFAULTS:-} == 1 ]]; then
	one go "$bin" "$sub" "$@" # Go's own default root: the working directory
else
	one go "$bin" --root "$root" "$sub" "$@"
fi
verdict=agree
for f in out rc ghout ghsum; do cmp -s "$w/sh.$f" "$w/go.$f" || verdict=differ; done
# The one known difference, in its one direction: a gh call failed, and Go runs the e2e where bash does not.
if [[ $verdict == differ && $sub == e2e-decide ]] && grep -q '^e2e-decide: gh failed' "$w/go.err" &&
	grep -qx 'needed=true' "$w/go.out" && grep -qx 'needed=false' "$w/sh.out" && cmp -s "$w/sh.rc" "$w/go.rc"; then
	verdict=known
fi
printf '%s %s %s :: %s\n' "$verdict" "$sub" "$*" "$w" >>"$log"
if [[ $record == 1 && $verdict == agree && ($sub == ci || $sub == e2e) && " $* " == *" --stdin "* ]] &&
	[[ ${HACK_PATHS_RULES:-} == "$root/hack/paths.rules" && ${CI_CHANGES_ROOT:-$root} == "$root" ]]; then
	tok() { # <env name> <dirs file>: the value as a token when it is the canonical graph
		if [[ ! -v $1 ]]; then echo null
		elif [[ ${!1}$'\n' == "$(cat "$tmp/$2")"$'\n' ]]; then echo "\"@$2@\""
		else jq -Rs . <<<"${!1}" | sed 's/\\n"$/"/'; fi
	}
	jq -cn --arg sub "$sub" --argjson args "$(printf '%s\n' "$@" | jq -R . | jq -sc .)" --rawfile in "$w/in" --rawfile out "$w/sh.out" --argjson rc "$(cat "$w/sh.rc")" \
		--argjson h "$(tok CI_CHANGES_HARNESSES_DIRS harnesses.dirs)" --argjson c "$(tok CI_CHANGES_CHARTSMOKE_DIRS chartsmoke.dirs)" \
		--arg plumb "${CI_CHANGES_IGNORE_PLUMBING:-}" \
		'{sub: $sub, args: $args, stdin: $in, harnesses: $h, chartsmoke: $c, ignore_plumbing: $plumb, rc: $rc, out: $out}' >>"$cases"
fi
cat "$w/sh.out"
cat "$w/sh.err" >&2
[[ -z $real_out ]] || cat "$w/sh.ghout" >>"$real_out"
[[ -z $real_sum ]] || cat "$w/sh.ghsum" >>"$real_sum"
rc=$(cat "$w/sh.rc")
[[ $verdict == differ ]] || rm -rf "$w"
exit "$rc"
EOF
	chmod +x "$tree/hack/$s.sh"
}
wrap ci-changes ci
wrap needs-e2e e2e
wrap ci-skip-heavy skip-heavy
wrap e2e-decide e2e-decide

fails=0
for t in ci-changes-test paths-test needs-e2e-test ci-skip-heavy-test e2e-decide-test; do
	if (cd "$tree" && "$bash" "hack/$t.sh" </dev/null >"$tmp/$t.log" 2>&1); then
		echo "ok: hack/$t.sh passes with the wrappers"
	else
		echo "FAIL: hack/$t.sh fails with the wrappers:"
		grep -m 20 -E 'FAIL' "$tmp/$t.log" | sed 's/^/    /' || true
		fails=$((fails + 1))
	fi
done

# The default lookup of the rules file and the checkout (no HACK_PATHS_RULES, no CI_CHANGES_ROOT): the
# tests above always pass both through the wrappers.
defaults=0
for c in "ci-changes.sh --stdin" "ci-changes.sh" "needs-e2e.sh --stdin"; do
	read -ra argv <<<"$c"
	before=$(grep -c . "$log" || true)
	(cd "$tree" && printf 'docs/x.md\ninternal/db/x.go\ncharts/koinon/values.yaml\n' |
		env -u HACK_PATHS_RULES -u CI_CHANGES_ROOT CI_CHANGES_HARNESSES_DIRS="$(cat "$tmp/harnesses.dirs")" \
			CHANGES_PARITY_DEFAULTS=1 "hack/${argv[0]}" "${argv[@]:1}" >/dev/null 2>&1) || true
	if [[ $(grep -c . "$log" || true) -gt $before ]]; then defaults=$((defaults + 1)); fi
done
if [[ $defaults -eq 3 ]]; then echo "ok: 3 calls with the default rules and checkout lookup"; else echo "FAIL: only $defaults of 3 default-lookup calls reached a wrapper"; fails=$((fails + 1)); fi

agree=$(grep -c '^agree ' "$log" || true)
known=$(grep -c '^known ' "$log" || true)
differ=$(grep -c '^differ ' "$log" || true)
for s in ci e2e skip-heavy e2e-decide; do
	printf '  %-10s agree %s, known %s, differ %s\n' "$s" "$(grep -c "^agree $s " "$log" || true)" "$(grep -c "^known $s " "$log" || true)" "$(grep -c "^differ $s " "$log" || true)"
done
if [[ $differ -gt 0 ]]; then
	echo "FAIL: $differ calls differ between bash and Go; the first ones:"
	grep -m 10 '^differ ' "$log" | while IFS= read -r l; do
		echo "    ${l% :: *}"
		d=${l##* :: }
		for f in rc out ghout ghsum; do
			cmp -s "$d/sh.$f" "$d/go.$f" || { echo "      $f: bash [$(head -c 300 "$d/sh.$f" | tr '\n' '|')] go [$(head -c 300 "$d/go.$f" | tr '\n' '|')]"; }
		done
	done
	fails=$((fails + 1))
fi
for s in ci e2e skip-heavy e2e-decide; do
	n=$(grep -cE "^(agree|known) $s " "$log" || true)
	[[ $n -gt 0 ]] || { echo "FAIL: no $s call agreed (the tests did not run its script?)"; fails=$((fails + 1)); }
done

if [[ $record == 1 && $fails -eq 0 ]]; then
	td=$src/hack/cmd/changes/testdata
	mkdir -p "$td"
	cp "$tree/hack/paths.rules" "$td/paths.rules"
	cp "$tmp/harnesses.dirs" "$tmp/chartsmoke.dirs" "$tmp/e2e.dirs" "$td/"
	sort -u "$cases" >"$td/cases.jsonl"
	echo "recorded $(grep -c . "$td/cases.jsonl") cases in hack/cmd/changes/testdata"
fi

if [[ $fails -ne 0 ]]; then
	echo "changes-parity-test: FAIL ($agree calls agree, $differ differ)"
	exit 1
fi
echo "changes-parity-test: ok ($agree calls agree, $known known differences, 0 differ)"
