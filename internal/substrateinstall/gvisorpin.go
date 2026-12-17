// SPDX-License-Identifier: Apache-2.0

package substrateinstall

// The gVisor release this Koinon release stages in the cluster object store (issue #1157).
//
// It is the release of the SandboxConfig `gvisor-default` that the pinned Substrate ships
// (manifests/ate-install/sandboxconfig-gvisor.yaml, version v9 of commit PinnedCommit). That config points at
// gs://gvisor, and atelet then reads the tarball from the internet. Koinon keeps the namespace of Substrate
// closed to the internet (ADR 0120 section 6), so the installer puts the same tarball in the cluster store.
//
// The values are the same as GVISOR_VERSION and GVISOR_SHA256_AMD64/ARM64 in hack/versions.env. A test
// compares the two. To bump: new values in both places, and a new SandboxConfig version name follows from
// the release. The old version stays enabled, unless upstream disables it: then it goes into GVisorDisabledReleases
// (see gvisorsandboxconfig.go). A spec compares the values with the default version of gvisor-default in the pinned
// Substrate tree, and the disabled list with its disabled versions.
const (
	GVisorRelease     = "20261207.3"
	GVisorSHA256AMD64 = "726ecf696617ed84779827efee8ba56c232c96b3954ed8e8dbbfca572c309b14"
	GVisorSHA256ARM64 = "b5eb766639dff6594dc1f86d995891f677c6dff0cf7bb09a4879dd6c03260d63"

	// GVisorDefaultMirror is the public bucket of the gVisor project. An operator mirror has the same layout
	// below its base URL: <base>/<release>/<x86_64|aarch64>/gvisor.tar.zstd.
	GVisorDefaultMirror = "https://storage.googleapis.com/gvisor/releases/release"
)

// GVisorDisabledReleases are the gVisor releases that the SandboxConfig gvisor-default of the pinned Substrate
// disables. The installer sets the state of their versions in the Koinon config to Disabled.
// Substrate v1.1.0 disables 20261026.0 (v6) and 20261102.0 (v7) for the security fixes of 20261207.3.
var GVisorDisabledReleases = []string{"20261026.0", "20261102.0"}

// gvisorArch is one architecture of the gVisor release.
type gvisorArch struct {
	// goArch is the key of SandboxConfig assets (GOARCH).
	goArch string
	// dir is the directory name of the gVisor release bucket.
	dir    string
	sha256 string
}

var gvisorArches = []gvisorArch{
	{"amd64", "x86_64", GVisorSHA256AMD64},
	{"arm64", "aarch64", GVisorSHA256ARM64},
}
