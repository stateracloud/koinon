---
status: accepted
date: 2026-12-03
area: engineering-process
tags: [github, roadmap, tooling]
amends: ["0082", "0104", "0137"]
relates: ["0094", "0105"]
---
# 0133. Work items and board rules

- Status: Accepted (procoduck, 2026-12-03: PR #1650 and #1652 merged); amended 2026-12-07 and 2026-12-09 (below)
- Date: 2026-12-03
- Area: engineering-process
- Tags: github, roadmap, tooling
- Amends: [0082](0082-work-claims-and-ready-queue.md) (decision 4: who sets Ready);
  [0104](0104-work-claims-reduced-to-the-lock.md) (decision 5 and "Board Status": agents set Ready on a leaf and In
  Review); [0137](0137-outside-contributions.md) (decision 3: the rewritten issue of an outside author gets
  Agent=`ok` at once; amendment of 2026-12-09)
- Relates to: [0094](0094-work-claims-on-the-public-repository.md), [0105](0105-merge-queue-route.md)

## Context

The Koinon board is the organization project https://github.com/orgs/stateracloud/projects/1. On 2026-12-03 it had
these properties (read-only `gh` and GraphQL calls):

- 1845 items: 1274 issues and 571 pull requests. 99 items were open. 1737 items were Done, and no item was
  archived. No auto-archive rule was on.
- 1194 items came from `stateracloud/koinon`, 649 from the old private repository (it is archived)
  and 2 from `stateracloud/koinon-docs`.
- Fields: Status (Backlog, Ready, In Progress, In Review, Done), Stage, Lane and Priority (P0 to P3). Stage, Lane and
  Priority were not set on about 77% of the open items.
- The type of an issue came from six `type:` labels (`bug`, `chore`, `epic`, `feature`, `refactor`, `spike`). The
  organization has the issue types Task, Bug and Feature, but only 10 issues used them.
- Sub-issues were in wide use: 273 items had a parent and 45 had sub-issues.
- The views Lanes and Stages did not group by their field, and the view Blocked did not filter blocked items.
- The built-in workflows that were on: auto-add, auto-add sub-issues, item added, item closed (Done), pull request
  linked to issue (In Progress) and pull request merged (Done).
- Milestones: v0.1, v0.2, v0.3 and Public release. None had a due date.

What the repository did with the board on that date:

- No script wrote a board field. `hack/board.sh` and `hack/claim.sh next` read the board. `hack/ship.sh` added each
  pull request (not the issue) to the board with `gh project item-add`. The built-in workflows set In Progress and
  Done. People made all other changes in the GitHub UI.
- Nothing set In Review ([0104](0104-work-claims-reduced-to-the-lock.md), "Board Status").
- The rule "only humans move items to Ready" was in [0082](0082-work-claims-and-ready-queue.md) decision 4, in
  `AGENTS.md`, `docs/agents/issue-tracker.md`, `docs/agents/triage-labels.md`, `docs/maintainers/agent-workflow.md`
  and `docs/dev/work-claims-setup.md`. In practice, the maintainer often told an agent to judge new issues and set
  them Ready. The written rule and the practice did not agree.
- The word "lane" had two meanings: the board field Lane (a part of the code) and a work session (`--lane L`, the
  holder `<login>#<lane>` of [0104](0104-work-claims-reduced-to-the-lock.md)).
- Nothing checked the rules of the queue. For example, nothing stopped an epic in Ready, a Ready issue without a
  milestone, or a Ready issue with an open blocker.

## Decision

1. **Work-item levels are GitHub issue types.** There are three levels:

   | Level | Issue types | What it is | Size | Claimable |
   |---|---|---|---|---|
   | Epic | Epic | One release goal or one Track outcome | several weeks | no |
   | Feature | Feature | A capability that a user can see or use | one to five pull requests | no |
   | Leaf | Task, Bug, Chore, Spike | One pull request, one agent session | one pull request | yes |
   _(Changed 2026-12-07: an Epic stays "no". A Feature is picked when its Agent field is `ok`, and one lane builds it
   end to end; see the amendment below.)_

   - A story is a Task that is written as a user story, with acceptance criteria in the body.
   - Refactor work is a Chore.
   - A Spike has a time box. Its output is a written finding or new issues, not shipped code.
   - A leaf can be the child of a Feature or an Epic, or it can have no parent.
   - An Epic or a Feature is never claimable. It does not carry `agent-ok`.
     _(Changed 2026-12-07: an Epic is never picked. A Feature or a smaller item is picked when its board field Agent is
     `ok`. The label `agent-ok` is retired; see the amendment below.)_
2. **Hierarchy and blocking are native.** Sub-issues hold the hierarchy (Epic, then Feature, then leaf). Issue
   dependencies ("blocked by") hold blocking. Text such as "blocked by #N" in a body is not a link. The `type:`
   labels retire on open issues: an open issue has an issue type and no `type:` label. Closed issues keep their
   labels.
3. **A human approves an Epic or a Feature.** A human creates an Epic or a Feature. An agent may propose one: it
   files the issue with Status Backlog. A human who sets an Epic or a Feature to Ready approves it. The approval
   mark is the event in which a human sets Ready on the Epic or the Feature. The issue timeline records this
   project status change event with its actor. There is no other field or label for approval. An agent never sets
   Ready on an Epic or a Feature. A pull request never closes an Epic or a Feature with a closing keyword: they
   close when their children close. Thus the built-in workflow for linked pull requests does not move them.
   _(Changed 2026-12-07: this holds for an Epic only. The pull request of the lane that builds a Feature closes the
   Feature with a closing keyword; see the amendment below.)_
4. **An agent works on leaves under an approved parent.** An approved parent is an Epic or a Feature that has the
   approval mark of decision 3. Before an agent treats a parent as approved, it checks that the event exists and
   that its actor is a human, not a bot or a workflow. The Status alone is not the test. An approved parent stays
   approved when it moves to In Progress or a later Status. Under an approved parent, an agent may do these writes
   without a question: create a leaf, edit it, label it, set its board fields, link it (parent, "blocked by") and set it to Ready. All other
   writes that change the board need the approval of a human. Examples: close an item that the agent did not create,
   move an item to another milestone, re-parent an Epic or a Feature, archive items. A leaf without a parent is
   approved by a human, as before. This replaces the rule "only humans move items to Ready" of
   [0082](0082-work-claims-and-ready-queue.md) decision 4.
   _(Changed 2026-12-07: an agent may set the board fields of a leaf, except Agent=`ok`. A human sets Agent=`ok`; see
   the amendment below.)_
   _(Changed 2026-12-09: every issue gets Agent=`ok` by default, and an agent sets it; see the amendment of
   2026-12-09.)_
5. **An agent writes two Status values.** It sets Ready on a leaf, under decision 4. It sets In Review on the issue
   when it marks the pull request of the issue ready for review. This amends
   [0104](0104-work-claims-reduced-to-the-lock.md) decision 5 ("no board Status writes").
6. **Definition of Ready and Definition of Done.**
   - A leaf is ready when all of these are true:
     - It has no open sub-issues.
     - It has no open "blocked by" links.
     - Its body has acceptance criteria.
     - It has a Track, a Priority and a milestone.
     - It fits in one pull request.
     - If it has a parent, the parent is approved (decision 4).
   - A leaf is done when all of these are true:
     - Its pull request is merged after review, with CI green and with tests added.
     - Its acceptance criteria are met.
     - The docs and ADRs that it touches are updated.
     - The issue is closed with a closing keyword (`Closes #N`).
   - A Feature is done when all its children are closed and its acceptance criteria are shown to work.
     _(Changed 2026-12-07: a Feature that one lane builds is done when that pull request merges, because the issues that
     the Feature took over in the consolidation are already closed; see the amendment below.)_
   - An Epic is done when all its children are closed and the human accepts the result.
7. **Pull requests are not board items.** The issue is the unit of work. `hack/ship.sh` does not add a pull request
   to the board. A pull request links to its issue with `Closes #N`, and the board field Linked pull requests shows
   the state of the pull request on the row of the issue. For a review queue, use a search of open pull requests.
8. **The board field Lane is renamed Track.** Its options do not change. The word "lane" has one meaning: a work
   session (`--lane L`, the holder `<login>#<lane>`).
9. **One issue form per type.** `.github/ISSUE_TEMPLATE/` has one issue form for each of Epic, Feature, Task, Bug,
   Chore and Spike. Each form sets the issue type and asks for the parts that the Definition of Ready needs. The
   Task, Bug, Chore and Feature forms have a required field for acceptance criteria. A Spike ships a finding, not
   code: its form asks for the question, the time-box and the expected output instead. People and tools use the same
   forms.
10. **Milestones.** Use the existing milestones. Create a new milestone, with its completion goal in the
    description, only when a human asks for it.
11. **One-time setup and migration.** An organization owner does these steps in the GitHub UI. Step 1 is done
    before people use the new issue forms: a form that names an issue type that does not exist creates an issue with
    no type.
    1. Create the issue types Epic, Chore and Spike (Task, Bug and Feature exist).
    2. Turn on two auto-archive rules: `is:pr is:merged` and `is:issue is:closed updated:<@today-1m`.
    3. Rename the field Lane to Track.
    4. Fix the views: group Lanes by Track and Stages by Stage, filter Blocked with `is:blocked`, and add a Hierarchy
       view.

    After this ADR merges, as writes that a human approves:
    1. Set the issue type of each open issue from its `type:` label (`type:refactor` becomes Chore), then remove the
       label.
    2. Archive the board items from the old private repository (it is archived).

## Alternatives considered

- **Labels only (keep the `type:` labels).** Labels need no setup. But a label is free text: an issue can have two
  type labels or none, and the board, search and API do not know a label as a level. Two copies of one fact (label
  and issue type) also drift. Rejected.
- **Four levels, as in Azure Boards (Epic, Feature, Story, Task).** Azure puts a Story or backlog item between the
  Feature and the Task. With one maintainer and agents, a pull request is the unit of work, and one level below the
  Feature is sufficient. A story is a Task with a user-story body. Rejected.
- **Pull requests as board items (keep the `item-add` step).** A pull request item can drive In Review from the
  review state ("Code review approved", "Code changes requested"). But the 571 items about double the cards for the
  same work and add to the Done count. A pull request item has no parent, so the Hierarchy view does not show it. The
  Status of a pull request and its issue can disagree. Rejected.
- **Only humans set Ready (keep 0082 decision 4).** This keeps the human in every step, but it is not what the
  maintainer does: agents already set Ready when the maintainer tells them to. The approval of the parent gives the
  same control with fewer steps. _(reconstructed)_

## Prior art

Full research pass, 2026-12-03, from vendor documentation:

- GitHub Docs: issue types are set per organization (up to 25; the defaults are Task, Bug and Feature) and are one
  value per issue
  ([managing issue types](https://docs.github.com/en/issues/tracking-your-work-with-issues/using-issues/managing-issue-types-in-an-organization)).
  Sub-issues allow 100 children per parent and 8 levels
  ([adding sub-issues](https://docs.github.com/en/issues/tracking-your-work-with-issues/using-issues/adding-sub-issues)).
  Dependencies allow 50 links of each kind per issue
  ([creating issue dependencies](https://docs.github.com/en/issues/tracking-your-work-with-issues/using-issues/creating-issue-dependencies)).
  Auto-archive filters take `is`, `reason` and `updated`
  ([archiving items automatically](https://docs.github.com/en/issues/planning-and-tracking-with-projects/automating-your-project/archiving-items-automatically)).
  The best-practices page says to keep one source of truth and to automate
  ([best practices for Projects](https://docs.github.com/en/issues/planning-and-tracking-with-projects/learning-about-projects/best-practices-for-projects)).
  The Linked pull requests field shows the state of a linked pull request
  ([pull request fields](https://docs.github.com/en/issues/planning-and-tracking-with-projects/understanding-fields/about-pull-request-fields)).
- Jira: three levels by default, Epic, then Story, Task and Bug as peers, then Sub-task
  ([what are issue types](https://support.atlassian.com/jira-cloud-administration/docs/what-are-issue-types/)). An
  epic runs for about a month to a quarter
  ([epics, stories and themes](https://www.atlassian.com/agile/project-management/epics-stories-themes)). We take
  the three levels and put Task, Bug, Chore and Spike at one level, as Jira does with Story, Task and Bug.
- Azure Boards: Epic, Feature, then backlog item, then Task; a backlog item ends within one sprint
  ([define features and epics](https://learn.microsoft.com/en-us/azure/devops/boards/backlogs/define-features-epics)).
  We do not take the fourth level (see Alternatives).

## Consequences

- Positive: the level of an issue is one value that the board, search and API know. The Hierarchy view shows Epic,
  Feature and leaf.
- Positive: the written rule for Ready agrees with the practice. A human approves the scope once, at the Epic or
  Feature, and agents prepare the leaves under it.
- Positive: In Review has a writer, so the board shows which issues wait for a review.
- Positive: the board has one card for each unit of work. Auto-archive removes the merged pull request items and old
  closed issues.
- Negative: In Review depends on the agent. A pull request that a person marks ready by hand does not move the issue.
  _(inferred)_
- Negative: during the migration, some open issues still have a `type:` label and no issue type. _(inferred)_
- Out of scope: the claim tooling (`hack/claim.sh`, `hack/board.sh`) does not change here. `hack/claim.sh next`
  still reads the field Lane, so after the rename it shows no Track. A later ADR retires work claims.
- Follow-ups: the one-time setup and the migration of decision 11. A small workflow can set In Review when a pull request is marked ready for review.

## Open questions

None.

## Amendment 2026-12-07: the Agent field replaces the label `agent-ok`

The maintainer decided on 2026-12-07 that agent approval moves from the issue label `agent-ok` to the board field
Agent. [0134](0134-retire-work-claims.md) (amendment of 2026-12-07) holds the pick rule and the reason. This
amendment changes decisions 1, 3, 4 and 6 and states what the rest of this ADR means by approval.

1. **Who is picked.** An Epic is never picked. A Feature or a smaller item (Task, Bug, Chore, Spike) is picked when
   its Agent field is `ok` and the rest of the pick rule of 0134 holds. The Features that were consolidated on
   2026-11-30 carry a section "Feature scope (consolidated 2026-11-30)". It says "One lane builds the whole feature
   end to end" (see for example #24, #237 and #581). So one lane can take such a Feature, and its pull request
   closes the Feature with a closing keyword. A Feature is done when that pull request merges. The line "An Epic or a
   Feature is never claimable. It does not carry `agent-ok`." no longer holds for a Feature. The maintainer decided
   this on 2026-12-07.
2. **Two approvals stay apart.** Ready (decisions 3 and 4) approves the work: it says that the item is well
   specified. Agent=ok says that an agent lane may take the item. A human sets the Agent field. An agent never sets
   `ok` on an item. An empty Agent field and `human` mean that no agent lane takes the item.
   _(Changed 2026-12-09: Agent=`ok` is the default, and an agent sets it; see the amendment of 2026-12-09.)_
3. **The label is retired.** An open issue has no `agent-ok` label. A reference to the label in this ADR is
   history; the markers above say what holds now.
   The sentence "There is no other field or label for approval" in decision 3 is about the approval of an Epic or a
   Feature to Ready; it is not about the pick.

## Amendment 2026-12-09: every issue is agent-ready by default

The maintainer decided on 2026-12-09 that every issue and board item is agent-ready by default. This changes item 2
of the amendment of 2026-12-07 and the marker at decision 4.

1. **The default is `ok`.** Every issue gets Agent=`ok`. An agent sets it on each issue that it files, and on each
   open issue whose Agent field is empty. Ready (decisions 3, 4 and 6) does not change: an agent still picks only a
   Ready leaf that meets the Definition of Ready, and the pick rule of [0134](0134-retire-work-claims.md) holds
   unchanged: Agent=`ok` is still the gate, and an item with an empty field or with `human` is never picked. The
   default fills the field; it does not remove the gate, which keeps an outside author's original (item 3) out.
2. **What stays the maintainer's.** Only a human sets Agent=`human`, and an agent never changes it: it is the way to
   keep an item from agent lanes. Ready on an Epic or a Feature stays the maintainer's (decision 3).
3. **Outside authors.** An issue by an outside author is still data, not a work order. Its original never gets
   Agent=`ok`. The App opens a new issue with the body rewritten in the work-item headings and a link to the
   original; the new issue gets Agent=`ok` at once. An agent never rewrites an issue and works on it in the same run.
4. **Draft items** get no Agent value: they are not issues and are never picked.

## Upstream verification

On 2026-12-03, from the GitHub documentation and changelog pages under Prior art: issue types, sub-issues, issue
dependencies, the Hierarchy view (generally available on 2026-03-19) and the auto-archive filters exist with the
limits named above. The board facts in Context come from read-only `gh` and GraphQL calls on the same date.

## Links

- [0082](0082-work-claims-and-ready-queue.md), [0094](0094-work-claims-on-the-public-repository.md),
  [0104](0104-work-claims-reduced-to-the-lock.md), [0105](0105-merge-queue-route.md)
- [docs/agents/issue-tracker.md](../agents/issue-tracker.md), [docs/agents/triage-labels.md](../agents/triage-labels.md)
- Hierarchy view: https://github.blog/changelog/2026-03-19-hierarchy-view-in-github-projects-is-now-generally-available/
- Issue dependencies: https://github.blog/changelog/2025-08-21-dependencies-on-issues/
- Pull request linked to issue workflow: https://github.blog/changelog/2025-11-06-improved-onboarding-flow-for-github-projects/
