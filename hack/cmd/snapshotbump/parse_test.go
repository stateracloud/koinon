// SPDX-License-Identifier: Apache-2.0

package main

import (
	"os"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// The seams are pure text functions: a Packages index in, records and a closure out; a Dockerfile in,
// pins and an edited Dockerfile out.
var _ = Describe("a Packages index", func() {
	build := func(stanzas ...string) *index {
		x := newIndex()
		x.add(parseIndex([]byte(strings.Join(stanzas, "\n\n") + "\n")))
		return x
	}

	It("keeps the first alternative of a dependency, without version or architecture qualifier", func() {
		recs := parseIndex([]byte("Package: git\nVersion: 1:2.43.0-1\nPre-Depends: libpre (>= 1)\nDepends: libdep1 (>= 1.0), virt-x | other-thing, libc6:any (>= 2.0)\nProvides: git-core (= 1), gitk\n"))
		Expect(recs).To(HaveLen(1))
		Expect(recs[0].name).To(Equal("git"))
		Expect(recs[0].ver).To(Equal("1:2.43.0-1"))
		Expect(recs[0].deps).To(Equal([]string{"libpre", "libdep1", "virt-x", "libc6"}), "Depends and Pre-Depends of one stanza are joined in the order of the lines")
		Expect(recs[0].provides).To(Equal([]string{"git-core", "gitk"}))
	})

	It("ends a stanza at a blank line or at the next Package line, and at the end of the data", func() {
		recs := parseIndex([]byte("Package: a\nVersion: 1\nPackage: b\nVersion: 2\n\nPackage: c\nVersion: 3"))
		Expect(recs).To(HaveLen(3))
		Expect([]string{recs[0].ver, recs[1].ver, recs[2].ver}).To(Equal([]string{"1", "2", "3"}))
	})

	It("takes the highest version of a package across stanzas, and its dependencies", func() {
		x := build(
			"Package: git\nVersion: 1:2.43.0-1ubuntu7.4\nDepends: old-dep",
			"Package: git\nVersion: 2.99.0-1\nDepends: wrong-dep",
			"Package: git\nVersion: 1:2.43.0-1ubuntu7.5\nDepends: new-dep",
			"Package: new-dep\nVersion: 3",
		)
		got := x.closure([]string{"git"})
		Expect(got).To(Equal(map[string]string{"git": "1:2.43.0-1ubuntu7.5", "new-dep": "3"}))
	})

	It("follows the dependency chain to the end", func() {
		x := build("Package: a\nVersion: 1\nDepends: b", "Package: b\nVersion: 2\nPre-Depends: c", "Package: c\nVersion: 3", "Package: unrelated\nVersion: 9")
		Expect(x.closure([]string{"a"})).To(Equal(map[string]string{"a": "1", "b": "2", "c": "3"}))
	})

	It("resolves a virtual dependency to its provider that sorts first by name", func() {
		x := build(
			"Package: a\nVersion: 1\nDepends: mta",
			"Package: postfix\nVersion: 5\nProvides: mta",
			"Package: exim4\nVersion: 4\nProvides: mta (= 1)",
		)
		got := x.closure([]string{"a"})
		Expect(got).To(HaveKeyWithValue("exim4", "4"))
		Expect(got).NotTo(HaveKey("postfix"))
		Expect(got).NotTo(HaveKey("mta"), "a virtual name has no version of its own")
	})

	It("does not look for a provider of a name that has a real package", func() {
		x := build("Package: a\nVersion: 1\nDepends: b", "Package: b\nVersion: 2", "Package: other\nVersion: 3\nProvides: b")
		Expect(x.closure([]string{"a"})).To(Equal(map[string]string{"a": "1", "b": "2"}))
	})

	It("leaves out a pin that no stanza has", func() {
		Expect(build("Package: a\nVersion: 1").closure([]string{"a", "ghost"})).To(Equal(map[string]string{"a": "1"}))
	})

	It("reads the Filename and SHA256 of one exact version, and only from a stanza that has both", func() {
		x := build(
			"Package: ca-certificates\nVersion: 2\nFilename: pool/two.deb",
			"Package: ca-certificates\nVersion: 2\nFilename: pool/two-b.deb\nSHA256: bbbb",
			"Package: ca-certificates\nVersion: 3\nFilename: pool/three.deb\nSHA256: cccc",
		)
		fn, sha, ok := x.debInfo("ca-certificates", "2")
		Expect(ok).To(BeTrue())
		Expect([]string{fn, sha}).To(Equal([]string{"pool/two-b.deb", "bbbb"}))
		_, _, ok = x.debInfo("ca-certificates", "4")
		Expect(ok).To(BeFalse())
	})
})

var _ = Describe("the Dockerfile of the harness apt base", func() {
	const dockerfile = `ARG UBUNTU_SNAPSHOT=20261027T000000Z
FROM ubuntu:24.04 AS ca-bootstrap
ADD --checksum=sha256:1111111111111111111111111111111111111111111111111111111111111111 \
    https://snapshot.ubuntu.com/ubuntu/${UBUNTU_SNAPSHOT}/pool/main/c/ca-certificates/ca-certificates_1_all.deb /tmp/ca-certificates.deb
FROM ubuntu:24.04
RUN printf 'Types: deb\nURIs: https://snapshot.ubuntu.com/ubuntu/%s/\nSuites: noble noble-updates noble-security\nComponents: main universe\nSigned-By: x\n' "$S" \
 && apt-get install -y --no-install-recommends \
      ca-certificates=1 \
      git=1:2.43.0-1ubuntu7.4 \
      zstd=1.5.5+dfsg2-2build1.1 \
 || exit 1
RUN echo git=9 is not a pin here
`

	It("reads the pins of the apt install list and stops at the first other line", func() {
		Expect(parsePins(dockerfile)).To(Equal([]pin{{"ca-certificates", "1"}, {"git", "1:2.43.0-1ubuntu7.4"}, {"zstd", "1.5.5+dfsg2-2build1.1"}}))
	})

	It("reads the snapshot, the suites and the components", func() {
		Expect(currentSnapshot(dockerfile)).To(Equal("20261027T000000Z"))
		suites, comps, ok := parseSources(dockerfile)
		Expect(ok).To(BeTrue())
		Expect(suites).To(Equal([]string{"noble", "noble-updates", "noble-security"}))
		Expect(comps).To(Equal([]string{"main", "universe"}))
		_, _, ok = parseSources("no sources here")
		Expect(ok).To(BeFalse())
	})

	It("reads the checksum and the pool path of the ca-bootstrap ADD", func() {
		sum, path, ok := parseCaBootstrap(dockerfile)
		Expect(ok).To(BeTrue())
		Expect(sum).To(Equal(strings.Repeat("1", 64)))
		Expect(path).To(Equal("pool/main/c/ca-certificates/ca-certificates_1_all.deb"))
	})

	It("does not pair a checksum with a URL that is not on the next line", func() {
		_, _, ok := parseCaBootstrap(strings.Replace(dockerfile, "\\\n    https", "\\\nRUN true\n    https", 1))
		Expect(ok).To(BeFalse())
	})

	It("rewrites the snapshot, the checksum, the URL and the changed pins, and no other line", func() {
		plan := bumpPlan{
			curSnapshot: "20261027T000000Z", snapshot: "20261108T000000Z",
			caSumOld: strings.Repeat("1", 64), caSumNew: strings.Repeat("2", 64),
			caPathOld: "pool/main/c/ca-certificates/ca-certificates_1_all.deb", caPathNew: "pool/main/c/ca-certificates/ca-certificates_2_all.deb",
			changed: []string{"ca-certificates", "git"},
			pinned:  map[string]string{"ca-certificates": "1", "git": "1:2.43.0-1ubuntu7.4", "zstd": "1.5.5+dfsg2-2build1.1"},
			cand:    map[string]string{"ca-certificates": "2", "git": "1:2.43.0-1ubuntu7.5", "zstd": "1.5.5+dfsg2-2build1.1"},
		}
		want := strings.NewReplacer(
			"ARG UBUNTU_SNAPSHOT=20261027T000000Z", "ARG UBUNTU_SNAPSHOT=20261108T000000Z",
			strings.Repeat("1", 64), strings.Repeat("2", 64),
			"ca-certificates_1_all.deb", "ca-certificates_2_all.deb",
			"      ca-certificates=1 \\", "      ca-certificates=2 \\",
			"git=1:2.43.0-1ubuntu7.4 \\", "git=1:2.43.0-1ubuntu7.5 \\",
		).Replace(dockerfile)
		Expect(rewriteDockerfile(dockerfile, plan)).To(Equal(want))
	})

	It("leaves a pin line alone when it no longer holds the version the run read, and moves the others", func() {
		plan := bumpPlan{
			changed:     []string{"git", "zstd"},
			pinned:      map[string]string{"git": "1:old", "zstd": "1.5.5+dfsg2-2build1.1"},
			cand:        map[string]string{"git": "9", "zstd": "2.0"},
			curSnapshot: "x", snapshot: "y", caSumOld: "s", caPathOld: "p",
		}
		got := rewriteDockerfile(dockerfile, plan)
		Expect(got).To(ContainSubstring("      git=1:2.43.0-1ubuntu7.4 \\\n"), "git held another version than the run read")
		Expect(got).To(ContainSubstring("      zstd=2.0 \\\n"))
	})

	It("replaces the snapshot ID in every line of the README and ends it with a newline", func() {
		Expect(rewriteReadme("a 20261027T000000Z b\nno id\nc 20261027T000000Z 20261027T000000Z", "20261027T000000Z", "20261108T000000Z")).
			To(Equal("a 20261108T000000Z b\nno id\nc 20261108T000000Z 20261108T000000Z\n"))
	})
})

// The real Dockerfile of the apt base is the input of every weekly run; a change of its shape that the
// parsers do not read must fail here, not in the next Monday's workflow.
var _ = Describe("harnesses/base/Dockerfile", func() {
	It("has a snapshot, apt pins with ca-certificates among them, a deb822 source and the ca-bootstrap ADD", func() {
		b, err := os.ReadFile("../../../harnesses/base/Dockerfile")
		Expect(err).NotTo(HaveOccurred())
		text := string(b)
		Expect(currentSnapshot(text)).To(MatchRegexp(`^[0-9]{8}T000000Z$`))
		var names []string
		for _, p := range parsePins(text) {
			names = append(names, p.name)
		}
		Expect(names).To(ContainElement("ca-certificates"))
		suites, comps, ok := parseSources(text)
		Expect(ok).To(BeTrue())
		Expect(suites).To(ContainElements("noble", "noble-updates", "noble-security"))
		Expect(comps).NotTo(BeEmpty())
		sum, path, ok := parseCaBootstrap(text)
		Expect(ok).To(BeTrue())
		Expect(sum).To(HaveLen(64))
		Expect(path).To(HavePrefix("pool/"))
	})
})
