---
status: proposed
date: 2026-12-08
area: engineering-process
tags: [release, registry, tooling]
supersedes: ["0027"]
relates: ["0049"]
---
# 0138. GHCR retention rule and a cleanup tool for old package versions

- Status: Proposed
- Date: 2026-12-08
- Area: engineering-process
- Tags: release, registry, tooling
- Supersedes in part: [0027](0027-repo-and-versioning.md) (the retention sentence of the amendment of 2026-11-05:
  "The old packages ... are neither deleted nor changed")
- Relates to: [0049](0049-v01-scope-decisions.md) (release signing)
- Verification: Pending ([#1627](https://github.com/stateracloud/koinon/issues/1627)): the text of the GHCR refusal
  of a delete of a version with more than 5000 downloads (the tool looks for "5000" and "download" in the message of
  a 4xx answer), and the field `metadata.container.tags` of the REST packages API. The first dry run checks both.

## Context

The GHCR packages of this repository grow without limit. On 2026-12-02, 23 container packages held about 1,400
versions. Up to about 490 of them were old untagged builds and `dev-*`, `probe-*` or `go*-<hash>` tags (issue
#1627). ADR 0027 said that old packages are never deleted or changed.

A version is not always a release image. A multi-platform image is an index with one child manifest per platform
and a BuildKit attestation manifest. These children are untagged versions. Cosign stores a signature, an
attestation and an SBOM as tags `sha256-<hex>.sig`, `.att` and `.sbom` next to the image. An OCI referrer names
its image in the `subject` field. A delete of one of these versions breaks `docker pull` or `cosign verify` of a
release that is still in use. So the rule must walk the registry. Tags alone do not show which versions a release
needs.

The chart pins the `sandbox` images by digest (issue #1360). An old chart still needs those digests after a newer
release.

GHCR does not let anyone delete a public version with more than 5000 downloads. The GitHub REST API refuses the
delete with an error.

On 2026-12-02 the maintainer deleted four unused packages by hand: the mirror of the previous gateway driver,
`koinon/spike-probe`, `koinon/ate-env-guest` and `koinon/flavors/opencode`.

## Decision

1. The retention rule below applies to every container package that is linked to this repository. The tool
   `hack/cmd/ghcrprune` applies it.
2. **Keep** every version that a final release tag or a release candidate tag names (`0.1.0`, `0.1.0-rc.N`, with or
   without `v`). Keep the digests that a kept chart pins.
3. **Keep** every cosign artifact (`sha256-<hex>.sig`, `.att`, `.sbom`, or an OCI referrer) whose subject is kept.
4. **Keep** every per-platform child manifest of a kept index. The tool reads the index and its referrers in the
   registry. It does not guess from tags.
5. **Keep** the newest 10 untagged versions of each package, and every version that is younger than 14 days.
6. **Delete** untagged versions older than 14 days that no kept version names.
7. **Delete** `dev-*`, `probe-*` and `go*-<hash>` tags older than 30 days. Keep the newest 5 of them in each package,
   and every tag that a file on `main` names.
8. **Keep** the `sandbox` `buildcache-*` tags. Do not touch the packages `harness-base`, `harness-base-fetch` and
   `base/distroless-static`: other images pin them by digest.
9. **Keep** every version that no delete line names. A tag that the rule does not know (for example `latest`) stays.
   A cosign artifact whose subject is not kept also stays: it is tagged, and no delete line names it.
10. The tool makes a dry run by default. It prints every version with `delete` or `keep` and the reason. Only the
    flag `--delete` deletes. A delete run reads every package, so `--package` cannot go with `--delete`. A dry run
    with `--package` that does not name the chart does not read the chart pins, and its last line says so. When GHCR
    refuses the delete of a public version with more than 5000 downloads, the tool logs it and continues. The last
    line counts the deleted, refused, failed and kept versions.
11. When the tool cannot read a package list, a manifest or a chart, it stops before it deletes anything. A
    manifest that is not in the registry (404) also stops the run. A release can push while a delete run is in
    progress. So, just before the first delete, the tool reads the version lists again and compares them with the
    lists of its plan. If a package has a new version, or a version is gone or has other tags, the tool stops with an
    error and deletes nothing. A new version stops the run also when the plan does not delete it: a reproducible
    build can give a new release index an old untagged child digest.
12. A weekly workflow runs the tool. Its first run is a dry run. The maintainer approves its list before the first
    real delete.

## Alternatives considered

- **Keep everything (the old rule).** Storage and the package lists grow without limit. The release versions are
  hard to find among the old builds.
- **A delete by tag pattern and age only** (for example the action `actions/delete-package-versions`, or a shell
  script around `gh api`). It cannot see the children of an index or the cosign artifacts of a release. It can
  delete the platform image of a kept release. _(reconstructed)_
- **A registry-side policy.** GHCR has no retention policy for container packages. _(reconstructed)_

## Consequences

- Positive: the packages stay small, and the list shows the releases. A delete never breaks a kept release, its
  platforms or its signatures, because the tool walks the registry. _(inferred)_
- Negative: an old dev build is gone after 30 days. To test an old commit, build it again. _(inferred)_
- Negative: a public version with more than 5000 downloads stays. Only GitHub support can delete it. _(inferred)_
- Negative: cosign artifacts of deleted versions stay until a later rule names them. _(inferred)_
- Negative: the second read of decision 11 makes the race with a release smaller, but it does not stop it. A
  release that pushes while the deletes run is not seen. _(inferred)_
- Follow-ups: the weekly workflow (issue #1627, work item 3). The check of the first list against one old rc:
  `helm install` of that rc's chart and `cosign verify` of its images still work after the delete.

## Open questions

- None.

## Upstream verification

- 2026-12-08, the source of the GitHub docs ("Deleting and restoring a package"): a version of a public package
  can be deleted only if it does not have more than 5,000 downloads. Result: matches decision 10.
- 2026-12-08, the cosign signature spec (`specs/SIGNATURE_SPEC.md`): the signature of an image is at the tag
  `sha256-<hex>.sig` in the image's repository. Result: matches decision 3.
- 2026-12-08, the OCI distribution spec (`spec.md`, "Referrers Tag Schema"): a client that has no referrers API
  uses the tag `sha256-<hex>`. Result: matches decision 3.
- Not checked in this ADR: the refusal text of GHCR and the field names of the REST packages API
  (`metadata.container.tags`, the version id). See the Verification line.

## Links

- Issue #1627.
- ADR [0027](0027-repo-and-versioning.md), ADR [0049](0049-v01-scope-decisions.md).
- GitHub REST API, packages: <https://docs.github.com/en/rest/packages/packages>
- OCI distribution spec, referrers: <https://github.com/opencontainers/distribution-spec/blob/main/spec.md>
