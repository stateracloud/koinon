// SPDX-License-Identifier: Apache-2.0

package preflight

// The Substrate release this Koinon release installs and tests (ADR 0119 D4). This is the one place the
// pin lives: the preflight accepts exactly this version, and the installer step (internal/substrateinstall)
// refuses an ate-setup or a source checkout that is not this commit.
//
// Substrate releases ship no ate-setup binary (only kubectl-ate, with .sha256 files), and ate-setup needs
// the manifests of a source checkout, so the pin is the commit of the release tag, not a binary digest:
// `git rev-parse v1.1.0^{commit}` in github.com/agent-substrate/substrate. v1.1.0 is an annotated tag:
// `git rev-parse v1.1.0` gives the tag object (98439b14), not the commit.
const (
	SubstratePinnedVersion = "v1.1.0"
	SubstratePinnedCommit  = "16a64bfcacc70d0c151d3a4be810fe87632f34a5"
	// SubstratePinnedImageRepo is the registry path of the release images (ate-setup --image-repo).
	// The images are pinned by tag (the release version), not by digest: image digests get pinned here when
	// Substrate publishes them with the release. They are named by component under this path, for example
	// ghcr.io/agent-substrate/substrate/ateapi:v1.0.1 (seen on a Talos install, #1089).
	SubstratePinnedImageRepo = "ghcr.io/agent-substrate/substrate"
)
