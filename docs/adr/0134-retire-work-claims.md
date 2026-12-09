---
status: proposed
date: 2026-12-03
area: engineering-process
tags: [claims, tooling, github, governance]
relates: ["0105", "0133"]
amends: ["0082", "0094", "0137"]
supersedes: ["0104"]
---
# 0134. Retire work claims

- Status: Proposed; amended 2026-12-07 (below)
- Date: 2026-12-03
- Area: engineering-process
- Tags: claims, tooling, github, governance
- Supersedes: [0104](0104-work-claims-reduced-to-the-lock.md) (whole)
- Amends: [0082](0082-work-claims-and-ready-queue.md) decisions 1 to 10, the exit codes and the session lanes
  amendment; [0094](0094-work-claims-on-the-public-repository.md) decisions 1 to 7, with the `claims.yml` row of
  decision 4; [0137](0137-outside-contributions.md) decision 3 (the label becomes the board field Agent)
- Relates to: [0105](0105-merge-queue-route.md), [0133](0133-work-items-and-board-rules.md)

## Context

Work claims started with [0082](0082-work-claims-and-ready-queue.md) on 2026-10-30. A claim is a ref
`claim/<N>` (or `claim/adr-NNNN`) that the GitHub API creates with a compare-and-set.
[0094](0094-work-claims-on-the-public-repository.md) added claims by comment and a conflict check.
[0104](0104-work-claims-reduced-to-the-lock.md) cut the design back to the lock: no lease, no heartbeat
and a holder `<login>#<lane>`. The maintainer audited the claims on 2026-12-03. These are the numbers:

- **Cost.** About 2,500 lines: `hack/claim.sh` (726 lines) and its test (401), `claims.yml` (124), the
  claim code in `hack/wt.sh`, `hack/pr-merge.sh` and `hack/cmd/worktidy` with their tests (about 200),
  the three ADRs (983) and the claim docs (about 140). 99 commits changed the claim files between
  2026-10-30 and 2026-11-26.
- **CI.** `claims.yml` ran 4,604 times from 2026-11-05 to 2026-12-03, about 15 runner-hours. 42 runs
  failed. Every failure was infrastructure: an HTTP 502, a ref that the queue could not read, a ref
  that changed during a release, and startup failures before #463.
- **Use.** There are 573 refs. One human wrote 572 of them; a second human wrote one. 87% of the
  releases were automatic on the merge. There were 500 different lane names for 544 issue claims, so
  a lane was one name for each issue, not a lasting slot.
- **Churn.** The design changed about eight times in four weeks: 0082, the cap of eight, 0094, #463,
  0104, the updater retired, the cap off, the check not required.
- **Value.** The `claim` check never caught a real conflict. With one human it cannot fail on a
  conflict. The lock stops two lanes of one human from taking one issue. But one session of the
  maintainer already starts all lanes, so that session can keep the list itself.

Most projects decide who works on an issue without a lock that a server enforces (Prior art, below). Most of the
systems below have one coordinator that assigns the work. Projects with outside contributors use the
assignee, a comment or a pull request, and a time limit that a human applies.

[0133](0133-work-items-and-board-rules.md) decisions 5 (the Status values that an agent sets) and 7 (pull
requests are not board items) do not depend on claims, so this ADR does not change them. 0133 is a
"relates" link only.

## Decision

1. **The maintainer dispatches maintainer work.** The maintainer's coordinating session is the only
   party that starts maintainer work. It picks an issue, assigns the issue to the human, and gives the
   issue number to the lane in the lane brief. It picks only an issue that is Ready, has `agent-ok`, is
   in the current milestone, has no open "blocked by" link, has no open pull request with `Closes #N`
   and has no other assignee, in order of Priority, then age. This applies to local lanes and to cloud lanes. A lane never claims.
   A lane opens a draft pull request with `Closes #N` early, as its proof of work. The state comes from
   GitHub: the board Status In Progress, the assignee, and the open pull requests with `Closes #N`.
   When the coordinating session starts again, it reads that state from GitHub. There is no other
   store.
   _(Changed 2026-12-07: the pick rule reads the board field Agent=ok, not the label `agent-ok`; see the amendment
   below.)_
2. **Claims retire.** The claim refs, `hack/claim.sh`, `.github/workflows/claims.yml` and the `claim`
   check retire. The claim checks in `hack/wt.sh`, `hack/pr-merge.sh` and `hack/cmd/worktidy` retire
   with them. The existing refs stay as history. Nothing writes a new ref. The code goes in later pull
   requests, after the replacement dispatch exists (Follow-ups). Until then the code stays, and no new
   work may depend on it. From the acceptance of this ADR:
   - Nobody runs `hack/claim.sh take` or `hack/claim.sh adr`.
   - `claims.yml` still runs, but its `release` job only updates old refs. A red `claim` result is
     information only.
   - At acceptance the maintainer releases each claim that is still held with `hack/claim.sh release`.
     Then `hack/wt.sh rm` and worktidy do not refuse a worktree because of a claim.
   - A doc that still tells you to claim is out of date. This ADR wins over it.
3. **ADR numbers.** The next number is one above the highest number of the ADR files on main and the
   ADR files that open pull requests add. There are no reservations. `hack/adr-lint.sh` rejects a
   duplicate number at the merge. A clash is a mechanical conflict: renumber the later ADR (AGENTS.md,
   "Conflicts").
4. **Outside contributors.** An outside contributor says on the issue that they work on it, or opens a
   pull request. If the contributor does not answer a ping for one week, a maintainer can give the
   issue to another person. There is no bot and no check that fails. This is the rule of LLVM.
5. **Stale work.** The maintainer's tooling reports an issue that is In Progress for 5 days or more
   with no draft pull request. 5 days is the default threshold of the tooling. A human then decides
   what to do. There is no lease, no heartbeat and no
   sweeper.
6. **Sensitive paths.** `hack/claim.sh sensitive-paths` prints the CODEOWNERS patterns that the
   required reviewers of the `main` ruleset use. The ruleset depends on it, so it moves to its own
   small public script before `hack/claim.sh` goes. Its output does not change.
7. **The `claims` ruleset.** An organization admin deletes the `claims` ruleset on
   `refs/heads/claim/**` when the claim code is removed.

## Alternatives considered

- **Keep the refs and add a stale threshold.** A ref older than a threshold counts as free, as in
  `dnd-it/action-lock`. This fixes abandoned claims, but it keeps the script, the workflow and the
  check. The lock gives no value when one session dispatches all work. Rejected.
- **Leases with a heartbeat.** [0082](0082-work-claims-and-ready-queue.md) had them and
  [0104](0104-work-claims-reduced-to-the-lock.md) removed them: a lost heartbeat loop released live
  work, and a restart changed the holder. Rejected again.
- **A label as the claim.** A label such as `in-progress` is visible on GitHub but has no
  compare-and-set. It adds one more field that can disagree with the assignee and the board. Rejected.
- **A local lock in the maintainer's tooling.** This works on one machine, but cloud lanes on other
  hosts cannot see it. The coordinating session gives the issue number to each lane, so a lock is not
  necessary. Rejected.

## Prior art

- **OpenAI Symphony.** One orchestrator is "the only component that mutates scheduling state".
  Workers never claim. On a restart it rebuilds the state from the tracker. A stalled agent stops after
  a timeout. <https://github.com/openai/symphony/blob/main/SPEC.md>
- **Claude Code agent teams.** The lead assigns tasks, or a teammate takes the next unblocked task with
  a file lock. A listed limit: the task status can lag and a task can stay stuck.
  <https://code.claude.com/docs/en/agent-teams>
- **Kubernetes Prow.** `/assign` and `/unassign` set the assignee. There is no timeout in the code. A
  triager asks an idle owner to open a pull request or release the issue.
  <https://github.com/kubernetes-sigs/prow/blob/main/pkg/plugins/assign/assign.go>,
  <https://github.com/kubernetes/community/blob/master/contributors/guide/issue-triage.md>
- **Rust triagebot.** `@rustbot claim` assigns the issue; `release-assignment` releases it. There is
  no documented release on inactivity. <https://forge.rust-lang.org/triagebot/issue-assignment.html>
- **LLVM.** Assignment is not necessary: leave a comment or open a pull request. A maintainer can give
  the issue to another person after one week with no answer to a ping.
  <https://github.com/llvm/llvm-project/pull/139858>
- **dnd-it/action-lock.** A lock is a ref `refs/locks/<name>`; HTTP 422 means "held". It needed a
  stale threshold for dead locks. <https://github.com/dnd-it/action-lock>

## Consequences

- Positive: about 2,500 lines and one workflow go, with their CI runs and their failures on
  infrastructure.
- Positive: the state of work is in GitHub only (the board Status, the assignee and the pull
  requests), and all contributors can see it.
- Positive: outside contributors follow one short rule with no bot.
- Positive: an ADR number needs no step before the pull request.
- Negative: nothing on GitHub stops two lanes that take one issue. Cloud lanes depend on the single
  dispatcher: a lane that starts outside the coordinating session has no protection. A second human
  must agree with the maintainer on who dispatches.
- Negative: two ADRs in progress can get the same number before their pull requests exist; the later
  one renumbers at the merge.
- Negative: a draft pull request exists only after the first push, so the stale report can show an
  issue that a lane works on but did not push yet _(inferred)_.
- Follow-ups, in this order:
  1. The replacement dispatch in the maintainer's coordinating session (decision 1) and the stale
     report (decision 5).
  2. The `sensitive-paths` script (decision 6), with its CI step, its `hack/paths.rules` line and the
     ruleset setup in MAINTAINING.md.
  3. Contributor and maintainer text: CONTRIBUTING (decision 4), AGENTS.md, the PR template,
     `docs/adr/README.md` step 1 and `docs/adr/AGENTS.md` (decision 3: no reserved numbers),
     `docs/maintainers/agent-workflow.md`, `docs/maintainers/lane.md`, `docs/agents/subagent-brief.md`,
     `docs/agents/issue-tracker.md`, `docs/agents/triage-labels.md`, `docs/agents/domain.md`,
     `docs/agents/guards.md`, `.github/CODEOWNERS` (lines 7, 10 and 28), the comment in
     `hack/adr-index.sh` (line 6), the `pr_only` list in `hack/release-gate.sh` (lines 42 to 54) and the
     comments in `hack/ship.sh` (lines 26 and 28). A separate lane removes the guard hooks and their
     references in `docs/agents/guards.md` and `docs/maintainers/lane.md`.
  4. The claim checks in `hack/wt.sh`, `hack/pr-merge.sh` and `hack/cmd/worktidy`.
  5. `hack/claim.sh`, its test, `.github/workflows/claims.yml`, `hack/ci-merge-group-test.sh` (it
     checks the shape of `claims.yml`), their CI steps and `hack/paths.rules` lines, and
     `docs/dev/work-claims-setup.md`.
  6. An organization admin deletes the `claims` ruleset (decision 7).

## Open questions

None.

## Amendment 2026-12-07: the board field Agent replaces the label `agent-ok`

The maintainer decided on 2026-12-07 that agent approval moves from the issue label `agent-ok` to a field of the
board (project 1 of `stateracloud`). This changes the pick rule of decision 1 only.

1. **The field.** The board has a single-select field `Agent` with two options. `ok`: an agent lane may take the
   item. `human`: only the maintainer, or a session that the maintainer supervises, works on the item.
2. **The pick rule.** Decision 1 reads: the coordinating session picks only an item that is Ready, has Agent=`ok`,
   is in the current milestone, has no open "blocked by" link, has no open pull request with `Closes #N` and has no
   other assignee, in order of Priority, then age. An item with an empty Agent field or with Agent=`human` is never
   picked. All other parts of decision 1 stand.
3. **The label is retired.** Every open issue that had the label `agent-ok` has Agent=`ok`. The label is deleted
   after this change. Nothing reads it. A reference to `agent-ok` in an accepted ADR is history.
   0082, 0094 and 0137 each have a marker that points here; 0133 has its own amendment of the same date.
4. **Outside contributions.** [0137](0137-outside-contributions.md) decision 3 says that the maintainer adds the
   label to the rewritten issue. It now says that the maintainer sets Agent=`ok` on that issue. The original issue
   of the outside author never gets Agent=`ok`.
5. **Reason.** The board is the one place where work is planned, approved and picked. Priority, Status, milestone,
   blocking and Stage are all on the board. A reader sees the whole state of an item in one view. An approval that
   is kept outside the board, as a label on the issue, is easy to miss. The board view does not show a label by
   default. A person can read the board and not see that an item is not approved. A label can change without a
   board event. A field keeps the approval next to the other facts that the pick rule reads. The rule then reads
   all of them from one source.

## Upstream verification

Not applicable: this decision removes tooling. The prior art above was read on 2026-12-03.

## Links

- [0082](0082-work-claims-and-ready-queue.md), [0094](0094-work-claims-on-the-public-repository.md),
  [0104](0104-work-claims-reduced-to-the-lock.md): the claim ADRs.
- [0105](0105-merge-queue-route.md): the merge queue, where the `claim` check ran on `merge_group`.
- [0133](0133-work-items-and-board-rules.md): the board rules and who sets each Status.
- LLVM's rule for outside contributors: <https://github.com/llvm/llvm-project/pull/139858>
