---
status: proposed
date: 2026-12-03
area: engineering-process
tags: [ci, e2e, github]
amends: ["0105"]
relates: ["0102", "0111"]
---
# 0135. GitHub workflow pull requests merge through the queue

- Status: Proposed
- Date: 2026-12-03
- Area: engineering-process
- Tags: ci, e2e, github
- Amends: [0105](0105-merge-queue-route.md) decisions 1, 5 and 6, and the split rule of its amendment of
  2026-11-11 (#572)
- Relates to: [0102](0102-merge-queue-runs-the-kind-e2e.md) (the kind e2e on the queue commit),
  [0111](0111-ci-requirements.md) (the merge queue build is the only e2e proof)
- Verification: pending, see decision 4

## Context

ADR 0105 decision 6 keeps the code-owner approval on `.github/**`. A pull request's own workflow files run on
`pull_request` and `merge_group`, so a pull request that edits a workflow can drop a check. The approval stops
that. Koinon has one maintainer. GitHub does not let an author approve his own pull request. Therefore nobody can
approve the maintainer's own `.github/**` pull request, and decision 6 merges it with `--admin` "(interim)".

An `--admin` merge skips the queue. The queue build is the only e2e proof (ADR 0105 decision 2, ADR 0111
"Stages"). So the admin route needs its own proofs, and each proof added a rule:

- An e2e-relevant `.github/**` pull request must show a green kind e2e (`quickstart`) on its head. The maintainer
  adds the `e2e` label to get it (ADR 0105 decision 5).
- The `harnesses` job and `flavors` run only on the queue commit and on main. A `.github/**` pull request that also
  changes harness or flavor inputs cannot prove them on the admin route. `hack/pr-merge.sh --admin` refuses it,
  and the author must split it (ADR 0105, amendment of 2026-11-11, #572).

The research of 2026-12-03 (Prior art) found no other public project that forces this split. The pressure comes
from Koinon's own setup: the code-owner rule on `.github/**`, the queue, and one maintainer. A heavy suite only at
the merge gate, with an on-demand run on the pull request, is common. Koinon's `e2e` label is that on-demand run.

## Decision

1. **Every pull request merges through the merge queue, `.github/**` pull requests included.** The merge
   queue build stays the only e2e proof (ADR 0111, ADR 0105 decision 2 unchanged). A `.github/**` pull request
   gets the same required checks, the same kind e2e rule and the same `harnesses` and `flavors` runs on the
   queue commit as every other pull request.

2. **The maintainer's own `.github/**` pull request satisfies the review rule through the ruleset bypass
   list, not through `--admin`.** The bypass actor is the organization admin role. The bypass applies to the
   pull-request review rule only. It does not apply to the required checks or to the merge queue. A
   contributor's `.github/**` pull request keeps the code-owner approval. So ADR 0105's guard against a pull
   request that edits a workflow to drop a check holds for every author except the maintainer. The
   maintainer is the code owner, so the approval adds no guard to his own pull requests.

3. **`--admin` is break glass only.** It follows the break-glass rule of ADR 0105 decision 5: only the owner
   approves it, it opens a `break-glass` issue, and the route guard reports every bypass. There is no
   `.github/**` admin route. There is no PR-head e2e proof and no PR-head harness proof for such a route. No
   pull request must be split because it changes `.github/**` together with harness or flavor inputs. Urgent
   merges keep `--jump` (ADR 0105 decision 5).

4. **Verification before acceptance.** This ADR stays proposed until one test passes: a throwaway pull request
   that changes only a comment in a workflow enters the queue and merges, with every required check green,
   under the new ruleset. The maintainer makes the ruleset change; this ADR does not make it.
   **If GitHub cannot scope the bypass to the review rule only, this ADR stays proposed.** The maintainer then
   decides between two options: drop the `.github/**` code-owner rule, or keep the admin route of ADR 0105.

### Out of scope

- The "everything on `ci.yml`" rule in `hack/paths.rules` stays. A later decision, from the runner cost,
  can change it.
- Tooling changes follow in a later pull request, after this ADR is accepted: the admin-route gates of
  `hack/pr-merge.sh` (the `.github/**` check, the e2e and `flavors` guards, exit 9 and 10), the route guard's
  "expected `--admin` merge" case, and the docs that name the admin route (`MAINTAINING.md`,
  `docs/maintainers/`, `docs/dev/ci.md`, the comment in `hack/paths.rules`).
- No ruleset and no file under `.github/` changes with this ADR.

## Prior art

From the research of 2026-12-03. A small model read the sources, so the points below are paraphrases, not
quotes.

- **Rust** ([dev guide, CI](https://rustc-dev-guide.rust-lang.org/tests/ci.html);
  [`ci.yml`](https://raw.githubusercontent.com/rust-lang/rust/master/.github/workflows/ci.yml)): a pull request
  runs a small `pr` job set. The full suite runs only on the bors `auto` build before the merge. To test a CI
  change, a developer starts a try build (`@bors try`) by hand, or copies an `auto` job into `pr` for a time.
- **Chromium CQ** ([cq.md](https://chromium.googlesource.com/chromium/src/+/main/docs/infra/cq.md)): a dry run
  runs the same tests as a full run and does not submit. CI builders catch what a filtered try builder skips.
- **Go** ([contribute](https://go.dev/doc/contribute)): maintainers start trybots, which run the full suite,
  before submit. The guide has no special rule for CI changes.
- **Kubernetes Prow** ([jobs](https://docs.prow.k8s.io/docs/jobs/)): presubmits filter by path, and a comment
  can start a filtered-out job. A change to the job config gets a targeted config check.
- **Projects on the GitHub merge queue** (Servo, Bevy, nixpkgs): every job runs on every event. None of their
  workflow files has a special rule for `.github` changes.
- **GitHub docs.** The [merge queue](https://docs.github.com/en/repositories/configuring-branches-and-merges-in-your-repository/configuring-pull-request-merges/managing-a-merge-queue)
  needs each required check to report on `merge_group`.
  [Code owners](https://docs.github.com/en/repositories/managing-your-repositorys-settings-and-features/customizing-your-repository/about-code-owners)
  require an owner's approval. A community thread confirms that an author cannot approve his own pull request
  ([discussion 14866](https://github.com/orgs/community/discussions/14866)). The
  [ruleset rules](https://docs.github.com/en/repositories/configuring-branches-and-merges-in-your-repository/managing-rulesets/available-rules-for-rulesets)
  page does not say whether a bypass actor can bypass one rule and not the merge queue. Decision 4 tests it.
- **We differ:** no project found forces a split of `.github/**` changes from other changes. Koinon removes the
  split at its cause, the admin route.

## Alternatives considered

- **Keep the admin route of ADR 0105.** It works, but each `.github/**` pull request needs a PR-head e2e, and a
  mixed pull request must be split. It is a fallback of decision 4. Not chosen.
- **Drop the `.github/**` code-owner rule.** It is simpler: no bypass is needed. But then only the
  maintainer's review stops a contributor's pull request that edits a workflow to drop a check. It is the
  other fallback of decision 4. Not chosen first.
- **A bot account or a GitHub App that approves.** ADR 0105 decision 6 already rejected a machine account. A
  bot that approves is also a path for anyone who can edit a workflow. _(reconstructed)_ Not chosen.
- **A pinned required workflow** (the exit condition of ADR 0105 decision 6). It stops a pull request from
  faking a check, but it does not remove the code-owner approval that the maintainer cannot give.
  _(reconstructed)_ Not chosen as the fix for this problem.

## Consequences

- Positive: one route to main for every pull request. The queue build proves `.github/**` changes as it
  proves every other change.
- Positive: no PR-head e2e for a `.github/**` pull request, and no forced split. The `e2e` label stays an
  optional early signal.
- Positive: `--admin` is rare. Each `--admin` merge is a break-glass event to explain.
- Negative: the maintainer's own `.github/**` pull request has no second review. That was already true on the
  admin route. _(inferred)_
- Negative: the overnight report reads the rule-suites API for bypasses. A queue merge that used the review
  bypass can show there as a bypass. The tooling change must tell it from a break-glass merge. _(inferred)_
- Follow-ups: the ruleset change and the throwaway pull request (decision 4), then the tooling and docs pull
  request (Out of scope).

## Open questions

- Can a ruleset bypass actor bypass the review rule only, so that the merge queue and the required checks still
  apply? Decision 4 answers it. An issue tracks it when the maintainer starts the test.

## Upstream verification

Pending. Decision 4 is the check. The GitHub docs read in the research do not answer the question.

## Links

- [0105](0105-merge-queue-route.md) the merge queue route
- [0111](0111-ci-requirements.md) CI requirements
- [0102](0102-merge-queue-runs-the-kind-e2e.md) the kind e2e on the queue commit
- [0117](0117-simplified-technical-english.md) Simplified Technical English
