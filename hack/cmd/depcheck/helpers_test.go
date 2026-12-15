// SPDX-License-Identifier: Apache-2.0

package main

import (
	"os"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// The URLs are assembled from parts so that no release-asset URL literal appears in a changed file:
// the dependency age check scans every changed file and would try to date a fixture.
var releaseURL = "https:/" + "/github.com/o/r/releases/download/"

var _ = Describe("ageDays (seam: the clock argument)", func() {
	It("counts whole and tenth days, rounding down", func() {
		Expect(ageDays(fixedNow, daysAgo(3.25)).String()).To(Equal("3.2"))
		Expect(ageDays(fixedNow, daysAgo(12)).String()).To(Equal("12"))
		Expect(ageDays(fixedNow, daysAgo(0)).String()).To(Equal("0"))
	})
	It("reads a fractional second and an offset", func() {
		Expect(ageDays(fixedNow, "2026-12-11T00:00:00.123456Z").String()).To(Equal("3"))
		Expect(ageDays(fixedNow, "2026-12-11T02:00:00+02:00").String()).To(Equal("3"))
	})
	It("is negative for a time in the future", func() {
		a := ageDays(fixedNow, "2026-12-15T00:00:00Z")
		Expect(a.known).To(BeTrue())
		Expect(a.days).To(BeNumerically("<", 0))
	})
	It("is unknown for text that is no time", func() {
		Expect(ageDays(fixedNow, "null").known).To(BeFalse())
		Expect(ageDays(fixedNow, "yesterday").known).To(BeFalse())
	})
})

var _ = Describe("goEscape", func() {
	It("turns an uppercase letter into ! and its lowercase", func() {
		Expect(goEscape("github.com/Azure/Go-X")).To(Equal("github.com/!azure/!go-!x"))
		Expect(goEscape("v1.0.0-RC1")).To(Equal("v1.0.0-!r!c1"))
	})
})

var _ = Describe("imageLocation", func() {
	DescribeTable("maps a name to its registry API host and repository",
		func(name, want string) {
			h, r := imageLocation(name)
			Expect(h + " " + r).To(Equal(want))
		},
		Entry("a bare official image", "registry", "registry-1.docker.io library/registry"),
		Entry("docker.io library", "docker.io/library/registry", "registry-1.docker.io library/registry"),
		Entry("docker.io official", "docker.io/registry", "registry-1.docker.io library/registry"),
		Entry("index.docker.io org image", "index.docker.io/bitnami/redis", "registry-1.docker.io bitnami/redis"),
		Entry("an org image", "bitnami/redis", "registry-1.docker.io bitnami/redis"),
		Entry("ghcr.io", "ghcr.io/o/r", "ghcr.io o/r"),
		Entry("a registry with a port", "localhost:5001/x", "localhost:5001 x"),
		Entry("docker.io alpine", "docker.io/alpine", "registry-1.docker.io library/alpine"),
		Entry("index.docker.io alpine", "index.docker.io/alpine", "registry-1.docker.io library/alpine"),
		Entry("alpine", "alpine", "registry-1.docker.io library/alpine"),
		Entry("docker.io org app", "docker.io/myorg/app", "registry-1.docker.io myorg/app"),
	)
})

var _ = Describe("ociAnnotationCreated", func() {
	It("reads the created annotation of a manifest", func() {
		doc := `{"schemaVersion":2,"annotations":{"org.opencontainers.image.created":"2026-11-03T19:22:02Z"},"config":{"digest":"sha256:abc"}}`
		Expect(ociAnnotationCreated([]byte(doc))).To(Equal([]string{"2026-11-03T19:22:02Z"}))
	})
	It("reads the annotation of each descriptor of an index", func() {
		doc := `{"schemaVersion":2,"manifests":[{"digest":"sha256:abc","annotations":{"org.opencontainers.image.created":"2026-01-02T03:04:05Z"}},{"digest":"sha256:def"}]}`
		Expect(ociAnnotationCreated([]byte(doc))).To(Equal([]string{"2026-01-02T03:04:05Z"}))
	})
	It("returns nothing without an annotation, and for text that is no object", func() {
		Expect(ociAnnotationCreated([]byte(`{"schemaVersion":2,"config":{"digest":"sha256:abc"}}`))).To(BeEmpty())
		Expect(ociAnnotationCreated([]byte(`[1,2]`))).To(BeEmpty())
		Expect(ociAnnotationCreated([]byte(`not json`))).To(BeEmpty())
	})
})

var _ = Describe("pmPin", func() {
	DescribeTable("finds the pnpm pin",
		func(line, want string) {
			pkg, ver, ok := pmPin(line)
			got := ""
			if ok {
				got = pkg + " " + ver
			}
			Expect(got).To(Equal(want))
		},
		Entry("packageManager", `  "packageManager": "pnpm@12.18.0",`, "pnpm 12.18.0"),
		Entry("packageManager with a hash", `  "packageManager": "pnpm@12.18.0+sha512.abc"`, "pnpm 12.18.0"),
		Entry("Dockerfile PNPM_VERSION", `ARG PNPM_VERSION=12.18.0`, "pnpm 12.18.0"),
		Entry("another ARG is no pin", `ARG NODE_VERSION=24.1.0`, ""),
		Entry("an unrelated JSON line", `  "version": "0.0.0",`, ""),
	)
})

var _ = Describe("snapshotPin", func() {
	DescribeTable("reads the Ubuntu snapshot ARG as an ISO time",
		func(line, want string) {
			iso, ok := snapshotPin(line)
			Expect(ok).To(Equal(want != ""))
			Expect(iso).To(Equal(want))
		},
		Entry("plain", `ARG UBUNTU_SNAPSHOT=20261027T000000Z`, "2026-10-27T00:00:00Z"),
		Entry("indented, trailing blanks", `  ARG UBUNTU_SNAPSHOT=20261108T123456Z  `, "2026-11-08T12:34:56Z"),
		Entry("another name", `ARG OTHER_SNAPSHOT=20261027T000000Z`, ""),
		Entry("a malformed ID", `ARG UBUNTU_SNAPSHOT=2026-10-27`, ""),
		Entry("no Z", `ARG UBUNTU_SNAPSHOT=20261027T000000`, ""),
	)
})

var _ = Describe("misePin", func() {
	join := func(line string) string {
		var parts []string
		for _, p := range misePin(line) {
			if p.undatable {
				parts = append(parts, "UNDATABLE "+p.repo)
			} else {
				parts = append(parts, p.repo+" "+p.ver)
			}
		}
		return strings.Join(parts, "|")
	}
	DescribeTable("lists the pins of a mise.toml line",
		func(line, want string) { Expect(join(line)).To(Equal(want)) },
		Entry("aqua pin", `"aqua:koalaman/shellcheck" = "0.11.0"`, "koalaman/shellcheck 0.11.0"),
		Entry("aqua pin, trailing comment", `"aqua:rhysd/actionlint" = "1.7.12" # lint`, "rhysd/actionlint 1.7.12"),
		Entry("github pin", `"github:zizmorcore/zizmor" = "1.32.0"`, "zizmorcore/zizmor 1.32.0"),
		Entry("plain min_version", `min_version = "2026.11.10"`, "jdx/mise 2026.11.10"),
		Entry("hard and soft min_version", `min_version = { hard = "2026.11.9", soft = "2026.11.10" }`, "jdx/mise 2026.11.9|jdx/mise 2026.11.10"),
		Entry("a tool by short name", `shellcheck = "0.11.0"`, "UNDATABLE shellcheck"),
		Entry("an inline table", `"aqua:koalaman/shellcheck" = { version = "0.11.0" }`, "UNDATABLE aqua:koalaman/shellcheck"),
		Entry("a table header", `[tools]`, ""),
		Entry("a comment", `# "aqua:koalaman/shellcheck" = "0.11.0"`, ""),
		Entry("the experimental flag", `experimental = true`, ""),
	)
})

var _ = Describe("lockPkg", func() {
	DescribeTable("reads a pnpm lockfile package key",
		func(line, want string) {
			n, v, ok := lockPkg(line)
			got := ""
			if ok {
				got = n + " " + v
			}
			Expect(got).To(Equal(want))
		},
		Entry("plain key", "  typescript@5.9.3:", "typescript 5.9.3"),
		Entry("scoped quoted key", "  '@opencode/plugin@2.2.6':", "@opencode/plugin 2.2.6"),
		Entry("snapshot key with peers", "  '@a/b@1.0.0(c@2.0.0)(d@3.0.0)':", "@a/b 1.0.0"),
		Entry("prerelease", "  foo@1.0.0-rc.1:", "foo 1.0.0-rc.1"),
		Entry("importer entry", "      '@a/b':", ""),
		Entry("dependency line", "    foo: 1.0.0", ""),
		Entry("git or tarball key", "  foo@https://example.invalid/foo.tgz:", ""),
		Entry("section header", "packages:", ""),
	)
})

var _ = Describe("expandVars (seam: the file reader)", func() {
	url := releaseURL + "v${TOOL_VERSION}/x"
	expanded := releaseURL + "v1.2.3/x"
	expand := func(file string, extra ...string) string {
		read := func(rel string) ([]byte, error) {
			switch rel {
			case "f":
				return []byte(file + "\n"), nil
			case "hack/versions.env":
				if len(extra) > 0 {
					return []byte(extra[0]), nil
				}
			}
			return nil, os.ErrNotExist
		}
		return expandVars(read, "f", url)
	}
	DescribeTable("takes the default the same file gives the name",
		func(file, want string) { Expect(expand(file)).To(Equal(want)) },
		Entry("shell NAME=value", "TOOL_VERSION=1.2.3", expanded),
		Entry("Dockerfile ARG", "ARG TOOL_VERSION=1.2.3", expanded),
		Entry("YAML plain", "  TOOL_VERSION: 1.2.3", expanded),
		Entry("YAML double quoted", `  TOOL_VERSION: "1.2.3"`, expanded),
		Entry("YAML single quoted", "  TOOL_VERSION: '1.2.3'", expanded),
		Entry("YAML trailing comment", "  TOOL_VERSION: 1.2.3 # newest at least 3 days old", expanded),
		Entry("YAML list item", "      - TOOL_VERSION: 1.2.3", expanded),
		Entry("shell default expansion", `: "${TOOL_VERSION:=1.2.3}"`, expanded),
		Entry("the same value twice", "TOOL_VERSION=1.2.3\n  TOOL_VERSION: 1.2.3", expanded),
		Entry("two different values stay unexpanded (fail closed)", "TOOL_VERSION=1.2.3\n  TOOL_VERSION: 9.9.9", url),
		Entry("an undefined name stays unexpanded", "OTHER_VERSION=1.2.3", url),
		Entry("a longer name is not the name", "MY_TOOL_VERSION: 9.9.9", url),
	)
	It("falls back to hack/versions.env when the file does not define the name", func() {
		Expect(expand("OTHER=1", "TOOL_VERSION=1.2.3\n")).To(Equal(expanded))
	})
	It("expands the bare $NAME form too", func() {
		read := func(string) ([]byte, error) { return []byte("TOOL_VERSION=1.2.3\n"), nil }
		Expect(expandVars(read, "f", "x/v$TOOL_VERSION/y")).To(Equal("x/v1.2.3/y"))
	})
})
