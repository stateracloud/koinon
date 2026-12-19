// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var d64 = strings.Repeat("a", 64)

// The seam of the two rules is checkDockerfile(name, text): the findings of one Dockerfile, one line each,
// as the awk pass of the old bash script printed them. The cases are those of its test, which ran them against
// both forms until #1692 (docs/dev/ci.md maps the old names).
var _ = Describe("dockerfile-lint rules", func() {
	DescribeTable("the digest rule",
		func(text, want string) {
			got := checkDockerfile("F", text)
			if want == "" {
				Expect(got).To(BeEmpty())
				return
			}
			Expect(got).To(HaveLen(1))
			Expect(got[0]).To(ContainSubstring(want))
		},
		Entry("a pinned Dockerfile passes",
			"FROM docker.io/library/alpine:3.20@sha256:"+d64+" AS a\nFROM scratch AS s\nFROM a\nENV GOTOOLCHAIN=local TOKEN_FILE=/run/secrets/t\nARG SHA256_amd64="+d64+"\n", ""),
		Entry("a tag without a digest fails", "FROM alpine:3.20\n", "F:1: digest: base image alpine:3.20 is not pinned by @sha256:<digest> (or # dockerfile-lint: allow=digest <reason>)"),
		Entry("latest without a digest fails", "FROM ubuntu\n", "digest: base image ubuntu"),
		Entry("a short digest fails", "FROM alpine@sha256:abc123\n", "digest:"),
		Entry("a digest in an ARG default passes", "ARG BASE=alpine:3.20@sha256:"+d64+"\nFROM ${BASE}\n", ""),
		Entry("an ARG default without a digest fails", "ARG BASE=alpine:3.20\nFROM ${BASE}\n", "F:2: digest: base image ${BASE}"),
		Entry("an ARG without a default is the caller's", "ARG BASE\nFROM ${BASE}\n", ""),
		Entry("a stage ARG without a default does not hide an unpinned global default", "ARG BASE=ubuntu:24.04\nFROM scratch AS a\nARG BASE\nFROM ${BASE}\n", "digest: base image ${BASE}"),
		Entry("a pinned stage ARG does not hide an unpinned global default", "ARG BASE=ubuntu:24.04\nFROM scratch AS a\nARG BASE=alpine:3.20@sha256:"+d64+"\nFROM ${BASE}\n", "digest: base image ${BASE}"),
		Entry("a tag with an @${ARG} digest passes when the ARG is a digest", "ARG D=sha256:"+d64+"\nFROM golang:1.27@${D}\n", ""),
		Entry("a tag with an @${ARG} digest fails when the ARG is not", "ARG D=latest\nFROM golang:1.27@${D}\n", "digest:"),
		Entry("a stage chosen by ARG passes", "FROM alpine@sha256:"+d64+" AS fetch-amd64\nARG TARGETARCH\nFROM fetch-${TARGETARCH} AS fetch\n", ""),
		Entry("a stage name with a variable in the middle passes", "FROM alpine@sha256:"+d64+" AS fetch-amd64-final\nARG TARGETARCH\nFROM fetch-${TARGETARCH}-final\n", ""),
		Entry("a stage name that does not match in full fails", "FROM alpine@sha256:"+d64+" AS fetch-amd64\nARG TARGETARCH\nFROM fetch-${TARGETARCH}-final\n", "digest:"),
		Entry("a stage name that only starts with the reference fails", "ARG V\nFROM alpine@sha256:"+d64+" AS node-build\nFROM node${V}\n", "digest:"),
		Entry("a stage name with a variable that holds an underscore passes", "FROM alpine@sha256:"+d64+" AS fetch-x86_64\nARG A\nFROM fetch-${A}\n", ""),
		Entry("--platform is skipped", "FROM --platform=linux/amd64 alpine@sha256:"+d64+"\n", ""),
		Entry("a line continuation in the neighbours does not hide FROM", "RUN echo a \\\n  b\nFROM alpine:3\n", "digest:"),
		Entry("a tab after FROM does not hide an unpinned base", "FROM\talpine:3\n", "digest:"),
		Entry("a stage name is matched without regard to case", "FROM alpine@sha256:"+d64+" AS Base\nFROM base\n", ""),
	)

	DescribeTable("heredocs are data, not instructions",
		func(text, want string) {
			got := checkDockerfile("F", text)
			if want == "" {
				Expect(got).To(BeEmpty())
				return
			}
			Expect(got).To(HaveLen(1))
			Expect(got[0]).To(ContainSubstring(want))
		},
		Entry("a heredoc body is not parsed", "FROM alpine@sha256:"+d64+"\nRUN <<EOF\nFROM nowhere\nENV API_KEY=x\nEOF\nENV A=1\n", ""),
		Entry("an instruction after a heredoc is still checked", "FROM alpine@sha256:"+d64+"\nRUN <<-EOF\n\tx\n\tEOF\nFROM alpine:3\n", "digest:"),
		Entry("a quoted << in a RUN is not a heredoc", "FROM alpine@sha256:"+d64+"\nRUN echo \"x <<END y\"\nFROM alpine:3\n", "digest:"),
		Entry("a quoted heredoc delimiter works", "FROM alpine@sha256:"+d64+"\nRUN <<\"EOF\"\nFROM nowhere\nEOF\nENV A=1\n", ""),
		Entry("a heredoc delimiter in single quotes works", "FROM alpine@sha256:"+d64+"\nRUN <<'EOF'\nFROM nowhere\nEOF\nENV A=1\n", ""),
		Entry("a << without a name is not a heredoc", "FROM alpine@sha256:"+d64+"\nRUN cat << EOF\nFROM alpine:3\nEOF\n", "digest: base image alpine:3"),
		Entry("a heredoc on a continued line is still a heredoc", "FROM alpine@sha256:"+d64+"\nCOPY <<EOF \\\n  /dest\nFROM nowhere\nEOF\nENV A=1\n", ""),
	)

	DescribeTable("the secret rule",
		func(text, want string) {
			got := checkDockerfile("F", text)
			if want == "" {
				Expect(got).To(BeEmpty())
				return
			}
			Expect(got).To(HaveLen(1))
			Expect(got[0]).To(ContainSubstring(want))
		},
		Entry("ENV TOKEN fails with the full text", "FROM alpine@sha256:"+d64+"\nENV TOKEN=koinon_test_not-a-real-token\n",
			"F:2: secret: TOKEN is named like a secret; its value would be in the image history (use a BuildKit secret mount, or # dockerfile-lint: allow=secret <reason>)"),
		Entry("ENV in the legacy form fails", "FROM alpine@sha256:"+d64+"\nENV API_KEY not-a-real-key\n", "secret: API_KEY"),
		Entry("ARG with a secret name fails", "FROM alpine@sha256:"+d64+"\nARG GITHUB_TOKEN\n", "secret: GITHUB_TOKEN"),
		Entry("a tab after ARG does not hide a secret name", "FROM alpine@sha256:"+d64+"\nARG\tGITHUB_TOKEN\n", "secret: GITHUB_TOKEN"),
		Entry("a second name in one ENV fails", "FROM alpine@sha256:"+d64+"\nENV A=1 \\\n    DB_PASSWORD=x\n", "secret: DB_PASSWORD"),
		Entry("a PAT name fails", "FROM alpine@sha256:"+d64+"\nARG GH_PAT\n", "secret: GH_PAT"),
		Entry("an AUTH name fails", "FROM alpine@sha256:"+d64+"\nENV NPM_AUTH=x\n", "secret: NPM_AUTH"),
		Entry("PATH and AUTHOR are not secret names", "FROM alpine@sha256:"+d64+"\nENV PATH=/x AUTHOR=me GH_PAT_FILE=/a NPM_AUTH_PATH=/b\n", ""),
		Entry("a _FILE name passes", "FROM alpine@sha256:"+d64+"\nENV TOKEN_FILE=/run/secrets/t\n", ""),
		Entry("an ordinary name passes", "FROM alpine@sha256:"+d64+"\nENV PI_TELEMETRY=0 GOTOOLCHAIN=local\n", ""),
	)

	DescribeTable("the allow comment",
		func(text, want string) {
			got := checkDockerfile("F", text)
			if want == "" {
				Expect(got).To(BeEmpty())
				return
			}
			Expect(got).To(HaveLen(1))
			Expect(got[0]).To(ContainSubstring(want))
		},
		Entry("an allow with a reason passes", "# dockerfile-lint: allow=digest a throwaway spike\nFROM alpine:3\n", ""),
		Entry("an allow without a reason fails", "# dockerfile-lint: allow=digest\nFROM alpine:3\n", "digest:"),
		Entry("an allow for another rule fails", "# dockerfile-lint: allow=secret why\nFROM alpine:3\n", "digest:"),
		Entry("an allow covers only the next instruction", "# dockerfile-lint: allow=digest why\nFROM alpine:3 AS a\nFROM alpine:4\n", "F:3: digest: base image alpine:4"),
		Entry("an allow=secret passes", "FROM alpine@sha256:"+d64+"\n# dockerfile-lint: allow=secret a public key id\nENV KEY_TOKEN_ID=x\n", ""),
		Entry("comment lines may follow each other above the instruction", "# dockerfile-lint: allow=digest why\n# more words\nFROM alpine:3\n", ""),
	)
})

// The seam of the exit codes is dockerLint.main(files): the root, the environment and the two streams are
// fields, hadolint is a stub script, and nothing else is read.
var _ = Describe("dockerfile-lint", func() {
	var root, bin, hadolintLog string
	var env map[string]string

	BeforeEach(func() {
		root = GinkgoT().TempDir()
		bin = filepath.Join(root, "bin")
		hadolintLog = filepath.Join(root, "log")
		write(root, "hack/versions.env", "HADOLINT_VERSION=2.14.0\n")
		write(root, "bin/hadolint", "#!/bin/sh\nif [ \"$1\" = --version ]; then echo \"Haskell Dockerfile Linter 2.14.0\"; exit 0; fi\necho \"hadolint $*\" >>"+hadolintLog+"\nexit \"${HADOLINT_STUB_RC:-0}\"\n")
		Expect(os.Chmod(filepath.Join(bin, "hadolint"), 0o755)).To(Succeed())
		env = map[string]string{"HADOLINT": filepath.Join(bin, "hadolint")}
	})

	lint := func(files ...string) result {
		return capture(func(o, e *bytes.Buffer) int {
			d := &dockerLint{root: root, getenv: func(k string) string { return env[k] }, stdout: o, stderr: e}
			return d.main(files)
		})
	}
	ok := func() string {
		write(root, "ok", "FROM alpine@sha256:"+d64+"\n")
		return filepath.Join(root, "ok")
	}

	It("a clean Dockerfile and a clean hadolint pass, and hadolint gets the config and the files", func() {
		f := ok()
		r := lint(f)
		Expect(r.rc).To(Equal(0), r.all())
		Expect(r.stdout).To(Equal("dockerfile-lint: ok (1 Dockerfiles)\n"))
		log, err := os.ReadFile(hadolintLog)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(log)).To(Equal("hadolint --config " + root + "/.hadolint.yaml " + f + "\n"))
	})

	It("a hadolint finding fails with exit 1", func() {
		GinkgoT().Setenv("HADOLINT_STUB_RC", "1") // the stub script reads it from its own environment
		Expect(lint(ok()).rc).To(Equal(1))
	})

	It("a missing hadolint is INCOMPLETE with exit 3, after the digest and secret rules ran", func() {
		env["HADOLINT"] = filepath.Join(bin, "nope")
		r := lint(ok())
		Expect(r.rc).To(Equal(3))
		Expect(r.stderr).To(Equal("dockerfile-lint: INCOMPLETE (missing hadolint): the digest and secret rules passed on 1 Dockerfiles; CI pins hadolint 2.14.0 (hack/versions.env)\n"))
	})

	It("a required hadolint that is missing fails with exit 1", func() {
		env["HADOLINT"] = filepath.Join(bin, "nope")
		env["KOINON_REQUIRE"] = "docker,hadolint"
		r := lint(ok())
		Expect(r.rc).To(Equal(1))
		Expect(r.stderr).To(Equal("dockerfile-lint: hadolint is required (KOINON_REQUIRE) and not installed\n"))
	})

	It("the digest rule fails with exit 1 and prints on stderr when hadolint is missing", func() {
		env["HADOLINT"] = filepath.Join(bin, "nope")
		write(root, "tag", "FROM alpine:3\n")
		r := lint(filepath.Join(root, "tag"))
		Expect(r.rc).To(Equal(1))
		Expect(r.stdout).To(BeEmpty())
		Expect(r.stderr).To(Equal(filepath.Join(root, "tag") + ":1: digest: base image alpine:3 is not pinned by @sha256:<digest> (or # dockerfile-lint: allow=digest <reason>)\n"))
	})

	It("a rule finding fails before hadolint's own verdict, and hadolint still runs", func() {
		write(root, "tag", "FROM alpine:3\n")
		r := lint(filepath.Join(root, "tag"))
		Expect(r.rc).To(Equal(1))
		Expect(r.stdout).NotTo(ContainSubstring("ok ("))
		Expect(hadolintLog).To(BeARegularFile())
	})

	It("another hadolint version only warns", func() {
		write(root, "bin/old", "#!/bin/sh\n[ \"$1\" != --version ] || { echo 'Haskell Dockerfile Linter 0.0.1'; exit 0; }\nexit 0\n")
		Expect(os.Chmod(filepath.Join(bin, "old"), 0o755)).To(Succeed())
		env["HADOLINT"] = filepath.Join(bin, "old")
		r := lint(ok())
		Expect(r.rc).To(Equal(0))
		Expect(r.stderr).To(Equal("dockerfile-lint: warn: CI pins hadolint 2.14.0 (hack/versions.env), this is 0.0.1; findings can differ\n"))
	})

	It("without files it lints the tracked Dockerfiles of the root, hack/testdata left out", func() {
		write(root, "a/Dockerfile", "FROM alpine@sha256:"+d64+"\n")
		write(root, "b/x.Dockerfile", "FROM alpine@sha256:"+d64+"\n")
		write(root, "hack/testdata/Dockerfile", "FROM alpine:3\n")
		write(root, "notes.txt", "x\n")
		Expect(run1("git", "-C", root, "init", "-q")).To(Succeed())
		Expect(run1("git", "-C", root, "add", "-A")).To(Succeed())
		r := lint()
		Expect(r.rc).To(Equal(0), r.all())
		Expect(r.stdout).To(Equal("dockerfile-lint: ok (2 Dockerfiles)\n"))
	})

	It("without files and without a tracked Dockerfile it exits 2", func() {
		Expect(run1("git", "-C", root, "init", "-q")).To(Succeed())
		r := lint()
		Expect(r.rc).To(Equal(2))
		Expect(r.stderr).To(Equal("dockerfile-lint: found no Dockerfiles\n"))
	})

	It("a finding in a named file is printed outside the module too: the root is needed only for the pin and the config", func() {
		outside := GinkgoT().TempDir() // no go.mod above it
		cwd, err := os.Getwd()
		Expect(err).NotTo(HaveOccurred())
		Expect(os.Chdir(outside)).To(Succeed())
		DeferCleanup(os.Chdir, cwd)
		write(outside, "tag", "FROM alpine:3\n")
		env["HADOLINT"] = "nope" // not installed: nothing then reads the pin or the config
		var o, e bytes.Buffer
		Expect(dockerfileCommand([]string{"tag"}, func(k string) string { return env[k] }, &o, &e)).To(Equal(1))
		Expect(e.String()).To(Equal("tag:1: digest: base image alpine:3 is not pinned by @sha256:<digest> (or # dockerfile-lint: allow=digest <reason>)\n"))
	})

	It("a relative FILE from a subdirectory is read against the CWD by the rules and by hadolint, as in the bash form (no cd to the root)", func() {
		sub := filepath.Join(root, "sub")
		write(sub, "Dockerfile", "FROM alpine:3\n")               // a finding only if the rules read this file
		write(root, "Dockerfile", "FROM alpine@sha256:"+d64+"\n") // the root's own file is clean: reading it would hide the finding
		cwd, err := os.Getwd()
		Expect(err).NotTo(HaveOccurred())
		Expect(os.Chdir(sub)).To(Succeed())
		DeferCleanup(os.Chdir, cwd)
		write(root, "bin/hadolint", "#!/bin/sh\n[ \"$1\" != --version ] || { echo 'Haskell Dockerfile Linter 2.14.0'; exit 0; }\necho \"$PWD $*\" >"+hadolintLog+"\n")
		r := lint("Dockerfile")
		Expect(r.rc).To(Equal(1), r.all())
		Expect(r.stderr).To(HavePrefix("Dockerfile:1: digest:"))
		log, err := os.ReadFile(hadolintLog)
		Expect(err).NotTo(HaveOccurred())
		wd, err := os.Getwd()
		Expect(err).NotTo(HaveOccurred())
		Expect(string(log)).To(Equal(wd + " --config " + root + "/.hadolint.yaml Dockerfile\n"))
	})

	It("the keywords and names are folded as ASCII only, as awk does in the C locale", func() {
		// U+017F (long s) upper-cases to S in Unicode: a name written with it is no secret name in awk
		Expect(checkDockerfile("F", "FROM alpine@sha256:"+d64+"\nENV \u017fECRET=x\n")).To(BeEmpty())
		Expect(checkDockerfile("F", "FROM alpine@sha256:"+d64+"\nENV SECRET=x\n")).To(HaveLen(1))
		// U+212A (Kelvin sign) lower-cases to k: not the stage name "k"
		Expect(checkDockerfile("F", "FROM alpine@sha256:"+d64+" AS k\nFROM \u212a\n")).To(HaveLen(1))
	})

	It("without files, a root that is no git work tree says it found no Dockerfiles, as the bash form does", func() {
		r := lint()
		Expect(r.rc).To(Equal(2))
		Expect(r.stderr).To(Equal("dockerfile-lint: found no Dockerfiles\n"))
	})

	It("the repository's own Dockerfiles pass the digest and secret rules", func() {
		real, err := findRoot()
		Expect(err).NotTo(HaveOccurred())
		env["HADOLINT"] = filepath.Join(bin, "nope")
		d := &dockerLint{root: real, getenv: func(k string) string { return env[k] }, stdout: &bytes.Buffer{}, stderr: &bytes.Buffer{}}
		Expect(d.main(nil)).To(Equal(3)) // 3: the rules passed, hadolint is not there
	})
})
