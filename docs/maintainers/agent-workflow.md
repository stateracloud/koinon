<!-- SPDX-License-Identifier: Apache-2.0 -->

# Maintainer workflow for agents

**Maintainers only.** This is how the maintainers and their agents take, ship, merge and release
work: claims, lanes, the merge queue and the release gate. Contributors do not need any of
it; [AGENTS.md](../../AGENTS.md) and [CONTRIBUTING.md](../../CONTRIBUTING.md) hold everything a
contribution needs. Agents working for a maintainer read AGENTS.md first, then this file. The rules
here moved out of AGENTS.md in issue 842; they are unchanged.

## Commands

- The maintainer scripts and the repository and board settings they read (`KOINON_REPO`,
  `KOINON_BOARD`; a fork cloned alone needs none): [hack/README.md](../../hack/README.md).
- Claims: `hack/claim.sh help`; `hack/claim_test.sh` (offline).
- Ship a branch with the maintainer's tooling, or with the plain steps of
  [CONTRIBUTING.md](../../CONTRIBUTING.md#make-a-change) (`make hooks` once, `git commit -s`, `git push`,
  `gh pr create`). CI checks the sign-off, the blob size and gitleaks on every pull request. Wait on a
  PR with `hack/pr-wait.sh` (in the background) and merge it with `hack/pr-merge.sh <PR>` (refuses a
  draft, reads every required context on the head); read why CI failed with `hack/ci-fail.sh <PR>`.
  Worktrees: `git worktree add`; the maintainer's tooling makes and cleans the lane worktrees.
- Mark the PR ready (`gh pr ready`) before you wait on it with
  `hack/pr-wait.sh`: a draft runs nothing in CI (its `go` and `web` report "draft: not run") and its
  green is not merge evidence.
- `hack/e2e-docker.sh` (the kind e2e on your local Docker) is dev feedback, not merge evidence:
  [testing layers](../dev/ci.md#testing-layers).
- When main's kind e2e goes red, fix forward within 2 hours or revert the merge (`go tool releasegate bisect`
  opens an `e2e-regression` issue). RC and release tags are cut only from a commit whose `quickstart`
  job succeeded (`go tool releasegate gate` checks it).

## Picking up work

Claim an issue before you work on it. The lock is the ref `claim/<N>` (ADR 0082, reduced by ADR
0104): creating it is a compare-and-set, so two lanes cannot hold one issue. A claim has no lease and
no heartbeat; it is held until a pull request that closes the issue merges, or you release it. Use
`hack/claim.sh` (gh and jq only). The holder is `<login>#<lane>`, so a restarted session keeps
its claims; the default lane is `main`.

1. `hack/claim.sh next` (or `next --label start-here`): Ready, board field Agent=`ok`, current-milestone,
   unblocked issues that nobody holds, by Priority then age. A human sets Ready on an Epic or a
   Feature; an agent may set Ready on a leaf under an approved parent ([ADR
   0133](../adr/0133-work-items-and-board-rules.md)). Never start an issue that is not listed unless
   your human names it. Then the overlap check (below).
2. `hack/claim.sh take <N>` (exit 2: pick another issue). One claim per lane; the per-human cap is
   off while one human works on the repository (ADR 0104 amendment); a PR that closes several issues
   takes them together, `take N M` (all or nothing). It assigns your human.
3. Push `<type>/<N>-<slug>` and open a draft PR with `Closes #N` (the board's built-in workflow moves
   the issue to In Progress). New work you discover becomes a Backlog issue; do not start it.
4. Finish: mark the PR ready, set the issue to In Review (ADR 0133), and merge it (see
   [Merging](#merging)). Set In Review before any auto-merge or `hack/pr-merge.sh`
   call, so that the merge queue cannot start first. The merge releases the claim
   (`claims.yml`); a PR closed without a merge needs `hack/claim.sh release-pr <PR>`. When a PR
   closes without a merge, set its issue back to Ready (a leaf under an approved parent), so that the
   issue can be picked again. Never delete a claim branch.
5. Stop early: `hack/claim.sh release <N> --note "<state, branch, next step>"` (keep the branch and
   draft PR), or `hack/claim.sh block <N> <M>` when another issue blocks it. Exit 3 means the claim
   is not yours (another lane: `--lane L`, or `--force` for your own other lane; another human: ask
   them).

`claim.sh next` shows the current milestone only. For another milestone set `KOINON_CLAIM_MILESTONE=<title>`
before you say that nothing is Ready.

The overlap check (`hack/claim.sh show <N>`) also applies to a PR you fix or merge, even one your human names.

Other rules:

- A branch is merged with `origin/main` only when GitHub reports a conflict (`hack/pr-wait.sh` exit 4,
  or the merge queue drops the entry, exit 8). There is no updater bot and no `needs-update` label.
  For a `--break-glass` merge, merge `origin/main` and wait for green first (it skips the queue, which
  would have tested on main's tip).
- Releases: either human's agents may push `-rc` tags on a green main; final `vX.Y.Z` tags stay
  procoduck's. Tags are immutable by ruleset: fix a bad tag with the next rc
  (`docs/dev/releasing.md`).
- Copilot coding agent pull requests are opened or adopted by a human.

## Several agents in one session (lanes)

The step-by-step procedure of one lane (implement, gates, one review, at most 2 fix rounds, hand
back) is in [lane.md](lane.md), with the "prior art first" rule and the PR "Prior art" section.

A session that runs agents in parallel gives each one a lane: the parent takes the claim with
`hack/claim.sh take N --lane L`, creates the lane's worktree (`git worktree add`), and hands the
agent the issue, the worktree and `docs/agents/subagent-brief.md`. One issue per lane. Pick the model
from the brief's "Which model" section. The parent ships and releases; agents never
call `claim.sh`. `hack/claim.sh mine` lists your claims with their lanes. Two sessions in one lane
are one holder; the lock does not separate them. Each session that runs at the same time as another
one uses its own `--lane`. Each lane tests its own worktree: `hack/e2e-docker.sh` tests the
checkout it is run from, so run it from the lane's worktree.

**Clean-up.** Remove a finished worktree with `git worktree remove <path>` after its pull request
merges, and delete its local branch with `git branch -d`. The maintainer's tooling does this for the
lanes; it keeps a worktree that has a live claim, a process in it, or changes that are not pushed.

## Working alongside another human

One human works on the repository today (ADR 0104); these rules hold when a second one joins. The
rules that hold for every branch (merge `main`, never rebase; dependency bumps; golden files;
conflict classes; when to stop and ask) are in
[AGENTS.md, Branches and pull requests](../../AGENTS.md#branches-and-pull-requests); proto, ADR and
migration numbers are in the AGENTS.md of their folders (`api/proto/`, `docs/adr/`, `internal/db/`). Before you
start, after `take`:

- **Overlap check.** It also applies to a PR you fix or merge, even one your human names
  (`hack/claim.sh show <N>` first). `gh pr list --state open --json number,author,headRefName,files`
  and the claim refs (`gh api repos/{owner}/{repo}/git/matching-refs/heads/claim/`; one claim:
  `hack/claim.sh show <N>`). If an open PR or another human's claim touches the same files with the
  same behaviour, run `hack/claim.sh block <N> <M>` or ask your human. If it only appends to a shared
  list or adds a sibling file (a new ADR, test, migration, chart assertion), proceed and say so in
  the PR.
- **Conflict classes** (mechanical, append-site, semantic) are in AGENTS.md. Semantic (the same
  function or behaviour) with the other human's open or last-7-days work: stop, comment on both PRs,
  ask your human.
- **ADR numbers:** reserve first with `hack/claim.sh adr` (prints `NNNN`), then write the file.
- **Stop and ask your human** when the change touches a sensitive path the other human owns
  (`.github/CODEOWNERS`; either human approves the other's PR there), or you would change a public
  API or data model another open PR also changes (the latter holds for every branch: AGENTS.md).
- **Keep branches under a day.** Split the issue and release the rest instead of holding a claim for
  days.

## Merging

The only merge method is a merge commit through the merge queue, and `hack/pr-merge.sh <PR>` does
it. A PR by an outside author (every author except `procoduck`, `procoduck-agents[bot]` and
`dependabot[bot]`) is enqueued only after a maintainer approves it, on every path ([ADR
0137](../adr/0137-outside-contributions.md) decision 1). The script refuses a draft, runs `hack/pr-wait.sh --checks`, reads every required context on the head,
then enqueues and comments on the PR. It takes and releases no claim (the push to main releases it: `claims.yml`,
`release-merged`); it warns when an issue the PR closes is claimed by another lane or login (#961). Do not hand-write the wait or the merge. `--jump` enqueues at
the front. A `.github/**` PR goes through the queue too (ADR 0135 decision 1); the `--admin` option is gone.
`--break-glass "<reason>" --approved-at <time>` is for an emergency the owner approved, and, until ADR 0135
decision 4 is live, for the maintainer's own workflow PR (an e2e-relevant one needs a green `quickstart` on
its head, and the #572 split rule holds); it opens a `break-glass` issue.
Details: `docs/dev/ci.md#merging`.

The issue tracker and the triage labels the claims work from: `docs/agents/issue-tracker.md` and
`docs/agents/triage-labels.md` (linked from AGENTS.md, Agent skills).
