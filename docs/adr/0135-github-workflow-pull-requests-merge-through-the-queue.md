---
status: proposed
date: 2026-12-03
area: engineering-process
tags: [ci, e2e, github]
amends: ["0102", "0105"]
relates: ["0111"]
---
# 0135. GitHub workflow pull requests merge through the queue

- Status: Proposed
- Date: 2026-12-03
- Area: engineering-process
- Tags: ci, e2e, github
- Amends: [0105](0105-merge-queue-route.md) decisions 1, 5 and 6, its "Exit conditions" line for `--admin`, and
  the split rule of its amendment of 2026-11-11 (#572); [0102](0102-merge-queue-runs-the-kind-e2e.md) decision 3
  and its amendment of 2026-11-10
- Relates to: [0111](0111-ci-requirements.md) (the merge queue build is the only e2e proof)
- Verification: the probes of 2026-12-03 (section "Verification"); acceptance waits for D2 and D3 to be live

## Context

ADR 0105 decision 6 keeps a required review on `.github/**`. The `main` ruleset carries it as a
`required_reviewers` entry of its `pull_request` rule: file pattern `.github/**`, team `maintainers`, 1
approval. The review exists because a pull request's own workflow files run on `pull_request` and
`merge_group`. Without it, a pull request could edit a workflow to drop or fake a check.

Koinon has one maintainer, and agents push with the maintainer's identity. GitHub does not let an author
approve their own pull request. Therefore nobody can approve a `.github/**` pull request. ADR 0105 decision 6
merges such a pull request with `hack/pr-merge.sh --admin` "(interim)".

An `--admin` merge skips the queue. The queue build is the only e2e proof (ADR 0105 decision 2, ADR 0111
"Stages"). So the admin route needs proofs of its own, and each proof added a rule:

- An e2e-relevant `.github/**` pull request must show a green kind e2e (`quickstart`) on its head. The
  maintainer adds the `e2e` label to get it (ADR 0105 decision 5).
- The `harnesses` job and `flavors` run only on the queue commit and on main. A `.github/**` pull request that
  also changes harness or flavor inputs cannot prove them on the admin route. `hack/pr-merge.sh --admin` refuses
  it, and the author must split it (ADR 0105, amendment of 2026-11-11, #572).

The research of 2026-12-03 (Prior art) found no other public project that forces this split. A heavy suite only
at the merge gate, with an on-demand run on the pull request, is common. Koinon's `e2e` label is that run.

ADR 0105 decision 6 also planned an exit: a pinned required workflow, so that a pull request cannot fake a
check. That plan alone does not solve the problem, because the required review still has no second human. The
probes of 2026-12-03 changed the design (section "Verification"):

- A ruleset bypass actor cannot put an unapproved pull request into the merge queue. So a bypass does not
  replace the review.
- The required-workflows rule works on an organization ruleset on the Team plan. It does not work on a
  repository ruleset.
- Agents now have their own identity, the GitHub App `procoduck-agents`. The maintainer can approve a pull
  request that the App authors.

## Decision

**Until this ADR is accepted, ADR 0105 decisions 5 and 6, the #572 split rule and `hack/pr-merge.sh --admin`
hold.**

1. **Every pull request merges through the merge queue, `.github/**` pull requests included.** The only
   exception is decision 5. The merge queue build stays the only e2e proof (ADR 0111; ADR 0105 decision 2 is
   unchanged). A `.github/**` pull request gets the same required checks, kind e2e rule, `harnesses` run and
   `flavors` run on the queue commit as every other pull request. No pull request must be split because it
   changes `.github/**` together with harness or flavor inputs.

2. **Agents author pull requests as `procoduck-agents[bot]`, and the maintainer approves them.** The App
   `procoduck-agents` is installed on every repository of the organization. It has write access to contents,
   pull requests and issues, and read access to actions, checks and metadata. It is on no bypass list. The
   `required_reviewers` entry on `.github/**` (team `maintainers`, 1 approval) stays, because the maintainer can
   now satisfy it. A contributor's `.github/**` pull request needs the same approval.

3. **An organization ruleset requires the e2e gate's workflow, pinned to main.** The workflow is
   `.github/workflows/e2e-kind.yml` of `stateracloud/koinon`, which produces `e2e result`. The rule runs main's
   copy of the file, not the pull request's copy. So no pull request can drop or fake that check. This is the
   pinned required workflow that ADR 0105 decision 6 planned as its exit.

4. **The App gets the workflows write permission only when decisions 2 and 3 are live.** Until then, an agent
   cannot push a change to `.github/workflows/`. The maintainer pushes such a change.

5. **`--admin` is only for the maintainer's own pull requests and for emergencies.** `hack/pr-merge.sh --admin`
   goes; `gh pr merge --admin` runs only behind `hack/pr-merge.sh --break-glass`. The break-glass rule of ADR
   0105 decision 5 applies: the owner approves, and the script opens a `break-glass` issue. The rule-suites
   report lists every `--admin` merge as a bypass. The route guard opens an issue for a push to main that has
   no queue run. With `pr-merge.sh --admin`, its PR-head e2e guard, its `flavors` guard and the split rule go.
   Urgent merges keep `--jump` (ADR 0105 decision 5).

### Out of scope

- The "everything on `ci.yml`" rule in `hack/paths.rules` stays. A later decision, from the runner cost, can
  change it.
- The tooling and docs change follows in a later pull request, after this ADR is accepted. It covers
  `hack/pr-merge.sh`, the route guard's "expected `--admin` merge" case, `MAINTAINING.md`,
  `docs/maintainers/`, `docs/dev/ci.md` and the comment in `hack/paths.rules`.
- This ADR changes no ruleset and no file under `.github/`. The maintainer makes the ruleset changes of
  decisions 2 and 3 and the App permission change of decision 4.

## Verification

Probes on 2026-12-03, in scratch repositories of the `stateracloud` organization:

- **Bypass and the queue.** A ruleset bypass actor tried to enqueue a pull request that had no approval. GitHub
  refused it: "At least 1 approving review is required". With auto-merge on, the pull request stayed `BLOCKED`.
  Only `gh pr merge --admin` merged it. That merge went directly to the branch and skipped both the review and
  the queue. Only the rule-suites API recorded it as a bypass.
- **Required workflows.** A repository ruleset with the `workflows` rule failed with HTTP 422 on the Team
  plan. An organization ruleset with the same rule succeeded (HTTP 201). The source repository must first share
  its Actions access with the organization.
- **Agent identity.** The App `procoduck-agents` exists with the permissions of decision 2 and no workflows
  or administration permission. Pull requests that it authors can get the maintainer's approval.

Acceptance needs two more facts: the organization ruleset of decision 3 is live, and one App pull request
that changes `.github/**` gets the maintainer's approval and merges through the queue with every required
check green.

## Prior art

From the research of 2026-12-03. A small model read the sources, so the points below are paraphrases, not
quotes.

- **Rust** ([dev guide, CI](https://rustc-dev-guide.rust-lang.org/tests/ci.html);
  [`ci.yml`](https://raw.githubusercontent.com/rust-lang/rust/master/.github/workflows/ci.yml)): a pull request
  runs a small `pr` job set. The full suite runs only on the bors `auto` build before the merge. To test a CI
  change, a developer starts a try build (`@bors try`) by hand. Or the developer copies an `auto` job into `pr`
  for a time.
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
  require an owner's approval. A community thread confirms that an author cannot approve their own pull request
  ([discussion 14866](https://github.com/orgs/community/discussions/14866)). The
  [ruleset rules](https://docs.github.com/en/repositories/configuring-branches-and-merges-in-your-repository/managing-rulesets/available-rules-for-rulesets)
  page does not say how a bypass actor and the merge queue interact. The probes answered it.
- **We differ:** no project found forces a split of `.github/**` changes from other changes. Koinon removes the
  split at its cause, the admin route.

## Alternatives considered

- **Keep the admin route of ADR 0105.** It works. But each `.github/**` pull request needs a PR-head e2e, and a
  mixed pull request must be split. Not chosen.
- **The ruleset bypass list satisfies the review.** The first draft of this ADR chose it. The probe showed that
  a bypass actor cannot enqueue an unapproved pull request. Not chosen.
- **Drop the `.github/**` required review.** It is simpler. But then only the maintainer's attention stops a
  pull request that edits a workflow to drop a check. Not chosen.
- **A pinned required workflow on a repository ruleset.** The Team plan refuses the rule there (HTTP 422). Not
  chosen; decision 3 uses an organization ruleset.

## Consequences

- Positive: one route to main for agent and contributor pull requests. The queue build proves `.github/**`
  changes as it proves every other change.
- Positive: no PR-head e2e for a `.github/**` pull request, and no forced split. The `e2e` label stays an
  optional early signal.
- Positive: a pull request cannot drop or fake `e2e result`, because main's copy of `e2e-kind.yml` produces it.
- Negative: the maintainer approves each agent `.github/**` pull request by hand. _(inferred)_
- Negative: the maintainer's own `.github/**` pull requests still skip the queue through `--break-glass`. The
  push to main then runs every job (ADR 0105 decision 8). _(inferred)_
- Follow-ups: the organization ruleset (decision 3), the App permission (decision 4), then the tooling and docs
  pull request (Out of scope).

## Open questions

None. The probes of 2026-12-03 answered the open question of the first draft.

## Upstream verification

See "Verification". The GitHub docs read in the research did not answer the bypass question; the probes did.

## Links

- [0105](0105-merge-queue-route.md) the merge queue route
- [0102](0102-merge-queue-runs-the-kind-e2e.md) the kind e2e on the queue commit
- [0111](0111-ci-requirements.md) CI requirements
- [0117](0117-simplified-technical-english.md) Simplified Technical English
