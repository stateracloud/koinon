// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// marker is the in-file marker that dates a pin. It is assembled so that this file does not carry it: the
// age check scans every changed file for it.
const marker = "dep-age" + ": github="

type scanRun struct {
	rc  int
	out string
	err string
}

// scan runs `depcheck age HEAD~1` in the repository with the given environment, on the fake network.
func scan(r *gitRepo, f *fakeFetch, env map[string]string, args ...string) scanRun {
	var out, errb bytes.Buffer
	if len(args) == 0 {
		args = []string{"age", "HEAD~1"}
	}
	rc := run(context.Background(), args, deps{
		dir:    r.dir,
		getenv: func(k string) string { return env[k] },
		stdout: &out, stderr: &errb,
		fetch: f,
		now:   func() time.Time { return fixedNow },
	})
	return scanRun{rc, out.String(), errb.String()}
}

func (s scanRun) lines() []string { return strings.Split(strings.TrimRight(s.out, "\n"), "\n") }

func ghRelease(f *fakeFetch, repo, tag string, daysOld float64) {
	f.gets[ghAPI+"repos/"+repo+"/releases/tags/"+tag] = `{"published_at":"` + daysAgo(daysOld) + `"}`
}

func ghCommitAt(f *fakeFetch, repo, ref string, daysOld float64, sha string) {
	f.gets[ghAPI+"repos/"+repo+"/commits/"+ref] = `{"sha":"` + sha + `","commit":{"committer":{"date":"` + daysAgo(daysOld) + `"}}}`
}

func goInfo(f *fakeFetch, mod, ver string, daysOld float64) {
	f.gets["https:/"+"/proxy.golang.org/"+goEscape(mod)+"/@v/"+goEscape(ver)+".info"] = `{"Time":"` + daysAgo(daysOld) + `"}`
}

// change makes a repository with one base commit and one change commit made by edit.
func change(base map[string]string, edit func(r *gitRepo)) *gitRepo {
	r := newGitRepo()
	r.write("README.txt", "base\n")
	for k, v := range base {
		r.write(k, v)
	}
	r.commit("base")
	edit(r)
	r.commit("change")
	return r
}

var _ = Describe("depcheck age: the run (seams: git in a temporary repository, the fake network)", func() {
	var f *fakeFetch
	BeforeEach(func() { f = newFakeFetch() })

	It("says what it checks and that nothing needed a check", func() {
		r := change(nil, func(r *gitRepo) { r.write("README.txt", "more\n") })
		s := scan(r, f, nil)
		short := r.git("rev-parse", "--short", "HEAD~1")
		Expect(s.rc).To(Equal(0))
		Expect(s.lines()).To(Equal([]string{
			"dependency age check (ADR 0079): minimum 3 days, changes since " + short,
			"",
			"0 versions checked; none younger than 3 days.",
		}))
	})
	It("fails for an unknown base ref, with git's exit code and its message", func() {
		r := change(nil, func(r *gitRepo) {})
		s := scan(r, f, nil, "age", "no-such-ref")
		Expect(s.rc).To(Equal(128)) // git's own code; 1 means "versions too young"
		Expect(s.err).To(ContainSubstring("fatal: Not a valid object name no-such-ref"))
	})

	Describe("section 1: go.mod", func() {
		It("dates each added require and tool line and the go directive once, and not an unchanged one", func() {
			r := change(map[string]string{"go.mod": "module m\n\ngo 1.26.0\n\nrequire example.com/old v1.0.0\n"}, func(r *gitRepo) {
				r.write("go.mod", "module m\n\ngo 1.27.5\n\nrequire example.com/old v1.0.0\n\nrequire (\n\texample.com/new v1.1.0\n\texample.com/new v1.1.0\n)\n\ntool example.com/cmd/x v0.2.0\n")
			})
			f.gets["https:/"+"/proxy.golang.org/golang.org/toolchain/@v/v0.0.1-go1.27.5.linux-amd64.info"] = `{"Time":"` + daysAgo(30) + `"}`
			goInfo(f, "example.com/new", "v1.1.0", 30)
			goInfo(f, "example.com/cmd/x", "v0.2.0", 1)
			s := scan(r, f, nil)
			Expect(s.rc).To(Equal(1))
			l := s.lines()
			Expect(l[1]).To(HavePrefix("OK      go directive 1.27.5"))
			Expect(l[2]).To(HavePrefix("OK      go example.com/new v1.1.0"))
			Expect(l[3]).To(HavePrefix("FAIL    go example.com/cmd/x v0.2.0"))
			Expect(s.out).NotTo(ContainSubstring("example.com/old"))
			Expect(l[len(l)-2]).To(Equal("1 of 3 checked versions are younger than 3 days (or could not be dated)."))
			Expect(l[len(l)-1]).To(Equal("Wait, or take the security fast path or a recorded waiver (ADR 0079, CONTRIBUTING.md)."))
		})
		It("reads a nested module's go.mod too", func() {
			r := change(nil, func(r *gitRepo) { r.write("hack/spike/go.mod", "module s\n\nrequire example.com/n v1.0.0\n") })
			goInfo(f, "example.com/n", "v1.0.0", 9)
			Expect(scan(r, f, nil).out).To(ContainSubstring("OK      go example.com/n v1.0.0"))
		})
	})

	Describe("section 2: actions pinned by SHA", func() {
		sha := strings.Repeat("c", 40)
		It("dates the commit and the release of the trailing comment, and skips a local action", func() {
			r := change(nil, func(r *gitRepo) {
				r.write(".github/workflows/ci.yml", "jobs:\n  a:\n    steps:\n      - uses: actions/checkout@"+sha+" # v7.0.1\n      - uses: ./.github/actions/x@"+sha+"\n")
			})
			ghCommitAt(f, "actions/checkout", sha, 40, sha)
			ghCommitAt(f, "actions/checkout", "v7.0.1", 40, sha)
			ghRelease(f, "actions/checkout", "v7.0.1", 35)
			s := scan(r, f, nil)
			Expect(s.rc).To(Equal(0))
			Expect(s.lines()[1]).To(HavePrefix("OK      action actions/checkout@" + sha[:12] + " (v7.0.1)"))
			Expect(s.out).NotTo(ContainSubstring("./.github"))
			Expect(s.out).To(ContainSubstring("1 versions checked; none younger than 3 days."))
		})
		It("checks a composite action under .github/actions", func() {
			r := change(nil, func(r *gitRepo) {
				r.write(".github/actions/x/action.yml", "runs:\n  steps:\n    - uses: o/r@"+sha+"\n")
			})
			ghCommitAt(f, "o/r", sha, 1, sha)
			s := scan(r, f, nil)
			Expect(s.rc).To(Equal(1))
			Expect(s.lines()[1]).To(HavePrefix("FAIL    action o/r@"))
		})
	})

	Describe("section 3: images pinned by digest", func() {
		It("dates an image of any non-doc file once, and ignores docs, lockfiles, json and checksum comments", func() {
			ref := "ghcr.io/o/img:1@" + digest("a")
			r := change(nil, func(r *gitRepo) {
				r.write("hack/x/Dockerfile", "FROM "+ref+"\nFROM "+ref+" AS again\n# checked sha256:"+strings.Repeat("e", 64)+"\n")
				r.write("docs/a.md", "FROM ghcr.io/o/doc@"+digest("b")+"\n")
				r.write("b.json", `{"image":"ghcr.io/o/json@`+digest("c")+`"}`+"\n")
				r.write("c.lock", "ghcr.io/o/lock@"+digest("d")+"\n")
			})
			f.gets["https:/"+"/ghcr.io/v2/o/img/manifests/"+digest("a")] = manifestDoc(daysAgo(20), digest("9"))
			s := scan(r, f, nil)
			Expect(s.rc).To(Equal(0))
			Expect(s.out).To(ContainSubstring("OK      image ghcr.io/o/img:1@sha256:"))
			Expect(strings.Count(s.out, "image ghcr.io/o/img")).To(Equal(1))
			Expect(s.out).NotTo(ContainSubstring("doc@"))
			Expect(s.out).To(ContainSubstring("1 versions checked"))
		})
	})

	Describe("section 4: release assets, raw tags and npm tarballs", func() {
		It("expands a version that the file keeps in an ARG", func() {
			r := change(nil, func(r *gitRepo) {
				r.write("Dockerfile", "ARG TOOL_VERSION=1.2.3\nADD "+releaseURL+"v${TOOL_VERSION}/tool.tgz /tmp/\n")
			})
			ghRelease(f, "o/r", "v1.2.3", 20)
			s := scan(r, f, nil)
			Expect(s.out).To(ContainSubstring("OK      github o/r v1.2.3"))
		})
		It("expands ${{ env.NAME }} of a workflow from hack/versions.env, and trims a trailing quote or backslash", func() {
			r := change(map[string]string{"hack/versions.env": "TOOL_VERSION=2.0.0\n"}, func(r *gitRepo) {
				r.write(".github/workflows/x.yml", "      - run: curl -fsSL \""+releaseURL+"v${{ env.TOOL_VERSION }}/t.tgz\" \\\n")
			})
			ghRelease(f, "o/r", "v2.0.0", 20)
			Expect(scan(r, f, nil).out).To(ContainSubstring("OK      github o/r v2.0.0"))
		})
		It("fails closed when the variable is not defined: the URL then has no known source", func() {
			r := change(nil, func(r *gitRepo) { r.write("hack/x.sh", "curl "+releaseURL+"v${NOPE}/t.tgz\n") })
			s := scan(r, f, nil)
			Expect(s.rc).To(Equal(1))
			Expect(s.out).To(ContainSubstring("github o/r v${NOPE}"))
		})
		It("dates an npm tarball URL, once for two lines", func() {
			u := "https:/" + "/registry.npmjs.org/@a/b/-/b-1.0.0.tgz"
			r := change(nil, func(r *gitRepo) { r.write("test/e2e/x/y.sh", "curl "+u+"\ncurl "+u+"\n") })
			f.gets["https:/"+"/registry.npmjs.org/@a%2fb"] = `{"time":{"1.0.0":"` + daysAgo(20) + `"}}`
			s := scan(r, f, nil)
			Expect(strings.Count(s.out, "npm @a/b 1.0.0")).To(Equal(1))
		})
	})

	Describe("section 4a: the pnpm binary", func() {
		It("dates the packageManager pin and the PNPM_VERSION default", func() {
			r := change(nil, func(r *gitRepo) {
				r.write("web/package.json", "{\n  \"packageManager\": \"pnpm@12.18.0+sha512.abc\"\n}\n")
				r.write("hack/e2e-toolchain/web.Dockerfile", "ARG PNPM_VERSION=12.18.0\n")
			})
			f.gets["https:/"+"/registry.npmjs.org/pnpm"] = `{"time":{"12.18.0":"` + daysAgo(20) + `"}}`
			s := scan(r, f, nil)
			Expect(strings.Count(s.out, "OK      npm pnpm 12.18.0")).To(Equal(1))
		})
	})

	Describe("section 4b: hack/versions.env", func() {
		It("dates each tool by the release its name maps to, with the tag prefix rules", func() {
			r := change(nil, func(r *gitRepo) {
				r.write("hack/versions.env", "KIND_VERSION=0.31.0\nHELM_VERSION=v4.3.1\nGVISOR_VERSION=20261201.0\nCARGO_ABOUT_VERSION=0.9.3\nUV_VERSION=0.13.14\nATE_ENV_VERSION="+strings.Repeat("a", 40)+"\nKO_SHA256_AMD64="+strings.Repeat("b", 64)+"\n")
			})
			for _, tg := range [][2]string{{"kubernetes-sigs/kind", "v0.31.0"}, {"helm/helm", "v4.3.1"}, {"google/gvisor", "release-20261201.0"}, {"EmbarkStudios/cargo-about", "0.9.3"}, {"astral-sh/uv", "0.13.14"}, {"agent-substrate/env", strings.Repeat("a", 40)}} {
				ghRelease(f, tg[0], tg[1], 20)
			}
			s := scan(r, f, nil)
			Expect(s.rc).To(Equal(0))
			Expect(s.out).To(ContainSubstring("github kubernetes-sigs/kind v0.31.0"))
			Expect(s.out).To(ContainSubstring("github helm/helm v4.3.1"))
			Expect(s.out).To(ContainSubstring("github google/gvisor release-20261201.0"))
			Expect(s.out).To(ContainSubstring("github EmbarkStudios/cargo-about 0.9.3"))
			Expect(s.out).To(ContainSubstring("github astral-sh/uv 0.13.14")) // uv tags its releases "0.13.14" (#1932)
			Expect(s.out).To(ContainSubstring("github agent-substrate/env " + strings.Repeat("a", 40)))
			Expect(s.out).To(ContainSubstring("6 versions checked"))
		})
		It("fails closed for a tool with no entry in the table", func() {
			r := change(nil, func(r *gitRepo) { r.write("hack/versions.env", "NEWTOOL_VERSION=1.0.0\n") })
			s := scan(r, f, nil)
			Expect(s.rc).To(Equal(1))
			Expect(s.out).To(ContainSubstring("FAIL    NEWTOOL 1.0.0 (no entry in toolRepo of hack/cmd/depcheck/scan.go)"))
			Expect(s.out).To(ContainSubstring("age=unknown   hack/versions.env\n"))
		})
	})

	Describe("section 4d: mise.toml", func() {
		It("dates the aqua pins and the mise version, trying the v tag first and then the plain one", func() {
			r := change(nil, func(r *gitRepo) {
				r.write("mise.toml", "min_version = \"2026.11.10\"\n\n[tools]\n\"aqua:koalaman/shellcheck\" = \"0.11.0\"\n\"aqua:rhysd/actionlint\" = \"1.7.12\"\n")
			})
			ghRelease(f, "jdx/mise", "v2026.11.10", 20)
			ghRelease(f, "koalaman/shellcheck", "v0.11.0", 20)
			ghRelease(f, "rhysd/actionlint", "1.7.12", 20) // no v tag: the plain one
			s := scan(r, f, nil)
			Expect(s.rc).To(Equal(0))
			Expect(s.out).To(ContainSubstring("github jdx/mise v2026.11.10"))
			Expect(s.out).To(ContainSubstring("github koalaman/shellcheck v0.11.0"))
			Expect(s.out).To(ContainSubstring("github rhysd/actionlint 1.7.12"))
		})
		It("fails closed for a tool that is not an aqua or github pin, without any request", func() {
			r := change(nil, func(r *gitRepo) { r.write("mise.toml", "[tools]\nshellcheck = \"0.11.0\"\n") })
			s := scan(r, f, nil)
			Expect(s.rc).To(Equal(1))
			Expect(s.out).To(ContainSubstring("FAIL    mise.toml shellcheck (not an aqua: or github: pin)"))
			Expect(f.calls).To(BeEmpty())
		})
	})

	Describe("section 4c: the Ubuntu snapshot", func() {
		It("dates the ID itself, and fails a snapshot younger than the minimum", func() {
			r := change(nil, func(r *gitRepo) {
				r.write("hack/base-images/Dockerfile", "ARG UBUNTU_SNAPSHOT=20261027T000000Z\n")
				r.write("hack/harness/Dockerfile", "ARG UBUNTU_SNAPSHOT=20261213T000000Z\n")
			})
			s := scan(r, f, nil)
			Expect(s.rc).To(Equal(1))
			Expect(s.out).To(ContainSubstring("OK      ubuntu snapshot 20261027T000000Z"))
			Expect(s.out).To(ContainSubstring("FAIL    ubuntu snapshot 20261213T000000Z"))
			Expect(f.calls).To(BeEmpty())
		})
		DescribeTable("selects a Dockerfile named like web.Dockerfile, in a directory or at the top (the pathspecs of dockerfileSpecs)",
			func(file string) {
				r := change(nil, func(r *gitRepo) { r.write(file, "ARG UBUNTU_SNAPSHOT=20261213T000000Z\n") })
				s := scan(r, f, nil)
				Expect(s.rc).To(Equal(1))
				Expect(s.out).To(ContainSubstring("FAIL    ubuntu snapshot 20261213T000000Z"))
			},
			Entry("hack/e2e-toolchain/web.Dockerfile", "hack/e2e-toolchain/web.Dockerfile"),
			Entry("x.Dockerfile at the top", "x.Dockerfile"),
		)
		It("fails a snapshot from the future", func() {
			r := change(nil, func(r *gitRepo) { r.write("hack/y/Dockerfile", "ARG UBUNTU_SNAPSHOT=20991231T000000Z\n") })
			s := scan(r, f, nil)
			Expect(s.rc).To(Equal(1))
			Expect(s.out).To(ContainSubstring("FAIL    ubuntu snapshot 20991231T000000Z"))
		})
	})

	Describe("section 5: platform pins and markers", func() {
		It("reads a tab-indented added line as bash does, tabs stripped at both ends", func() {
			r := change(nil, func(r *gitRepo) {
				r.write("test/e2e/kind/up.sh", "\tKNP_VERSION=0.7.0\n\tOTHER_VERSION=1.0.0\n")
				r.write("mise.toml", "\tmin_version = \"2026.12.13\"\t\n")
			})
			ghRelease(f, "kubernetes-sigs/kube-network-policies", "v0.7.0", 0.5)
			ghRelease(f, "jdx/mise", "v2026.12.13", 0.5)
			s := scan(r, f, nil)
			Expect(s.rc).To(Equal(1))
			Expect(s.out).To(ContainSubstring("FAIL    github kubernetes-sigs/kube-network-policies v0.7.0"))
			Expect(s.out).To(ContainSubstring("FAIL    github jdx/mise v2026.12.13"))
			Expect(s.out).To(ContainSubstring("WARN    test/e2e/kind/up.sh: OTHER_VERSION has no entry"))
		})
		It("dates the pins of test/e2e/kind/up.sh and warns for a name without an entry", func() {
			r := change(nil, func(r *gitRepo) {
				r.write("test/e2e/kind/up.sh", "KNP_VERSION=0.7.0\nCNPG_VERSION=v1.30.0\nOTHER_VERSION=1.0.0\n")
			})
			ghRelease(f, "kubernetes-sigs/kube-network-policies", "v0.7.0", 20)
			ghRelease(f, "cloudnative-pg/cloudnative-pg", "v1.30.0", 20)
			s := scan(r, f, nil)
			Expect(s.rc).To(Equal(0))
			Expect(s.out).To(ContainSubstring("github kubernetes-sigs/kube-network-policies v0.7.0"))
			Expect(s.out).To(ContainSubstring("github cloudnative-pg/cloudnative-pg v1.30.0"))
			Expect(s.out).To(ContainSubstring("WARN    test/e2e/kind/up.sh: OTHER_VERSION has no entry in upPins (hack/cmd/depcheck/scan.go); its age is not checked\n"))
		})
		It("dates a pin by its marker, with and without a tag prefix, and warns when the line has no version", func() {
			r := change(nil, func(r *gitRepo) {
				r.write("release/versions.yaml", "foo: 1.4.0 # "+marker+"o/foo\nbar: 2.0.1 # "+marker+"o/bar tag-prefix=bar-v\nbaz: none # "+marker+"o/baz\n")
				r.write("docs/x.txt", "1.0.0 # "+marker+"o/docs\n")
				r.write("notes.md", "1.0.0 # "+marker+"o/md\n")
			})
			ghRelease(f, "o/foo", "1.4.0", 20)
			ghRelease(f, "o/bar", "bar-v2.0.1", 20)
			s := scan(r, f, nil)
			Expect(s.out).To(ContainSubstring("github o/foo 1.4.0"))
			Expect(s.out).To(ContainSubstring("github o/bar bar-v2.0.1"))
			Expect(s.out).To(ContainSubstring("WARN    release/versions.yaml: dep-age marker without a version on the line: baz: none # " + marker + "o/baz\n"))
			Expect(s.out).NotTo(ContainSubstring("o/docs"))
			Expect(s.out).NotTo(ContainSubstring("o/md"))
		})
	})

	Describe("section 6: chart dependencies", func() {
		chart := func(deps ...string) string {
			s := "apiVersion: v2\nname: koinon\nversion: 0.1.0\ndependencies:\n"
			for _, d := range deps {
				s += d
			}
			return s
		}
		dep := func(name, ver string) string {
			return "  - name: " + name + "\n    version: " + ver + "\n    repository: oci://ghcr.io/o/charts\n"
		}
		It("dates only a dependency that the change adds or changes", func() {
			r := change(map[string]string{"charts/koinon/Chart.yaml": chart(dep("old", "1.0.0"))}, func(r *gitRepo) {
				r.write("charts/koinon/Chart.yaml", chart(dep("old", "1.0.0"), dep("new", "2.0.0")))
			})
			f.gets["https:/"+"/ghcr.io/v2/o/charts/new/manifests/2.0.0"] = manifestDoc(daysAgo(20), digest("9"))
			s := scan(r, f, nil)
			Expect(s.rc).To(Equal(0))
			Expect(s.out).To(ContainSubstring("OK      image ghcr.io/o/charts/new:2.0.0"))
			Expect(s.out).NotTo(ContainSubstring("charts/old"))
		})
		It("does not read a chart that the change leaves alone", func() {
			r := change(map[string]string{"charts/koinon/Chart.yaml": chart(dep("old", "1.0.0"))}, func(r *gitRepo) { r.write("README.txt", "x\n") })
			Expect(scan(r, f, nil).out).To(ContainSubstring("0 versions checked"))
		})
	})

	Describe("section 7: pnpm lockfiles", func() {
		It("dates the versions a changed lockfile adds, in any directory, and a young one fails", func() {
			r := change(map[string]string{"plugins/sub/pnpm-lock.yaml": "lockfileVersion: '9.0'\n\npackages:\n\n  old@2.0.0:\n    resolution: {integrity: x}\n"}, func(r *gitRepo) {
				r.write("plugins/sub/pnpm-lock.yaml", "lockfileVersion: '9.0'\n\npackages:\n\n  old@2.0.0:\n    resolution: {integrity: x}\n\n  young@1.0.0:\n    resolution: {integrity: x}\n\n  older@2.0.0:\n")
			})
			f.gets["https:/"+"/registry.npmjs.org/young"] = `{"time":{"1.0.0":"` + daysAgo(1) + `"}}`
			f.gets["https:/"+"/registry.npmjs.org/older"] = `{"time":{"2.0.0":"` + daysAgo(40) + `"}}`
			s := scan(r, f, nil)
			Expect(s.rc).To(Equal(1))
			Expect(s.out).To(ContainSubstring("FAIL    npm young 1.0.0"))
			Expect(s.out).To(ContainSubstring("OK      npm older 2.0.0"))
			Expect(s.out).NotTo(ContainSubstring("npm old 2.0.0"))
		})
		It("is not exempted by a minimumReleaseAgeExclude entry in the project's workspace file", func() {
			r := change(map[string]string{"plugins/sub/pnpm-lock.yaml": "packages:\n"}, func(r *gitRepo) {
				r.write("plugins/sub/pnpm-lock.yaml", "packages:\n\n  young@1.0.0:\n")
				r.write("plugins/sub/pnpm-workspace.yaml", "minimumReleaseAgeExclude:\n  - young@1.0.0\n")
			})
			f.gets["https:/"+"/registry.npmjs.org/young"] = `{"time":{"1.0.0":"` + daysAgo(1) + `"}}`
			Expect(scan(r, f, nil).rc).To(Equal(1))
		})
	})

	Describe("the waiver and the minimum", func() {
		young := func() *gitRepo {
			r := change(nil, func(r *gitRepo) { r.write("go.mod", "module m\n\nrequire example.com/y v1.0.0\n") })
			goInfo(f, "example.com/y", "v1.0.0", 1)
			return r
		}
		It("reports a young version as WAIVED and exits 0 when DEP_AGE_WAIVER is set", func() {
			s := scan(young(), f, map[string]string{"DEP_AGE_WAIVER": "someone"})
			Expect(s.rc).To(Equal(0))
			Expect(s.out).To(ContainSubstring("WAIVED  go example.com/y v1.0.0"))
			Expect(s.out).To(ContainSubstring("::warning::dependency age waived for go example.com/y v1.0.0 (age 1d, minimum 3d) by someone"))
			Expect(s.lines()[len(s.lines())-1]).To(Equal("1 versions checked; young versions are WAIVED by someone (label dependency-age-waiver)."))
		})
		It("turns the tool with no entry into WAIVED when the waiver is set", func() {
			r := change(nil, func(r *gitRepo) { r.write("hack/versions.env", "NEWTOOL_VERSION=1.0.0\n") })
			s := scan(r, f, map[string]string{"DEP_AGE_WAIVER": "someone"})
			Expect(s.rc).To(Equal(0))
			Expect(s.out).To(ContainSubstring("WAIVED  NEWTOOL 1.0.0"))
		})
		It("exempts a young version of a nested lockfile when the waiver is set", func() {
			r := change(map[string]string{"plugins/sub/pnpm-lock.yaml": "packages:\n"}, func(r *gitRepo) {
				r.write("plugins/sub/pnpm-lock.yaml", "packages:\n\n  young@1.0.0:\n")
			})
			f.gets["https:/"+"/registry.npmjs.org/young"] = `{"time":{"1.0.0":"` + daysAgo(1) + `"}}`
			s := scan(r, f, map[string]string{"DEP_AGE_WAIVER": "someone"})
			Expect(s.rc).To(Equal(0))
			Expect(s.out).To(ContainSubstring("WAIVED  npm young 1.0.0"))
		})
		It("refuses a MIN_AGE_DAYS that is no number, as a usage error", func() {
			for _, bad := range []string{"soon", "NaN", "Inf"} {
				s := scan(young(), f, map[string]string{"MIN_AGE_DAYS": bad})
				Expect(s.rc).To(Equal(2), bad)
				Expect(s.out).To(BeEmpty())
				Expect(s.err).To(ContainSubstring("MIN_AGE_DAYS must be a number of days"))
			}
		})
		It("takes the minimum from MIN_AGE_DAYS and prints it as given", func() {
			s := scan(young(), f, map[string]string{"MIN_AGE_DAYS": "0.5"})
			Expect(s.rc).To(Equal(0))
			Expect(s.lines()[0]).To(ContainSubstring("minimum 0.5 days"))
			Expect(s.lines()[len(s.lines())-1]).To(Equal("1 versions checked; none younger than 0.5 days."))
		})
		It("sends GITHUB_TOKEN to the GitHub API only", func() {
			r := change(nil, func(r *gitRepo) {
				r.write("hack/versions.env", "KIND_VERSION=0.31.0\n")
				r.write("go.mod", "module m\n\nrequire example.com/y v1.0.0\n")
			})
			ghRelease(f, "kubernetes-sigs/kind", "v0.31.0", 20)
			goInfo(f, "example.com/y", "v1.0.0", 20)
			scan(r, f, map[string]string{"GITHUB_TOKEN": "koinon_test_not-a-real-token"})
			Expect(f.headers[ghAPI+"repos/kubernetes-sigs/kind/releases/tags/v0.31.0"].Get("Authorization")).To(Equal("Bearer koinon_test_not-a-real-token"))
			Expect(f.headers["https:/"+"/proxy.golang.org/example.com/y/@v/v1.0.0.info"].Get("Authorization")).To(BeEmpty())
		})
	})

	Describe("the direct forms", func() {
		It("dates one version without a banner or a summary, and exits 1 when it is too young", func() {
			r := change(nil, func(r *gitRepo) {})
			goInfo(f, "example.com/y", "v1.0.0", 1)
			goInfo(f, "example.com/o", "v1.0.0", 30)
			young := scan(r, f, nil, "age", "go", "example.com/y", "v1.0.0")
			old := scan(r, f, nil, "age", "go", "example.com/o", "v1.0.0")
			Expect(young.rc).To(Equal(1))
			Expect(young.lines()).To(HaveLen(1))
			Expect(young.lines()[0]).To(HavePrefix("FAIL    go example.com/y v1.0.0"))
			Expect(old.rc).To(Equal(0))
		})
		It("has a form for each source", func() {
			r := change(nil, func(r *gitRepo) {})
			sha := strings.Repeat("a", 40)
			ghCommitAt(f, "o/r", sha, 30, sha)
			ghRelease(f, "o/r", "v1", 30)
			f.gets["https:/"+"/registry.npmjs.org/p"] = `{"time":{"1.0.0":"` + daysAgo(30) + `"}}`
			f.gets["https:/"+"/ghcr.io/v2/o/i/manifests/1"] = manifestDoc(daysAgo(30), digest("9"))
			for _, a := range [][]string{
				{"action", "o/r", sha},
				{"action", "o/r", sha, "v1"},
				{"github", "o/r", "v1"},
				{"npm", "p", "1.0.0"},
				{"image", "ghcr.io/o/i:1"},
				{"url", releaseURL + "v1/x.tgz"},
			} {
				s := scan(r, f, nil, append([]string{"age"}, a...)...)
				Expect(s.rc).To(Equal(0), strings.Join(a, " "))
				Expect(s.lines()[0]).To(HavePrefix("OK "), strings.Join(a, " "))
			}
		})
		It("is a usage error (2) when an argument is missing", func() {
			r := change(nil, func(r *gitRepo) {})
			s := scan(r, f, nil, "age", "go", "example.com/y")
			Expect(s.rc).To(Equal(2))
			Expect(s.err).To(ContainSubstring("usage"))
		})
	})
})
