<!-- SPDX-License-Identifier: Apache-2.0 -->

# Lane procedure

**Maintainers only.** A lane is one agent that works one issue in its own worktree and hands the
result back to a parent session. This file is the procedure. It is plain text, so any tool can run it
(Claude Code, Codex, Cursor). The claim, ship and merge steps are in
[agent-workflow.md](agent-workflow.md); the rules for the lane agent are in [the subagent brief](../agents/subagent-brief.md).

## Roles

- **Parent:** takes the claim (`hack/claim.sh take N --lane L`), makes the worktree
  (`hack/wt.sh new`), starts the lane, and after the hand-back ships (`hack/ship.sh`) and merges.
- **Lane agent:** works only in its worktree. It never calls `claim.sh`, never pushes, never opens
  or edits a PR and never comments on the issue.
- **Reviewer:** a separate agent that did not write the change.

## Steps

1. **Claim and worktree.** The parent does both. The lane gets the issue text (read once, not again
   per stage), the worktree path and the branch.
2. **Implement.** Do the prior-art check first ([below](#prior-art-first)). Fix root causes. Update
   every test, doc and CI job list that mentions what you change. Add a test for each behaviour the
   issue's "done when" names. Commit with `git commit -s` in Conventional Commits, with
   `Closes #N` in the body of the main commit.
3. **Gates.** Run the gates once with `hack/lane-gates.sh --start origin/main`. It detaches the run
   and prints a verdict file at once. Then call `hack/lane-gates.sh --wait <file> --max 540`: it
   blocks for at most 540 seconds (less than the 600 s tool limit) and exits 75 while the run
   continues, so call it again after a 75. A tool time limit then does not lose the verdict. The run picks the gates the change touches and prints one
   `gate=... verdict=pass|fail|notrun` line each. `notrun` is not green. The gates write their tool
   state only where the sandbox allows it ([docs/dev/ci.md](../dev/ci.md), "Tool state in the
   sandbox"), so run them with the sandbox on. Also run directly any test that names a file or
   string the diff renames or removes.
4. **Review.** One independent review of `git diff origin/main...HEAD` against the issue: spec
   (everything in "done when", nothing outside it), ripple (what else mentions the change), repo
   rules from AGENTS.md, correctness. Findings are blocker, major or minor.
5. **Fix rounds.** At most 2. Each round is one fresh agent with the worktree, the findings and the
   head SHA, and one separate signed-off commit. Run steps 3 and 4 again after each round. If round
   2 still finds a new class of problem, stop and ask the human; do not start round 3.
6. **Hand back.** At most 40 lines: what changed, the commits, each gate with its real result, what
   did not run and why, where you deviated, and a "Prior art" paragraph. The change is ready when
   every gate is `pass` and no blocker or major finding remains. Minor findings go to the parent.
7. **Ship.** The parent only. The lane never pushes.

## Status comments

A cloud lane whose brief lets it push and comment tells main its status only on GitHub: a NEW issue
comment on the issue (before the pull request exists) or on the pull request. Do not only edit an old
comment. The relay classifier reads these comments ([below](#the-relay-classifier)):

- The first line is `<!-- koinon-lane-status -->`. Without it, the comment is not news for main.
- A line that starts with `STOP` (the lane stopped and main must act), `question:` or `needs main`
  (main must answer or do a step). Write `question:` only when there is a question.
- `review: READY at <full sha>` when the review passed at that head. The same line in the pull
  request body also counts.

## Prior art first

For a feature, a mechanism or a process (not a plain bug fix in our own code), look at how
well-known projects solve the same problem before you design. Read their source or process files,
not only their docs, and cite a permalink with a commit SHA.

- **Quick** (about 15 minutes): for a small mechanism. One or two projects.
- **Full:** for an ADR, a new component, security or a product choice. Do not do it inside the
  lane. Stop and tell the parent that a full research pass is needed.

The PR body has a "Prior art" section:

```markdown
## Prior art

<what you borrow, from where (links with SHA), and why you differ>
or: none found (what you searched)
or: exempt: plain bug fix
```

Quick or full, the section says which one it was. A reviewer checks that the section exists and
that its links are real.

## Security work (auth, rate limits, keys)

See "Security work" in [the subagent brief](../agents/subagent-brief.md#security-work-auth-rate-limits-keys):
a short threat model and prior art before code, and a "Threat model" section in the PR.

## The relay classifier

Each relay event (a comment, a review, a check run) started a full model turn, but the event has no
comment body. About 1,000 turns in one day said only "nothing new" (issue 1488).
`hack/relay-classify.sh` (`hack/cmd/relayclass`, ADR 0118) reads the event from GitHub and prints one
line:

| Line | When |
| --- | --- |
| `STOP` | a lane status comment has a line that starts with `STOP` |
| `question` | a lane status comment has a line that starts with `question` or `needs main` |
| `red required check` | the newest run of a check in `hack/ci-required.txt` on the head is red |
| `READY at <sha>` | a lane status comment or the pull request body says `review: READY at <sha>`, and the sha is the head |
| `draft` | the pull request is a draft |
| `nothing new` | none of these; also a closed pull request and a READY for an older head |

A lane status comment is an issue comment whose first line is `<!-- koinon-lane-status -->` (the
rule is in [Status comments](#status-comments)). Other
comments (bots, CI, people) never make news. When more than one line applies, the line higher in the
table wins. Exit 0 with a line; exit 2 on a usage or read error (then start the turn, so that no event
is lost).

A relay that starts a turn from a GitHub event calls it like this:

1. For an issue comment event, pass the comment URL (`.../pull/N#issuecomment-ID`): only that comment
   counts. For any other event (a review, a review comment with a `#discussion_r` or
   `#pullrequestreview-` URL, a check run, a push), pass the pull request number and `--since <time of the last event that started
   a turn for this pull request>` (RFC 3339): only the status comments after it count. Without
   `--since`, only the newest status comment counts.
2. If the line is `nothing new`, drop the event: no turn.
3. For an event without a comment URL: if the line is the same as the last line for this pull request,
   drop the event (a red check or a draft stays the same over many events).
4. Else start a turn with the line and the event URL as its text, and store the line and the time.
