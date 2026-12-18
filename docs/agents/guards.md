<!-- SPDX-License-Identifier: Apache-2.0 -->

# Guards around agents

A guard is anything that stops or redirects an agent: a script refusal, a CI check, the
GitHub ruleset, the Claude Code permission classifier or the sandbox. Claude Code hooks are not guards
of this repository: the maintainer's tooling is outside it. Guards come from different
people at different times. This table lists them together.

Rule: each guard has a legal route. When a guard refuses, the agent can reach the same goal with a
command or step that the other guards allow. A guard with no legal route is a defect (section 2).

Status: written 2026-11-09 from the files named in it; the Claude Code hook rows were removed
when the hooks left the repository. The live ruleset for `main` was read on 2026-11-09
with `gh api`; the ruleset rows match it. The classifier was not re-read from Claude Code.

## 1. The table

Owner: "repo" means a pull request changes it. "Owner" means only the human owner can change it.

| Rule | Guard, where | What the agent sees | Legal route | Owner |
|---|---|---|---|---|
| Only the parent takes claims | `docs/agents/subagent-brief.md` ("Work in your worktree"); `hack/claim.sh` exit 3 when the claim is not this lane's ("not yours") | text only; no hook | The parent runs `hack/claim.sh take/release` | repo |
| One claim per issue; a claim is a plain lock (no lease, no beat; ADR 0104) | `hack/claim.sh` (claim branches, ADR 0082); CI check `claim` (`.github/workflows/claims.yml`, not required since #682) | exit 2 (taken), exit 3 (not yours); `claim` red on the PR (does not block the merge) | `claim.sh next`, then `take`; `block`, or `release --note` to hand off; a PR closed without a merge needs `release-pr <PR>` or `release <N>` | repo |
| Sign-off on every commit | CI check `quick checks`, step `commit identities` (`hack/git-identity-check.sh range`, #682) | `quick checks` red | `git commit -s` | repo |
| No secret in any commit of a PR | CI check `gitleaks` (`.github/workflows/secrets.yml`) | `gitleaks` red; a later fix commit does not clear it | Fake secrets that look fake from the first commit; `gitleaks git --redact --no-banner --log-opts="origin/main..HEAD" .` before the push; `make hooks` makes `git push` run it (`hack/githooks/pre-push`) | repo |
| A needs-e2e change has a green e2e on the queue commit | CI check `e2e result` (`.github/workflows/e2e-kind.yml`, ADR 0105); `go run ./hack/cmd/changes e2e` (read its printed answer, not its exit code: `go run` reports the "cannot say" exit 2 as 1) | the queue entry is dropped | Fix the failure; the `e2e` label forces the e2e; `hack/e2e-docker.sh` is dev feedback only | repo |
| A commit reached main without a queue build | `.github/workflows/route-guard.yml` (`go tool releasegate route-guard`) | an issue labelled `break-glass` (for every merge without a queue run, a `.github/**` PR with green checks included, ADR 0135 decision 5) | Close it with a line saying what happened | repo |
| A draft PR is not merge evidence | `go` and `web` show red on a draft on purpose (`.github/workflows/ci.yml`); `hack/pr-merge.sh` exit 5 | red checks; exit 5 | `gh pr ready`, then wait. WIP feedback: `go tool gates preflight` | repo |
| Merge only with every required context green | `hack/pr-merge.sh` (reads `hack/ci-required.txt` on the head); `hack/pr-wait.sh` exits 1 to 8 | exit 1 (not green), 2 (timeout), 3 (closed), 4 (conflict), 6 (stale head), 7 (open review threads), 8 (left the queue) | Fix the cause; for 7 reply to and resolve the threads (`hack/pr-threads.sh`, `docs/dev/ci.md` "Merging"); for 4 merge `origin/main` | repo |
| Merge by merge commit, through a queue | GitHub ruleset on `main`: merge queue on | PR waits in the queue | `hack/pr-merge.sh <PR>` (adds `--auto`) | owner |
| 14 required checks and resolved review threads | GitHub ruleset on `main` | PR `BLOCKED` | as the row above; `hack/ci-fail.sh <PR>` reads why a check failed | owner |
| One team approval for PRs that touch `.github/**` | GitHub ruleset on `main` (required reviewers on `.github/**` only) | PR `BLOCKED`, "required review" | The maintainer approves the App-authored PR and the queue merges it (ADR 0135 decisions 1 and 2) | owner |
| An admin merge is the exception | Claude Code permission classifier (outside the repository); `hack/pr-merge.sh --break-glass` is the only route to `gh pr merge --admin` | tool call denied | The human owner runs `hack/pr-merge.sh <PR> --break-glass "<reason>" --approved-at <time>`. See section 2 | owner |
| A new `ci.yml` job is listed in `hack/ci-required.txt` | `hack/ci-required.txt` and its check `hack/ci-required-test.sh` (`docs/dev/ci.md` "required status checks") | the check fails | Add the job to the list, or mark it advisory, in the same PR | repo |
| Worktrees are removed only when they hold no live work | the maintainer's tooling (outside the repository) refuses a live claim, a process in the tree, uncommitted changes, unpushed commits | a refusal with the reason | Commit, push or release first | owner |
| No commit of a PR adds a blob over 5 MiB | CI check `quick checks`, step `blob sizes` (`hack/blob-size-check.sh`, #1714) | `quick checks` red, with the path and size | Keep large files out of git; remove the file from the branch's commits | repo |
| Commit and merge commit carry an allowed git identity | CI check `quick checks`, step `commit identities` (`hack/git-identity-check.sh range`); list: `hack/git-identities.allowed` | `quick checks` red, with the identity named | Set the repository git identity; a new contributor adds a line to the list in a PR. In CI the allowed list is read from the base commit, so a new contributor's line counts from their next PR | repo |
| Migrations are numbered, forward-only and, on a patch line, expand-only | `hack/migrate-lint.sh` (ADR 0047, 0085, 0099) | the script exits 1 with the file and rule | Add a new migration instead of editing a merged one; `hack/migrate-renumber.sh` after merging main | repo |
| A dependency is at least 3 days old | `hack/dep-age-check.sh` (ADR 0079) | the script exits 1 with the version and its age | Pick an older version, or wait; a security fix follows the fast path in ADR 0079 | repo |
| Release tags are immutable | the `release tags: immutable` ruleset (`docs/dev/releasing.md`) | push of a moved or deleted tag is refused | Cut the next rc tag | owner |
| Write only where the sandbox allows | Claude Code sandbox, set in the owner's local settings; worktrees in an allowed directory | `Operation not permitted` | A worktree in an allowed directory; `$TMPDIR`. `go tool gates lane` reports a sandbox denial as `notrun` | owner |
| No cluster by default | rule in AGENTS.md "Working rules" (explicit `KUBECONFIG`); no hook | text only | `KUBECONFIG=/dev/null`, or an explicit file | repo |

Guards in the table: 21.

## 2. Guards with no legal route today

1. **Admin merge by an agent.** The ruleset needs one team approval for PRs that touch `.github/**`
   (see the ruleset row; before 2026-11-11 it covered the 15 sensitive path patterns, which 74% of merged PRs touched: 293 of 395 PR
   merges in the 30 days to 2026-11-09, from the diff of each first-parent merge). The permission
   classifier denies `--admin` from an agent (4 of 4 on 2026-11-08, from the audit record).
   `hack/pr-merge.sh` has no `--admin` option since ADR 0135 decision 5; `gh pr merge --admin` runs only behind `--break-glass`, and the agent cannot use it. The owner runs the command; the agent hands over
   `hack/pr-merge.sh <PR> --break-glass "<reason>" --approved-at <time>` and the evidence.

Already repaired or not a contradiction on this tree:
- The bash form of `go tool gates lane` (deleted in #1690) reported a sandbox denial as a failed gate. Fixed on 2026-11-08 or before
  (commits `4edea9286`, `6ec112458`, `e98781670`); it now prints `verdict=notrun` with the reason
  `sandbox denial`.

Not checked against the live system: the classifier record. It is from the audit.

## 3. Rule for maintainers

A new guard (script refusal, required check, ruleset rule) comes with its row in section 1 and
its legal route, in the same PR. A PR that adds a guard without the row is not ready. When an agent
reports a refusal that has no route, add it to section 2 with the evidence and the smallest fix.
