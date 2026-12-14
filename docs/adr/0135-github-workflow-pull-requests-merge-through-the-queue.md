---
status: accepted
date: 2026-12-03
area: engineering-process
tags: [ci, e2e, github]
amends: ["0102", "0105"]
relates: ["0111"]
---
# 0135. GitHub workflow pull requests merge through the queue

- Status: Accepted (procoduck, 2026-12-07)
- Date: 2026-12-03
- Area: engineering-process
- Tags: ci, e2e, github
- Amends: [0105](0105-merge-queue-route.md) decisions 1, 5 and 6, its "Exit conditions" line for `--admin`, and
  the split rule of its amendment of 2026-11-11 (#572); [0102](0102-merge-queue-runs-the-kind-e2e.md) decision 3
  and its amendment of 2026-11-10
- Relates to: [0111](0111-ci-requirements.md) (the merge queue build is the only e2e proof)
- Verification: the probes of 2026-12-03 (section "Verification"). Of the facts listed there, the organization rulesets (decisions 2 and 3) are live, and App-authored pull requests merged through the queue after the maintainer's approval (decisions 1 and 2). Decision 4, the negative probe and the pinned rule on `merge_group` are pending (see the note of 2026-12-07).

## Context

ADR 0105 decision 6 keeps a required review on `.github/**`. The `main` ruleset carries it as a
`required_reviewers` entry of its `pull_request` rule: file pattern `.github/**`, team `maintainers`, 1
approval. The review exists because a pull request's own workflow files run on `pull_request` and
`merge_group`. Without it, a pull request could edit a workflow to drop or fake a check.

Koinon has one maintainer, and agents push with the maintainer's identity. GitHub does not let an author
approve their own pull request. Therefore nobody can approve the maintainer's or an agent's `.github/**` pull
request. ADR 0105 decision 6 merges such a pull request with `hack/pr-merge.sh --admin` "(interim)".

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
   exception is decision 5. The merge queue build stays the only e2e proof (ADR 0111). ADR 0105 decision 2 is
   unchanged. A `.github/**` pull request gets the same required checks, kind e2e rule, `harnesses` run and
   `flavors` run on the queue commit as every other pull request. No pull request must be split because it
   changes `.github/**` together with harness or flavor inputs.

2. **Agents author pull requests as `procoduck-agents[bot]`, and the maintainer approves them.**
   - The App `procoduck-agents` is installed on every repository of the organization. It has write access to
     contents, pull requests and issues. It has read access to actions, checks and metadata. It is on no
     bypass list.
   - The required review applies only to the paths that can change what CI checks or who may approve:
     `.github/workflows/**`, `.github/actions/**` and the CODEOWNERS file (`CODEOWNERS`, `.github/CODEOWNERS` and
     `docs/CODEOWNERS`, the three places GitHub reads it). It is a `required_reviewers` entry with team
     `maintainers` and 1 approval. Other `.github` files (issue forms, the pull request template and so on)
     need no approval. A contributor's pull request on these paths needs the same approval.
   - An organization ruleset applies the same path list to the default branch of the organization's other
     repositories (maintainer decision, 2026-12-03).
   - Agent sessions hold only the App token (`sc auth`), never a maintainer token. Only the maintainer, by
     hand, approves a pull request or uses `--break-glass`.
   - The missing workflows permission stops the App from pushing a workflow file, not from merging one. A
     probe of 2026-12-03 showed this: the App merged a pull request by another author that changed a workflow.
     The required review on the paths above, with the App on no bypass list, is the guard against an agent
     merging a contributor's workflow change.

3. **An organization ruleset requires the e2e gate's workflow, pinned to main.** The workflow is
   `.github/workflows/e2e-kind.yml` of `stateracloud/koinon`, which produces `e2e result`. The ruleset targets
   the repository `stateracloud/koinon`, branch `main`. The rule runs main's copy of the file, not the pull
   request's copy. So a pull request cannot drop the check or replace its workflow. The e2e still runs the
   pull request's code. This is the pinned required workflow that ADR 0105 decision 6 planned as its exit.
   `stateracloud/koinon` shares its Actions access with the organization. Then the repositories of the
   `stateracloud` organization can use its workflows, and repositories outside it cannot.

4. **The App gets the workflows write permission only when decisions 2 and 3 are live.** Until then, an agent
   cannot push a change to `.github/workflows/`. The maintainer pushes such a change. When decision 4 is live,
   the maintainer's own workflow changes also go as App-authored pull requests. The maintainer approves them,
   and the queue merges them.

5. **`--admin`: until decision 4 is live, for the maintainer's own workflow pull requests; after that, for
   emergencies only.** `hack/pr-merge.sh --admin`
   goes. `gh pr merge --admin` runs only behind `hack/pr-merge.sh --break-glass`. The break-glass rule of ADR
   0105 decision 5 applies: the owner approves, and the script opens a `break-glass` issue. The rule-suites
   report lists every `--admin` merge as a bypass. The route guard opens an issue for a push to main that has
   no queue run. Urgent merges keep `--jump` (ADR 0105 decision 5).
   - Until decision 4 is live, the maintainer's own workflow pull request keeps the PR-head guards. It needs
     a green e2e and a `flavors` proof on its head. Each `--break-glass` use for it opens the `break-glass`
     issue, as expected.
   - When decision 4 is live, the PR-head guards and the split rule go.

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
  Only `gh pr merge --admin` merged it. That merge went directly to the branch. It skipped both the review and
  the queue. Only the rule-suites API recorded it as a bypass.
- **Required workflows.** A repository ruleset with the `workflows` rule failed with HTTP 422 on the Team
  plan. An organization ruleset with the same rule succeeded (HTTP 201). The source repository must first share
  its Actions access with the organization.
- **Agent identity.** The App `procoduck-agents` exists with the permissions of decision 2. It has no
  workflows or administration permission. Pull requests that it authors can get the maintainer's approval.
- **Merge without the workflows permission.** The App merged a pull request by another author that changed a
  workflow.

Acceptance needs these facts:

- The organization ruleset of decision 3 is live.
- The maintainer's token is out of the agents' reach on the Mac. `gh` and `git` run as the App through
  `sc auth`.
- One App pull request that changes `.github/**` gets the maintainer's approval. It merges through the queue
  with every required check green.
- A negative probe, as ADR 0105 decision 6 required. An App pull request edits `e2e-kind.yml`, or adds a job
  named `e2e result` to `ci.yml`. The pinned rule still runs main's copy.
- The pinned rule reports on `merge_group`, and the queue waits for it.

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
- **Drop the required review on workflow paths.** It is simpler. But then nothing stops an agent from merging a
  contributor's workflow change. Not chosen.
- **A pinned required workflow on a repository ruleset.** The Team plan refuses the rule there (HTTP 422). Not
  chosen. Decision 3 uses an organization ruleset.

## Consequences

- Positive: one route to main for agent and contributor pull requests. The queue build proves `.github/**`
  changes as it proves every other change.
- Positive: no PR-head e2e for a `.github/**` pull request, and no forced split. The `e2e` label stays an
  optional early signal.
- Positive: a pull request cannot drop the `e2e result` check or replace its workflow. The e2e still runs the
  pull request's code.
- Positive: issue forms and the pull request template need no approval. _(inferred)_
- Negative: the missing workflows permission stops the App from pushing a workflow file, not from merging one.
  The required review on the workflow paths, with the App on no bypass list, is the guard.
- Negative: the maintainer approves each agent workflow pull request by hand. _(inferred)_
- Negative: workflows still run `hack/` scripts from the pull request's checkout, and those scripts need no
  approval. This was true before this ADR (ADR 0105). The e2e rule files come from the base branch.
- Negative: until decision 4 is live, the maintainer's own workflow pull requests skip the queue through
  `--break-glass`. They keep the PR-head guards. The push to main then runs every job (ADR 0105 decision 8).
  _(inferred)_
- Follow-ups: the organization ruleset (decision 3), `sc auth` for agent sessions, the App permission (decision
  4), then the tooling and docs pull request (Out of scope).

## Open questions

None. The probes of 2026-12-03 answered the open question of the first draft.

## Upstream verification

See "Verification". The GitHub docs read in the research did not answer the bypass question. The probes did.

## Links

- [0105](0105-merge-queue-route.md) the merge queue route
- [0102](0102-merge-queue-runs-the-kind-e2e.md) the kind e2e on the queue commit
- [0111](0111-ci-requirements.md) CI requirements
- [0117](0117-simplified-technical-english.md) Simplified Technical English

## Note (2026-12-07): agent identity and approval today

The Context says "agents push with the maintainer's identity". That was true when this ADR was proposed. Today
agents push and author pull requests as the GitHub App `procoduck-agents[bot]`, through `sc auth`; the
maintainer pushes the branch of a workflow change. The maintainer approves a workflow pull request with the
maintainer's own account, and it merges through the merge queue. The organization rulesets of decisions 2 and 3 are live.

The repository ruleset `main` (its ID is not recorded here) had a `required_reviewers` entry on all `.github/**`. The maintainer
narrowed it on 2026-12-07 (the entry list is now empty). Only the organization ruleset requires the review, on
the paths of decision 2. So decision 2 is live. Decisions 1 and 2 hold for App-authored pull requests: they
merged through the queue after the maintainer's approval. Decision 4 is not shown to be live: the maintainer's own account
pushed the workflow branches of #1709 and #1727, and the App's workflows permission is not shown.

Pending verification: decision 4 (the App pushes a workflow change), the negative probe (an App pull request that
edits `e2e-kind.yml` or adds a job named `e2e result` stays blocked), and the pinned rule reporting on
`merge_group` with the queue waiting for it.

## Correction (2026-12-14, #1902): a ruleset ID removed

The ID of the repository ruleset that this ADR named is replaced by a placeholder. It is a lab detail that a reader does not need. No decision changes.
