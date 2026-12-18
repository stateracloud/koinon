# Triage Labels

The skills speak in terms of five canonical triage roles. This file maps those roles to the label
strings Koinon uses, so the triage skill and `hack/claim.sh` share one vocabulary (ADR 0082).

| Label in mattpocock/skills | Label in our tracker | Meaning                                                        |
| -------------------------- | -------------------- | -------------------------------------------------------------- |
| `needs-triage`             | `needs-triage`       | A maintainer needs to evaluate this issue (board Status: Backlog) |
| `needs-info`               | `needs-info`         | Waiting on the reporter for more information                   |
| `ready-for-agent`          | board field Agent=`ok` | Fully specified; an agent may pick it up once it is Ready. Every issue gets `ok` by default, and an agent sets it; only a human sets `human` (not a label) |
| `ready-for-human`          | `human-only`         | Needs a human to drive it (a design decision, pairing, access) |
| `wontfix`                  | `wontfix`            | Will not be actioned                                           |

When a skill mentions a role (e.g. "apply the AFK-ready triage label"), use the corresponding label
string from this table.

The board field **Agent** (`ok` or `human`) replaces the label `agent-ok`, which is retired
([ADR 0134](../adr/0134-retire-work-claims.md), amendment of 2026-12-07). Agent=`ok` alone does not make an
issue pickable: dispatch also needs the board Status **Ready**, a milestone, and no open blocker. An empty
Agent field and `human` are never picked; an agent fills an empty field with `ok` (amendment of 2026-12-09 of ADR
0133). A human sets Ready on an Epic or a Feature; an agent may
set Ready on a leaf under an approved parent
([ADR 0133](../adr/0133-work-items-and-board-rules.md)). `start-here` (a starter issue
for a new contributor) is not a triage label. `good first
issue` and `help wanted` mark issues for outside contributors; there are no comment claims since
[ADR 0104](../adr/0104-work-claims-reduced-to-the-lock.md).

## Issue types and area labels

The GitHub issue type is the level of an issue
([ADR 0133](../adr/0133-work-items-and-board-rules.md)). The `type:` labels are retired: an open issue
has an issue type and no `type:` label (closed issues keep theirs; `type:refactor` became Chore).

- **Epic**: one release goal or one Track outcome. **Feature**: a capability a user can see or use.
  A human approves each one by setting it to Ready. An Epic is never picked. A Feature or a smaller item is picked when its
  Agent field is `ok`.
- **Leaf**: Task (a story is a Task written as a user story), Bug, Chore (also refactor work) or Spike
  (time-boxed; its output is a finding or new issues). One leaf is one pull request.
- `area:docs` (was `documentation`), `area:harness` (was `area:flavors`).
- `parked` holds deferred work (the old `deferred` label is merged into it).

## Board fields

- **Status**: Backlog (new or not triaged), Ready (approved; a leaf or a Feature is pickable when its Agent field is `ok`), In Progress (a pull
  request with `Closes #N` is open; built-in workflow), In Review (the agent sets it when it marks the
  pull request ready for review), Done (closed or merged; built-in workflow).
- **Stage** says when the work happens: `0 Runway`, `1 Foundations`, `2 Model path`, `3 MCP path`,
  `4 Gateway default`, `Side`, `Later`.
- **Track** (was Lane, before that Component) says which part of the code the work changes:
  `gateway-model`, `gateway-mcp`, `scale`, `api`, `agentd`, `reconciler`, `keys`, `web`, `ci`,
  `product`. Two open issues in one Track can touch the same files, so run them one after the other.
  A Track is not a lane: a lane is a work session
  (`--lane L`).
- **Priority**: `P0` to `P3`; it sets the order in `hack/claim.sh next`.
- **Agent**: `ok` (an agent lane may take the item) or `human` (only the maintainer, or a session that the
  maintainer supervises). Empty is never picked. Every issue gets `ok` by default: an agent sets it on each issue
  that it files and on each open issue whose field is empty, except an outside author's original. Only a human sets
  `human`, and an agent never changes it ([ADR 0133](../adr/0133-work-items-and-board-rules.md), amendment of
  2026-12-09). It replaces the label `agent-ok`.

`break-glass` is not a triage label: `hack/pr-merge.sh --break-glass` and
`.github/workflows/route-guard.yml` put it on the issue for a main commit that the merge queue did not
build (ADR 0105). Every such merge opens an issue, an `--admin` merge of a `.github/**` pull request with green checks included (ADR 0135 decision 5).
