---
status: accepted
date: 2026-11-16
area: engineering-process
tags: [tooling, ci]
relates: ["0079", "0090"]
---
# 0118. Logic in hack/ moves to Go programs that run with go tool

- Status: Accepted; amended 2026-11-17 (wrapper deletion) and 2026-12-04 (built tools, group ports), below
- Date: 2026-11-16
- Area: engineering-process
- Tags: tooling, ci
- Relates to: [0079](0079-dependency-cooldown.md), [0090](0090-scripts-require-bash-5.md)
- Issue: #1040

## Context

Much of `hack/` is logic written in bash and awk. Some scripts parse JSON from `gh`, YAML or
Dockerfiles. Parsing bugs in these scripts come back: see #954 and the Dockerfile lint in PR #1034.
A shell script has no real parser, no typed data and no unit test framework. We have 78 shell tests,
and 33 of them need PATH shims or fakes.

The maintainer asked whether a task runner such as mage fixes this. A comparison of mage, plain Go
programs, `go tool`, Task and just (sources: the mage releases and its issue #247 and draft PR #561;
the Go 1.24 release notes; the `cmd/go` source; the Task and just documentation; the projects named
under Alternatives considered) gives one result: the gain comes from the language, not from a task
runner. Make is already the task runner and the front door.

Facts that decide this (checked 2026-11-16):

- Go 1.24 added `tool` directives to `go.mod` (<https://go.dev/doc/go1.24>). A tool can be a package
  of the main module (`go get -tool ./hack/cmd/<name>`). `go.mod` of Koinon already lists eight tools.
- `go tool <name>` passes the exit code of the tool through (`cmd/go/internal/tool/tool.go`).
  `go run` does not: its documentation says the exit status of `go run` is not the exit status of
  the program. `hack/go-test.sh` builds `hack/testverdict` for this reason (exit code 3 is part of
  the gate contract).
- Koinon already has Go programs in `hack/`: `testverdict`, `chartlint` and `pgserver`.

## Decision

1. **Logic goes in Go.** A script that parses data or holds a lot of logic becomes a Go program in
   `hack/cmd/<name>`. The program has Ginkgo unit tests beside it. It follows the exit codes of the
   script it replaces. A new program uses 0 for success, 1 for findings and 2 for a usage or read
   error, and 3 for a missing requirement where the gate contract needs it.
2. **Programs are main-module tools.** Declare each one with `go get -tool ./hack/cmd/<name>`. Run it
   with `go tool <name>`, not with `go run`, so the exit code reaches the caller.
   _(Changed: `go tool` stays the default. A caller that runs a copy from another tree, runs the tool many
   times or in several steps, or must tell a failed build from an exit code builds the tool with
   `go build -o` and runs the binary; such a tool need not be in the `tool` block. No caller reads a
   specific non-zero exit code through `go run`. See the amendment of 2026-12-04 below.)_
3. **Bash 5 stays for glue.** Calling programs, wiring files and starting processes stay in bash
   ([ADR 0090](0090-scripts-require-bash-5.md)). Make stays the front door. We add no task runner.
4. **A ported script keeps its path as a thin wrapper.** The wrapper has the shebang, the bash 5
   guard, and a line that runs `go tool <name>` with the same arguments (it goes to the repository
   root first, because `go tool` finds the tool through the module of the working directory). The
   wrapper resolves every path argument against the caller's directory before it changes
   directory, so a relative argument keeps its meaning.
   So Make, `hack/paths.rules`, preflight and `ci.yml` do not change. The only change in
   `hack/paths.rules` is that the Go sources join the inputs of the gate.
   _(Changed: in a group port there is no wrapper. A parity test runs the old tests against the bash
   and the Go form, and the callers change to the Go tool. See the amendment of 2026-12-04 below.)_
5. **The old test stays.** The `*-test.sh` of a ported script keeps running against the wrapper and
   proves that the Go version behaves like the old one. A test may read a constant from the Go
   source instead of from the old script. The Go unit tests add the cases that are hard to write in
   shell.
   _(Changed: in a group port the old tests run in the parity test while the bash form exists; then
   they run against the Go tool or become Go test data. See the amendment of 2026-12-04 below.)_
6. **One script per pull request.** There is no big rewrite. Each port is its own issue.
   _(Changed: scripts that move into one Go tool may be ported as one group, in one or more pull
   requests, each with a parity test. The bash is deleted in its own later pull request, after the Go
   path ran for real. See the amendment of 2026-12-04 below.)_
7. **Candidates** are scripts of these kinds:
   - parse-heavy scripts: they read JSON, YAML, TOML, Dockerfiles or other structured text with
     awk, sed, grep or jq chains;
   - scripts with many fix commits: `git log --oneline -- <script>` shows repeated fixes for
     parsing or quoting;
   - scripts whose test needs many PATH shims, because a Go program takes the shim as an interface.

   Glue scripts are not candidates: scripts that only call other programs in order, wait, or set
   up the environment stay in bash.
8. **Dependencies follow [ADR 0079](0079-dependency-cooldown.md).** A port may import a library
   only when the release is at least 3 days old, or under the fast path and the waiver process of
   that ADR. `hack/dep-age-check.sh` already reads `go.mod`.
   Prefer the standard library, and prefer parsers that the upstream tool itself uses (for example
   the Dockerfile parser of BuildKit).
9. **Existing programs stay where they are.** `hack/testverdict`, `hack/chartlint` and
   `hack/pgserver` do not move now. They may move to `hack/cmd/` when a change touches them anyway.
   Their callers use `go run` or `go build` today; a change moves them to `go tool` then.
10. **First port: `hack/bash5-lint.sh`** becomes `hack/cmd/bash5lint`. It sets the pattern.
    Other ports are separate issues (see #1042).

## Alternatives considered

- **mage.** Rejected. The last release before 2026 is v1.15.0 (2023-05-11); v1.16.0 to v1.17.2
  followed in March and April 2026. One maintainer wrote 42 of the last 100 commits. Mage writes
  `mage_output_file.go` into the source directory on every run. Two runs in one directory collide
  (magefile/mage#247, open since 2019). Make already is our front door, so mage would be a second one.
- **Task and just.** Rejected. The logic stays in shell strings inside a YAML or text file, so the
  parsing bugs stay. Task runs commands in `mvdan.cc/sh`, not in bash 5. just is a Rust binary that
  needs a pinned download and a checksum.
- **`go run ./hack/<name>`.** Rejected as the default. It hides exit codes other than 0 and 1.
- **Keep bash and awk.** Rejected for parse-heavy scripts. It stays right for glue.

## Consequences

- Positive: real parsers and typed data; tests with `go test`; the exit-code contract stays; no new
  tool in the repository.
- Negative: a Go build runs on the first call of a tool (later calls use the Go build cache);
  CI jobs that run a wrapper need Go installed (the `scripts` job has it); each port costs time.
- Follow-ups: ports are separate issues. `CONTRIBUTING.md` says how to propose one.

## Amendment (2026-11-17): a wrapper may be deleted

Decision 4 keeps a wrapper so callers do not change. When every caller of a ported script is code in
this repository that the same pull request updates, the pull request may delete the wrapper and
have the callers run `go tool <name>` directly. Then the pull request also updates `hack/paths.rules`,
the workflow and the docs that named the script. A script with a caller outside the repository, or
a caller the pull request cannot change, keeps its wrapper. First use: `hack/drill-web-run.sh` becomes
`hack/cmd/drillwebrun` (#1072); its only callers are in `test/drill`.

## Amendment (2026-12-04): built tools and group ports

Issue #1686. The port of the change detection (#1674, #1682, #1685) did not follow decisions 2, 4, 5
and 6 of this ADR, for reasons that also apply to the next ports. This amendment records the form it
used. "Rule N" below means rule N of this amendment; "decision N" means decision N of this ADR.

Facts at the time (commit 41a9dd92b):

- `hack/cmd/changes` is not in the `tool` block of `go.mod`. Every caller that reads its exit code
  builds it with `go build -o <dir>/changes ./hack/cmd/changes` and runs the binary: the `changes` job
  of `ci.yml`, the `decide` job of `e2e-kind.yml`, `hack/pr-merge.sh --admin`, `hack/e2e-bisect.sh`,
  `hack/preflight.sh` and `hack/release-gate.sh`.
- The `decide` job and `hack/pr-merge.sh` build the copy of the BASE branch (`git archive <base> go.mod
  go.sum hack`, built in a directory of its own), so a pull request cannot change the rule that decides
  whether it is tested. `go tool` finds a tool only through the module of the working directory, so it
  cannot run that copy against the checkout.
- `hack/e2e-bisect.sh` runs the tool once for each merge in a range. It builds the tool once. The
  `changes` job of `ci.yml` builds it once and runs it in three steps (`skip-heavy decide`, `ci`,
  `skip-heavy apply`).
- The rule `changes e2e` uses exit 1 for "not needed" and exit 2 for "cannot say". A failed build
  through `go tool` or `go run` also exits 1, so a caller cannot tell it from "not needed". The callers
  that build first count a failed build as "cannot say" (fail-closed).
- #1674 ported five scripts that read one rules file (`hack/paths.rules`) in one pull request. In place of
  wrappers it added a parity test that ran the old shell tests against bash and Go on every call (736
  calls agreed; the one deliberate difference was listed in the pull request). The switch took two pull
  requests: #1682 changed the CI callers, `hack/pr-merge.sh` and `hack/e2e-bisect.sh` to the Go tool,
  with a parity job in CI; #1685 changed `hack/preflight.sh` and `hack/release-gate.sh`. #1685 also
  deleted three of the bash scripts and the parity job, after the Go path ran in every CI caller and a
  release candidate was cut from it.
- #1685 kept `hack/ci-changes.sh` and `hack/paths-lib.sh`, because `hack/lane-gates.sh` and
  `hack/gate-reuse-lib.sh` (not ported yet) still call or hash them. `hack/ci-changes-test.sh` and
  `hack/paths-test.sh` compare them with the Go tool on every call.

Decisions:

1. **A caller may build the tool.** `go tool <name>` stays the default (decision 2). A caller may build
   the tool with `go build -o <dir>/<name> ./hack/cmd/<name>` and run the binary when one of these is
   true:
   - it runs a copy of the tool from another tree than its working directory, for example the base
     branch's copy;
   - it runs the tool many times in one run, for example once for each commit of a range;
   - it runs the tool in several steps of one job;
   - it must tell a failed build from an exit code of the tool, because the tool uses exit 1 for an
     answer (not only for a failure).

   The build uses the `go.mod` and `go.sum` of the tree it builds, so the dependencies stay pinned
   (decision 8). The binary goes in a temporary directory that the caller owns, not in the tree. A
   failed build is a failure or "cannot say" for the caller, never a pass or "not needed".
2. **Such a tool need not be in the `tool` block.** A tool that no caller runs with `go tool` need not
   be declared with `go get -tool`. A tool that any caller runs with `go tool` stays in the `tool` block.
3. **No caller reads a specific exit code through `go run`.** `go run` reports every non-zero exit as 1.
   A caller may use `go run` when it only tells zero from non-zero and every non-zero exit is a failure:
   a failed build then also fails, so the caller fails closed. A caller that tells one non-zero code
   from another (for example 2 from 1) uses `go tool` or a built binary (rule 1). A person may use
   `go run` to read the printed answer of a tool; the docs then say to read the text, not the exit code.
4. **A group port.** A group is a set of scripts that move into one Go tool or package (for example
   scripts that share one reader, one data file or one parser). A group that spans several issues has one parent issue. Its
   steps are:
   - **Add.** One or more pull requests (each with its own issue) add the Go code to the tool. Each
     pull request has a parity test that runs the old shell tests of the scripts it ports against the
     bash form and the Go form on every call, and fails on a difference. The pull request lists each
     deliberate difference, with the reason. The parity test replaces the wrapper of decision 4 and the
     check against the wrapper of decision 5 for these scripts.
   - **Switch.** The callers change to the Go tool directly, with no wrapper, in the same pull request
     as Add or in a later one, before Delete. The parity check stays (in CI when the change detection
     selects it) while the bash form exists.
   - **Delete.** A later pull request of its own deletes the bash form and the parity check. It merges
     only after the Go path ran for real: every caller ran it on `main`, and for a tool that a release
     depends on, a release or release candidate was cut from it. One Delete pull request may delete the
     bash form of more than one group. The old tests that check the live rules or the workflow wiring
     then run against the Go tool. Cases recorded from the bash output stay as Go test data.
   - **A bash file that a script not yet ported still calls stays**, with its parity check, until the
     group that ports that caller deletes it.
5. **One script per pull request stays the default** for a script that is not part of a group. The
   amendment of 2026-11-17 still applies to such a port.

Why: the base branch's copy decides whether a pull request is tested, so it must not come from the
pull request; a rule that uses exit 1 for an answer must not read a failed build as that answer. A
group that shares a reader or a tool cannot be ported one script at a time with a wrapper each without
two readers in the tree. The parity test proves more than a wrapper: it compares both forms on every
case of the old tests. The separate delete step keeps the bash form as a fallback until the Go form ran
in CI and in a release, and it does not break a caller that is still in bash.

Prior art: the Go documentation adds tool dependencies with `go get -tool` and runs them with `go tool`.
Kubernetes builds its lint tools from `hack/tools` with `go -C <dir> build -o "$GOBIN/<name>"` and runs the
binary (`hack/verify-golangci-lint.sh`). etcd installs the tools pinned in `tools/mod` with `go install`
and runs the binary from its install path (`run_go_tool` in `scripts/test_lib.sh`).

## Upstream verification

- Go 1.24 release notes, tool directives: <https://go.dev/doc/go1.24>
- `go tool` exit status and `go run` exit status: `cmd/go/internal/tool/tool.go` and
  `cmd/go/internal/run/run.go` in Go 1.27.4.
- Tool dependencies and `go tool`: <https://go.dev/doc/modules/managing-dependencies> (section "Tool
  dependencies"). Go 1.24 caches the executables of `go run` and `go tool` in the build cache
  (<https://go.dev/doc/go1.24>).
- Built tools in other projects (2026-12-04):
  <https://github.com/kubernetes/kubernetes/blob/master/hack/verify-golangci-lint.sh>,
  <https://github.com/etcd-io/etcd/blob/main/scripts/test_lib.sh>.
- mage releases and issue 247: <https://github.com/magefile/mage/releases>,
  <https://github.com/magefile/mage/issues/247>
- Prior art in other projects: Trivy declares `tool` entries and runs mage on top; Hugo pins mage
  in `go.mod` but installs another version in CI. Gitea, Cilium and Dapr keep Make as the front door.
