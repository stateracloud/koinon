<!-- SPDX-License-Identifier: Apache-2.0 -->

# Releasing (plan item REL1, ADR 0027)

A release is a Git tag. Pushing `vX.Y.Z` or `vX.Y.Z-rc.N` runs
[`.github/workflows/release.yml`](../../.github/workflows/release.yml), which publishes to the
`ghcr.io/stateracloud/koinon` (every package lives under the repository that builds it, so
the workflow's own token owns it; #167; the packages are public from the first signed rc, see
[Make the packages public](#make-the-packages-public)) and drafts the GitHub release. Nothing is committed for a version:
the images, the chart's `version` and `appVersion` all come from the tag, without the leading `v`.

| Artifact | Where |
| --- | --- |
| `api` (with the web UI), `reconciler`, `agentd`, `gateway` | `ghcr.io/stateracloud/koinon/<name>:<version>`, linux/amd64 and linux/arm64, ko SPDX SBOMs. `latest` moves only for final releases |
| `harnesses/opencode`, the OpenCode harness (ADR 0059) | `ghcr.io/stateracloud/koinon/sandbox:<version>`, linux/amd64 and linux/arm64, BuildKit SBOM and provenance attestations. `latest` moves only for final releases |
| `sandbox-substrate`, the harness image plus the guest server and the guest launcher (ADR 0119, ADR 0016), built on the released `sandbox` digest | `ghcr.io/stateracloud/koinon/sandbox-substrate:<version>`, linux/amd64 and linux/arm64, BuildKit SBOM and provenance attestations. The chart uses it for the default harness with `execution.driver=substrate` |
| Helm chart | `oci://ghcr.io/stateracloud/koinon/charts/koinon`, tag `<version>` |
| Release notes | A draft GitHub release, from the Conventional Commits since the previous tag: features, fixes, others. `docs`, `ci`, `test`, `chore` and `style` commits are left out |

## Cut a release candidate

1. Merge everything to `main` and wait for the `ci` and `secrets` checks on the merge commit. `ci`
   cancels a run when a newer commit lands on `main`, so a superseded merge commit can be left with
   cancelled checks: tag the newest commit whose checks are green. Write down its SHA: step 3 tags this SHA, not
   whatever `main` is by then.
2. Re-check the gateway fallback, for every release, rc and final (ADR 0040, amendment 2026-11-12).
   Do it before you push the tag. Koinon stays on agentgateway behind `ModelGateway`; Agent Router
   (formerly Envoy AI Gateway, `github.com/theagentrouter/agent-router`) is the documented fallback
   for the model path while agentgateway is the driver (ADR 0097 amends ADR 0040: agentgateway is
   only the first driver behind Koinon's own gateway). The change that ships ADR 0097 step 3
   (agentgateway removed) deletes this step and closes the amendment in ADR 0040.

   - Look at the upstream pull request theagentrouter/agent-router#2834
     (https://github.com/theagentrouter/agent-router/pull/2834) and at the Agent Router release notes
     since the last release. Note in the release pull request or the tracking issue whether it is
     open, merged or closed, and the version of Agent Router you looked at.
   - Check the three gaps that ADR 0040 gives as reasons not to choose it: budgets are token windows
     of at most one day with no USD or never-reset budget; quota fails open by default; it needs
     Envoy Gateway. That pull request would emit partial metrics when the stream is torn down mid-response.
   - Reconsider the fallback only if one of these holds: agentgateway fails a requirement of ADR
     0040 or ADR 0041 that we cannot fix (USD budgets per key, unpriced models, spend after a
     streamed response, MCP authorization), or Agent Router closes all three gaps. Weigh also the
     reasons in ADR 0097 for rejecting Agent Router as the data plane: it charges after the
     response, it needs Redis, and it brings vendor coupling. Then open an
     issue and write an ADR that amends or supersedes ADR 0040. Otherwise write "no change" and go
     on.

3. Tag the commit you wrote down in step 1 and push the tag (signed tags are fine; the workflow only
   needs the commit). A commit may have landed on `main` during step 2; do not tag it, because the
   `release` gate checks the tagged commit and tags are immutable:

   ```sh
   git fetch origin
   git tag -s v0.1.0-rc.1 -m "v0.1.0-rc.1" <sha-from-step-1>
   git push origin v0.1.0-rc.1
   ```

4. Watch the `release` workflow. The `gate` job runs first and fails the release if the tag is not
   `vX.Y.Z` or `vX.Y.Z-rc.N`, the commit is not an ancestor of `origin/main`, or any required status
   check that applies to `main` has not concluded `success`. The gate reads the required checks from `hack/ci-required.txt` of the tagged commit (#971), so an
   earlier rc is judged by its own tree, whatever the ruleset names today. It reads the `main` ruleset
   (`rules/branches/<default>`, every active repository and organization rule for the branch) only
   when that tree has no usable list, and it fails closed when it can read neither. See
   [Renaming a required check](ci.md#renaming-a-required-check).
   Each context is read in this order: the tagged commit itself; where it reports `skipped` (the push to
   main skips its heavy jobs when the merge queue already tested the tree, `hack/ci-skip-heavy.sh`), the
   successful `merge_group` `ci` run on a commit with the same tree (the queue build, found through the
   run's own `head_commit.tree_id` among the newest `QUEUE_RUN_LIMIT`; the result is read from that run's
   check runs (Actions app, by run id; `claim` and `e2e result` from the other `merge_group` workflow runs on that head), not as the newest check run on the commit, because a queue merge
   fast-forwards main to the queue commit and the push run adds a later `skipped` to the same sha); and, for the contexts a push to main
   does not report as a result, the queue build first and then the merged pull request's head:
   `dco` (removed by #682; read only for a tag whose own `hack/ci-required.txt` still requires it), `claim`
   (`pull_request`, `merge_group`; skipped on main; not required since #682, the same rule) and
   `e2e result` (a composite that also passes when the e2e was skipped on main; its real subject, the kind
   e2e, the gate asks for through the `quickstart` rule below). `go`, `web` and every other `ci` job are
   never read from a PR head: a draft's green is vacuous. `quick checks` (proto, migrations, adr-lint,
   claim-tests, and the dependency age, commit subject, identity and sign-off steps, which run on pull requests only) must succeed on the tagged
   commit and also on the merged pull request's head (`both` in the script). These contexts are listed in
   the script (`pr_only`); the pull request head is the newest run that started before the merge (the
   `closed` event reruns some of them as skipped). When the tagged commit is a merge commit, the merged
   pull request is the one whose head is the second parent of the commit (#1373). A merge queue group of
   two or more pull requests puts one merge commit for each pull request on main, but GitHub gives each
   pull request of the group the first merge commit of the group as its merge commit. Thus the pull
   request list of a later merge commit in the group is empty. The merge commit of that pull request must
   be the tagged commit, or the first merge commit of the same group: the first-parent walk from the tagged
   commit reaches it in `MERGE_GROUP_LIMIT` steps or fewer (default 10), and each commit between them merges
   a pull request of that group. Each of these merge commits must also bring its second parent onto main for
   the first time (`git merge-base --is-ancestor` in the clone). Thus a later merge of an old pull request
   head is not evidence. A group with more merge commits than the limit fails the gate; set
   `MERGE_GROUP_LIMIT` (at most 100) for that release. A commit
   with one parent (a squash or rebase merge) uses the pull request of the commit whose merge commit is the
   tagged commit. The contexts are listed rather than inferred from "no run on the
   commit", so a new push-triggered required check that is missing or red on the commit cannot be excused.
   When a workflow gains or loses a `push` trigger, move its context in or out of `pr_only`.
   An admin-merged commit has no queue build: its `ci` jobs ran in its own push run, `claim` and
   `e2e result` come from the PR head, and the `quickstart` rule fails with a dispatch hint unless the
   batched push run ran it. A skipped `go-test` needs the queue build's `go-test` to be green, or a change
   with no Go (#682 removed the old `go-test-lab` status; no commit status excuses it).
   A queue run older than the newest `QUEUE_RUN_LIMIT` (90 days of API retention at most) is not found and
   the gate fails closed.
   The gate also requires the `quickstart` job of the kind e2e to have succeeded on the commit. It
   reruns no tests. `hack/release-gate-test.sh` tests it against a stubbed `gh`.
   It also asks for the restore drill (ADR 0109 decision 2, #1039): every tag, rc or final, needs its own green
   drill on kind in project CI. The push of the tag starts the `drill` job of `e2e-kind.yml`; it uploads the
   `drill-logs` artifact, and the gate reads the `drill-result.json` in it. That result must say the tagged commit,
   profile `kind`, verdict `pass`, the checks `signin`, `provider-key`, `schedule`, `workflow-dead-executor`,
   `archive` and `browser-signin` each passing once (ADR 0085 decision 15 plus the browser sign-in; a removed or
   renamed spec cannot pass silently) and the browser sign-in on in its topology summary. Only the artifact of
   the tag's own run counts (its ref is the tag): never a release asset, never a result someone uploaded, never
   the nightly run. To make one without a new tag push, dispatch on the tag:
   `hack/e2e-dispatch.sh --ref vX.Y.Z-rc.N --suite drill` (it prints `run=<id> url=<url>`; not with `--commit`, and not on a
   branch: the gate matches the run's own commit and ref). The drill takes about half an hour, so the
   release `gate` job first runs `hack/release-drill-wait.sh`: it waits (75 minutes at most) for the tag push's
   `e2e-kind` run to finish, and only waits. It never reads a result and cannot make anything pass; the gate
   then judges the `drill-logs` artifact as above. A run that never appears, a wait that runs out or an API
   error end in the gate's own failure ("no green result"), which fails closed; no person has to re-run
   anything while the drill is running. After a red or missing drill, fix it and re-run the `gate` job (or the
   workflow) once a green drill artifact for the tag exists. The gate copies the green result it judged
   (`DRILL_RESULT_OUT`), and the `release` job attaches it to the draft release as `drill-result.json` for every
   tag. Artifacts keep 14 days. A check that is neither `pass` nor `known-gap` makes a result red whatever its
   `verdict` field says. Known gaps do not block an rc tag; the gate prints them. A final tag allows none:
   the gate refuses a result with a known gap. It fails closed on anything it cannot read. A run on your
   own cluster is informing and never read by the gate: [run the drill on your own cluster](ci.md#run-the-drill-on-your-own-cluster).
   No checkout in the workflow keeps git credentials (`persist-credentials: false`), and no job
   restores an Actions cache (#579). The gate's `git fetch origin main` is anonymous, so it relies on
   the repository being public. If the repository becomes private, the fetch fails and the gate
   refuses to release (it fails closed): give that step a token then.

   Patch releases (vX.Y.Z, Z > 0) are tagged on `main` like every other release. There is no schema
   or upgrade promise before v0.3 (ADR 0099), so the marker `hack/migrate-patch-line` stays `none`
   for v0.1 and v0.2 and their release branches may contract. Once the v0.3 line has shipped its
   `.0`, set the marker to that line (`v0.3`); from then on the `migrations` check applies the
   patch-line rule (ADR 0085) to every migration a pull request adds: no rename, drop or retype, so
   the previous patch release keeps working on the new schema. The marker is the only switch, on
   `main` and on `release/*` bases alike, so land the marker change before you cut `release/v0.3`.
   The change that opens the next minor line resets the file to `none`, which lets it contract. The
   file is read at the merge base, so the same change cannot lift the rule.
5. Check that every job succeeded: `release` and `harness` run side by side after `gate`, so a failed
   `harness` still leaves a draft release and a chart whose default harness image does not exist, and
   it skips `sign`. Then open the draft release and read the notes. `-rc.N` releases are already
   marked as a prerelease. Publishing the draft is the only manual step.

A failed run can be re-run from the Actions page ("Re-run failed jobs" reruns `harness`, then
`sign`): the draft release is replaced, the images are pushed again (the harness under the same tag
with a new digest) and the chart tag is overwritten. Do not move a tag that was published; cut `rc.N+1`.

## Cut a final release

Same steps with `vX.Y.Z` after the last rc was exercised (REL2). The final release also moves the
`latest` image tag and is not marked as a prerelease.

A final tag runs its own kind drill like an rc tag (above); it needs no rc and no upload. A known gap that
an rc carried must be fixed first: the gate refuses it in a final tag.

Checklist for the v0.1.0 gate (ADR 0085 decision 1 and implementation item 22, ADR 0099). It is
tracked in #313 ("release: v0.1.0 tag-time gate checklist"), separate from the docs change that
added it. Tick it on the tag commit, not before:

- [ ] The restore drill passed in project CI for the tag, with no known gap (ADR 0085 decision 15, ADR 0109), RTO
      and RPO recorded in the release's `drill-result.json` (#275); `hack/release-gate.sh` checks it.
- [ ] The ADR 0085 implementation issues still in the v0.1.0 gate (decisions 2-4 and 13-16, ADR 0099
      decision 2) are closed.
- [ ] `hack/release-gate.sh` is green for the commit.
- [ ] The `quickstart` job of the kind e2e succeeded on the tagged commit.
- [ ] The release notes carry the pre-v0.3 notice (upgrade may need a reinstall or manual steps;
      backups and the restore runbook are supported), from the template below.

Checklist step for every `vX.Y.0` from v0.3.0 on (not for v0.1.0 or v0.2.0, ADR 0099): after the
final tag is published, open a pull request that sets `hack/migrate-patch-line` to `vX.Y` (for
v0.3.0: `v0.3`). Until it merges, main can still contract the schema that the shipped release runs
on (ADR 0085).

Checklist step for every `vX.Y.0`, with the one above: record the persisted-state compatibility
folder (old issue 652) from the tagged commit, so later changes are checked against what that release wrote:

```sh
git switch --detach vX.Y.0
hack/record-compat-fixtures.sh vX.Y.0 --out "${TMPDIR:-/tmp}/compat-vX.Y.0"
git switch -c test/compat-vX.Y.0 origin/main
mkdir -p internal/compat/testdata && cp -R "${TMPDIR:-/tmp}/compat-vX.Y.0" internal/compat/testdata/vX.Y.0
```

Commit the folder on a branch from `main` and merge it by pull request. `internal/compat` loads every
folder under `internal/compat/testdata/` and, until the first one exists, reports "NO RECORDED RELEASE". Do
not record a release candidate. Refreshing and what to do when a folder stops loading:
[docs/dev/ci.md](ci.md#persisted-state-compatibility).

## Release notes: "Upgrading from vX.Y"

The generated notes list commits only. Before you publish the draft (step 5), add an "Upgrading from
vX.Y" section by hand, where X.Y is the previous minor line (for `v0.2.0`, "Upgrading from v0.1").
Operators follow [Upgrading Koinon](https://koinon.stateracloud.com/docs/operate/upgrading/) (ADR 0085); the notes
say what is specific to this release. Template:

```markdown
## Upgrading from vX.Y

- **Procedure:** stop, migrate, start (the minor upgrade of the Upgrading Koinon guide).
  For a patch release write "rolling upgrade, no schema change that breaks the previous patch" instead.
- **Rollback:** none short of restoring the pre-upgrade database and key backup. For a patch
  release: roll the images back.
- **Schema:** the migrations that contract (rename, drop, retype) and what they remove.
- **Values:** values added, renamed or removed, and what to change in `values.yaml`.
- **Substrate:** the pinned version, and whether it changed (a change recreates every sandbox over time).
- **Other manual steps:** anything an operator must do before or after.
```

For a release before v0.3.0, open the section with this notice, then the list above:

```markdown
Until v0.3.0 there is no schema or upgrade promise (ADR 0099). An upgrade, a patch upgrade
included, may need a reinstall or the manual steps below. Backups of the database and the encryption
keys, and restoring from them, are supported: take both before you upgrade.
```

For `v0.1.0` and `v0.2.0` use the notice above. v0.1.0 is a first release, so its "Upgrading from"
section says there is nothing to upgrade from and keeps the notice. Name the restore runbook only if
it exists on `main` when you publish the notes; otherwise link
[Upgrading Koinon](https://koinon.stateracloud.com/docs/operate/upgrading/#roll-back). For `v0.3.0`, write that
it is the compatibility baseline, and how an earlier install reaches it (stop, migrate, start, or a
reinstall) and that it cannot roll back to an earlier release.

## Signing and SBOM attestations

The workflow signs with cosign keyless and attests the SBOMs, but its `sign` job runs only when
the repository variable `RELEASE_SIGNING` is `true` (default: unset, off). Keyless signing writes
image names and digests to the public Rekor log (ADR 0049), which is fine now that the packages are
public (owner decision 2026-11-12).

The `sign` job runs after `release`, `harness` and `harness-substrate` and is the only job with `id-token: write`. It gets
`dist/digests.txt` and the SPDX SBOMs from the release job as an uploaded artifact (`hack/release-refs.sh`
turns the digests into image references), signs every image by digest and the pushed chart artifact,
and attaches each Go image's SBOM as a cosign attestation (`cosign attest --type spdxjson`). The
harness image is signed by the digest the `harness` job reports; its SBOM is BuildKit's attestation,
pushed with the image. The `sandbox-substrate` image is signed by the digest the `harness-substrate` job reports; its SBOM is also BuildKit's attestation. A release publishes no `ate-env-guest` image: the guest server runs inside `koinon-guest-front` (#1309). Verify as shown under [Verify with no login](#verify-with-no-login).

Set it with `gh variable set RELEASE_SIGNING --body true`, and remove it again with
`gh variable delete RELEASE_SIGNING`.

## Test images

The workflow's `test-images` job publishes the images that the drill needs, built at the tagged
commit, under the release images' repository path: `ghcr.io/<owner>/<repo>/koinon-fakemodel` (the fake model
server of `test/drill`, `cmd/koinon-fakemodel`), `ghcr.io/<owner>/<repo>/koinon-fakemcp` (the fake MCP server,
`cmd/koinon-fakemcp`) and `ghcr.io/<owner>/<repo>/rt1-*` (the eight RT1 fixture
images of `hack/rt1-fixtures-build.sh`; `rt1-prometheus`, `rt1-searxng` and `rt1-searxng-mcp` are copies of
pinned upstream images, unmodified). Tags are the release version without the `v` (the upstream copies also
keep their upstream tag). A cluster that cannot build images mirrors them by digest; the job's artifact
`test-image-refs` lists each image as a digest reference. When `RELEASE_SIGNING` is `true`, the
`sign-test-images` job signs each one keyless, like the release images (a failed test image never blocks the
signing of the release images). These are **test images, not product images**: the chart does not reference
them, nothing installs them in production, and they carry no support promise. A signature says only that this
workflow pushed the digest at that commit. A new GHCR package starts private: after the first rc, make each
public in its package settings if the lab pulls anonymously (as under [Make the packages public](#make-the-packages-public)).

Adding an image needs no package setup: the first push creates the package. GHCR links a new package to the
repository (which is what gives the workflow's `GITHUB_TOKEN` write access) asynchronously, so the first
manifest PUT can answer `DENIED: requested access to the resource is denied` while the blobs and the SBOM go
up (#950; v0.1.0-rc.19 needed one re-run per new package). `hack/push-retry-lib.sh` retries a push that failed
with DENIED, 5 attempts with 3, 6, 12 and 24 seconds between them (`PUSH_RETRY_ATTEMPTS`, `PUSH_RETRY_DELAY`);
any other error fails at once. A DENIED that lasts all five attempts (about 45 seconds of waiting) is a real permission problem: check the
package's **Manage Actions access** and the job's `packages: write`. The release images pushed by GoReleaser
and the `flavors` jobs are not covered; if a new image of those hits it, re-run the job and open an issue.

## Make the packages public

Koinon is pre-alpha (README). The packages go public with the first rc cut after `RELEASE_SIGNING` is
on, so that no public image is unsigned. Making a package public cannot be undone: GitHub does not
let a public package become private again, and pulls and mirrors cannot be taken back. Check the rc
first. Do the steps in this order:

1. `gh variable set RELEASE_SIGNING --body true` (repository admin).
2. Tag an rc as in "Cut a release candidate".
3. Check the `sign` job passed in the release run. If it failed, fix it and cut the next rc; do not
   make anything public.
4. Org owner: for each package under `github.com/orgs/stateracloud/packages` set **Package settings →
   Change visibility → Public**: `koinon/api`, `koinon/reconciler`, `koinon/agentd`, `koinon/gateway`, `koinon/sandbox`,
   `koinon/charts/koinon` and any other `koinon/*` package the run pushed (the run's package list is
   the check). A package that was created earlier stays private until you change it.
5. Verify with no login (below).

### Verify with no login

Run these on a machine with no `docker login ghcr.io` and no `gh auth` (for example
`DOCKER_CONFIG=$(mktemp -d)`), with `V` set to the rc tag without the leading `v`:

```sh
V=0.1.0-rc.N
for p in api reconciler agentd gateway sandbox sandbox-substrate; do
  docker pull ghcr.io/stateracloud/koinon/$p:$V
  cosign verify ghcr.io/stateracloud/koinon/$p:$V \
    --certificate-identity-regexp '^https://github.com/stateracloud/koinon/\.github/workflows/release\.yml@refs/tags/v' \
    --certificate-oidc-issuer https://token.actions.githubusercontent.com
done
helm pull oci://ghcr.io/stateracloud/koinon/charts/koinon --version $V
cosign verify ghcr.io/stateracloud/koinon/charts/koinon:$V \
  --certificate-identity-regexp '^https://github.com/stateracloud/koinon/\.github/workflows/release\.yml@refs/tags/v' \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com
```

Every command must succeed. A `denied` or `unauthorized` error means that package is still private.

## Stand-ins for owner-only steps

One person (the project lead) holds each of these today. Any other maintainer (`MAINTAINERS.md`) can do
the ones that need only repository write access; the others need an
org owner, and the stand-in is a written procedure. Until a second org owner exists, the org-owner
steps wait for the project lead. Adding one is the fix and is tracked in #853. The packages are made public, signed first (ADR 0027, amendment of 2026-11-12, #854).

| Step | Needs | Stand-in or procedure |
| --- | --- | --- |
| Cut an rc | repository admin (ruleset `release tags: admins create`) | Any maintainer with the repository admin role is the stand-in: "Cut a release candidate". A maintainer without the admin role cannot push the tag and waits for an admin. Final `vX.Y.Z` tags stay with the project lead |
| Publish the draft release | repository write | Any maintainer, after reading the notes |
| Package visibility | org owner | Org owner only: "Make the packages public" |
| `RELEASE_SIGNING` variable | repository admin | Repository admin only; steps above |
| Docs deploy | write access to `stateracloud/koinon-docs` | Any maintainer: the docs repository's README says how its CI deploys; the page checks run against the release tag you name |
| Mirror dispatch (release) | none beyond registry login | Any maintainer: "Mirror a release to a registry" (`hack/mirror-release.sh`); run it from your own machine |
| Mirror dispatch (agentgateway test image) | repository write to dispatch; org owner or package admin for the package | Dispatch with `gh workflow run mirror-agentgateway-test-image.yml` (any maintainer). After the first run, someone must set **Manage Actions access** on `ghcr.io/stateracloud/agentgateway`: org owner only, waits for the project lead (#853). This package is a CI test image and stays private; it is not in "Make the packages public". |
| Red `main` | repository write | Fix forward within 2 hours or revert the merge (`hack/e2e-bisect.sh` opens the issue); a maintainer other than the author may revert. Do not cut a tag from a red commit (`hack/release-gate.sh`) |
| Conduct and security reports | none | Security: GitHub private vulnerability reporting (`SECURITY.md`). Conduct: `CODE_OF_CONDUCT.md`, a private report to the maintainers, not to one login. A report about a maintainer must not use the advisory (every admin sees it): send a private GitHub message to another maintainer |

## What protects release tags

The workflow's gate checks that the tagged commit is on `main`, but anyone who can push a tag can
start a release from a commit on a branch that was merged later, or move a tag afterwards. Two tag
rulesets on `refs/tags/v*` close that (repository settings, added 2026-10-26; not created by the
repository's code):

| Ruleset | Blocks | Bypass |
| --- | --- | --- |
| `release tags: admins create` | creating a matching tag | repository admins |
| `release tags: immutable` | updating or deleting a matching tag | none |

They are separate because a ruleset's bypass covers all of its rules: one ruleset with an admin
bypass would let admins move or delete a published tag. To fix a bad tag, cut the next `rc.N`; only
disabling the `immutable` ruleset in the repository settings lets anyone move or delete one.

## Mirror a release to a registry

`hack/mirror-release.sh <version> <registry>` copies a release's images and chart to another
registry, for example to test an rc from a registry your cluster can reach. Install the mirrored chart with
`helm install koinon oci://<registry>/charts/koinon --version <version> --set image.registry=<registry>`.

### The harness image when installing a release

The packaged chart defaults `harnesses.opencode.image` to `<image.registry>/sandbox:<appVersion>`,
which the release publishes (the `harness` job, `hack/release-harness.sh`) and `hack/mirror-release.sh`
copies, so a default install needs no harness values. To run a harness you built yourself (`make
harnesses`, then tag and push), set `harnesses.opencode.image.repository` and `.tag`.
`harnesses.<x>.image.registry` does not exist; a harness in another registry needs
`harnesses.<x>.image.repository` to be a path below `image.registry`.

## Dry runs

```sh
goreleaser check
goreleaser release --snapshot --clean --skip=publish,sign   # builds the web UI and loads the images into Docker
```

`KOINON_IMAGE_REGISTRY=localhost:5000` redirects a real (non-snapshot) run's image push to a
throwaway `registry:2`, which is how `hack/mirror-release.sh` is tested; combine it with a copy of the
config whose `release` is disabled so that nothing reaches GitHub.

The harness image is built outside GoReleaser. Before the build, the script checks the pinned harness base with
`hack/harness-apt-base.sh check --strict` and `verify` (#1578), so it needs `cosign` and network access to `ghcr.io`
and the Sigstore services. An unsigned base stops it. Dry-run it against a throwaway registry with a builder that
can reach it:

```sh
docker run -d --rm --name dryrun-registry -p 127.0.0.1:5000:5000 registry:2
docker buildx create --name dryrun --driver docker-container --driver-opt network=host
BUILDX_BUILDER=dryrun hack/release-harness.sh 0.0.0-rc.0 localhost:5000 "$(git rev-parse HEAD)"
```

It prints the pushed index's digest reference. The release itself does not run this form: the `harness-build` matrix builds each platform natively (`hack/release-harness.sh --platform linux/amd64|linux/arm64 ...`, `ubuntu-24.04` and `ubuntu-24.04-arm`, pushed by digest, with a registry build cache `sandbox:buildcache-<arch>` that is never a release artifact and can be deleted at any time), and the `harness` job joins the digests with `hack/release-harness.sh --merge ...` (`docker buildx imagetools create`) into the tagged manifest list. The gate does not check the harness contract suite
(`harnesses` in `ci.yml` is required but runs only in the merge queue and on main, and only when harness files change; see `hack/ci-required.txt`), and CI
builds only the runner's own platform, so the release's native build of the other platform is the
first one: dry-run the `--platform` and `--merge` forms (or the one-call form on an x86 host, where arm64 is emulated) before an rc that
changes `harnesses/`.

### Reproducible harness layers

One commit builds the same harness image layers (#176), as `ko` already does for the Go images.
`hack/release-harness.sh` and the `harness-publish` job set the build arg `SOURCE_DATE_EPOCH` to the
commit time (`git show -s --format=%ct`) and push with BuildKit's `rewrite-timestamp=true` exporter
option, which clamps every file time in the layers to that epoch. The base image and every download
are pinned by digest and the apt packages by the Ubuntu snapshot date, so those inputs do not move.

`hack/harness-repro-check.sh [harness [platform]]` is the check: it builds the harness twice on
a fresh builder with no cache, for one platform, and fails when the two image digests differ (it keeps
both OCI layouts and prints their paths). It always checks `HEAD` and refuses to run when `harnesses/`
has uncommitted changes, because the build reads the working tree. The advisory `harness-repro` job
(`.github/workflows/harness-repro.yml`) runs it for the runner's platform on a push to main, nightly
and on dispatch; it is not in the pull request or merge queue path, so it never blocks a merge. Run it
by hand after a commit that changes `harnesses/`; it needs Docker with buildx and the network, and takes
as long as two uncached builds.

What it does not cover: the BuildKit SBOM and provenance attestations of a release carry build data,
so the release's index digest (the one the `sign` job signs) differs between two runs while the image
manifests under it stay equal. Apt content beyond the snapshot pin is out of scope.

## Not released yet

- Signatures and attestations (the `sign` job) exist only for releases cut after `RELEASE_SIGNING` is switched on.
- Binary archives and checksums; the release ships images and the chart.
- A "local checks recorded" gate in place of the CI status gate (`hack/release-gate.sh`).
