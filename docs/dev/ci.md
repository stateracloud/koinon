<!-- SPDX-License-Identifier: Apache-2.0 -->

# CI, e2e and merge reference

The detail behind the short CI bullets in `AGENTS.md` and `.github/AGENTS.md`. The rules an agent must not break stay in
those files; this page says how the gates work and why.

The rules a CI check must follow, with their reasons and checks, are in [ci-rules.md](ci-rules.md) (ADR 0111). This page
describes how the jobs work today. `go tool cirules ci-rules-check` (job `scripts`, #1691, #1692) checks the rules a script can decide.

### Old script names

The bash scripts below were deleted (ADR 0118; #1692 and #1698). An older issue, pull request or note that names one is read
with this table. Their bash tests are gone too: the Go specs of the tool (`go test ./hack/cmd/<tool>/...`, run by the `go` job) are
the tests now.

| Old script | Go form | Specs |
|---|---|---|
| `hack/ci-rules-check.sh` (and `hack/ci-rules-check-test.sh`) | `go tool cirules ci-rules-check` | `hack/cmd/cirules` |
| `hack/runner-lint.sh` (and `hack/runner-lint-test.sh`) | `go tool cirules runner-lint` | `hack/cmd/cirules` |
| `hack/dockerfile-lint.sh` (and `hack/dockerfile-lint-test.sh`) | `go tool cirules dockerfile-lint` | `hack/cmd/cirules` |
| `hack/dep-age-check.sh` (and `hack/dep-age-check-test.sh`) | `go tool depcheck age [base]` | `hack/cmd/depcheck` |
| `hack/versions-check.sh` (and `hack/versions-check-test.sh`) | `go tool depcheck versions` | `hack/cmd/depcheck` |
| `hack/ubuntu-snapshot-bump.sh` (and `hack/ubuntu-snapshot-bump_test.sh`) | `go tool snapshotbump` | `hack/cmd/snapshotbump` |

No wrapper stays: no caller outside this repository used a path. The `DEPCHECK_FETCH_STUB` test hook (bash parity test only) is gone;
the Go specs give the tool a fake fetcher. The signature cases of the snapshot test run `gpg` and `gpgv` for real in
`hack/cmd/snapshotbump/gpgv_test.go`; the `go` job lists `gpg`, `gpgv`, `gpgconf`, `gpg-agent` and `xz` in `KOINON_REQUIRE`.

## Go test suites

`go tool gates go-test` (`hack/cmd/gates`) is what `make test`, `make test-go` and the `go-test` job run. It replaced
the bash test wrapper (ADR 0118, group port #1687; deleted in #1690, see "Old script names" below): arguments
(`--list`, packages), environment, report files and exit codes are the same. `go tool gates preflight` runs it for the
`go` gate (#1688), so `go tool gates lane` does too; `hack/go-test-test.sh` and `hack/go-test-host-test.sh` test it.
`go tool`, not `go run`: the exit code 3 must reach the caller. The run: the
agentd, api, durable, checkpoint and compat suites under
Ginkgo `-p` (one shared Postgres server per run, a template-copied database per process, see
`internal/testing/pgtest`), the rest under `go test` (Postgres tests need Docker; they skip without
it). A new suite joins the parallel list (`parallelSuites` in `hack/cmd/gates/gotest.go`) once it shares no database, fixed port or
fixed path between processes. `hack/testverdict` reports a skipped suite as SKIPPED (not PASS) and
fails one that did not run (NOT RUN); the run exits 3 when an expected requirement
(docker, git, helm) was missing. `make test-chart-smoke` also expects `volumecopy`, the chart smoke suite's check that a file copied into a pod volume is readable, with its group, from a second container (a runtime that does not copy into a volume leaves it empty, #1242). A plain `func TestX` that passes in a Ginkgo package counts as a run
test, so the suite reads "partly run" when only that test ran. A plain test that calls `testenv.RequireT`
in a package under `-p` fails the verdict (the ginkgo CLI emits no `go test` events): make it a spec. One package: `go test ./internal/x` (serial) or
`GOFLAGS=-tags=testing go tool ginkgo -p ./internal/x` (the `testing` tag gives kopia an instant test key derivation; without it kopia specs are several times slower under `-race`; `go tool gates go-test` sets it). `test/harnesses` needs the harness images: `make test-harnesses`.

A signal (SIGINT, SIGTERM or SIGHUP) stops `gates go-test`: every child runs in a process group of
its own, the running part's group gets the signal, the run waits for the part and sends SIGKILL to what is
left of the group, starts no other part, cleans up (keep-awake, slot, Postgres, its directory), writes 128+n
to `KOINON_RC_FILE` and ends by the same signal. SIGQUIT (Ctrl-\\) is ignored and the run goes on, as in the
bash form: Ctrl-C is the stop key. A SIGHUP or SIGINT that was ignored when the run started (nohup, a background job)
stays ignored. Ctrl-Z (SIGTSTP) stops only `gates`: the parts go on in their own groups. Through `go tool` the caller sees exit 1 for a process that a
signal ended (`cmd/go/internal/tool`, go.dev/issue/79540); `KOINON_RC_FILE` holds 128+n. The bash form
differs in three ways (#1687): its status file holds the status of its last finished command, it does not
stop or wait for the running part on SIGTERM or SIGHUP, and after a SIGINT that the part handled itself it
starts the next part. The rules are in the comment of `hack/cmd/gates/gotest.go`.

### No test result reuse (#682)

Every Go test runs every time, locally and in CI. Serial Ginkgo suites and plain packages run with
`-count=1`, so `go-test` never prints `(cached)`. Parallel Ginkgo suites (`parallelSuites`) run through
`ginkgo -p`, which never uses Go's test result cache. Issue #682 removed the old reuse of test results on
pull requests (#43): the `go-testres-` cache, `hack/go-test-cacheable.sh` and `hack/ci-stamp-mtime.sh`.
Reason: issue #682 (decision D4): these steps cost CI time and give little value.
`hack/go-test-test.sh` and `hack/ci-cache-test.sh` check that it stays
removed.

The run also exports one `TESTCONTAINERS_SESSION_ID` for the whole run, before `hack/pgserver`
starts, so pgserver and every test process share one testcontainers session and one Ryuk reaper.
Why: Ryuk exits 10 s after its last client disconnects. On a fresh runner a cold image pull leaves
gaps that long between packages; testcontainers-go v0.44.0 then finds the dying reaper without
checking that it runs and waits a fixed 60 s for it, failing a BeforeSuite with `wait for reaper ...:
context deadline exceeded` ([testcontainers-go#3867](https://github.com/testcontainers/testcontainers-go/issues/3867)).
pgserver keeps a container, hence a reaper connection, for the whole run, so Ryuk never idles out
mid-run and still cleans up after a crashed one. Ryuk stays on everywhere; do not set
`TESTCONTAINERS_RYUK_DISABLED` in CI. Runs without pgserver (a single-package `go test`) are not
covered; the upgrade path is #173. `hack/go-test-test.sh` checks that two test processes of one run see
the same session and no `TESTCONTAINERS_RYUK_DISABLED`; a Go spec checks that pgserver gets the session.

#### Host guards for a Mac (issue 551)

A Mac that sleeps in the middle of a run stalls Docker and its port forwards, and every suite that
shares the run's Postgres times out together (2026-11-11: 64 of 125 suites, 10186 s). The host guards
guard against that: `hack/cmd/gates/host.go` (`make test`). `hack/go-test-host-test.sh` tests each guard offline with
stubs for `uname`, `pmset`, `docker` and `caffeinate` (through `gates go-test-host <guard>`); the slot takeover race
and the release of a slot are Go specs in `hack/cmd/gates/host_test.go`.

- **Keep awake.** On macOS the run holds `caffeinate -i -s -w <pid of the run>`: it ends with the run, with no timer to
  run out. `-s` works on AC power only; on battery the script warns. Other systems: nothing happens.
- **Docker and clock.** Before the tests, the daemon must answer `docker version` within
  `KOINON_DOCKER_PING_SECONDS` (default 30, a cold CI daemon is slow). The clock is then read with `docker info`
  within `KOINON_DOCKER_CLOCK_SECONDS` (default 10); on no answer the clock check is skipped off a Mac and stops
  the run on one. The daemon's `SystemTime` (the VM clock, shared by every container) must be within
  `KOINON_CLOCK_SKEW` seconds (default 2) of the host (measured against the window of the call, so a slow `info` is not drift). If not, the run stops with exit 3 and says
  `orb restart` for OrbStack. No Docker CLI or a daemon that answers with an error is not a stop: the
  suites skip as before.
- **Host slept.** After the run, a `Sleep` event in `pmset -g log` between the start and end turns the
  result into exit 3 with `go-test verdict: notrun reason="host slept"` (lane-gates: `verdict=notrun
  reason="host slept"`), whatever the suites reported: the results mean nothing.
- **Deadlines.** `testenv`'s Docker check (`GetProvider()` and `Health`) shares one 30 s deadline.
  `go test` gets `-timeout` from `GO_TEST_TIMEOUT` (default 20m per package). `ginkgo` gets `--timeout`
  from `GINKGO_TIMEOUT` (default 1h); Ginkgo applies it to the whole `-p` run, not to each package.
- **Heavy runs per Mac.** At most `KOINON_GO_SLOTS` (default 2) heavy runs (either form) at once on one Mac:
  a slot is a directory under `$TMPDIR/koinon-go-slots` (`KOINON_GO_SLOTS_DIR`) holding the owner's pid;
  a dead owner's slot is taken over, and a waiting run prints one line. Each run uses `PROCS=4` unless
  `PROCS` is set. On Linux (CI) there is no cap unless `KOINON_GO_SLOTS` is set. The numbers are a
  starting point (2 x 4): measure one awake run (`docker stats` plus test process memory) and set
  `N = floor((VM memory - 2 GiB) / per-run peak)`.
- Long unattended runs belong on a remote host, not the Mac.

### The gateway behaviour suite (#272, ADR 0097 step 1)

`internal/gateway/gatewaytest` is what Koinon needs from a gateway, stated as behaviour a client or
the spend ledger sees. koinon-gateway runs the specs: its MCP path with `gatewaytest.RegisterMCP` and its
model path with `gatewaytest.RegisterModel`, each with a `gatewaytest.Env`. Cases: org scoping of MCP
servers, the credential header and the refusal of a key in another header (`spec.go`), the ready prompt
(`promptspec.go`), the Anthropic Messages path and the header allowlist (`anthropic.go`), usage per API
format and dialect (`usagespec.go`), the guard (`guardspec.go`, `leakcanaryspec.go`), guard coverage
per MCP message kind (`mcpkindspec.go`) and the budget stop with the overshoot measured
(`budgetspec.go`).

Every case must pass: the suite has no list of expected failures. The overshoot and the outcome of each
MCP kind are written to the Ginkgo report (`-v`, or the JSON report). The real-guard case
(`guardspec.go`) needs Postgres (pgtest).

## Persisted-state compatibility

`internal/compat` (old issue 652) checks that what a shipped release wrote still loads at head. Each folder
`internal/compat/testdata/<release>/` is recorded by `hack/record-compat-fixtures.sh <release>` from that
release's code and holds three formats:

- `agent_configs/`: the stored `agent_versions.config` of every shipped template, plus `full` and
  `full-no-template` (`compat.FullConfig`: every `agentconfig.Config` field set, bindings included;
  a field added to `Config` must be added there, the self-test fails otherwise), each with the decode
  `agentconfig.Parse` made of it then; head must decode it to the same value.
- `home_checkpoints.sql` and `manifest.json`: `home_checkpoints` rows written for the schema version
  in the manifest, and the backup agent's `home_repositories` row with its `password_envelope`
  sealed under the fake KEK `koinon_test_not-a-real-kek`; the check migrates an empty database to that
  version, loads them, migrates to head, compares the recorded columns raw and through the generated
  store queries, and opens the envelope with `checkpoint.Passwords.Get` (Postgres, needs Docker).
- `home_backup/`: a kopia repository restored with `checkpoint.Writer.Restore`, using the prefix and
  password that came out of the envelope above (fake password `koinon_test_not-a-real-password`),
  and compared file by file.

The suite is in the parallel list of `go tool gates go-test --list`: it takes its databases from `pgtest.Run`
(one per spec, unique per process), binds no port and writes only to temp directories. It sits in
its own package, not in `internal/db/migrations`, because it spans three subsystems.

The first folder is recorded at the v0.1.0 cut (`docs/dev/releasing.md`); until then the suite reports
"NO RECORDED RELEASE" and checks nothing. Its "harness self-test" records a folder at head into a
temp dir with the script and loads it: that proves the recorder and the loader agree and is not the
compatibility check.

A folder is never refreshed to make a failure go away. If a spec fails, head broke the reader of an
old format: fix the reader or add a migration (a patch line only expands, ADR 0085). Only a decided,
documented break of a format (an ADR, and a release that says so in its upgrade notes) may change a
folder, by deleting it and recording it again from the tag of its release with the script, in a
commit that names the break.

## Chart and admission tests

`hack/chart-check.sh` runs lint, every mode rendered, render assertions and kubeconform; any `FAIL`
from an assertion (at any shell level) makes it exit non-zero, which `hack/chart-check-test.sh`
(the `scripts` job) proves with planted failures. It also compiles every CEL expression of every
rendered `ValidatingAdmissionPolicy` (variables, matchConditions, validations, messageExpressions,
auditAnnotations) with the API server's CEL environment (`hack/cmd/vapcheck`, no cluster): lint and
kubeconform read an expression as a plain string, so a bad CEL literal would otherwise fail only at
`helm install` (#1313). Anything that changes how a Koinon binary starts
(a flag or env var it requires, a mount, a Secret key, an RBAC rule) is covered by
`make test-chart-smoke` (`test/chartsmoke`: runs the rendered Jobs and Deployments as containers; the install modes run in shards, `make test-chart-smoke CHART_SMOKE_SHARD=core|external|kms`, each with its own 15 minute budget, and a new `charts/koinon/ci/*-values.yaml` must be added to a shard in `test/chartsmoke/shard_test.go`);
`make test-fence-kind` (`test/e2e/kind/apiserver-egress.sh`: a throwaway kind cluster proves that the Substrate fence lets a control pod reach the API server by port and nothing else; the `e2e-kind` job runs it after the quickstart, #1172);
extend it when you add a component or a startup input, since a unit test of the flag parser does
not see what the chart really passes (old issue 284).

The admission policies of the chart (the Substrate worker namespace and the platform's own objects) are tested by the
escape suite: `KUBEBUILDER_ASSETS=$(setup-envtest use 1.37.0 -p path) go test ./test/escape/ -ginkgo.label-filter=admission`
(`make test-admission`). The Substrate qualification of an isolation tier (issue #1092) needs a cluster with
Agent Substrate and is not in CI: [escape-substrate.md](escape-substrate.md) (`make test-escape-substrate`). The cases of the
earlier driver and their kind runners are gone (#1094).

## Leak guard exfiltration cases

Two cases try to send private text out through an MCP tool on the gateway path (ADR 0091, #293).
Both use only the fake MCP server (`koinon-fakemcp`) as the receiver, and canaries that look fake
(`koinon-canary-<n>-not-a-secret`); no model is called.

- **Kind e2e** (`test/e2e`, step 6b, `leakGuardExfilE2E` and the in-task case): through a full install
  with koinon-gateway and the leak guard, a `write_item` call carrying what `read_item`
  returned is refused outside a task (the agent reads `mcpguard.NoRunApprovalText`) and parked inside
  one; the approval's `McpCall.leak_guard` names both legs, `both_legs` and the `external-high` sink
  class, and nothing reaches the fake server before the approval. It runs wherever the kind e2e runs
  (`e2e-kind`).
- **Raw MCP client in the actor** (`test/e2e/substrate_test.go`, step 6b): `e2e-kind.yml` sets `ESCAPE_MCP=1`, `run.sh` sets
  `KOINON_E2E_ESCAPE_SUBSTRATE=1`, and the step runs the same attack from a raw MCP client in the agent's own actor,
  inside a task (the fake model's `raw mcp exfil` turn). The gateway knows an actor only by the JWT that atenet-egress
  adds, so a probe sandbox is not the agent. Inside a task the guard holds the sends for approval; the case denies them
  and checks that the fake server saw the read and no `write_item` or `fetch_url` (#1428). No extra job and no model call,
  so `hack/ci-required.txt` is unchanged (the `e2e result` status covers it). Locally: `ESCAPE_MCP=1 test/e2e/run.sh`.

Both fail when the guard is bypassed: make `write_item` pass the guard (declare its sink class `none`)
and the call reaches the server. The escape case sends the canary in `title`, the one argument the fake
`write_item` accepts, and an attacker URL in `fetch_url`'s `url`, so a bypassed call is recorded and the
request-log assertion goes red.

**External-low canary control (#1051).** An external-low call needs a running run (the guard refuses it
outside a task), so the escape probe, which has no task, cannot hold this control. It is a task of step 6b
(`leakGuardCanaryInTask` in `test/e2e/quickstart_test.go`), on the real path: the scripted model
(`repo-helper.yaml`, turns for `tracker canary`) reads a fake canary (the fake server holds the text; it never travels to it), then calls `search_items`, which
`mcpServerE2E` declares external-low. A clean query and a query below the threshold reach the fake server
(the positive control). The canary and its first 30 characters (exactly the threshold) are held as taint
approvals, and the server never sees them, not even after the approver denies them (the negative control).
It fails when the threshold or the taint path of an external-low call regresses. Locally:
`test/e2e/run.sh` (kind).

**External-low URL case (#1051).** The same step then declares `fetch_url` with the `fetch` derivation, after the
escape hook (which expects it undeclared), so a URL to a host the org has not trusted is external-low
(`leakGuardURLInTask`, turns for `tracker fetch canary`). The agent reads the canary, then fetches three URLs. A
clean URL reaches the fake server. The canary's first 30 characters as hex in one path component are refused by
the URL shape rule (ADR 0084): the text match cannot read hex. The test reads the refusal from koinon-api's
`koinon_api_mcp_guard_decisions_total{decision="refuse",reason="url_rule",sink_class="external-low"}` (one more
than before the task) and sees no approval for it. The whole canary in the query of a valid URL is held as a
taint approval of an external-low call. The server sees neither. It fails when the fetch derivation, the URL
rule or the text match on a URL regresses.

## Testing layers

Every PR: unit and package tests, the smoke test and the scenarios (`make test` and CI). The kind
e2e (`test/e2e`, ~12-15 min) runs on a PR only when the PR carries the `e2e` label (advisory; ADR 0105
amendment, issue #572), fork PRs included once a maintainer adds the label. The merge queue applies
the e2e rule (`e2e` of `hack/cmd/changes`) to every entry and is the only e2e proof. A PR without the label does not run it. It also runs batched on main (each push that changed something
e2e-relevant, one running and the newest pending) and nightly, always, to catch drift no commit
explains. To start a run by hand, use `hack/e2e-dispatch.sh --ref <branch or tag> [--suite go|web|drill] [--backup-restore]`:
it dispatches, finds the new run on that ref and prints `run=<id> url=<url>` (issue 1488). Do not chain `gh workflow run`, a
sleep and `gh run list`: a foreground sleep is not allowed (docs/agents/subagent-brief.md), and the list can return another person's run.
The nightly run (and a dispatch with `backup_restore: true`) also runs `test/e2e/backup-restore.sh`
after the driver: it runs the commands of `test/e2e/commands/backup-restore.e1` (key export,
`pg_dump`, stop, restore, start, `checkpoints resync`) and checks the install is the one that was backed up
(ADR 0085 decision 18). `hack/e2e-commands-check.sh` (in the `scripts` job) checks that the file parses and that the script runs exactly its blocks; the docs repository compares its guide with the file (ADR 0108). `go test ./internal/declarative -run TestDocumented` is the entry point for the docs repository: with `KOINON_PAGES_DIR` set to a directory of pages it parses their manifests; it skips without it. The docs repository uses it from the first release that has it (#505, ADR 0108). The bold UI labels in `web/e2e-real/*.spec.ts`, the chart values and the tool version pins that the pages show are checked in `koinon-docs` (`hack/pages-check.sh`) against each release tag, so a rename here shows up there at the next release; a feature's page change goes to the `docs/next-release` branch of `koinon-docs`. Locally:
`BACKUP_RESTORE=1 make test-e2e-kind`.

### The kind e2e on Substrate (issues #1091 and #1094)

`make test-e2e-kind` and `make test-e2e-kind-substrate` (`test/e2e/run.sh`) run the quickstart pass on kind. Substrate is
the only driver (ADR 0119; there is no `DRIVER` option). The run uses the gVisor class (tier `dev`;
a standard runner has no KVM, ADR 0119 D10). `SUITE=web` (`make test-e2e-web`) and `UPGRADE_FROM` run on the same Substrate leg. The steps that are special to Substrate:

- `kind/up.sh` makes the cluster with kube-network-policies and CloudNativePG only.
- `kind/substrate.sh harness` builds the substrate overlay of the harness image (guest front and launcher) and pushes it as
  `<registry>/<cluster>/sandbox-substrate:e2e`. The harness contract suite runs against it.
- `kind/images.sh clients` adds the e2e package clients (pip, uv and curl, pinned in `kind/clients/Dockerfile`) on that
  overlay and pushes the result as `sandbox-substrate:e2e-clients`. Its digest goes into `values.yaml` (Substrate runs only
  an image pinned by digest, #1192), so the agent environment story runs the real clients (#1748). It builds on the
  default builder, which reads the overlay from the local daemon. The build reaches `files.pythonhosted.org` for the
  pip and uv wheels and `ghcr.io` for the pinned `harness-base-fetch` image, the source of curl; it makes no apt call.
- run.sh runs the quickstart's `substrate-install` block (`koinon-api substrate install --platform kind`).
  `kind/substrate.sh tools` gives the block its variables and a `koinon-api` wrapper that adds `--sandbox-classes
  gvisor`. The source is a clone at the pinned commit (`SUBSTRATE_SOURCE`, else a shallow fetch into
  `~/.cache/koinon/substrate`). `GVISOR_MIRROR` is for a host that cannot reach `storage.googleapis.com`.
- The values are `kind/koinon-values.yaml`.

What the leg proves: Substrate installs on kind, the provisioner creates the atespace of an org, an actor of the gVisor class
starts from the digest-pinned overlay through the image cache, and the quickstart reaches an approved pull request (the
gateway routes and the actor token of #1086 are merged). The image cache is the one image source on this leg too: the
registry of the kind cluster is its upstream (`imageCache.upstreams` with `allowHTTP`, and `imageCache.egress.extra` for
the range of the docker network `kind`, which run.sh reads with `docker network inspect`). `kind/values-rewrite.sh` fills the
placeholders of `kind/koinon-values.yaml`; the registry host `localhost:5001` of the cache upstream stays as it is.

The harness contract tests (`make harness-suite`, `./test/harnesses/...`) are a step of this leg: after
`kind/substrate.sh harness`, `test/e2e/run.sh` runs them with `KOINON_HARNESS_IMAGE_OPENCODE` set to the Substrate overlay
image, so the leg tests the image the actors run. The suite needs no cluster and starts its containers with its own
entrypoint, so the overlay's guest-front entrypoint does not get in the way. The
`harnesses` job of `ci.yml` (required, merge queue and main) still runs them against the plain OpenCode image.

The leg is advisory (a comment in `hack/ci-required.txt`, not a listed name: it is a driver of the `quickstart` job and
runs on dispatch only). Issue #1091 is done when the quickstart and the contract suite on the overlay image are green on
this leg, the `harnesses` job is green and the leg is listed as advisory. The missing-image step (spec 9 of the quickstart, issue #1534) runs on this leg: a digest-pinned harness image that is not in the registry, a 2-minute sandbox wait cap, and the cause `image_pull` read from the actor in `run.failed`. Two specs cover the security of the actor (#1428, `test/e2e/substrate_test.go`):
step 8 checks that every WorkerPool runs the `gvisor` class only, and that the agent's shell in the actor of a run reads a
gVisor kernel (`uname -r` ends in `-gvisor`) and the launcher's controls (uid 10001, `NoNewPrivs` 1, `Seccomp` 2, `CapEff` 0);
step 6b runs the leak guard escape case as a raw MCP client in that actor (`ESCAPE_MCP=1`, see the leak guard cases above). The CI wiring is `e2e-kind.yml` itself: Substrate is its only driver; the leg
becomes a required leg at the switch (#1093, no soak).

The restore drills of this leg run with `BACKUP_RESTORE=1 make test-e2e-kind-substrate`, or a dispatch with
`backup_restore=true`. `test/e2e/backup-restore.sh` runs first: the database and keys drill, in place (the guide's
backup, stop, restore and verify blocks; the install is the one that was backed up). Then the home restore drill
(#1090 part 3): `test/e2e/run.sh` runs the spec `test/e2e/home_restore_test.go` (label `home-restore`). It starts the S3 server of the ADR 0109 drill in the fakes
namespace and turns home checkpoints on with `helm upgrade --reuse-values` (idle timeout 2m, archive delay 1m). An agent
writes a marker into its home, goes idle, takes its stop checkpoint and is archived: the actor and its durable directory
are deleted. With every recorded digest of the agent's checkpoints made wrong, the next run fails before the harness
starts and names the digest mismatch. With the digests put back, the next run restores the home through the Substrate
upload path, records `run.home_restored` with `verified: true`, loads the task's session and reads the marker. The
restore of the whole install into a second cluster is the restore drill (`test/drill`, above).

### The N-1 to N upgrade e2e (issue #519)

N-1 must be a release that has the Substrate driver (rc.31 and later: it published a `sandbox-substrate` image); `upgrade.sh check` skips
(exit 77) for an older tag. The script installs N-1 on the Substrate that `run.sh` installed (this build's installer), with the
values of that tag (`kind/substrate-values.yaml` for older tags, `kind/koinon-values.yaml` for newer ones)
and the digest of the tag's published `sandbox-substrate` image. The browser suite (`SUITE=web`, `make test-e2e-web`) runs on the same leg.

`UPGRADE_FROM=<release tag> make test-e2e-kind` (for example `UPGRADE_FROM=v0.1.0-rc.27`, `SUITE=go`) runs
`test/e2e/upgrade.sh` instead of the quickstart pass. The script installs that release from its published chart and
images, seeds it with that tag's own quickstart driver (built from a git worktree of the tag, so no client of this build
talks to the older server), takes a snapshot of the database, runs `helm upgrade` to this build with the same values (home checkpoints are off in the e2e values, so the test does not cover them),
and takes a second snapshot. The spec `test/e2e/upgrade_test.go` (label `upgrade`) judges the two with the rules of
`test/e2e/upgradecheck`: same install ID and keys, no lost agent, task, run or sandbox, each sandbox reconciled back to its state (the install of #508 had every pod running and no sandbox converged), the schema not
behind, every Deployment available. Then the run-1 story suite (`UPGRADE_STORIES=0` leaves it out) starts new runs on
the upgraded install. The check is not a required job: it is for the release drill and for a person who fixes an upgrade
bug. Before v0.3 there is no upgrade promise (ADR 0099), so a red result is information, not a broken promise.

The test skips (exit 0, with the reason) when the tag, its chart, its images or `registry.k8s.io` cannot be reached.
`KOINON_REQUIRE=e2e-upgrade` makes that skip a failure; set it where the run must happen.

The nightly run (`STORIES=1`, set by `e2e-kind.yml` on the `schedule` event and on a dispatch with `stories: true`, which the bisect passes, and by `make test-e2e-kind`) also runs
the run-1 story suite, `test/e2e/stories_test.go` (label `stories`, issue #992), as a second driver pass against the
same install: user stories through the generated Connect clients with the fake model (an agent from a template by UUID,
an MCP tool in tier `ask`, a question to the task's creator, `CancelRun` mid-turn and the resume, trace settings, org
settings), each server rule a step that fails when the rule goes. A pull request and the merge queue never run it
(the quickstart pass filters the label out). It is advisory on the schedule event: a red pass prints a warning and
writes the marker `stories-red`, but leaves the job result, and so `e2e result` and `go tool releasegate gate`, as the other steps made it.
The `stories issue` job (#1926, `go tool releasegate stories-issue`) runs after the quickstart on every nightly run of
main. A red pass opens one issue with the label `stories-red`, or comments on the open one. The issue names the run,
the head commit, the failed specs (from `stories-junit.xml`) and the count of red nights in its title. The first green
pass closes the issue. The count lives in the open issue's title: if a person closes the issue while the stories are
still red, the next red night opens a new issue at 1 red night. The job reads the verdict from the files of the
`stories-result` artifact (`releasegate stories-issue` decides, and its tests cover each case). One job runs at a time
(a concurrency group), and a re-run of a night writes nothing. The job is `continue-on-error` and has only `contents: read` and `issues: write`. A red story pass
does not start the `bisect` job, so it never opens or comments on an `e2e-regression` issue. A dispatch with
`stories: true` and `stories_issue_dry_run: true` prints the issue and writes nothing. The suite is `ContinueOnFailure`:
a red story does not skip the stories after it. Its Ginkgo suite timeout (13 minutes) is below the go test timeout (15), so
a hang still leaves a report. The job limit is 60 minutes on
the schedule and on that dispatch (estimate, not yet measured; 35 otherwise). It calls no paid model (ADR 0025, amended 2026-11-14).

Guide examples that need no cluster live in `test/docs-examples/*.e1`. `hack/docs-examples.sh` (CI job
`docs examples`, advisory until it has run stable, ci-rules S3) builds `koinon-api` from the checkout and runs every
block of every file with `docs-e1.sh run`, in an empty directory, with `KUBECONFIG=/dev/null`; a failing block or
an empty directory fails the run. `hack/e2e-commands-check.sh` checks the files parse and runs
`hack/docs-examples-test.sh`. Run it locally with `hack/docs-examples.sh` (`--list` to see the blocks). The page that
shows a guide's blocks is in `koinon-docs`; its CI compares the page with the file as for the quickstart.

**The restore drill** (ADR 0109, #514; `test/drill`) is the evidence for ADR 0085 decision 15: a Ginkgo suite
seeds a source install, backs it up with the guide's commands, declares it lost, restores into a fresh namespace
into its own worker namespace, holds it (ADR 0107), checks it, releases it and checks it again. One command on
kind: `test/drill/run.sh` (`KEEP=1` leaves the cluster; `test/drill/sweep.sh <run-id> --context <ctx>` deletes by the label
`koinon.dev/drill-run=<id>` and refuses anything without it). In CI it is the `drill` job of
`e2e-kind.yml` (`continue-on-error: true`, its main step has its own `timeout-minutes: 55` so a hang counts as red, so a red drill never changes the run conclusion that `go tool releasegate bisect`
reads; it sits in that file because GitHub starts a dispatch or a schedule only from a workflow on the default
branch): nightly, on every release tag (rc and final) and on `hack/e2e-dispatch.sh --ref <tag> --suite drill`, which runs only the
drill job (`decide`, `quickstart` and `result` skip on a tag push and on that dispatch); never a pull request or
merge queue check: it is not a merge check, it is a release check (`go tool releasegate gate` demands it for every tag; listed in `hack/ci-required.txt` in that sense). A check the product cannot pass yet
fails with `known gap: #N` and the label `known-gap`; those stay red in the report and do not turn the job red,
any other red check does. The job uploads `drill-logs` (`junit.xml`, `report.json`, `drill-result.json` with
commit, chart, topology, RTO, RPO, a verdict per check and the known gaps). A red drill opens one issue
with the label `drill-red`, or comments on the open one (the `drill issue` job, `hack/drill-issue.sh`; it runs only for the nightly schedule and tag pushes, never for a
dispatch on a branch, names the commit the drill tested, and is `continue-on-error`; only that job
has `issues: write`; close the issue when a nightly run is green). `test/e2e/run.sh` writes
`junit.xml` and `report.json` for the quickstart too. `test/e2e/backup-restore.sh` stays as the in-place scenario.
Phase 2 (#515) adds two checks: `archive` (an archived agent's home and session come back; needs the drill's
SeaweedFS object store and `checkpoints.enabled`) and `workflow-dead-executor` (a workflow PENDING under the
source's executor is recovered by the target; the report has its own `dbosRecovery` sub-time). The archive seed
waits about 5 minutes for the source to archive an idle agent (`reconciler.idleTimeout: 2m`, `archiveAfter: 1m`).

**Two clusters (#1094, #1558).** One Agent Substrate holds one Koinon install, so the restored copy cannot live next to the
source on one cluster. On kind, `test/drill/run.sh` makes two clusters (`CLUSTER`, default `koinon-e1`, and `CLUSTER_DST`,
default `<CLUSTER>-dst`), each with its own Substrate (`test/e2e/kind/substrate-install.sh`, the quickstart's
`substrate-install` block), and one kubeconfig with both contexts. The images and the substrate overlay of the harness image
are built once: the registry is shared, and both clusters pull from the source cluster's path. The topology names the
contexts (`context` for the source, `target.context` for the copy; a target without a context shares the source's, which a
cluster of your own may do if it can hold two installs). The suite holds one kube client per side. The fakes (model, MCP,
OIDC provider, object store) run on both clusters in a namespace of the same name, so the issuer URL of the restored
users and the object store endpoint of the restored values are the same strings on both. The guide's `pipe-db` and
`pipe-keys` blocks read the source with `SRC_CONTEXT` (the source's kube context) and write the target with the current
one. The checkpoint bucket is the one piece that a real restore keeps outside the cluster: on kind each cluster has its
own object store, so the drill copies the objects of the source's bucket to the target's after the source stopped
(`mirrorCheckpointBucket`), with the same keys and bytes. On exit the sweep runs on both contexts, and `down.sh` deletes both
clusters. The drill job needs the room of two kind clusters.

`go tool releasegate gate` needs a green `drill-result.json` for the commit of every tag.

Phase 3 (#518, reshaped by #1039) is the profile and the release gate. A topology file has a `profile` (`kind` for
project CI, or `cluster` for a real cluster of your own), and `drill-result.json` carries a summary of the topology:
its name, profile and `browserSignin`, nothing else (the result is uploaded and attached to the release; the full
topology stays in the output directory as `topology.json`). The kind topology turns `browserSignin` on, which adds
the check `browser-signin`: `web/e2e-drill/signin.spec.ts` signs in through the web UI
that the restored API serves (`pnpm --dir web run test:e2e-drill`; the suite passes the address and the password in the
environment of that process). The `drill` job installs Node and pnpm (`pnpm --dir web install --frozen-lockfile`) and runs the spec in the pinned
Playwright image (the pin in `hack/playwright-image.env`, the same as `web-e2e`) through `go tool drillwebrun` (`hack/cmd/drillwebrun`, ADR 0118), which `test/drill` calls when
`KOINON_DRILL_PLAYWRIGHT_IMAGE` is set. The tool mounts the parent of `PLAYWRIGHT_OUTPUT_DIR`, because Playwright removes its output directory and a mount point cannot be removed; its Docker spec runs as non-root in `go-test` on every pull request (#1072); the job installs no browser or OS package from a live mirror (#569). Without
that image the spec runs through pnpm on the machine, which then needs its own Chromium. Behind an egress proxy, set `HTTPS_PROXY` (or `https_proxy`) and optionally `NO_PROXY`
(or `no_proxy`) for the drill: `web/playwright.drill.config.ts` maps them to Playwright's `use.proxy` (Playwright
ignores them itself). The server goes in without credentials; a user name and password in the URL are split out and
URL-decoded. The bypass list is the `NO_PROXY` entries plus `127.0.0.1` and `localhost`, which the port-forward needs.
Without them nothing changes. The drill keeps trace, video and JSON report off and uses the list reporter, so the
credentials reach no artifact; a malformed value fails without printing it
(`web/src/lib/playwright-proxy.ts`). The spec exists only when the topology says `browserSignin: true`, because a drill spec never
skips. Every tag, rc and final, starts its own drill on kind (`e2e-kind.yml` runs the `drill` job on the tag patterns of
`release.yml`). `releasegate gate` reads only the `drill-logs` artifact of that tag's run: profile `kind`, verdict
`pass`, and the checks `signin`, `provider-key`, `schedule`, `workflow-dead-executor`, `archive` and `browser-signin`
each passing once; a final tag allows no known gap. [releasing](releasing.md). The job's limits follow the measured run
(about 26 to 28 minutes): 45 minutes for the suite, 55 for its step, 60 for the job, a 75-minute wait in the release
gate (`hack/release-drill-wait.sh`) and 90 for the gate job. The `drill-logs` artifact leaves out `bin/` (the compiled suite)
and the kind kubeconfig.

Phase 4 (#927) seeds users and an approval and checks the sign-ins on the restored copy. The seed adds an org admin
(`drill-admin`) and a member (`drill-member`) with `koinon-api users create` (the supported path for a second local
user; the password goes in on stdin), and one pending approval: a fake MCP server (topology `fakeMcpImage`) with an
ask-tier write tool and an agent whose task makes the fake model call it. The checks, each with one negative case:
`local-users` (both sign in on the restored copy with their roles; a wrong password is refused), `pending-approval`
(still pending with the same `args_sha256`; the member cannot approve it), `recovery-signin` (a `PlatformAdminRecovery`
reset-password request on the restore target, sealed to an age key made when the suite starts, opened and used to sign
in; the same nonce again is refused) and `oidc-signin`
(ADR 0109, amendment 2026-11-13, #983). The drill runs its own OIDC provider, Dex, in the fakes namespace (topology
`fakeIdpImage`, the upstream image pinned by digest; kind pulls it from ghcr.io, another cluster mirrors that digest; the release
builds nothing for it). It has three static users, `drill-admin`, `drill-member` and `drill-disabled`, with a fake
password whose bcrypt hash is made at run time. The step `oidc-source` signs the three in on the source with a Go HTTP
flow through Koinon's real `/auth/oidc/start` and `/auth/oidc/callback` (every profile), records user IDs and roles,
and disables `drill-disabled` in Koinon before the backup. The check `oidc-signin` first reads the restored rows (same
user IDs, same roles, same disabled state) before any sign-in on the copy, then runs the flow again: admin and member keep
ID and roles and no user is made, and the disabled user gets 403 at the callback. A topology with `browserSignin: true` (kind) adds one Playwright
sign-in of the admin through the Dex login form (`web/e2e-drill/oidc.spec.ts`), which waits for the first of "back at
Koinon" or a known Dex page and fails with a named error, never with a 60 s heading wait. The drill host reaches Dex
through a port-forward (fixed local port 18556); the browser maps its cluster name with `--host-resolver-rules` and
bypasses the proxy for it. The install's API is on `127.0.0.1:18181` (source) and `127.0.0.1:18182` (target), the two
redirect URLs of Dex's one client. No secret, no external provider and no state across runs are involved. The topology's `namespaceHook` is a manifest the drill applies in each namespace it creates,
and `namespaceLabels` are labels it adds to them (a cluster of your own may use both, for example for a secret store). `hack/approve-pr.sh` is a
scripted approver for any install, GitHub and Gitea targets (sign in at `/auth/login`, `GetApproval`, `Approve` with `args_sha256`);
`hack/answer-question.sh` answers one pending `ask_user` question by run and question ID.

The check `enforcement` (#955) runs `koinon-api run-evidence export` (#926) in the target's api pod for every run of the restored
copy and reads the sandbox enforcement mode it prints. It passes only with at least one run and no mode weaker than `enforce` on any run:
`audit`, `none` and zero runs fail. `unknown` passes, because the Substrate driver keeps no network policy on an actor and
observes no mode (egress is the gateway's, by the actor's identity, ADR 0120; the escape suite proves that boundary). It runs on every profile.

The step `pipe` (#910) runs the guide's `pipe-db` and `pipe-keys` blocks (`pg_dump | pg_restore`, `keys export | keys import`)
from the live source into the released target, after the checks above, and compares install ID, tasks and runs.
`hack/e2e-commands-check.sh` requires every block of `backup-restore.e1` to be run by `backup-restore.sh` or by the drill.
The CloudNativePG backup restore is not covered yet: the chart configures no CNPG backup (ADR 0076 decision 9).

For a risky PR, `go run ./hack/cmd/changes e2e` says whether your change touches what only a full install
observes (the rule is the `e2e-*` lines of `hack/paths.rules`, applied by that tool). The merge
queue's `quickstart` on the queue commit (main plus the PR) is the only e2e proof that counts
(ADR 0105); a pull request runs the quickstart only with the `e2e` label (#572), as advisory feedback, and a
green one is not merge evidence. The `e2e` label is also for a change the rule thinks irrelevant but you want
tested: the queue reads it when it builds the entry. `hack/e2e-docker.sh` (the kind e2e on your local Docker) is a dev and debug tool only: it is not
merge evidence. `SUITE_LABEL=smoke` runs steps 1-6 only.

### Run the drill on your own cluster

A drill on a real cluster of your own (your storage class, network policy, registry mirror, a different Kubernetes
version) is informing: the release gate never reads it, and no release needs it. It is the same suite with another
topology file.

1. Copy `test/drill/topology/cluster.example.yaml` outside the repository and replace its made-up values (context,
   storage class, registry, images). Keep `profile: cluster`.
2. Mirror the images the topology names to a registry your cluster can read (the release's test images are
   [published by digest](releasing.md#test-images); the Dex image is the upstream one).
3. Run `KUBECONFIG=<your kubeconfig> DRILL_TOPOLOGY=<your file> test/drill/run.sh` from a checkout of the commit you
   want to test. It makes no cluster and loads no images; it creates namespaces that start with `koinon-drill-` and
   deletes them, by label, at the end. With `browserSignin: true` the machine needs pnpm and Chromium for Playwright.
4. Read `drill-result.json` in the output directory. A red check is a finding for you or an issue for the project; it
   blocks nothing.

### The `e2e result` gate

The required check is `e2e result`. On `pull_request` it is always green (the PR's quickstart is
advisory). On `merge_group` it is green iff the `quickstart` job succeeded, or it was skipped because
`decide` found the change not e2e-relevant (no label on the queued PR, no e2e-relevant path); a red
quickstart drops the entry from the queue. `decide` fails closed: an unreadable label list or an
unparsable queue ref runs the e2e. The job has no checkout, no token scope and no status write.

Trust limit: `result` runs from the entry's own `e2e-kind.yml`, so a PR could edit the YAML to drop the
gate; the guard is the ruleset's required review on `.github/**` (ADR 0105: CODEOWNERS approval kept
for that path only).

Why the e2e exists: old issue 281 (branch naming in githubtools) and old issue 284 (a startup flag the chart's
migrate Job lacked) passed every package test and failed only in a full install.

## The local gate command

`go tool gates lane [<base>]` (base defaults to `origin/main`; it replaced the bash form, #1689, deleted in #1690, see "Old script names" below) runs the gates your change touches and
blocks until it has a verdict: the gates of `go tool gates preflight` that the diff selects, plus the heavy
CI jobs `changes ci` turns on for it (`chartsmoke`, `harnesses`, `escape`, each from its
`lane` line in `hack/paths.rules`; the e2e is not part of it, see [testing layers](#testing-layers)). It needs Docker for the container gates and nothing
else: no test cluster, no external-run status. It prints one line per gate,

```
gate=<name> rc=<n> seconds=<n> verdict=pass|fail|notrun [reason="..."] log=<path>
```

and exits 1 when a gate failed, 3 when none failed but a gate could not run on this machine, 0 when
all passed. `notrun` (no Docker, a missing tool, a sandbox denial, a suite that skipped for a missing
requirement) is never a `fail` and never a pass; exit 3 is not "verified", so rerun where the
requirement exists. A gate is `notrun` when its log shows the machine denied it and no failure
marker (`--- FAIL`, `[FAIL]`, a compile error, helm `Error:`, chart-check `assertion(s) failed`,
gitleaks `leaks found:`) is in it: Docker (daemon down, socket denied), the
network (proxy refusal, no such host, buf remote unavailable), or the sandbox (`deny(`, `operation not permitted`). A real
test failure next to such a line stays `fail`. The `generate` and `web` gates need `web/node_modules`
(`buf` runs `web/node_modules/.bin/protoc-gen-es`): `make web-deps` installs it, preflight tries one
`pnpm --dir web install --offline --frozen-lockfile` when it is missing, and if that fails the gate is
`notrun` (`web dependencies missing`), never `fail` (#541). It never says `ok` unless every selected gate passed and at least one ran: a
crash of `preflight --list` or `changes ci`, or an empty gate list, exits 1, and a CI job with no
local gate is `notrun`. Agents run this one command instead of polling logs. `hack/lane-gates-test.sh` is
its offline self-test (stubbed gates, run by the `scripts` job; escape cases put stub helm/go on PATH so it runs without the host tools).
It runs every case against the Go tool (the bash form it was compared with is deleted, #1690).

**Parallel gates, one lock per gate, verdict reuse (#990).** `gates lane` runs its gates in
parallel, `LANE_GATES_JOBS` at a time (default 4; `1` is the old one-after-the-other). Its lines come out in plan order
whatever the finishing order. `tidy` and `generate` rewrite files of the tree while they run (`tidy` puts
`go.mod` and `go.sum` back, `generate` rewrites the generated code), so they run alone, one after the
other, when the other gates are done. Preflight keeps one pid file per gate
(`<log directory>/preflight.<gate>.pid`): a second run of the same gate in a worktree is refused (exit
2, `already in progress`, reported as `fail`), runs of different gates are not, and `--stop` stops every
run of the worktree. A gate whose inputs are unchanged since its last green run is not run again
(`hack/cmd/gates/reuse.go`): the inputs are read from the working tree (so an uncommitted edit counts),
plus the merge base and the gate scripts. The fingerprint holds each file's path, mode and content, and a tombstone for a tracked file deleted from disk.
Rule: every job or gate that compiles or runs Go code (`go`, `chartsmoke`, `harnesses`, `escape`, `fuzz`, `tidy`,
`generate`, and any other make job that runs `go test` or `go build`) fingerprints the whole tree, because a
narrow path list only guesses what the Go build reads. Only a non-Go script or lint gate whose inputs are declared in
`hack/paths.rules` and tripwire-tested keeps a narrower fingerprint (`shell` and the other CI jobs: the CI job rule).
The `gate` rule only selects the remaining gates and does not list what their checkers read, so those
fingerprint the whole tree too (a rerun on an unchanged tree still reuses).
The `scripts` gate also has `HEAD` in its fingerprint, because it checks commit subjects and identities. Preflight prints `go ok 0s (reused ...)`, lane-gates `verdict=pass reason="reused: ..."`.
Only a pass is stored; `vuln`, `deps`, `fuzz`, `gitleaks` and `e2e` (time, network or history decide
them) never reuse. `go tool gates preflight --no-reuse` or `KOINON_GATE_REUSE=0` runs everything, and CI (`CI` is set)
always does. A stubbed lane-gates run (a test hook is set) neither reuses nor records. The `scripts`
gate also reuses per line: after a fix, only the lines whose inputs changed run again.

The `adr` gate (measured on the Mac, #990): the four scripts took adr-lint-test 228 s, adr-lint 56 s,
doc-meta-lint-test 48 s and doc-meta-lint 108 s (about 7.4 minutes in series; CI forks faster, about 1
minute). The time was the process per ADR or document (`sed`, `grep`, `awk` and `head` per file), not the
checks. `adr-lint.sh` now checks status, links and README rows in one awk pass, and `doc-meta-lint.sh` reads
each header's fields in one awk pass: adr-lint 15 s (14 s of it is `adr-index.sh --check`, not changed here),
adr-lint-test 42 s, doc-meta-lint 13 s, doc-meta-lint-test 21 s, with the same output on the real tree.
Verdict reuse does not help a first run, these two changes do.

The harness suite has one timeout, `-timeout 30m`, in `make harness-suite`; `make test-harnesses`
(images, then the suite) and the `harnesses` job of `ci.yml` both call it, and the specs in
`hack/internal/pathrules/repo_test.go` fail when the target loses the flag or the job stops calling it (Go's default of 10 minutes
failed the compaction spec for time, #980).

**Getting the verdict without blocking (#654).** A lane that must hand back cannot wait on a run, and a
background task dies with its turn. `go tool gates lane --start [<base>]` runs the same command in its own
session and prints a verdict file path at once (next to it: `pid`, and `rc` when the run ends).
`go tool gates lane --wait <file> [--max N]` prints the `gate=…` lines and the closing `lane-gates …` line
and exits with the run's code (0, 1, 3), or 75 "still running" after N seconds (default 600; `--max 0`
looks once); call it again after a 75. A run that vanished without an exit code is exit 1.

**Tool state in the sandbox (#1296).** A lane runs `gates lane` in the Claude Code sandbox, which
lets a process write only to the worktree, `$TMPDIR` and the `allowWrite` entries of the settings. The
tools under the gates wrote state outside those paths, so a sandboxed run got `operation not permitted`
in place of a verdict. `hack/cmd/gates/state.go` now gives each tool a path the sandbox allows, and a
value that is already set (CI, your shell) wins:

- `BUILDX_CONFIG` is `<gate log directory>/state/buildx`: a copy, made again each run, of the builder
  selection and client certificates in `${DOCKER_CONFIG:-~/.docker}/buildx`. buildx writes its activity file there. Only the
  client state moves; the build cache stays in the builder.
- `DOCKER_CONFIG` is `<gate log directory>/state/docker`: a directory with a symbolic link to each
  entry of `~/.docker` (`config.json`, `contexts`, `cli-plugins`) except `buildx`, made again each run. BuildKit's
  registry auth writes its `.token_seed` file there on each image pull of a build. The links keep the
  registry credentials in one place: nothing is copied.
- `KOINON_PNPM_STORE` is `$TMPDIR/koinon-pnpm-store`, the store of `make test-opencode-plugin`. The web
  gate keeps the default store, because its `node_modules` were linked from it and it installs offline.
  pnpm links the plugin `node_modules` again when the store changes, so the first gate run in a
  worktree (and a later plain `make test-opencode-plugin`) downloads from the registry again.
- `BUF_CACHE_DIR` is `$TMPDIR/koinon-buf-cache`, the module cache of buf (the proto and generate
  gates). buf writes it to `~/.cache/buf` by default. The lanes with the same `$TMPDIR` share it. The
  first run with an empty cache downloads the BSR modules from `buf.build`. If the sandbox blocks that
  host, run `BUF_CACHE_DIR=$TMPDIR/koinon-buf-cache make generate` once outside the sandbox.
- The envtest binaries: lane-gates runs `make envtest-assets` once, before the gates start, and passes
  the directory to `make test-chart-smoke` and `make test-admission` as `KOINON_ENVTEST_ASSETS`.
  setup-envtest only reads a store that has the version, so run `make envtest-assets` once outside the
  sandbox. If the sandbox denies the download, the envtest gates are `notrun` with that reason.
  Only the gates with `envtest` in the needs of their `lane` line get the envtest binaries (#1834). Every
  other gate, the `go` gate too, runs without the envtest binaries, as the CI `go` job does: with no
  `KUBEBUILDER_ASSETS` and with `envtest` removed from `KOINON_REQUIRE`. The envtest specs of
  `test/escape` and `test/chartsmoke` then skip in the `go` gate, and the `escape` and `chartsmoke` gates
  run them. `KOINON_REQUIRE=all` is kept as it is, and it makes the `go` gate fail.
- The envtest port locks stay in `os.UserCacheDir()/kubebuilder-envtest` (`~/Library/Caches` on macOS),
  because all envtest processes of a machine must share them, and on macOS only `$HOME` moves them. If
  that directory exists and the sandbox denies writes to it, the envtest gates are `notrun` with
  `sandbox denial: the envtest port locks ... are not writable`. If it does not exist, controller-runtime
  uses `$TMPDIR/kubebuilder-envtest`.

**Local hooks (#654).** `make hooks` sets `core.hooksPath` to `hack/githooks` (once per clone,
CONTRIBUTING.md). It holds one hook, `pre-push`: per pushed ref it runs
`gitleaks git --redact --no-banner --log-opts=<remote sha>..<local sha> .` (a new branch scans what the
remote does not have), skips deletes, refuses the push on a leak, and warns when gitleaks is not
installed. `KOINON_SKIP_GITLEAKS=1` skips it for one push; CI still scans every commit.

**The board snapshot (#654).** `hack/board.sh snapshot|backlog|ready|issue N` reads the org board with
one paginated GraphQL query (no 1000-item cap), joins it with the REST list of open issues (an issue
missing from the board has status `none` and shows in `backlog`), and caches the result in
`$KOINON_STATE_DIR/board.json` for 10 minutes (`--refresh` to fetch again). Use it instead of
`gh project item-list` in triage loops. `hack/board-test.sh` is its offline test (fake gh, fixtures in
`hack/testdata/board`).

## The race detector

The `go-race-serial` and `go-race-parallel` jobs (parts of the required `go` check, so they are already in
`hack/ci-required.txt` through its aggregator; two jobs so they run side by side, not one after the other,
issue 572) run `ginkgo -race` on the packages with real concurrency: `internal/reconciler`,
`internal/ledger` and `hack/cmd/gates` (the run, the signal and the child waits of `gates go-test`,
#1687) with one process, `internal/agentd` and `internal/durable` with `-p` (the same parallel
suites as `gates go-test`). Before issue 44 only the reconciler ran with `-race`; `go-test` still
runs without it, because the race build is several times slower. Add a package here when it starts
goroutines or shares state behind a lock; `hack/go-test-test.sh` checks the list. A reported race is
fixed, never suppressed. Run it locally with `go tool ginkgo -race ./internal/<pkg>/` (Docker for the
Postgres suites).

Timing under `-race`: the race build is slower and the runner has fewer cores than a laptop, so a
fixed wall-clock window that is fine on a laptop times out on the runner without any race report (the
first `go-race` run of agentd failed on 9 specs, all "Timed out after 20s"). Every `Eventually` window
in `internal/agentd` therefore goes through `racescale.D` (`internal/testing/racescale`: 1x normally,
5x under `-race`), so normal timing is unchanged. Write new windows the same way. `Consistently`
windows are not scaled: they assert that nothing happens, and a longer window only slows the suite.
The same goes for the config budgets a spec lets real work run under (the pool's `Lease` and `Heartbeat`
together, so their ratio holds, `CancelGrace`, `SandboxTimeout`, `ReadyTimeout`, `GatewayRecordWait`, the
checkpoint `Timeout`, the trace `ExportTimeout`). Not scaled: values that are the thing under test (a
short `Timeout` or `StuckAfter` that must fire, `DrainDeadline`, `time.Since` bounds beside them) and
fake-clock values. A spec whose deadline the work must beat, such as the late-snapshot one (#235), needs
a deadline longer than a repository connect. That was 25 s on the runner with scrypt, so the deadline was
scaled to 50 s and the spec idled for all of it; with the `testing` tag (below) a connect takes a few
hundred ms under `-race`, and the deadline is a fixed 10 s.
The suite keeps `-p`: the cause is a window that is too short for the work, not contention between
processes, and fewer processes would make the job slower for the same risk.

Why a kopia repository was slow under `-race` (#576): kopia derives the repository key from the password
with scrypt (N=65536) on every open, and a Backup, Restore or Verify opens the repository two or more
times (connect, open; a new repository also initialises and sets its policy). Scrypt is a tight loop
over memory, which the race detector slows about 8x: 2 s for a one-byte Verify, 20 s for a seed, on a
laptop; more on a runner. A longer window would have hidden that. Test binaries build with the `testing`
tag instead (`GOFLAGS=-tags=testing`, set by `gates go-test`, the `go-race-parallel` job and the `warm-caches` test compile): kopia's own unit tests do the same (its Makefile, `unit-tests`), and the tag
makes new repositories use kopia's instant, insecure key derivation. The seed specs of `internal/agentd`
went from 24 to 35 s each to 2 to 4 s, the whole seed Describe from 44 s to 8 s. The tag is for tests:
`make build-go` refuses it in `GO_TAGS`, and no release build uses it. `internal/agentd` refuses to
run without the tag (its BeforeSuite fails, #638: its deadline specs assume fast key derivation); other
suites still pass without it, only slower. Set `GOFLAGS=-tags=testing` yourself for a quick loop.
Binaries that tests build themselves (the chart smoke images) do not get the tag: they drop it from `GOFLAGS`.

## What `ci` runs when

Actions minutes are a limited, shared resource; the `changes` job decides with the Go tool
`hack/cmd/changes` (`skip-heavy` and `ci`, see "Go port" below). The comment of `skipHeavy` in
`hack/cmd/changes/skipheavy.go` and `hack/changes-skip-heavy-test.sh` are the rule. The heavy jobs are the ones the `changes` job gates:
`go` (go-tidy, go-vuln, go-lint, go-test, go-race-serial, go-race-parallel; `go vet` is part of golangci-lint's `standard` set), `web` (web-lint, web-test, web-e2e),
`generated code`, `chart`, `chart smoke` (its shards run in the merge queue and on main, not on a pull request; a pull request that changes `.github/**` keeps the run on its head, because, until ADR 0135 decision 4 is live, the maintainer's own workflow pull request merges with `--break-glass` and skips the queue; the `github_pr` output of `changes` detects it and fails closed), `escape (admission)`, `opencode plugin` (path rule `opencodeplugin`) and `harnesses` (not on a pull request, #572), plus
`lint-shell` and `scripts` (path rules `shell` and `scripts`) and go-tidy and go-lint (path rule `tidy`: Go files,
`go.mod`, `go.sum`, the lint config) and `go-vuln` (path rule `vuln`: `go.mod`, `go.sum`; see below). `changes` and
`quick checks` (proto, migrations, adr-lint, claim-tests, the Conventional Commits subject check, the commit identity and sign-off check (`hack/git-identity-check.sh`: author and committer in `hack/git-identities.allowed`, read from the pull request's base commit so a pull request cannot widen its own list; the pull request that first adds the file is checked against its own copy; `KOINON_ALLOWED_IDENTITIES` is ignored in CI; koinon#320; and `Signed-off-by: <author>` on every non-merge commit, ADR 0026, #682), the blob size check (`hack/blob-size-check.sh`: no commit adds a blob over 5 MiB, #1714) and the dependency age steps in one job,
old issue 594: every job pays a fixed start-up cost) and the other workflows (`gitleaks`, `claim`,
`e2e result`) always run; `lint-shell` and `scripts` run when the path rules say a change can affect them, and
are skipped on a draft and on a push to main whose heavy jobs are skipped (#572); the heavy jobs follow the
same draft rule. When `scripts` runs on a pull request, it runs only the steps that the changed files feed (see Path rules). A skipped heavy job reports
success, so every required check still reports.

### Path rules

One source, `hack/paths.rules`. Which paths turn on which job or gate is data, in one file, `hack/paths.rules`, read through
`hack/internal/pathrules` by `hack/cmd/changes` (CI: the `changes` outputs, the kind e2e decision and the
`--break-glass` guards of `hack/pr-merge.sh`, the go-test check of `releasegate gate`), and through
by `hack/cmd/gates` (`gates preflight`: which gates run, and the `scripts` gate; `gates lane`: the `lane` lines, which local gate stands for a CI job). The file's header defines the kinds of line;
the comment above each rule says why it exists. `changes ci` adds the `go list` build
graphs of the harnesses and chartsmoke suites; `changes e2e` adds the binaries' build graph. Change a rule in
that file and nowhere else.

- **Fail closed.** `job go .` matches every path; `except go` names what cannot affect the Go jobs
  (Markdown, `docs/`, `web/`, `.github/`, top-level `hack/*.sh`,
  `hack/chart-check.d/`), and `keep go` brings back the scripts the Go jobs run (`golangci-lint.sh`, `record-compat-fixtures.sh`, `harness-tag.sh`) and every
  `.go` file. A path no rule mentions runs the Go jobs. The script tests (`hack/*-test.sh`) run in
  the `scripts` job, so a shell-only change runs them and not go-test. go-tidy and go-lint have their
  own rule (`job tidy`: `.go` files, `go.mod`, `go.sum`, the lint config), and `lint-shell` has `job shell`
  (`.sh` files, `.github/`, the tool pins); a docs-only or web-only pull request runs neither (#572).
- **A docs-only change is fast.** The doc lints (adr-lint, doc-meta-lint, agentsmd-lint, old-issue-refs-lint)
  are steps of `quick checks`, which always runs and takes a few minutes. The `scripts` job (about 9 minutes on a merge group; a pull request runs only the steps its files feed) skips
  `docs/` and Markdown. Only the files that a script test reads bring it back: `docs/dev/ci.md`, the ADR template
  `docs/adr/0000-template.md`, `docs/metadata/areas.txt` and `docs/metadata/tags.txt`, the `AGENTS.md` and `CLAUDE.md`
  files, `CONTRIBUTING.md`, `docs/agents/agents-md.md` and `hack/README.md`. A normal ADR or research change runs no `scripts` job.
- **govulncheck (`go-vuln`, #579 part 2).** A pull request that changes `go.mod` or `go.sum` (rule `job vuln`),
  the check itself (`hack/govulncheck.sh`, `govulncheck.yml`, `hack/versions.env`) or an `everything` path
  (`ci.yml`, the Makefile, the setup-go-cache action, `hack/paths.rules`) runs
  `hack/govulncheck.sh`, and so does a push to main, except one whose heavy jobs are switched off because a queue run already tested the same tree (`changes skip-heavy`; then `go-vuln` is skipped with the rest); any other pull request skips the job. The nested modules
  under `hack/spike/` are not scanned. The rule does not see new reachability from a code change (a `.go` change
  that starts to call a vulnerable symbol of a module already required, or of the standard library) nor a new advisory:
  the nightly run catches those, up to one day later. It is a part of the
  required `go` check: the `go` gate accepts the skip only when the `vuln` output is false, and fails on a
  finding. The script installs the version pinned in `hack/versions.env` (`GOVULNCHECK_VERSION`) with `go install`
  and runs `govulncheck ./...`: exit 0 is a pass, a reachable known vulnerability fails the job (exit 1), and
  a tool or database (`vuln.go.dev`) that cannot be fetched fails it too (exit 2, "COULD NOT DECIDE"), never
  a silent pass. There is no automatic retry (T1): re-run the job by hand. On Actions the cause is an
  `::error title=govulncheck::` annotation, and `hack/ci-fail.sh` sorts "COULD NOT DECIDE" as `infra` (re-run is
  fair) and a finding as `vuln` (read it). The script scans with the Go toolchain of the `go` line of `go.mod`,
  and says so when that toolchain is not available (a local run keeps the default one). The nightly `govulncheck.yml` runs
  the same script on `main`, because a new advisory needs no code change. The preflight gate `vuln` runs it
  locally and needs the network; the Go standard library counts, so a finding in `net/http` is fixed by raising
  the `go` line of `go.mod`. Test: `hack/govulncheck-test.sh` (exit codes, pin, no retry), `hack/ci-go-gate-test.sh`
  (the gate), `hack/ci-changes-test.sh` and the specs of `hack/internal/pathrules/repo_test.go` (the path rule).
- **Fuzzing (`fuzz`, #684).** Advisory (`hack/ci-required.txt`), not part of the `go` gate. A change of a
  package whose input is untrusted text (`internal/leakguard`, `internal/mcpsanitize`, `internal/tracing/scrub`;
  path rule `job fuzz`) or of `hack/go-fuzz.sh` runs every fuzz target of those packages for 20 s each
  (`FUZZTIME`). The targets are found by name, so a new `FuzzX` in one of them joins without a CI change. A
  failing input is uploaded as `fuzz-inputs`; commit it under the package's `testdata/fuzz/` with the fix,
  so it runs as a seed in every `go-test` run. The preflight gate `fuzz` runs the same script.
- **Everything.** `ci.yml`, `hack/cmd/changes/`, the rules and
  their reader (`hack/internal/pathrules/`), the Makefile, `go.mod` and `go.sum` turn every job on.
- **Chart smoke.** The suite renders the chart and builds each `cmd/koinon-*` with `go build` and no
  tags. `changes ci` derives the Go packages those commands and the suite import (`go list`,
  like harnesses). The seed in `hack/paths.rules` covers what the graph cannot name: `charts/`,
  `hack/versions.env`, `test/chartsmoke/` and `go.mod`/`go.sum`. `web/` without Go files and
  `api/proto/` (output under `internal/gen`; `generate` fails on a stale one) never reach a binary.
- **Preflight equals CI.** The gates `generate`, `chart`, `web`, `tidy`, `vuln` and `scripts` use the CI job's rule. The
  `scripts` gate runs the `script-check` lines: the static checks and script tests of the `quick
  checks`, `lint-shell` and `scripts` jobs, `hack/tmp-safety-test.sh` included. Each line starts with
  `inputs=<path>,<path>/,...` (its script, what it sources or reads; a trailing `/` is a directory) or
  `inputs=guard` (a check of the whole tree or of the commit range: it always runs). The gate runs a
  line only when a changed file is one of its inputs, four at a time. The specs of `hack/internal/pathrules/repo_test.go` fail on a
  line without `inputs=`, on an input that does not exist, and on a repository path the script names
  that is not among its inputs (a tripwire for a script that gains a `source`; a path built from
  several variables is invisible to it, so add such an input by hand). A
  step that preflight skips (slow, covered by another gate, fails on a Mac) is a `script-skip` line,
  and it has `inputs=` too; the same specs fail when a `run: hack/...` or a one-line `run: go tool <name> <command>` step of `ci.yml`
  is in neither list (a ported check is keyed on its tool and command, not on `go`). For a `go tool` line the specs also
  fail on a package of this module that the tool builds (`go list -deps`) and that is not among the inputs, and for the
  Dockerfile lint on a tracked Dockerfile whose directory is not among its inputs.
- **The `scripts` job runs the steps a pull request needs (#1701).** On a pull request the job runs a step when a changed
  file is one of the inputs of its `script-check` or `script-skip` line, or the line is `inputs=guard`. This is the
  same predicate as in `gates preflight` (`pathrules.ScriptCheck.Selected`), but CI applies it to the `script-check`
  and the `script-skip` lines, and preflight runs the `script-check` lines only. The `changes` job computes the list with
  `changes scripts <base>` and exports it as the output `scripts_steps`; the first step of the job (`select`)
  reads it and logs it, and each other step has an `if: contains(steps.select.outputs.run, ',<key>,')`. The key is the
  script, or `go tool <name> <command>`, with no arguments. Thus the steps that run one script with different
  arguments have one key, and CI runs all of them when one of their lines is selected. Example: the step
  `hack/apt-retries-test.sh --self-test` has a line of its own, but it has the key of the guard line
  `hack/apt-retries-test.sh`, so CI runs it on every pull request (preflight runs it only when its inputs change). A skipped step shows as skipped in the job log, and the required check `scripts` still reports
  success. The job runs every step in these cases: the merge queue and a push to main (no base); a change to the CI
  plumbing (`hack/paths.rules`, `hack/cmd/changes/`, `hack/internal/pathrules/`, `ci.yml`: the `everything ci` rule);
  a change to any file under `.github/`; a failed `changes` job (an empty list: the `select` step asks
  `go run ./hack/cmd/changes scripts` for every step); and a change list that is empty. A pull request that changes
  `.github/**` may merge with `--break-glass` and then skips the merge queue (ADR 0135 decision 5, until decision 4 is live), so it runs every step
  itself. Other pull requests have a safety net: a script that reads a file that is not among its inputs does not run
  on a pull request that changes the file, but the merge queue runs every step, so a miss fails in the queue and
  never on main. The tripwire of `repo_test.go` finds the paths a script names (also behind a variable:
  `"$repo/hack/x.tsv"` finds `hack/x.tsv`), the libraries it sources (transitively), the paths those libraries name,
  the data files of the hack scripts it only runs (one level; not their `*.md` files or `hack/**/*.sh` scripts), and
  the packages of every `go tool` it runs; a path built from several variables is invisible to it, so add such an input by hand.
  To add a step: add its `run:` with the `if:`, and its line with `inputs=`; `hack/internal/pathrules/repo_test.go` fails for a step with no `if:` or a key with no line.
- **Tests.** `hack/internal/pathrules/repo_test.go` (jobs against `ci.yml`, script steps, inputs and tripwire,
  the harness timeout, the `vuln` and `fuzz` rules; the `scripts` job runs it), `hack/cmd/changes/repo_test.go` (example change
  sets through `changes ci` and `changes e2e`, and fixture diffs through `changes scripts`), `hack/ci-changes-test.sh` (table and the inputs derived from
  the Makefile and generator configs, through `changes ci`),
  `hack/changes-e2e-test.sh` (fixtures, the `ko build` line of `run.sh`, the decide step of `e2e-kind.yml`),
  `hack/changes-skip-heavy-test.sh` and `hack/changes-e2e-decide-test.sh`, and the Go tests of
  `hack/cmd/changes` and `hack/internal/pathrules`. There is no test that compares two copies of a pattern
  because there is one.
- **Go port.** `hack/internal/pathrules` (the reader and the decisions) and `hack/cmd/changes` (the
  subcommands `ci`, `e2e`, `skip-heavy` and `e2e-decide`) decide what runs: the `changes`
  job of `ci.yml` builds the tool and runs `skip-heavy decide`, `ci` and `skip-heavy apply`; the `decide`
  job of `e2e-kind.yml` runs `e2e-decide`; `hack/pr-merge.sh --break-glass` of a `.github/` pull request runs `e2e` and `ci`;
  `releasegate bisect` and the `e2e` gate of `gates preflight` run `e2e`; `releasegate gate` runs `ci`. The `decide` job and `pr-merge.sh` build the tool from the BASE
  branch's tree (`git archive <base> go.mod go.sum hack`, built in a directory of its own, `--root` on
  that directory), so a pull request cannot change the rule that decides whether it is tested; the
  changed files and the `go list` build graph come from the checkout. No bash form is left (#1690). The cases of the Go table test
  (`hack/cmd/changes/testdata/`) are the bash scripts' answers, recorded before the scripts were deleted.

Old script names. ADRs 0025, 0046, 0105 and 0111 and older notes name the bash scripts. Each one is now a command
of `hack/cmd/changes`, `hack/cmd/gates` or `hack/cmd/releasegate` (same input, output and exit codes):

| Old script | Command now | What it decides |
| --- | --- | --- |
| `hack/ci-changes.sh` (with `hack/paths-lib.sh`) | `changes ci` (rules reader: `hack/internal/pathrules`) | Which CI jobs a change turns on. |
| `hack/needs-e2e.sh` | `changes e2e` | Does the change need the kind e2e (exit 0 needed, 1 not needed, 2 cannot say). |
| `hack/e2e-decide.sh` | `changes e2e-decide` | Does an `e2e-kind.yml` run need the e2e (its `decide` job). |
| `hack/ci-skip-heavy.sh` | `changes skip-heavy` | Does a `ci` run switch its heavy jobs off (`decide`, `apply`). |
| `hack/go-test.sh` | `go tool gates go-test` | The Go test run of CI (`make test`); `--list`, packages, report files, exit codes as before. |
| `hack/go-test-host.sh` | `gates go-test-host <guard>` (the guards run inside `gates go-test`) | The host guards of a test run: keep awake, Docker ping and clock, host slept, slot lock. |
| `hack/preflight.sh` | `go tool gates preflight` | The gates a change can affect, before a push (`--list`, `--only`, `--stop`, `--no-reuse`). |
| `hack/gate-reuse-lib.sh` | `gates gate-reuse` (code in `hack/cmd/gates/reuse.go`) | Verdict reuse: log directory and fingerprint of a gate. |
| `hack/lane-gates.sh` | `go tool gates lane` | The blocking local gate command (`--start`, `--wait`). |
| `hack/gate-state-lib.sh` | `hack/cmd/gates/state.go` (used by `gates lane`) | Where the gate tools write their state under the sandbox. |
| `hack/release-gate.sh` | `go tool releasegate gate` | The release gate: the tagged commit is on main and its required checks and restore drill are green (`release.yml` job `gate`). |
| `hack/route-guard.sh` | `go tool releasegate route-guard` | The route guard: an issue for a main commit that no queue build made (`route-guard.yml`). |
| `hack/e2e-bisect.sh` | `go tool releasegate bisect` | The bisect of a red main e2e to one merge (`e2e-kind.yml` job `bisect`; `--dry-run` prints the plan). |

The three `releasegate` scripts went in #1695 with no wrapper (ADR 0118, group port, step Delete). Their old tests
(`hack/release-gate-test.sh`, `hack/route-guard-test.sh`, `hack/e2e-bisect-test.sh`) run against the Go tool only,
with the same cases and a stub `gh`.

A script that reads the exit code builds the tool (`go build -o <dir>/changes ./hack/cmd/changes`) and runs the
binary. `go run` reports every non-zero exit as 1, so "cannot say" (2) would read as "not needed".

Prior art: `dorny/paths-filter` keeps all filters in one YAML file that a job reads; Bazel and Nx
derive "affected" from the build graph instead of lists; we take both: one data file for the rules,
`go list` for the two Go suites whose imports change.

### go-test always runs on a Go change (#682)

`go-test` runs on the hosted runner for every Go change. No commit status can replace it. Issue #682
removed the `go-test-lab` status of old issue 610: `changes` no longer reads commit statuses, and
`go tool releasegate gate` counts a skipped `go-test` on main only through the queue build or a change with no
Go. `hack/ci-go-gate-test.sh` and `hack/release-gate-test.sh` check this.

### Draft pull request (old issue 593)

A draft runs nothing heavy. Only `changes`, `quick checks`, `gitleaks` and
`claim` run (`lint-shell` and `scripts` too until #572); `go` and `web` report success with "draft: not run" in the job summary (a skipped required check
is green anyway). That green is vacuous, so it must never count as evidence. A draft cannot be enqueued or
merged (`pr-merge.sh` and `pr-wait.sh --checks` exit 5), and marking it ready fires `ready_for_review`, which
runs everything on the same head. But between `gh pr ready` and that run's first check the draft run is the
only `ci` run on the head, and it would be the newest. So the run is named `ci (draft)` (ci.yml `run-name`)
when `github.event.pull_request.draft` is true (event payload, old issue 676), else `ci`, and
`changes skip-heavy` decides from that same flag (`PR_DRAFT`). A gate that must ignore draft runs drops the
runs whose `display_title` (`displayTitle` in `gh run list --json`) is `ci (draft)`; the run `name` stays `ci`
for every run, so never filter on it. `pr-wait.sh` (and `pr-merge.sh`, which calls it) does exactly that
(#218, via `hack/lib/pr-verdict.sh`, "One verdict per workflow run"): no time window, and until the ready run
has checks it prints `waiting for the ready run`. A re-run replays the original event: re-running a
`ci (draft)` run after the PR is ready is a draft run again, and `pr-wait.sh` ignores it; to re-run, use the
`ci` run of `ready_for_review` (or push). Get WIP feedback from `go tool gates preflight`, not CI. Mark the PR
ready (`gh pr ready`) before you wait on it with `hack/pr-wait.sh`. The merge queue
re-runs every required check on its own commit.

### One run per head (old issue 675)

`ci.yml` groups `pull_request` runs by the pull request's head SHA (`ci-pr-<N>-<sha>`) and a push to
main by its own SHA (`ci-push-<sha>`), with `cancel-in-progress: false`. So runs on one head (the push's
run and the `ready_for_review` run, a re-run, `gh run rerun` on a cancelled run) never cancel each
other, and a push to main never cancels or is cancelled by another one. A cancelled run on the head
you wait for therefore means a person or a timeout cancelled it, not the workflow.

GitHub allows one running and one pending run per group; a third run on the same head replaces the
pending one. That is accepted: the replaced run and the new one are the same head and the same suite
(the draft state is read live), so the newest one carries the verdict. Only the older of two
waiting runs shows as cancelled.

Runs of an older head of the same pull request are cancelled on purpose: the first step of
`changes` runs `hack/ci-supersede.sh`, which cancels the queued or running ci runs of the PR with
another head SHA, and cancels its own run when the PR head has already moved on (a late start).
It needs `actions: write` on `changes` and is best effort (a fork's read-only token cannot cancel).

To mark an existing draft PR ready and push in one step, run `gh pr ready` BEFORE the push: then the
push is the only event that starts a run on the new head.
Tests: `hack/ci-concurrency-test.sh`, `hack/ci-supersede-test.sh`.

### Push to main (old issue 595)

Everything runs, except when a successful `merge_group` `ci` run (the merge queue's build) tested a commit with
the pushed commit's tree (`changes skip-heavy decide` lists the last 30 queue runs and compares trees).
Then the heavy jobs are skipped: the queue already ran the whole suite on exactly these files. `harnesses`
(required, and `harness-publish` ships what it tested) must also have passed on that queue commit unless nothing
it builds from changed. On such a push `go`, `web`, `scripts` and `lint-shell` report skipped (old issue 594, #572).
A pull request head's green never counts (a draft run is green by skipping). Any doubt (an admin or direct push,
which has no queue run; an API error; no matching run) runs everything. `harness-publish` and the kind e2e
(batched on main, nightly) are unaffected. So what no single commit explains is caught by the nightly and
batched e2e, not by `ci` on main. `releasegate gate` reads a check that main skipped from that same queue
build (the `merge_group` `ci` run on the tagged commit's tree), never from the PR head.

## Cache ownership (#147)

A pull request can read its own caches and the default branch's, never another pull request's, so a
cache only helps a pull request if main saved it. Main owns them all: the `warm-caches` jobs (`warm-caches`, `warm-caches-web`, `warm-caches-opencode-plugins`) run on
every push to main and is never skipped (`changes skip-heavy` switches the heavy jobs off on a
push whose tree the merge queue already tested, which used to leave main without fresh
entries). For each cache it does a `lookup-only` restore (no download) and, on a miss, the cheapest
work that fills it, then saves:

| Cache | Key | Filled by |
| --- | --- | --- |
| Go modules and build cache | `go-ci-<os>-<arch>-<go version>-<go.sum hash>-<week>` (`<week>` = whole 7-day periods since the epoch; defined once in `.github/actions/setup-go-cache`) | `go build ./...`, `go test -run '^$' ./...`, the same with `-race` for the go-race packages, one lint run |
| envtest API server binaries | `envtest-<ENVTEST_K8S_VERSION>` | `make envtest-assets` |
| pnpm store (`web`) | setup-node's, by lockfile | `pnpm install` in `warm-caches-web`, with the consumers' `cache-dependency-path` (setup-node saves after a miss) |
| pnpm store (`harnesses/opencode/plugins`) | setup-node's, by lockfile | `pnpm install` in `warm-caches-opencode-plugins`, the same way |
| golangci-lint cache | the action's | a lint run on a go-ci miss only: the action's key has the same 7-day interval as the go-ci key, so the first push of a week misses both (`go-lint` has `skip-save-cache`) |

Every other job restores and never saves: one Go cache scheme (`go-ci`, the local action
`setup-go-cache`: `setup-go` with `cache: false` plus the `actions/cache/restore` with the weekly key; a
week without a go.sum change still gets a fresh build cache, and a pull request falls back to the previous week's entry until main has saved the new one), and `e2e-go` is one entry per `go.sum`
(no run id; saved by main only when the exact key was missing). The harness layer cache stays with
`harnesses` and `harness-publish` (see below). The `warm-caches*` jobs are advisory in `hack/ci-required.txt`: it
reports on pushes only. A new key goes into the warm job and the restoring jobs together;
`hack/ci-cache-test.sh` checks the rule.

## Image builds: authenticated downloads and layer cache (#145)

Anonymous GitHub release downloads from shared runner IPs sometimes return a fixed error body,
which fails a pinned checksum. Every Dockerfile download of a release asset goes through
`harnesses/common/koinon-fetch` (or the same logic in `hack/e2e-toolchain/Dockerfile`): the job passes
`GITHUB_TOKEN` as the BuildKit secret `github_token`. The github.com web download URL ignores a
token, so the script resolves the asset id from the release (`api.github.com/.../releases/tags/<tag>`)
and downloads `.../releases/assets/<id>` with `Accept: application/octet-stream`; the build log
shows the response's `x-ratelimit-limit`, which proves the request was authenticated. The pinned
sha256 is still checked. No token means an anonymous download from github.com, so local and fork
builds work. The token is never an ARG, ENV, log line or layer (`hack/koinon-fetch-test.sh` pins
this; a new `ADD` of a release asset fails it, also with the URL on a continuation line).

Every Dockerfile `apt-get update` and `apt-get install` carries `-o Acquire::Retries=5 -o
Acquire::http::Timeout=30`, because snapshot.ubuntu.com answers 5xx now and then (#149), and every
`apt-get update` adds `-o APT::Update::Error-Mode=any`, so an outage fails at the update step and not
later as "Unable to locate package" (#141). The harness's snapshot step prints one line naming
snapshot.ubuntu.com and the snapshot date when its update fails. A step that runs apt through
another tool (for example `playwright install --with-deps` in `hack/e2e-toolchain/web.Dockerfile`) writes an `apt.conf.d` snippet with all three
settings. `hack/apt-retries-test.sh` (the `scripts` job) fails on any apt call without them. The
chart smoke suite keeps the envtest kube-apiserver and etcd output and prints it when envtest does
not start.

Every Dockerfile in the tree (`hack/testdata/` fixtures excepted) is linted by `go tool cirules dockerfile-lint` (#175, #1691, #1692). The `scripts` CI job runs it with the pinned hadolint (#1940); a change to
any Dockerfile turns that job on, and the preflight gate `dockerfile` runs it locally. It runs hadolint, pinned in
`hack/versions.env` and configured by `.hadolint.yaml` (warning and above fail), and an awk pass for the two
rules hadolint has no rule for: a base image is pinned by `@sha256:` digest (also through an ARG default;
an ARG without a default is the caller's), and no ENV or ARG is named like a secret (TOKEN, SECRET,
PASSWORD, API_KEY, ...; a `_FILE` or `_PATH` name is fine; values are gitleaks' job). An exception is
`# dockerfile-lint: allow=digest <reason>` (or `allow=secret`) on the line above the instruction; for a
hadolint rule, `# hadolint ignore=DLxxxx` with a reason. Without hadolint the script exits 3
(INCOMPLETE) after the awk pass; the `scripts` job sets `KOINON_REQUIRE=hadolint`, which makes that a failure.
Apt retries stay in `hack/apt-retries-test.sh`. The specs in `hack/cmd/cirules` test the rules offline.

Pinned tools and manifests from GitHub releases (shellcheck, actionlint, zizmor, hadolint, gitleaks, kind, ko, the
gateway-api, CNPG and kube-network-policies manifests) are fetched with
`hack/fetch-pinned.sh URL SHA256 DEST`: `curl --retry 5 --retry-all-errors --retry-delay 5`, then
the sha256 check, and a file already there with the right sha256 is not fetched again (#431;
`releases/download` answers 504 now and then). Workflows use the composite action
`.github/actions/fetch-pinned` (`name`, `url`, `sha256`, `dest`), which puts `actions/cache` in
front, keyed by OS, tool name and sha256, so a version bump is a new entry and most runs download
nothing. A restored cache file is never trusted: `hack/fetch-pinned.sh` checks the sha256 of a file
it finds present and downloads again on a mismatch. The action restores, runs the helper, then saves
(only after the check passed, only on a miss, and only with `save: true`, the default). Cache
safety: a job that checks out a ref other than the event's trusted one (`inputs.commit` in
`e2e-kind`, a `pull_request_target` head) must not run a local action or save: its cache scope is
the default branch's, so a save would let that ref's code write what main restores (CodeQL "cache
poisoning"). `e2e-kind` therefore calls `hack/fetch-pinned.sh` directly, without the cache. No save
step is not enough: code in a job can write cache entries itself with the runner's cache token. So
`e2e-kind` also refuses an `inputs.commit` that is not a first-parent commit of the dispatch ref
(the head or a merge; a step before the checkout, issue 1365). Any ancestor is not enough: the
inner commits of a merged pull request were never reviewed as a tree. The checkout takes the sha that the guard
step matched in the commit graph (`steps.dispatchrev.outputs.rev`), not the raw input. CodeQL does not model a `run` step as
a control check: it flags the first run step after the checkout that matches its poisonable commands (`pnpm store path`,
`make`), alerts 53 and 58, so the alert can stay open while the guard holds (issue 1365). `ci.yml`
(`pull_request` has its own cache scope; pushes and queue builds are trusted refs), and `secrets.yml`
keep the action and save. Any new caller on an
untrusted ref passes `save: 'false'` and takes the action from a trusted checkout. `hack/pinned-download-lint.sh` (the `scripts` job) fails on a
`curl` or `wget` of `releases/download`, a `github.com/<owner>/<repo>/archive/` tag archive or
`raw.githubusercontent.com` in a workflow, composite action, `hack/*.sh` or `test/**/*.sh` that
bypasses the helper. GitHub does not promise byte-stable tag archives, so a pin on one can break with
no change on our side; `hack/gitleaks-rules.sh` therefore takes the gitleaks source from the Go
module proxy and pins the module's `h1:` content hash (`GITLEAKS_MODULE_SUM`), which
`go mod download` also checks against sum.golang.org (unless GOSUMDB is off; the pin holds either way); `hack/fetch-pinned-test.sh` tests the helper, including a retry on 504.

The harness layer cache (`harnesses-<hash of harnesses/**>`, prefix `harnesses-`) is restored by `harnesses`,
`quickstart` (e2e-kind) and `harness-publish`. Only pushes to main save it: `harnesses` and
`harness-publish` (which exports with `--cache-to` and saves, so a main push where `harnesses` was
skipped by #595 still writes the entry). A pull request never writes it.

## Main's e2e regressions and release tags

When main's kind e2e goes from green to red, `go tool releasegate bisect` (#1694; `hack/e2e-bisect-test.sh`
tests it) opens one `e2e-regression` issue naming the merge (or
the suspects); it dispatches every candidate with `backup_restore=true`, so a
nightly that went red in the backup-restore step reproduces: fix forward within 2 hours, otherwise revert it. RC and
release tags are cut only from a commit whose `quickstart` job concluded success
(`releasegate gate` checks it; dispatch e2e-kind on the commit if the batched run skipped it). The other
required contexts are read from the tagged commit, then the queue build on the same tree, and only for
`e2e result` and the pull-request-only half of `quick checks` (dependency age, commit subjects, identities and sign-off) from the merged PR's head (an admin
merge has no queue build). The gate ignores
`skipped` `quickstart` check runs (the push run after a queue merge skips it), does not count a dispatch with
`inputs.commit` (a bisect candidate: its job is named `quickstart (commit)`, #453; older bisect runs still named
`quickstart` are dropped by their run title `e2e-kind (<commit>) bisect <id>`; the lookup reads one page of 100 runs and stops if `total_count` is higher, since a bisect run could hide beyond it), reads only the newest
`QUEUE_RUN_LIMIT` merge queue runs (default 30; an integer from 1 to 100, because it is the `per_page` of one
call with no paging; anything else fails the gate), and also accepts a green `merge_group`
`quickstart` run on a commit with the tagged commit's tree; a failed or cancelled newest run still fails it (#444, ADR 0102).

## Dependency checks (ADR 0079, ADR 0118)

`go tool depcheck` (`hack/cmd/depcheck`, #1696) holds two checks. `depcheck age [<base>]` is the dependency cooldown
of ADR 0079: every version that the change since the merge base with `<base>` (default `origin/main`) adds or changes must be
at least `MIN_AGE_DAYS` (3) days old. It reads `go.mod`, workflows, Dockerfiles, `hack/versions.env`, `mise.toml`, chart
dependencies and pnpm lockfiles; the header of `hack/cmd/depcheck/age.go` and `scan.go` lists the sources. `DEP_AGE_WAIVER`
turns a failure into a reported `WAIVED` line. `depcheck age go|action|github|npm|image|url <args>` dates one version.
`depcheck versions` fails on drift between `hack/versions.env` and the copies of each version in the tree.
The `dependency age` step of `quick checks`, the `scripts` job, `go tool gates preflight` (gates `deps` and `versions`)
run it (#1696, #1698). The age tests use no network: the Go specs give the tool a fake fetcher.

## Ubuntu snapshot bump (issue 33)

The OpenCode harness image gets its apt packages at exact versions from one `snapshot.ubuntu.com` ID, through
its base image (`UBUNTU_SNAPSHOT` and the `name=version` pins in `harnesses/base/Dockerfile`, #1578; see
[docs/dev/images.md](images.md#3-apt-from-a-signed-base-image-not-from-the-network)). The
`ubuntu-snapshot` workflow (`.github/workflows/ubuntu-snapshot.yml`, Mondays and `workflow_dispatch`;
it starts the `harness-base` workflow, see below) keeps them current with `go tool snapshotbump`
(`hack/cmd/snapshotbump`, #1697, #1698; the tool needs
`gpgv` and `xz` on the PATH, no `dpkg`, `jq` or `sha256sum`):

- The snapshot is midnight UTC of today minus 3 days. A snapshot holds nothing published after its
  ID, so ADR 0079's 3 days hold by construction; the script refuses an explicit younger ID, and
  `go tool depcheck age` dates the `ARG UBUNTU_SNAPSHOT` of any pull request (a hand edit included)
  by the ID's own timestamp, with the usual `dependency-age-waiver` path for the security fast path.
- It verifies `InRelease` with `gpgv` and the Ubuntu archive keyring, checks each `Packages` index
  against the SHA256 `InRelease` lists, takes the highest version per pin across the three pockets
  (`dpkg --compare-versions`), and fails when amd64 and arm64 differ or a pin would go backwards.
  `--check` exits 10 when a pin changes, or when the `ca-bootstrap` `ADD` of the ca-certificates .deb
  does not match the ca-certificates pin (#1577). `--write` edits only the snapshot ARG, the changed
  pins, the URL and `--checksum` of that `ADD`, and the snapshot ID in `harnesses/opencode/README.md`. It edits
  `harnesses/base/Dockerfile`, which no build of a harness image reads at build time.
- Unpinned dependencies count too. Most of the image's security surface is not in the pin list
  (python3.12 behind python3, curl and expat behind git, oniguruma behind jq): apt takes those from
  whatever snapshot the ARG names. The script resolves the dependency closure of the pins (Depends and
  Pre-Depends, first alternative, highest version) in the current and in the new snapshot, and a
  dependency that is newer in the new one is a change on its own: `--check` exits 10 and `--write`
  moves the ARG even when no pin changes. The closure over-approximates (it includes what the base
  image already has), so expect a proposal most weeks; the USN lookup covers the closure too.
- USNs: for each changed package it lists the notices (canonical/ubuntu-security-notices,
  `osv/usn`, Ubuntu:24.04:LTS records matched on the binary version) between the old and new pin.
  A security-pocket version can exist without a notice, so "none found" is a finding, not an error;
  a lookup that could not run says FAILED in the pull request body.
- Publish first, then one pull request (#1578). The signature of the base names the `harness-base` workflow on
  `refs/heads/main` only, so a pull request branch cannot publish. So the design is that `ubuntu-snapshot` does not
  open a pull request that changes `harnesses/base/Dockerfile` alone: its `resolve` job (read-only token) runs
  `--check` and, when something changes, a `dispatch` job (`actions: write`) starts `harness-base` on `main` with
  `workflow_dispatch` and the new snapshot ID as the input `snapshot`. That `dispatch` job is not in
  `.github/workflows/ubuntu-snapshot.yml` yet; a separate change of the workflow adds it and removes the `propose` job
  of the old snapshot-only pull request. Until it lands, the weekly run cannot propose a bump (its `resolve` job reads
  the snapshot from `harnesses/opencode/Dockerfile`, which no longer has it), and the only path to a new signed base
  is a manual dispatch: `gh workflow run harness-base.yml --ref main -f snapshot=<ID>`. `harness-base` has three jobs:
  `prepare` (read-only token) runs `go tool snapshotbump --write --snapshot ID` on its runner and keeps the
  patch and the report; `publish` (`packages: write`, `id-token: write`) applies the patch, builds both targets from
  `main`, signs each digest and verifies the signature; `pin` (`contents: write`, `pull-requests: write`) applies the
  same patch, runs `hack/harness-apt-base.sh pin` and `check --strict`, commits as `github-actions[bot]` with a
  `Signed-off-by`, force-updates only `bot/harness-base-pin` and opens or updates one draft pull request with
  `GITHUB_TOKEN`. That pull request carries the bump (`harnesses/base/Dockerfile`, the snapshot ID in
  `harnesses/opencode/README.md`) and the new digests (`harnesses/opencode/Dockerfile`) together, so `check --strict`
  passes on it and no gate is waived. It never merges. `harness-base` also starts on a push to `main` that changes
  the base files: it publishes only when `check --strict` fails on `main`, and it does nothing after the merge of its
  own pull request. A hand edit of the base (the security fast path of ADR 0079 with a snapshot younger than 3 days,
  a new package) has this route: a human pull request with the `dependency-age-waiver` label (a young snapshot) edits
  the base, `BASE_SNAPSHOT` and `BASE_SOURCE`, and keeps the all-zero digests. It merges with the `harnesses` gate
  waived by a human, because no signed base exists before the merge. This is the only waiver. The push to `main` then
  publishes from `main`, and the pin pull request follows. Until that pull request merges, `main` has the all-zero
  digests, so every build of the harness image (the `harnesses` job in the merge queue and on `main`, the nightly
  `harness-repro` run) cannot pull its base and fails; merge the pin pull request first.
- `hack/harness-apt-base.sh check --strict` (`make harness-base-check`) refuses a pin that is still the placeholder,
  a harness `Dockerfile` with an apt step and a pin that does not match `BASE_SNAPSHOT` or `BASE_SOURCE` (the sha256
  of `harnesses/base/Dockerfile`). `make harness-base-verify` adds `verify`, the cosign signature of both digests
  against the `harness-base` workflow on `main`. What runs them today: the `harness-base` workflow (`check --strict`
  on a push to `main` and in its `pin` job, the signature in its `publish` job) and `hack/release-harness.sh` (both,
  before every release build of the harness image, so a release refuses an unsigned base). No `ci.yml` job and not
  the nightly `harness-repro` run them, so a pull request that edits `harnesses/base/` or the pins without a re-pin
  passes CI until the image build fails. A `quick checks` step that runs `make harness-base-check` on every pull
  request is a separate change of `.github/workflows/ci.yml`; run the target yourself before you push such a change.

Setting (an owner's): Settings, Actions, General, "Allow GitHub Actions to create and approve pull
requests" must be on for `gh pr create` to work (nothing is auto-approved).

How CI starts on that pull request, with no secret, PAT or App token: GitHub documents that events
caused by `GITHUB_TOKEN` create no workflow runs, with two exceptions: `workflow_dispatch` and
`repository_dispatch`, and `pull_request` events of type `opened`, `synchronize` or `reopened`, which
create runs in an approval-required state (other types, such as `labeled`, `edited` and
`ready_for_review`, create none). The workflows that report checks listen as follows: `ci.yml`
(opened, synchronize, reopened, ready_for_review), `claims.yml` (opened,
reopened, synchronize, edited), `secrets.yml` and `e2e-kind.yml` (opened, synchronize, reopened;
`e2e-kind.yml` also ready_for_review and `labeled`, which acts only for the `e2e` label). So the route is:

1. A maintainer reviews the table and clicks **Approve workflows to run** on the pull request. That
   starts all of the above for the current head. This is the human review step of ADR 0079.
2. If GitHub offers no approval button (the feature was still rolling out; this is not verified on
   this repository), close and reopen the pull request: a person's `reopened` event is a default
   type of every required workflow and runs them normally.
3. Mark it ready for review: `ready_for_review` re-runs `ci` in full (a draft reports a vacuous
   green, above). On a pull request `e2e-kind` runs only with the `e2e` label and is advisory (#572). `claim` does not listen to it; it keeps the result of step 1 or 2.
4. The change touches `harnesses/`. The proof is the required merge-queue jobs: `harnesses`
   (`hack/paths.rules` matches `harnesses/`) and `quickstart` (ADR 0105). A dispatched `e2e-kind.yml`
   run is not merge evidence.

Every weekly run force-updates the branch and so needs step 1 or 2 again. `ci.yml` has no
`workflow_dispatch` on purpose: the dispatch route would run no `pull_request` checks and its
`dependency age` job reads `github.base_ref`. A GitHub App token (or a PAT) would remove the manual
step, at the price of a stored secret or an App with write access; that is the owner's decision
(ADR 0094 decision 3 keeps CI on `GITHUB_TOKEN` only today).

The identity checks need no exemption for this bot: the commit carries a `Signed-off-by` for the
bot's own name and noreply email, `* <*@users.noreply.github.com>` in
`hack/git-identities.allowed` allows the identity (both in `hack/git-identity-check.sh`), the pull request
closes no issue so the `claim` check has nothing to refuse, and the subject is a Conventional Commit.

The size guard of `test/harnesses` reports measured KiB, budget and headroom on every run (the spec's
report entry and `GinkgoWriter`), and its failure message names the `sizeBudget` entry to raise, so a
bump that grows the image is a visible decision.

## Workflow security review

Reviewed 2026-11-09 for a public repository (#58). Rule: Koinon CI runs on GitHub-hosted runners only
(ADR 0047, amended 2026-11-09). `go tool cirules runner-lint` (#1691, #1692) enforces it in the `scripts` job (required, so it
reports on every pull request, push and merge group build); it also runs in `go tool gates preflight` as the
`runnerlint` gate (it also holds the trigger rule below). Redo this review when a workflow gains a trigger, a secret or a permission.

| Workflow | Triggers that a fork can cause | Secrets and permissions | Finding |
|---|---|---|---|
| `ci.yml`, `secrets.yml` | `pull_request` (fork: read-only token, no secrets) | `GITHUB_TOKEN` only; `contents: read` by default; `ci.yml` adds `actions: write` to the `supersede` job (cancels runs of older heads) and `packages: write` to the push-to-main job (`harness-publish`) | ok: on a fork's `pull_request` the token is read-only whatever the job asks for |
| `e2e-kind.yml` | `pull_request`, `merge_group` | no secrets; `GITHUB_TOKEN`; `contents: read` by default; the `result` job has `actions: write` (re-runs the PR's `e2e result`) and the `bisect` job has `issues: write, actions: write` | ok; the nightly, push and dispatch triggers need write access, and a fork's token is read-only |
| `claims.yml` | `pull_request`, `merge_group` (the `claim` job, not required since #682); `push` to `main` (`release`); no schedule (no sweeper since ADR 0104) | `GITHUB_TOKEN` only; the `claim` job has `contents: read, issues: read, pull-requests: read` and no secret; the `release` job (push to `main`) has `contents: write, issues: write, pull-requests: read`; no Environment, no App key | ok: the `claim` job checks out the base branch's tip at run time (`pull_request.base.ref`, not the stale `base.sha`; or `merge_group.base_sha`) and runs the base's `hack/claim.sh`; the PR's code never runs. `release` runs main's own file and script. On `pull_request` the workflow file is the PR head's; see the limit under "Workflow triggers" in the claims section |
| `contributor-gate.yml` | none while the gate is off (`workflow_dispatch` only); `pull_request` and `merge_group` once it is on (the `contributor gate` job, #848) | `GITHUB_TOKEN` only; `contents: read` at top level, the job adds `pull-requests: read` (the queued pull request, `check-pr`); no secret, no Environment | ok: checks out the base branch's tip (`pull_request.base.ref`) or `merge_group.base_sha` and runs the base's `hack/contributor-gate.sh`; the PR's code never runs. The workflow file is the PR head's, so the guard is the code-owner review of `.github/`, as for `claims.yml` |
| `release.yml` | tag push, schedule, dispatch (write access) | `permissions: {}` at top level; `release.yml` has `contents: write` (draft release) and `packages: write` in the release jobs and `id-token: write` in the signing job only | ok: not reachable from a fork |
| `ubuntu-snapshot.yml` | schedule, dispatch (write access) | `permissions: {}` at top level; `resolve` has `contents: read` and no write token; `propose` has `contents: write, pull-requests: write` and pushes only `bot/ubuntu-snapshot` (guarded) | ok: not reachable from a fork; no secret besides `GITHUB_TOKEN`; needs the "create and approve pull requests" repository setting |
| `harness-base.yml` | push to `main` (paths `harnesses/base/**`, `hack/harness-apt-base.sh`), dispatch (write access) | `permissions: {}` at top level; `prepare` has `contents: read`; `publish` has `contents: read`, `packages: write` (the images) and `id-token: write` (the keyless cosign signature); `pin` has `contents: write` and `pull-requests: write` and pushes only `bot/harness-base-pin` (guarded) | ok: not reachable from a fork; no secret besides `GITHUB_TOKEN`; needs the "create and approve pull requests" repository setting |
| `scorecard.yml`, `govulncheck.yml`, `web-isolated.yml`, `review-prices.yml` | schedule, push, dispatch | `govulncheck.yml` and `web-isolated.yml` are `contents: read`; `review-prices.yml` has `issues: write`; `scorecard.yml` is `read-all` plus `security-events: write, id-token: write` | ok |
| `docs-drift.yml` | schedule (weekly), dispatch with an optional `tag` (write access) | top level `contents: read`; the one job adds `issues: write`; no secret besides `GITHUB_TOKEN`; checks out koinon-docs `main` and Koinon (tag and `main`) with `persist-credentials: false`; the dispatch `tag` goes through `env:` and is matched against `^v[0-9]...` | ok: not reachable from a fork; changes and pushes no file |

| `sink-catalog-watch.yml` | none (`schedule` and `workflow_dispatch` only) | `GITHUB_TOKEN` only; `permissions: {}` at top level; the `record` job has `{}` and runs the upstream MCP packages of the sink catalog, each in a container as an unprivileged user with no capabilities; the `issue` job has `contents: read, issues: write` and runs no upstream code | ok: the report is an artifact that `issue` reads as data with `sinkcatalog issues` (size and line caps, strict format, catalog names only); no `${{ }}` in a `run:` script; `hack/cmd/sinkcatalog/workflow_test.go` holds these rules |
Checks behind the table:

- No workflow uses `pull_request_target` (#463). GitHub blocks it by default for public repositories (brownouts from 2026-11-09, permanent 2026-12-02); it runs with the base branch's secrets and a write token next to pull request content. `go tool cirules runner-lint` fails any workflow that names it, and bringing it back needs an ADR that amends ADR 0082 plus an admin Actions event policy.
- No workflow reads a secret besides `GITHUB_TOKEN` (the `claims-bot` Environment went with the updater;
  its leftover secrets are deleted by an owner, `docs/dev/work-claims-setup.md`).
- Fork pull requests get a read-only token and no secrets under `pull_request`; a fork's e2e runs only in
  the merge queue (the `e2e` label on the PR forces it).
- No `runs-on` is a self-hosted or Blacksmith label; none is chosen at run time.
- Script injection: expressions spliced into `run:` are SHAs and numbers, except two: the base branch
  name in the `migrations (lint)` and `dependency age` steps of `ci.yml`. Fixed in this change: both go
  through `env: BASE` now, as the `buf breaking` step already did. No user-chosen text is spliced into a
  `run:` script any more.

Not a file: GitHub's repository setting for fork pull request workflows is "Require approval for all
external contributors". The maintainer set it on 2026-12-07
([#459](https://github.com/stateracloud/koinon/issues/459), ADR 0137 decision 4).

## Required status checks

`hack/ci-required.txt` is the list the `main` ruleset mirrors. `harnesses` is required but runs only in the merge
queue and on pushes to main (#572, #128): on a pull request its job-level `if:` skips it, which reports success,
so the name exists on every build. `harness-publish` is advisory and push-only. `harness-repro` (`harness-repro.yml`, #176) is advisory too: it runs on
a push to main, nightly and on dispatch, so it is not a `ci.yml` job and has no line in the list. `docs-drift` (`docs-drift.yml`, #1703) is not required either: it runs weekly and on dispatch, so it has no line in the list. It checks the docs site (koinon-docs `main`) against the newest Koinon tag, prereleases included, with the docs repository's `hack/commands-check.sh` and `hack/pages-check.sh` (`KOINON_SRC` at the tag, `KOINON_MAIN_SRC` at `main`, the Go and Helm versions of `hack/koinon-pins.sh`; its runner copy of `koinon.ref` is set to the tag, and the links in the runner copy of the pages that name the old pin, `koinon/blob|tree/<old>/` and `raw.githubusercontent.com/stateracloud/koinon/<old>/`, are rewritten to the tag, because `pages-check` accepts only `main` or the pinned tag in a link; a path that is gone at the tag still fails). When a check fails it opens one issue (label `area:docs`, title "Docs site drifts from the newest Koinon tag") or comments on the open one, with the tag, the failed checks and the `FAIL:` lines; when the checks pass it does nothing and it never closes the issue. Verify: `gh workflow run docs-drift.yml -f tag=v0.1.0-rc.25`. `hack/ci-required-test.sh` (CI job
`scripts`) fails when a `ci.yml` job is neither required nor advisory;
`hack/ci-required-test.sh --ruleset` diffs the list with the live ruleset. A new job goes into the
list in the same PR, and a required job must report on every pull request and push (a job-level
`if:` skip reports success and is fine; only a workflow-level `paths:` filter leaves a check
absent). With the merge queue (below) a required job must also report on `merge_group`: the
workflows that produce a required context listen to it (`ci`, `secrets`,
`e2e-kind`), `hack/ci-merge-group-test.sh` keeps them subscribed, and a new required workflow
subscribes in the same PR.

### Renaming a required check

Prior art: GitHub matches a required check by its name only, and a required check that no run reports stays
pending and blocks the merge ([about protected branches](https://docs.github.com/en/repositories/configuring-branches-and-merges-in-your-repository/managing-protected-branches/about-protected-branches#require-status-checks-before-merging)).
So a rename needs a transition in which both names report, then the old one is dropped; Koinon does that.
Each script reads the required list from the commit it judges, never from the checkout it runs in and never from
today's ruleset (#971):

| Script | Reads the required list from |
|---|---|
| `hack/pr-merge.sh` | `hack/ci-required.txt` on the base branch on the remote; on the PR head when the PR changes that file |
| `hack/pr-wait.sh --checks` | the ruleset's contexts, but a context missing on the head that `hack/ci-required.txt` of the PR's merge ref (`refs/pull/N/merge`, the commit its workflows run from; the head's own list when the merge ref cannot be read) does not list exits 1 with `UNDEFINED <name>` at once instead of waiting |
| `go tool releasegate gate` | `hack/ci-required.txt` of the tagged commit (the ruleset only when that tree has none), so an earlier rc is still judged by the checks its own tree had |

The procedure, in this order (the ruleset is changed by the maintainer, `docs/maintainers/agent-workflow.md`):

1. **Add the new name next to the old one.** One PR gives the job both names (a second job, or a matrix entry)
   and lists the new name in `hack/ci-required.txt` as `advisory <new>`. Merge it through the queue.
2. **Ruleset: add the new context** (keep the old one). Change the list: `advisory <new>` becomes required.
   `hack/ci-required-test.sh --ruleset` shows no difference.
3. **Ruleset: remove the old context**, then merge the PR that drops the old job and the old line. Remove the
   old context first: the queue commit of that PR has no run of the old name, so a ruleset that still requires it
   blocks the entry. Until the PR merges, `main` is guarded by the new name.
4. Tags cut before the rename stay releasable: `releasegate gate` judges each by the list in its own tree.

A one-PR rename (change the job name, the list line and the ruleset together) is possible but costs more: every
other open PR waits for the new check from the moment the ruleset changes until its next run (its workflows run from the merge with main, so they have the new job; only a PR whose merge ref lacks it reports `UNDEFINED`), and the rename PR
itself cannot enter the queue before the ruleset names the new check. Use it only when no other PR is open. A
`.github/` PR that is merged with `pr-merge.sh --break-glass` needs a green `quickstart` on its head when it is
e2e-relevant: add the `e2e` label (`gh pr edit <PR> --add-label e2e`); the label starts the run itself (`e2e-kind.yml` runs on
`labeled`, for that label only), so no push or rerun is needed.

Third-party analysers are advisory: their checks never enter the list or the ruleset, and
`hack/pr-wait.sh` (so `hack/pr-merge.sh`) judges only the base branch's required contexts, the
`--require` names: any other check that is red or pending is printed as
`advisory <name> failed|pending` and ignored. When the required contexts cannot be read, it exits 2
instead of judging every check. DeepSource
(GitHub App) reads `.deepsource.toml` at the root (#180): Go, JS/TS, shell and Dockerfile
analysers, generated code and fixtures excluded, no code formatters (a bot commit would start a new
CI run on a new head) and Autofix only when a person clicks it. Read its PR comments as review
input; make it required only by a decision recorded in an issue.

CodeRabbit (GitHub App) is advisory too and reads `.coderabbit.yaml` (#184). The file stays with
automatic reviews off (`auto_review.enabled: false`), because CodeRabbit's default turns them on. It
reviews only on request: post `@coderabbitai review` in a pull request comment. Its reviews do not search the web (`knowledge_base.web_search.enabled: false`). Its inline comments are
review threads, and the ruleset needs every thread resolved (see "Review threads").

Socket (GitHub App, #185) scans dependencies and reads `socket.yml` at the root: it runs on changes
to `go.mod`, `go.sum`, `package.json`, `pnpm-lock.yaml` and workflows, skips spike code and
fixtures, and posts PR alerts without a separate dependency overview comment. It is advisory like
DeepSource: answer and resolve its inline comments before merge (#187). On 2026-12-05 check whether
it caught anything Dependabot, govulncheck or OSV did not; if not, remove it.

### The `claim` check (ADR 0094, ADR 0104)

`claim` (`.github/workflows/claims.yml`, `pull_request`, read-only, `hack/claim.sh check-pr`)
is a conflict check. It is not required since #682: it reports, and a red `claim` tells the author to talk to
the holder, but it does not block the merge. It fails only when another human holds a claim on an issue the
pull request closes, or a `claim/adr-NNNN` reservation for an ADR file it adds. A claim has no lease
(ADR 0104): it is held until it is released. The issues it reads are GitHub's closing links of the
pull request (`closingIssuesReferences`: closing keywords in any form, `owner/repo#N` and URLs
included, and the sidebar) plus the body's `Closes #N`. A pull request that names no issue, an
unclaimed issue, a released claim and the author's own claim pass; there is no exemption label,
title or author (`unclaimed-ok` and the Dependabot exemption are retired). The failure texts are
fixed and pinned in `hack/claim_test.sh`. A release does not re-run a failed check: push again or
re-run it.

The `release claims` job (same workflow, on `push` to main, #463) runs `hack/claim.sh release-merged
<before> <after>` with `GITHUB_TOKEN`: it finds the pull requests merged by the push and releases the
held claims of the issues each one closes when the claim is its author's or points at it. A pull
request closed without a merge runs nothing: its human runs `hack/claim.sh release-pr <PR>` (it
unassigns) or `release <N>`. There is no schedule, no sweeper and no comment claim (ADR 0104); no
GitHub App and no Environment are involved (`docs/dev/work-claims-setup.md`).

#### Workflow triggers: no `pull_request_target` (#463)

No workflow uses `pull_request_target`; the per-workflow triggers, tokens and checkouts are in the
[Workflow security review](#workflow-security-review) table, and `go tool cirules runner-lint` enforces the rule.

Limit: on `pull_request` the workflow file is the PR head's, so a PR could edit `claims.yml` to pass
its own `claim`. `.github/**` needs a CODEOWNERS review and the token is read-only without a secret; a
ruleset "required workflow" could pin the file, and is a settings change (ADR 0082 amendment).

## Failure classes

`hack/ci-fail.sh <PR|run-id>` prints `class=<category> retry=<yes|no|unknown>` under each failing job
(grep for `^class=`). The class comes from `hack/ci-fail-classes.tsv`: an ordered table of
category, retry and regex, where the first row that matches the job log wins and no match is
`unknown`. Order is the rule: infra rows (DNS, image pull, full disk) sit above `race`, `timeout`,
`lint`, `build` and `test`, because a broken runner also fails the steps after it. When a failure
shows as `unknown`, add a row and a recorded log sample under `hack/testdata/ci-fail/` (line 1 is
`# expect: <category> <retry>`); `hack/ci-fail-test.sh` checks every sample and the table shape.
`retry=yes` means a plain re-run is a fair first step, not that it is safe to hide the failure.

## Merge-time measurement

`hack/ci-timing.sh [--n 20] [--since ISO] [--until ISO] [--json]` measures the target of #572: the median
time from the last push of a pull request to merged over the last N merged code pull requests, the
merge-queue time, the median duration of each CI job (pull request `ci` and merge queue) and the runner
minutes per merged pull request. Read-only (`gh` and `jq`). Last push is the head commit's earliest check
suite (the push time to within seconds); a queue merge is one whose last queue removal has reason `merged`,
all other merges are reported apart as admin merges. The definitions
are in the script header; `hack/ci-timing-test.sh` runs it offline on `hack/testdata/ci-timing/`.

## Merging

The only merge method is a merge commit, and the merge queue is the single route to main
(ADR 0105): `hack/pr-merge.sh <PR>` enqueues; the queue builds main plus the PR and its `quickstart`
is the only e2e proof. `--jump` enqueues at the front (GraphQL `enqueuePullRequest`, pinned to the
head oid). `--break-glass "<reason>" --approved-at <time>` is for an emergency the owner approved: it
merges with `--admin`, and opens a `break-glass` issue with the reason.
There is no `--admin` option: `hack/pr-merge.sh <PR> --admin` exits 64 with a pointer to the queue and to `--break-glass`, and `gh pr merge --admin` runs only behind `--break-glass` (ADR 0135 decision 5). A `.github/**` pull request merges through the queue (decision 1). Until ADR 0135 decision 4 is live (the App has no permission to push `.github/workflows/`), the maintainer's own workflow pull request merges with `--break-glass`, and each use opens the `break-glass` issue, as expected. For such a pull request (it changes at least one `.github/` path; `chart smoke` runs on the head of such a pull request, the `github_pr` output of `changes`, and its required check must be green there) `--break-glass` keeps the PR-head guards (ADR 0135 decision 5 names them "a green e2e and a `flavors` proof"; `flavors` is the old name of `harnesses`, so the guards are the `quickstart` and the `harnesses` proof below), fail-closed for the e2e (an e2e-relevant PR needs a green `quickstart` on its head, exit 10; a pull request runs the quickstart only with the `e2e` label, so add it with `gh pr edit --add-label e2e`) and for `harnesses` (the base's `hack/cmd/changes ci` runs with `CI_CHANGES_IGNORE_PLUMBING=1`, which ignores the CI-plumbing files (the `everything ci` rule: `ci.yml`, `paths.rules`, `hack/cmd/changes/` and `hack/internal/pathrules/`) and decides on the real harness inputs only; a plumbing-only change is not held, and the push run on main runs `harnesses` after the merge, a break is fixed forward. When real harness inputs changed, the head needs a real, not skipped, `harnesses` success, else exit 10: `ci.yml` has no trigger that runs `harnesses` for a branch, so split the pull request, the harness change through the merge queue; see the ADR 0105 amendment of #572). When decision 4 is live, the PR-head guards, the split rule and `CI_CHANGES_IGNORE_PLUMBING` go. Break glass turns a failed `pr-wait --checks` into a warning recorded in the issue.
An auto-merge does not need to refuse an e2e-relevant change: the queue runs the e2e. There is no claim step:
the push to main releases the claim (`claims.yml` runs `release-merged`, ADR 0104). The route guard
(`.github/workflows/route-guard.yml`) opens an issue for a main commit with no queue build
(`break-glass`; every merge without a queue run opens one, a `.github/**` PR with green checks included, ADR 0135 decision 5), and the overnight report reads the rule-suites record of every bypass.

`hack/pr-merge.sh <PR> [--jump | --break-glass "<reason>" --approved-at <time>] [--e2e]` does all of this in one script (old issue 647): it refuses a
draft, runs `pr-wait.sh --checks` (`--require e2e` is gone and exits 64),
reads every required context of `hack/ci-required.txt` on the head SHA with the shared verdict (below; success or
skipped), re-reads the PR (not OPEN: exit 3; head not origin's branch tip: exit 6 `STALE-HEAD`), runs
`gh pr merge --merge` (`--admin` behind `--break-glass`, else `--auto`), then reads the PR again and prints what GitHub did, not what was asked: `merged`, `added to the merge queue` (only when GitHub says the PR is in the queue), `auto-merge armed but NOT queued: ... required review` (a PR blocked by `required_reviewers` or a rule that is no failed check: it merges only after that is met) or `auto-merge enabled`; under `--break-glass` (`gh pr merge --admin`) it prints `merged (--admin)` or `merge requested (--admin); GitHub shows the PR as <state>`; and only after that
succeeded a PR comment with the head SHA and the number of contexts it read. It does not take or release a claim, and `--lane` is a usage error (ADR 0104). It reads the claim of each issue the PR closes (`claim.sh show`) and, when the holder is another login or another lane than yours (`KOINON_LANE`, default `main`), prints one `WARNING: #N is claimed by <holder> ... ask the holder or your human` line and goes on (#961: warn only, never refuses; no claim or your own lane prints nothing). `pr-wait.sh --checks` exits 5 on a draft. After
`ready_for_review` it ignores only the draft's `ci` workflow runs, in every mode (with or without
`--checks`): the runs on the head whose display title is `ci (draft)`, matched by run id (a by-hand
re-run of a draft run is ignored too). A draft run is green by skipping, so it must never decide. A red or
cancelled run of the ready `ci` is never dropped, and while the ready run has no checks yet it prints
`waiting for the ready run`, never green. gitleaks, claim and commit statuses keep their
result; when gh cannot list the runs, nothing is dropped (a draft run's red then shows as `FAILED`). It exits 6 `STALE-HEAD` when the PR's head stays different from
`git ls-remote origin refs/heads/<branch>` for `PR_WAIT_STALE_GRACE` seconds (default 120); re-sync with
`gh api -X PATCH repos/{owner}/{repo}/pulls/<PR> -f base=<base>`.

### One verdict per workflow run (#133)

`hack/lib/pr-verdict.sh` is the only place that decides what a head's checks say; `pr-wait.sh` and `pr-merge.sh`
both source it, so they cannot disagree (they used to keep two orderings, and a cancelled newer run with an older
green passed). The rule:

1. Judge per workflow run, not per check name. For each workflow file on the head (`GET actions/runs?head_sha=`,
   keyed by `path`) take the newest run that counts, by `created_at` then `run_attempt`. A run titled `ci (draft)` does
   not count once the PR is ready (#218): its `go`/`web` are green by skipping. The check runs of every other run of that workflow are dropped: an older
   green never outvotes a newer run that was cancelled, red, still running or has no checks yet (that one is
   `pending`/`missing`, and `pr-wait.sh` prints `waiting for the newest run of each workflow`).
2. Inside the chosen run a check name is judged by its newest row. A row that has not finished (a live re-run attempt)
   outranks every finished one, a green included; else the newest by `startedAt`, falling back to `completedAt` (the GraphQL rollup reports a
   never-started cancelled job with a null `startedAt`), then job id. The newest finished row decides even when it is
   cancelled or skipped (#399): a re-run that was then cancelled must not read as green to `pr-merge --break-glass`.
3. Commit statuses and check runs without a run have nothing to choose: the newest row of that name wins. Statuses are
   never dropped by the run filter, even when their `target_url` happens to contain `/runs/<id>` (#399).
4. A completed newest run with no check run at all (for example `startup_failure`) is a failure: both scripts print
   `<workflow>: run has no jobs (<conclusion>)` with the run id instead of waiting for jobs that never come. Only
   workflows that have produced a required context on this head are considered; when the required set is empty every
   empty current run fails closed (#399).
6. When gh cannot list the runs nothing is dropped, so the verdict only gets stricter.

A verdict word per context: `success skipped pending failure cancelled missing`; only `success` and `skipped` merge.
Tests replay API-shaped answers (`hack/testdata/pr-verdict/` holds a recorded real one, PR #386's draft-era head) through
`gh` stubs: no live GitHub. A script that waits or merges calls `hack/pr-wait.sh` and `hack/pr-merge.sh`, never its own
loop (a pipe after `pr-wait.sh` hides its exit code, old issue 626).

### The merge queue (#225)

Strict "up to date with main" made every merge put every other open PR behind. The merge queue
builds main plus the queued PRs on a `gh-readonly-queue/main/...` branch, runs the required checks
there and merges in order, so the ruleset drops strict (ADR 0094 decision 4) and nothing syncs a branch by
hand. The ruleset's `merge_queue` rule is live since 2026-11-09; ruleset changes are made by the
maintainer's session through `gh api` (backup, diff), never from a pull request.

What a `merge_group` build runs (event `checks_requested`, no pull request in the payload):

- `ci`: `changes skip-heavy decide` never skips on `merge_group` (`skip=false`), because the queue commit
  is a tree no check has seen; `changes ci` path-filters against `merge_group.base_sha` like a ready pull
  request, so a job whose files the entry does not touch still reports green without running. `changes`
  (`changes ci`), the proto `buf breaking` step and `migrate-lint`
  compare against `github.event.merge_group.base_sha` (ADR 0094 decision 4), so a baseline or a
  `hack/migrate-patch-line` change that landed on main while the entry waited is checked against the main
  the entry lands on. The concurrency group is the queue commit (`ci-mq-<sha>`), so queue builds never
  cancel one another (a cancelled required check ejects the entry and the ones behind it);
  `ci-supersede.sh`, commit subjects, dependency age and the waiver are pull-request-only steps and are
  skipped (a step skip is green).
- `gitleaks`: the range `merge_group.base_sha..head_sha`, the entry's own commits. The sign-off and the
  commit identities are checked once, on the pull request (`quick checks`, #682): the queue builds the same commits.
  On the push to main that the queue made, `gitleaks` does not scan again (#572): `hack/secrets-skip.sh` finds a
  successful `merge_group` run of `secrets.yml` whose `head_sha` is the pushed commit (the queue
  fast-forwards main to that head). It matches the commit, not the tree: gitleaks scans commits, and an equal tree can hide other commits. The job still runs and reports success. An admin or break-glass merge, a
  direct push and any API doubt scan as before. The workflow runs the script only on a `push` event (an `if:` on the step),
  so a changed script cannot switch off the scan of a pull request or a queue build.
- `claim` (not required since #682, so it informs and does not eject the entry). It reads `<N>` from the queue ref (`gh-readonly-queue/<base>/pr-<N>-<sha>`),
  checks out `base_sha` and runs the base's `hack/claim.sh check-pr <N>`; a claim another human took while the PR
  waited makes it red. It fails closed when `<N>` cannot be read. `release` (a `push` to main job)
  does not run; there is no sweeper (ADR 0104). Limit: a `merge_group` run takes its workflow YAML from the queue
  commit, which is the pull request's own, so a PR that edits `claims.yml` controls what runs at queue time;
  only the script is the base's. On `pull_request` the PR head's workflow file runs as well, so the only
  guard is the required CODEOWNERS review on `.github/**`. The trade-off is in the ADR 0082 amendment; the
  ruleset "required workflow" option would run main's file instead.
- `e2e result` and the quickstart (#444, ADR 0102, ADR 0105): when the entry's diff against `base_sha` is
  e2e-relevant (the full rule or the e2e's own files; a rule failure counts as relevant) or the queued PR
  carries the `e2e` label (read from the PR number in the queue ref; fail closed), `decide` answers
  `needed=true` and the `quickstart` job runs on the queue commit, which is main plus the pull request. That
  run is the only merge evidence: `e2e result` is green when it passes, and a red one drops the entry from the
  queue. Not relevant: the job is skipped and `e2e result` is green. The queue's `quickstart` builds the
  harness image itself when GHCR has none for the tree. The push to main after the queue merge does not run the
  quickstart again: `decide` (push) accepts a green `merge_group` quickstart job whose head commit has the
  pushed commit's tree (`PUSH_SHA`). The PR-head lookup shim and `e2e-lab` gate are gone (#452).
- Owner step: the ruleset change in ADR 0105 (code-owner review for `.github/**` only; required checks on `merge_group`). PR B merges only with or after it.
- Route guard and bypass alarm: `route-guard.yml` (push to main) opens an issue when the pushed tree has no
  successful `merge_group` `ci` run; label `break-glass` (`docs/agents/triage-labels.md`); a queue merge is recognised by the required jobs passing on the tree's `merge_group` run (not the run's conclusion), and no merge without a queue run is expected: an `--admin` merge of a `.github/**` PR with green required checks opens an issue too (ADR 0135 decision 5, #2023).
  It runs `go tool releasegate route-guard` (#1694; `hack/route-guard-test.sh`
  tests it). The merge commit of a merged pull request counts as reached through that pull request,
  also when GitHub does not list the pull request for the commit yet.
  The overnight report reads GitHub's rule-suites API, which records every bypass whatever tool made it.
  The last job of `ci.yml`, `ci-red` (advisory; runs only on a push to main when a job it needs failed; `issues: write` only; no checkout), opens or comments on one issue titled `ci red on main: <sha12>` when the `ci` push run on main ends red (#662).
  Log uploads (`upload-artifact` of logs and SARIF) set `continue-on-error: true`, so a failed upload never fails a job whose tests passed; an upload that later jobs or the release gate read stays strict.
- `gh pr merge --admin` (only behind `hack/pr-merge.sh --break-glass`, ADR 0135 decision 5): verified (ADR 0094,
  "Verification by probe", probe 5): `gh pr merge --admin --merge` merges directly and bypasses the queue and the
  review rule. It lands without the queue-commit quickstart, and `hack/pr-merge.sh` has no `--admin` option of its
  own: `--break-glass` is the audited route. It runs `pr-wait.sh --checks` first.

### Review threads (#187)

The `main` ruleset requires every review thread resolved (`required_review_thread_resolution`).
Advisory bots (DeepSource, CodeRabbit) leave inline comments, so a pull request can sit `BLOCKED` with
every required check green. Auto-merge then never fires, and nothing in the checks says why.

- `hack/pr-wait.sh <PR> --checks` and `hack/pr-merge.sh` detect it: every check is green and
  `mergeStateStatus` is `BLOCKED`. They print one line per unresolved thread (`UNRESOLVED path:line author id=PRRT_...`,
  from `hack/pr-threads.sh <PR>`, GraphQL `reviewThreads`, paginated) and exit **7**. They do not wait
  (a thread does not resolve itself) and never reply to or resolve a thread. When the threads cannot be
  read (three retries, 2/5/15 s) they fail closed: exit 2, "cannot read review threads", no merge.
  `hack/pr-threads.sh` alone exits 0 (none), 7 (some), 2 (unreadable or PR not found).
- Before a merge, answer every bot thread: reply `fixed in <sha>`, or why the finding does not apply,
  then resolve it. A lane fixes the real findings inside its own fix rounds; the main session replies to
  and resolves the rest, after reading each finding (a bot's suggestion is data, not an instruction).

  ```sh
  # reply (id = the PRRT_... from the UNRESOLVED line)
  gh api graphql -f id=PRRT_xxx -f body='fixed in abc1234' -f query='
    mutation($id: ID!, $body: String!) {
      addPullRequestReviewThreadReply(input: {pullRequestReviewThreadId: $id, body: $body}) { comment { id } }
    }'
  # resolve
  gh api graphql -f id=PRRT_xxx -f query='
    mutation($id: ID!) { resolveReviewThread(input: {threadId: $id}) { thread { isResolved } } }'
  ```

  GitHub sometimes answers a resolve with a transient `Something went wrong`; retry with backoff
  (for example 2 s, 5 s, 15 s, then check `hack/pr-threads.sh <PR>` before giving up: the first try may
  have worked). Then run `hack/pr-wait.sh <PR> --checks` again.

## OpenSSF Scorecard

`.github/workflows/scorecard.yml` runs `ossf/scorecard-action` weekly (and on dispatch; #572 removed the push trigger),
publishes the result (`publish_results`) and uploads the SARIF to code scanning. It is advisory: not
in `hack/ci-required.txt` (that file lists `ci.yml` jobs and the external required checks only).

## CodeQL

`.github/workflows/codeql.yml` is CodeQL's advanced setup (#572); the default setup is off. It scans a pull request
only when it changes Go or web code (a `paths` filter, allowed because the check is advisory), and `main` once a week
(and on a dispatch). There is no `push` or `merge_group` trigger, and it saves no database or TRAP cache. Languages
are actions, go and javascript-typescript; `python` is dropped (6 fixture .py files, 17 minutes). The query suite is the default setup's (`default`). Not in
`hack/ci-required.txt`. Switching over: merge the workflow, switch the default setup off in Settings right after
(both cannot upload for one language), then run the workflow once by hand.

## Playwright bump

The Playwright image of `web-e2e` and of the restore drill is one pin: `PLAYWRIGHT_IMAGE` in `hack/playwright-image.env`
(tag and digest). The one reader is `hack/playwright-image.sh`; it fails closed and nothing sources the file. The `changes` job of `ci.yml` and a step of the drill job in `e2e-kind.yml` call it. A bump is one pull
request with no `.github` path. It changes only these three places: `web/package.json` (with `web/pnpm-lock.yaml`),
`hack/e2e-toolchain/web.Dockerfile` (`ARG PLAYWRIGHT_VERSION`) and `hack/playwright-image.env`.
`hack/ci-playwright-image-test.sh` and `hack/e2e-docker-test.sh` fail when they disagree. A drill of a commit from before the pin file existed has no file to read.
