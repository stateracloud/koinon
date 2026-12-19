#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
#
# Maintainer script (hack/README.md): runs in the upstream release workflow, before the release gate (the `gate` job).
#
# Waits for the restore drill that the push of a tag starts, rc or final (the `drill` job of e2e-kind.yml, ADR 0109,
# #1039; it takes about half an hour), so the release `gate` job does not fail only because the drill is still
# running. It never reads a result and never makes anything pass. The release gate stays the single judge
# and fails closed on a missing, red or unreadable drill result. A run that outlasts the wait limit ends the
# wait with exit 0 (the gate decides on what exists). A run that never appears (or an API that never answers)
# within the appear limit is an error here: exit 1, so the job does not go on as if there were nothing to wait
# for (#1639). Every tag has its own drill, so every tag waits.
#
# Environment: TAG, SHA, GITHUB_REPOSITORY, GH_TOKEN (actions:read). Optional, in seconds:
#   DRILL_WAIT_APPEAR (600)  how long to wait for the tag's e2e-kind run to exist at all
#   DRILL_WAIT_MAX (4500)    how long to wait for that run to finish (75 minutes; the job's own limit is 60)
#   DRILL_WAIT_POLL (60)     seconds between two looks
#   DRILL_ARTIFACT_LIMIT (30) how many newest drill-logs artifacts to look at (1 to 100; as in the release gate)
# Set by GitHub Actions: GITHUB_RUN_ATTEMPT (1); above 1, a run that never appears is left to the gate.

# Needs bash 5 (ADR 0090); keep this line above any bash 4+ syntax.
[ "${BASH_VERSINFO:-0}" -ge 5 ] || { echo "Koinon's scripts need bash 5 or newer (this is $BASH_VERSION); on macOS: brew install bash" >&2; exit 2; }

set -euo pipefail

: "${TAG:?}" "${SHA:?}" "${GITHUB_REPOSITORY:?}" "${GH_TOKEN:?}"
appear=${DRILL_WAIT_APPEAR:-600}
max=${DRILL_WAIT_MAX:-4500}
poll=${DRILL_WAIT_POLL:-60}
limit=${DRILL_ARTIFACT_LIMIT:-30}
[[ $limit =~ ^([1-9][0-9]?|100)$ ]] || { echo "release drill wait: DRILL_ARTIFACT_LIMIT '$limit' is not an integer from 1 to 100" >&2; exit 1; }
for v in "$appear" "$max" "$poll"; do
	[[ $v =~ ^[0-9]+$ ]] || { echo "release drill wait: '$v' is not a number of seconds" >&2; exit 1; }
done

# The newest e2e-kind run of this tag and commit that the tag push started, as "<id> <status>"; empty when there is none.
# Only event push counts (#1643): a workflow_dispatch run on the tag can be any suite (quickstart, web), and the runs API
# shows no input: the run-name of e2e-kind.yml does not carry the suite, so a drill dispatch cannot be told from another.
# A drill dispatched on the tag (docs/dev/releasing.md) is not waited for; the gate judges its artifact.
# The list is not filtered on the server: with head_sha=, event= or branch= the API leaves the tag-push run out
# (it returns only the main push run of the same commit; #1639). The filter is in jq.
run_of_tag() {
	gh api "repos/$GITHUB_REPOSITORY/actions/workflows/e2e-kind.yml/runs?per_page=50" \
		--jq "[.workflow_runs[] | select(.head_branch == \"$TAG\" and .event == \"push\" and .head_sha == \"$SHA\")] | sort_by(.created_at) | last | select(. != null) | \"\\(.id) \\(.status)\""
}

# 0 when a drill-logs artifact of this tag and commit exists (same selection as the release gate: not expired, same
# sha and tag, from a run of this repository, not of a fork; same DRILL_ARTIFACT_LIMIT): the gate can judge it.
artifact_of_tag() {
	local n
	n=$(gh api "repos/$GITHUB_REPOSITORY/actions/artifacts?name=drill-logs&per_page=$limit" \
		--jq "[.artifacts[] | select((.expired | not) and .workflow_run.head_sha == \"$SHA\" and .workflow_run.head_branch == \"$TAG\" and .workflow_run.head_repository_id == .workflow_run.repository_id)] | length") || return 1
	[[ $n =~ ^[0-9]+$ ]] && ((n > 0))
}

start=$SECONDS
seen=
warned=
while :; do
	row=$(run_of_tag) || { [[ -n ${warned:-} ]] || echo "release drill wait: the API call failed (will keep trying until the limits)" >&2; warned=1; row=; }
	if [[ -n $row ]]; then
		[[ -n $seen ]] || { echo "release drill wait: the drill run of $TAG is ${row% *}; waiting for it to finish"; seen=1; }
		if [[ ${row#* } == completed ]]; then
			echo "release drill wait: run ${row% *} finished after $((SECONDS - start)) s"
			exit 0
		fi
		if ((SECONDS - start >= max)); then
			echo "release drill wait: run ${row% *} is still going after $max s; the gate decides on what exists" >&2
			exit 0
		fi
	elif [[ -n $seen ]]; then
		# the run was seen and one look failed: keep waiting, up to the same limit
		if ((SECONDS - start >= max)); then
			echo "release drill wait: no answer from the API after $max s; the gate decides on what exists" >&2
			exit 0
		fi
	elif ((SECONDS - start >= appear)); then
		# A re-run of the job, or a drill that already left its artifact (a drill dispatched on the tag after a red or missing
		# drill, docs/dev/releasing.md), is for the gate to judge: it fails closed on its own.
		if ((${GITHUB_RUN_ATTEMPT:-1} > 1)); then
			echo "release drill wait: no e2e-kind run for $TAG at $SHA in the list, but this is re-run $GITHUB_RUN_ATTEMPT; the gate decides on what exists" >&2
			exit 0
		fi
		if artifact_of_tag; then
			echo "release drill wait: no e2e-kind run for $TAG at $SHA in the list, but a drill-logs artifact exists; the gate decides on what exists" >&2
			exit 0
		fi
		echo "release drill wait: no e2e-kind run for $TAG at $SHA after $appear s; the drill did not start (or the API did not list it), and there is no drill-logs artifact" >&2
		exit 1
	fi
	sleep "$poll"
done
