#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
#
# Checks the CI rules that a text scan can decide (ADR 0111, docs/dev/ci-rules.md). One line per rule:
#
#   rule=<ID> verdict=pass|fail|report detail="..."
#
# Exit 1 when any rule fails, 0 otherwise. `report` never fails: it is a rule whose check is not yet
# blocking (the guide says which and when it turns on).
#
#   W1  every workflow has a top-level `permissions:` key.
#   W2  every `uses:` of a third-party action is pinned by a full 40-character commit SHA.
#   W5  no workflow reads a secret other than GITHUB_TOKEN (so no model key: T6, and none for fork code).
#   Q1  a workflow that defines a required check (names in hack/ci-required.txt) has no workflow-level
#       `paths:` or `paths-ignore:` filter under `on:`. The job-level `if:` form is fine.
#   Q6  a workflow that defines a required check never cancels runs of a queue or main build: a literal
#       `cancel-in-progress: true` fails; an expression must name `pull_request`.
#   T1  no automatic test retry: no ginkgo flake attempts above 1, no retry action, no gotestsum `--rerun-fails`,
#       no Playwright `retries` above 0 (in playwright*.config.* and in test files), no Playwright `--retries N` and no
#       Vitest `--retry N` on a command line, no Vitest `retry` above 0 (config or test file). A text scan: known limits
#       are listed under rule T1 in docs/dev/ci-rules.md.
#   T2  a flaky-test waiver `flaky-waiver: #<issue> until <YYYY-MM-DD>` is well formed and not past its date.
#   T11 an Eventually window in a Go test is inside racescale.D(...), or has `// t11-ok: <reason>`. Files that have
#       not moved yet are in hack/ci-rules-t11-baseline.txt; the list only shrinks.
#   T7  every job of every workflow sets `timeout-minutes`. hack/runner-lint.sh is the check; this rule runs it and
#       reports its real result (a tree without the lint falls back to counting ci.yml jobs).
#
# Not here, because another script already decides it: W3 (hack/runner-lint.sh), Q2 and Q3
# (hack/ci-required-test.sh, hack/ci-merge-group-test.sh), the 3-day age of dependencies and the
# action pin age (hack/dep-age-check.sh), migrations (hack/migrate-lint.sh).
#
# Prior art: zizmor (excessive-permissions, unpinned-uses audits) covers W1 and W2 more deeply; it
# arrives with part 2 of #579. This script keeps the Koinon-specific rules (Q1, Q6, T1, T2, T7, T11) that no
# linter knows. actionlint does not check permissions or pins (github.com/rhysd/actionlint).
#
# Usage: hack/ci-rules-check.sh [root]    (default: the repository root)
# CI_RULES_TODAY=YYYY-MM-DD overrides today's date (the test uses it).

# shellcheck disable=SC2016 # '${{' is a literal GitHub expression opener, not a shell expansion

# Needs bash 5 (ADR 0090); keep this line above any bash 4+ syntax.
[ "${BASH_VERSINFO:-0}" -ge 5 ] || { echo "Koinon's scripts need bash 5 or newer (this is $BASH_VERSION); on macOS: brew install bash" >&2; exit 2; }

set -uo pipefail

root=${1:-$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)}
wfdir=$root/.github/workflows
list=$root/hack/ci-required.txt
today=${CI_RULES_TODAY:-$(date +%F)}
failed=0

# verdict ID pass|fail|report DETAIL
verdict() {
	printf 'rule=%s verdict=%s detail="%s"\n' "$1" "$2" "$3"
	[[ $2 == fail ]] && failed=1
	return 0
}

shopt -s nullglob
workflows=("$wfdir"/*.yml "$wfdir"/*.yaml)
shopt -u nullglob
if [[ ${#workflows[@]} -eq 0 ]]; then
	echo "ci-rules-check: no workflow under $wfdir" >&2
	exit 2
fi

# Drop comment-only lines so a comment cannot satisfy or break a rule.
code_lines() { grep -v -E '^[[:space:]]*#' "$1" || true; }

# --- W1 -------------------------------------------------------------------------------------------
bad=()
for f in "${workflows[@]}"; do
	# A variable, not a pipe: `code_lines | grep -q` under pipefail writes "grep: write error: Broken pipe" at random
	# on Linux when SIGPIPE is ignored (grep -q exits at the first match while the other grep still writes; #1969).
	lines=$(code_lines "$f")
	grep -q -E '^permissions:' <<<"$lines" || bad+=("$(basename "$f")")
done
if [[ ${#bad[@]} -eq 0 ]]; then
	verdict W1 pass "${#workflows[@]} workflows set top-level permissions"
else
	verdict W1 fail "no top-level permissions: ${bad[*]}"
fi

# --- W2 -------------------------------------------------------------------------------------------
bad=()
for f in "${workflows[@]}"; do
	while IFS= read -r line; do
		spec=${line#*uses:}
		spec=${spec#"${spec%%[![:space:]]*}"}
		spec=${spec%%[[:space:]#]*}
		spec=${spec//\"/}
		spec=${spec//\'/}
		[[ $spec == ./* || $spec == docker://* ]] && continue
		[[ $spec =~ @[0-9a-f]{40}$ ]] || bad+=("$(basename "$f"): $spec")
	done < <(code_lines "$f" | grep -E '^[[:space:]-]*uses:[[:space:]]')
done
if [[ ${#bad[@]} -eq 0 ]]; then
	verdict W2 pass "every action is pinned by a full commit SHA"
else
	verdict W2 fail "not pinned by SHA: ${bad[*]}"
fi

# --- W5 -------------------------------------------------------------------------------------------
# Every way to reach the secrets context in a workflow: `secrets.NAME`, `secrets['NAME']`, `secrets["NAME"]`
# (any `secrets[...]`), any scalar after a `secrets:` key (`inherit` quoted or not, `>`/`|` block scalars, a `{...}` flow map), and the bare object (`toJSON(secrets)`, `fromJSON(secrets)`,
# `format(..., secrets)`). Only a literal GITHUB_TOKEN passes. A YAML key `secrets:` followed by a map is not
# a read: its values are expressions and are scanned on their own lines. Any other value on the same line
# (a scalar in any quoting or block style, or a flow map) fails: only a comment may follow the colon.
w5_re='(^|[^[:alnum:]_.-])secrets(\.[[:alnum:]_*]+|\[[^]]*\]|[[:space:]]*[,)}])'
w5_scalar_re='^[[:space:]-]*secrets:[[:space:]]*[^[:space:]#]'
bad=()
for f in "${workflows[@]}"; do
	while IFS= read -r name; do
		name=${name#[!a-zA-Z0-9_]}
		case ${name,,} in
		secrets.github_token | "secrets['github_token']" | 'secrets["github_token"]') ;;
		*) bad+=("$(basename "$f"): $name") ;;
		esac
	done < <(code_lines "$f" | grep -o -i -E "$w5_re" || true)
	while IFS= read -r name; do
		bad+=("$(basename "$f"): ${name//[[:space:]]/ }")
	done < <(code_lines "$f" | grep -E "$w5_scalar_re" || true)
done
if [[ ${#bad[@]} -eq 0 ]]; then
	verdict W5 pass "no workflow reads a secret besides GITHUB_TOKEN"
else
	verdict W5 fail "${bad[*]}"
fi

# --- Q1 and Q6: workflows that define a required check ---------------------------------------------
# Required names: every non-comment line of the list except `advisory ...`; the first word is a kind
# (`aggregator`, `external`) only when it is one of those two.
required=()
if [[ -f $list ]]; then
	while IFS= read -r line; do
		[[ -z $line || $line == \#* || $line == advisory\ * ]] && continue
		line=${line#aggregator }
		line=${line#external }
		required+=("$line")
	done <"$list"
fi

# yaml_scalar VALUE: a plain or quoted YAML scalar as text. A quoted value ends at its closing quote (so a
# trailing comment is dropped); a plain one loses a trailing ` # comment` and trailing blanks.
yaml_scalar() {
	local v=$1
	v=${v#"${v%%[![:space:]]*}"}
	if [[ $v == \"* ]]; then
		v=${v#\"}
		v=${v%%\"*}
	elif [[ $v == \'* ]]; then
		v=${v#\'}
		v=${v%%\'*}
	else
		v=${v%%[[:space:]]#*}
		v=${v%"${v##*[![:space:]]}"}
	fi
	printf '%s' "$v"
}

# defines_required FILE: succeeds when a job of FILE has a `name:` (4 spaces, plain or quoted) or an id
# (2 spaces; the check name when the job has no `name:`) that is in the list.
defines_required() {
	local n l v
	while IFS= read -r l; do
		if [[ $l =~ ^"    name:"(.*)$ ]]; then
			v=$(yaml_scalar "${BASH_REMATCH[1]}")
		elif [[ $l =~ ^"  "[^[:space:]#][^:]*:[[:space:]]*(#.*)?$ ]]; then
			v=${l#  }
			v=${v%%:*}
			v=$(yaml_scalar "$v")
		else
			continue
		fi
		for n in "${required[@]}"; do
			[[ $v == "$n" || $v == "$n:" ]] && return 0
		done
	done < <(code_lines "$1")
	return 1
}

producers=()
for f in "${workflows[@]}"; do
	defines_required "$f" && producers+=("$f")
done

if [[ ${#required[@]} -eq 0 ]]; then
	verdict Q1 fail "no required check names found in hack/ci-required.txt"
	verdict Q6 fail "no required check names found in hack/ci-required.txt"
else
	bad=()
	for f in "${producers[@]}"; do
		# Under the top-level `on:` block, a key at 4 spaces named paths or paths-ignore is workflow-level.
		if code_lines "$f" | awk '
			/^on:/ { inon = 1; next }
			/^[^ \t]/ { inon = 0 }
			inon && /^    paths(-ignore)?:/ { hit = 1 }
			END { exit !hit }'; then
			bad+=("$(basename "$f")")
		fi
	done
	if [[ ${#bad[@]} -eq 0 ]]; then
		verdict Q1 pass "${#producers[@]} workflows with a required check have no workflow-level paths filter"
	else
		verdict Q1 fail "workflow-level paths filter on a workflow with a required check: ${bad[*]}"
	fi

	bad=()
	for f in "${producers[@]}"; do
		while IFS= read -r line; do
			val=${line#*cancel-in-progress:}
			val=${val#"${val%%[![:space:]]*}"}
			if [[ $val == true* ]]; then
				bad+=("$(basename "$f"): cancel-in-progress: true")
			elif [[ $val == '${{'* && $val != *"github.event_name == 'pull_request'"* ]]; then
				bad+=("$(basename "$f"): cancel-in-progress expression without github.event_name == 'pull_request'")
			fi
		done < <(code_lines "$f" | grep -E '^[[:space:]]+cancel-in-progress:')
	done
	if [[ ${#bad[@]} -eq 0 ]]; then
		verdict Q6 pass "no workflow with a required check cancels a queue or main run"
	else
		verdict Q6 fail "${bad[*]}"
	fi
fi

# --- T1 -------------------------------------------------------------------------------------------
# One file list (tracked and untracked files that git does not ignore, else find), one grep over it, then a
# classification of the matched lines only. Docs are excluded (they explain the rule), and so are this script and its test,
# and the source of its Go form (hack/cmd/cirules, #1691), which holds the patterns of the rules as text.
if git -C "$root" rev-parse --is-inside-work-tree >/dev/null 2>&1 && [[ $(git -C "$root" rev-parse --show-toplevel) == "$(cd "$root" && pwd -P)" ]]; then
	mapfile -t all_files < <(git -C "$root" ls-files -z --cached --others --exclude-standard | tr '\0' '\n' | grep -vE '(^|/)(node_modules|docs|testdata)/|^hack/cmd/cirules/' || true)
else
	mapfile -t all_files < <(cd "$root" && find . \( -name .git -o -name node_modules -o -name docs -o -name testdata \) -prune -o -type f -print | sed 's|^\./||' | grep -v '^hack/cmd/cirules/' || true)
fi
cand=()
for f in "${all_files[@]}"; do
	base=${f##*/}
	case $base in
	ci-rules-check.sh | ci-rules-check-test.sh) ;;
	*.go | *.sh | *.yml | *.yaml | *.mk | Makefile | Tiltfile | Dockerfile* | package.json | *.ts | *.tsx | *.mts | *.cts | *.js | *.mjs | *.cjs) cand+=("$f") ;;
	*.*) ;;
	*) # no extension: a script when the first line is a shell shebang
		first=''
		[[ -f $root/$f ]] && IFS= read -r first <"$root/$f" 2>/dev/null || true
		[[ $first =~ ^#!.*(sh|bash) ]] && cand+=("$f")
		;;
	esac
done
raw=''
if [[ ${#cand[@]} -gt 0 ]]; then
	raw=$(cd "$root" && command grep -n -I -H -F -e flake-attempts -e FlakeAttempts -e rerun-fails -e retry-action -e wretry \
		-e /retry -e retries -e retry -e flaky-waiver: -- "${cand[@]}" 2>/dev/null || true)
fi
# Patterns (ERE). Quotes around a key and a space before the colon are allowed.
re_flake_cli='(^|[^-[:alnum:]])-{1,2}(ginkgo\.)?flake-attempts[=[:space:]]+([2-9]|[1-9][0-9]|\$)'
re_flake_off='FlakeAttempts\([[:space:]]*[01][[:space:]]*\)'
re_flake_set='FlakeAttempts[[:space:]]*[:=][[:space:]]*([2-9]|[1-9][0-9])'
re_action='nick-fields/retry|nick-invision/retry|Wandalen/wretry|wretry\.action|retry-action'
re_retries_cli='--retries[=[:space:]]+([1-9]|\$\{\{)'
re_retry_cli='--retry[=[:space:]]+([1-9]|\$\{\{)'
re_retries_key="retries[\"']?[[:space:]]*:[[:space:]]*[^0[:space:]]"
re_retry_key="(^|[^a-zA-Z])retry[\"']?[[:space:]]*:[[:space:]]*[^0[:space:]]"
re_retry_off="retry[\"']?[[:space:]]*:[[:space:]]*(false|0)([^a-zA-Z0-9]|$)"
re_retry_num="(^|[^a-zA-Z])retry[\"']?[[:space:]]*:[[:space:]]*[1-9]"
hits=''
while IFS= read -r line; do
	[[ -n $line ]] || continue
	file=${line%%:*}
	rest=${line#*:}
	ln=${rest%%:*}
	text=${rest#*:}
	base=${file##*/}
	trimmed=${text#"${text%%[![:space:]]*}"}
	# kind: go, js (ts and js), json (package.json), shell (scripts, workflows, Makefile, Tiltfile, Dockerfile)
	case $base in
	*.go) kind=go ;;
	*.ts | *.tsx | *.mts | *.cts | *.js | *.mjs | *.cjs) kind=js ;;
	package.json) kind=json ;;
	*) kind=shell ;;
	esac
	case $kind in
	go) [[ $trimmed == //* ]] && continue; code=${text%%[[:space:]]//*} ;;
	js) [[ $trimmed == //* || $trimmed == \** || $trimmed == /\** ]] && continue; code=${text%%[[:space:]]//*} ;;
	shell)
		[[ $trimmed == '#'* ]] && continue
		# cut a trailing ` #` comment, unless the cut-off part holds a quote (the `#` may be inside a string)
		code=${text%%[[:space:]]\#*}
		cut=${text#"$code"}
		[[ $cut == *[\"\']* ]] && code=$text
		;;
	json) code=$text ;;
	esac
	isbad=0
	if [[ $kind != js ]]; then
		[[ $code =~ $re_flake_cli ]] && isbad=1
	fi
	case $kind in
	go)
		if [[ $code == *FlakeAttempts\(* ]] && ! [[ $code =~ $re_flake_off ]]; then isbad=1; fi
		[[ $code =~ $re_flake_set ]] && isbad=1
		;;
	shell | json)
		[[ $code == *--rerun-fails* ]] && isbad=1
		[[ $code == *playwright* && $code =~ $re_retries_cli ]] && isbad=1
		[[ $code == *vitest* && $code =~ $re_retry_cli ]] && isbad=1
		[[ $kind == shell && $code =~ $re_action ]] && isbad=1
		;;
	js)
		case $base in
		playwright*.config.*) [[ $code =~ $re_retries_key ]] && isbad=1 ;;
		vite.config.* | vitest.config.* | vitest.workspace.* | vite.*.config.* | vitest.*.config.*)
			[[ $code =~ $re_retry_key && ! $code =~ $re_retry_off ]] && isbad=1
			;;
		esac
		if [[ $file == */e2e/* || $file == e2e/* || $base == *.spec.* || $base == *.test.* ]]; then
			[[ $code =~ $re_retries_key ]] && isbad=1
			[[ $code =~ $re_retry_num ]] && isbad=1
		fi
		;;
	esac
	[[ $isbad == 1 ]] && hits+="$file:$ln: $text"$'\n'
done <<<"$raw"
if [[ -n $hits ]]; then
	verdict T1 fail "automatic test retry (rule T1; file:line): $(tr '\n' ' ' <<<"$hits" | cut -c1-400)"
else
	verdict T1 pass "no automatic test retry"
fi

scan() { # PATTERN: lines of the T1 grep output for the files T2 reads, as "root/file:line:text"
	grep -E -- "$1" <<<"$raw" | grep -E '^[^:]+\.(go|ts|tsx|sh|yml|yaml):' | sed "s|^|$root/|" || true
}

# --- T2 -------------------------------------------------------------------------------------------
bad=()
n=0
while IFS= read -r line; do
	[[ -z $line ]] && continue
	n=$((n + 1))
	where=${line%%:*}
	where=${where#"$root"/}
	if [[ $line =~ flaky-waiver:[[:space:]]+#([0-9]+)[[:space:]]+until[[:space:]]+([0-9]{4}-[0-9]{2}-[0-9]{2}) ]]; then
		[[ ${BASH_REMATCH[2]} < $today ]] && bad+=("$where: waiver for #${BASH_REMATCH[1]} expired ${BASH_REMATCH[2]}")
	else
		bad+=("$where: malformed waiver (want: flaky-waiver: #<issue> until <YYYY-MM-DD>)")
	fi
done < <(scan 'flaky-waiver:')
if [[ ${#bad[@]} -eq 0 ]]; then
	verdict T2 pass "$n flaky-test waivers, none past its date"
else
	verdict T2 fail "${bad[*]}"
fi

# --- T7 -------------------------------------------------------------------------------------------
# hack/runner-lint.sh decides it (every job of every workflow file); this rule reports its real result: a
# "has no timeout-minutes" line fails, and no such line passes whatever else the lint says (W3 is its own rule).
# A tree without the lint (a fixture) falls back to counting the ci.yml jobs and only reports.
ci=$wfdir/ci.yml
if [[ -f $root/hack/runner-lint.sh ]]; then
	lint=$(bash "$root/hack/runner-lint.sh" "$root" 2>&1)
	missing=$(grep -c 'has no timeout-minutes' <<<"$lint")
	if ((missing == 0)); then
		verdict T7 pass "hack/runner-lint.sh finds a timeout-minutes on every workflow job"
	else
		verdict T7 fail "$missing job(s) have no timeout-minutes (hack/runner-lint.sh lists them)"
	fi
elif [[ -f $ci ]]; then
	counts=$(code_lines "$ci" | awk '
		/^jobs:/ { injobs = 1; next }
		injobs && /^[^ \t]/ { injobs = 0 }
		!injobs { next }
		/^  [A-Za-z0-9_-]+:[ \t]*$/ { jobs++; next }
		/^    timeout-minutes:/ { tm++ }
		END { printf "%d %d", jobs + 0, tm + 0 }')
	jobs=${counts% *}
	tm=${counts#* }
	if ((jobs == tm)); then
		verdict T7 pass "all $jobs ci.yml jobs set timeout-minutes (no hack/runner-lint.sh in this tree)"
	else
		verdict T7 report "$((jobs - tm)) of $jobs ci.yml jobs have no timeout-minutes (no hack/runner-lint.sh in this tree)"
	fi
else
	verdict T7 report "no ci.yml"
fi

# --- T11 ------------------------------------------------------------------------------------------
# An Eventually window in a Go test is a literal duration (`time.Second`, "5s") only inside racescale.D(...) or
# with a `// t11-ok: <reason>` comment on its line. The window is the time that tells a hang from a slow machine;
# under -race and -p it must grow with the machine. A file that has not moved yet is in
# hack/ci-rules-t11-baseline.txt (one path per line): the list only shrinks, so a new or migrated file is checked.
# A text scan of one line: a window on another line than the Eventually( call is found by its `).WithTimeout(`.
# Consistently is exempt (it tests that time passes); so is a window that is a variable.
t11_base=$root/hack/ci-rules-t11-baseline.txt
t11_re='(Eventually\(|[)}]\.WithTimeout\(|^[[:space:]]*\}\)?,[[:space:]]*[^,]+\)\.(Should|ShouldNot)\()'
t11_dur='(time\.(Nanosecond|Microsecond|Millisecond|Second|Minute|Hour)|"[0-9.]+(ms|s|m|h)")'
t11_bad=()
t11_known=0
while IFS= read -r f; do
	[[ $f == *_test.go ]] || continue
	[[ -f $root/$f ]] || continue
	hits=$(grep -n -E "$t11_re" "$root/$f" | sed -E 's/WithPolling\([^)]*\)//g' | grep -E "$t11_dur" | grep -v -E 'racescale\.D\(|t11-ok:|Consistently\(' || true)
	[[ -n $hits ]] || continue
	if [[ -f $t11_base ]] && grep -qxF -- "$f" "$t11_base"; then
		t11_known=$((t11_known + 1))
	else
		t11_bad+=("$f:${hits%%:*}")
	fi
done < <(printf '%s\n' "${all_files[@]}")
if [[ ${#t11_bad[@]} -eq 0 ]]; then
	verdict T11 pass "no unscaled Eventually window outside the baseline ($t11_known files still in hack/ci-rules-t11-baseline.txt)"
else
	verdict T11 fail "Eventually window not in racescale.D (rule T11; file:line): ${t11_bad[*]:0:12}"
fi

exit "$failed"
