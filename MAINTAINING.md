# Maintaining Koinon

This file is the public contract for how a maintainer merges, releases and keeps `main` protected.
Each rule stands without a script. Where a script in `hack/` does the steps, this file names it, but
you can do every step by hand with `git`, `gh` and the GitHub web UI. Who the maintainers are and how
to become one: [MAINTAINERS.md](MAINTAINERS.md). How to contribute: [CONTRIBUTING.md](CONTRIBUTING.md).

The model is git.git's
[Documentation/howto/maintain-git](https://github.com/git/git/blob/master/Documentation/howto/maintain-git.adoc):
the process is public, even when a maintainer's own tools are not.

## Who may merge

- A maintainer or the project lead merges ([MAINTAINERS.md](MAINTAINERS.md#roles)). A reviewer
  approves in an area but does not merge.
- A contributor needs nothing from the maintainers' setup. The pull request needs a sign-off on each
  commit, green required checks and resolved review threads ([CONTRIBUTING.md](CONTRIBUTING.md)).

## How main is protected

The `main` ruleset applies to the default branch. The repository settings hold it, not the code. Its
rules today:

| Rule | Value |
| --- | --- |
| Pull request | Required. Merge method: merge commit only (squash and rebase are off). |
| Review threads | Every review thread must be resolved. |
| Approvals | 0 in general. One approval from the `maintainers` team for a change to `.github/**`. GitHub does not count the author, so the other maintainer approves. |
| Required checks | The list in [`hack/ci-required.txt`](hack/ci-required.txt). Strict "up to date" is off: the merge queue tests on main's tip. |
| Merge queue | On. Merge method `MERGE`, all entries green (`ALLGREEN`), up to 5 entries built and 1 merged at a time, 60 minutes check timeout. |
| Force-push, deletion | Blocked. |
| Bypass | Organization admins, through a pull request only (no direct push). |

`hack/ci-required.txt` is the source of truth for the required checks; the ruleset mirrors it. A
change to the list and the matching ruleset change go together. `hack/ci-required-test.sh --ruleset`
shows the difference between the file and the live ruleset. Change the ruleset only from a
maintainer's own session with `gh api` or the settings page, after you save a copy of the old ruleset.
Never change it from a pull request. The first setup is in
[docs/dev/work-claims-setup.md](docs/dev/work-claims-setup.md#5-ruleset-main).

## Required checks and a red check

- A check that does not apply to a change reports success (a skipped job). A missing check blocks the
  merge. Every required check must report on each pull request, each push to `main` and each merge
  queue build ([docs/dev/ci.md](docs/dev/ci.md#required-status-checks)).
- `harnesses` runs only in the merge queue and on `main`. On a pull request it reports a skip.
- A draft pull request runs no CI. Its green is not evidence. Mark it ready to run CI
  ([ADR 0105](docs/adr/0105-merge-queue-route.md) decision 7).
- A red required check stops the merge. Do not re-run a red check until it goes green by chance. Find
  the cause first. An advisory check (listed `advisory` in `hack/ci-required.txt`) informs only.
- A red `main`: fix forward within 2 hours, or revert the merge. A maintainer other than the author may
  revert. Do not cut a release from a red commit
  ([docs/dev/releasing.md](docs/dev/releasing.md#stand-ins-for-owner-only-steps)).

## Merging

The merge queue is the one route to `main` ([ADR 0105](docs/adr/0105-merge-queue-route.md)). The
queue builds main's tip plus the pull request, runs every required check on that commit and merges
only that commit. The queue's kind e2e (`quickstart`) is the only e2e proof.

### The normal route

1. Make sure that the pull request is open and not a draft.
2. Read every required check on the head commit. Each must be success or skipped.
3. Make sure that every review thread is resolved. Read each bot finding, reply (`fixed in <sha>`, or
   why it does not apply), then resolve it ([docs/dev/ci.md](docs/dev/ci.md#review-threads-187)).
4. Make sure that the head you read is still the head of the branch.
5. Add the pull request to the queue: `gh pr merge <PR> --merge --auto`, or "Merge when ready" on the
   pull request page.
6. If the queue ejects the entry, read the failed check, fix it, and enqueue again.

`hack/pr-merge.sh <PR>` does these steps. It also pins the merge to the head SHA that it read.

- **Urgent:** to put the entry at the front of the queue (for a red `main` or a security fix, not for
  "slow"), use the GraphQL `enqueuePullRequest` mutation with `jump: true`. `hack/pr-merge.sh --jump`
  does this. The queue still tests the change on main's tip.
- **Force the queue e2e:** add the `e2e` label before you enqueue. The queue reads the label when it
  builds the entry.

### The `.github/**` route

A workflow file runs from the pull request, so a change to `.github/**` keeps the approval of the
`maintainers` team. When the other maintainer approves, use the normal route. When no other
maintainer can approve, an organization admin merges with admin rights
(`gh pr merge <PR> --admin --merge`). This skips the queue, so these conditions apply (fail closed):

- The pull request changes at least one path under `.github/`. Use the queue for all other changes.
- The required checks are green on the head, and every review thread is resolved.
- If the change needs the e2e (the base branch's `hack/needs-e2e.sh` says yes, or cannot say), the
  head needs a green `quickstart` of its own. Add the `e2e` label to run it.
- If the change has real harness inputs (not only CI plumbing), the head needs a real `harnesses`
  success. A pull request cannot get one, so split it: the harness change goes through the queue.

`hack/pr-merge.sh --admin` checks these conditions. This route is temporary. Its exit condition is a
pinned required workflow ([ADR 0105](docs/adr/0105-merge-queue-route.md) decision 6).

### Break glass

Break glass is only for a queue that cannot merge anything (GitHub's queue or the hosted runners are
down, or every entry fails for a cause outside the pull request). It is never for "slow" or "flaky".
The project lead approves it. Merge with admin rights, then open an issue with the `break-glass`
label that records the SHA, the reason, the approver and the checks that did not run.
`hack/pr-merge.sh --break-glass "<reason>" --approved-at <time>` does both steps.

### Checks after the merge

On each push to `main`, the route guard (`.github/workflows/route-guard.yml`, `hack/route-guard.sh`)
looks for a merge queue build of the pushed tree. If there is none, and the commit is not an expected
`.github/**` admin merge with green checks, it opens a `break-glass` issue. It never turns `main` red.
GitHub also records each bypass of the ruleset (the rule-suites API). Read that record to find a
bypass that a tool did not report.

## Releasing

A release is a Git tag. The full procedure is
[docs/dev/releasing.md](docs/dev/releasing.md). Versioning and artifacts:
[ADR 0027](docs/adr/0027-repo-and-versioning.md). The release gate:
[ADR 0085](docs/adr/0085-upgrade-compatibility-and-recovery-policy.md) decision 1 and
[ADR 0109](docs/adr/0109-automated-restore-drill.md).

1. Find the newest commit on `main` whose required checks are green. Write down its SHA.
2. Tag that SHA, not the tip of `main`, and push the tag: `vX.Y.Z-rc.N` for a release candidate,
   `vX.Y.Z` for a final release.
3. The `release` workflow runs. Its `gate` job (`hack/release-gate.sh`) refuses the release unless:
   the tag is a SemVer release tag; the commit is on `main`; every required check of the tagged
   commit's `hack/ci-required.txt` is green on the commit or on its merge queue build; the kind
   `quickstart` succeeded on the commit; and the tag's own restore drill passed. A final tag allows no
   known gap in the drill. The gate fails closed when it cannot read a result.
4. Check that every job succeeded. Read the draft release notes and add the "Upgrading from vX.Y"
   section. Publishing the draft is the only manual step.
5. If a run fails, re-run the failed jobs. Never move a published tag: cut `rc.N+1`.

Who may tag (tag rulesets on `refs/tags/v*`):

- A repository admin creates an `-rc` tag.
- Only an organization admin creates a final `vX.Y.Z` tag.
- Nobody updates or deletes a release tag.

The steps that only one person can do today, and their stand-ins, are in
[docs/dev/releasing.md](docs/dev/releasing.md#stand-ins-for-owner-only-steps).

## Decisions behind this file

- [ADR 0105](docs/adr/0105-merge-queue-route.md): the merge queue is the one route; the `.github/**`
  admin route; break glass; the route guard.
- [ADR 0094](docs/adr/0094-work-claims-on-the-public-repository.md) decision 4: the merge queue
  replaces strict "up to date" checks.
- [ADR 0027](docs/adr/0027-repo-and-versioning.md),
  [ADR 0085](docs/adr/0085-upgrade-compatibility-and-recovery-policy.md),
  [ADR 0109](docs/adr/0109-automated-restore-drill.md): versions, the release gate and the restore drill.
- [ADR 0117](docs/adr/0117-simplified-technical-english.md): public text is Simplified Technical English.
