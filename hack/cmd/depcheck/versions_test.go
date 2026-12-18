// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// vtree is a small tree with the inputs of `depcheck versions`, in a temporary directory. The copy of
// hack/ko-config.sh is the real script (bash, no network): the check runs it for the base images.
type vtree struct{ root string }

func hex64(c string) string { return strings.Repeat(c, 64) }

func repoRoot() string {
	d, err := os.Getwd()
	Expect(err).NotTo(HaveOccurred())
	for {
		if _, err := os.Stat(filepath.Join(d, "go.mod")); err == nil {
			return d
		}
		Expect(filepath.Dir(d)).NotTo(Equal(d), "no go.mod above the working directory")
		d = filepath.Dir(d)
	}
}

func newVTree() *vtree {
	t := &vtree{root: GinkgoT().TempDir()}
	var env, df strings.Builder
	for i, tool := range []string{"KIND", "KO", "HELM", "KUBECTL"} {
		c1, c2 := string("abcd"[i]), string("0123"[i])
		fmt.Fprintf(&env, "%s_VERSION=v%d.0.0\n%s_SHA256_AMD64=%s\n%s_SHA256_ARM64=%s\n", tool, i+1, tool, hex64(c1), tool, hex64(c2))
		fmt.Fprintf(&df, "ARG %s_VERSION=v%d.0.0\nARG %s_SHA256_amd64=%s\nARG %s_SHA256_arm64=%s\n", tool, i+1, tool, hex64(c1), tool, hex64(c2))
	}
	env.WriteString("GOLANGCI_LINT_VERSION=v2.15.0\n")
	for i, p := range miseTools {
		fmt.Fprintf(&env, "%s_VERSION=1.%d.0\n%s_SHA256_AMD64=%s\n", p[0], i, p[0], hex64(string("56789"[i])))
	}
	t.write("hack/versions.env", "# the one place tool versions live\n\n"+env.String())
	t.write("hack/e2e-toolchain/Dockerfile", "FROM scratch\n"+df.String())
	t.write(".github/workflows/ci.yml", `jobs:
  a:
    steps:
      - uses: azure/setup-helm@aaaa
        with:
          version: v3.0.0 # the pin
      - uses: golangci/golangci-lint-action@bbbb
        with:
          version: ${{ env.GOLANGCI_LINT_VERSION }}
`)
	t.write("CONTRIBUTING.md", "| Tool | Version |\n| Helm | v3.0.0 |\n| kind | v1.0.0 |\n| ko | v2.0.0 |\n| gitleaks | 1.4.0 |\n| golangci-lint | v2.15.0 |\n")
	t.write("hack/base-images/Dockerfile", "FROM cgr.dev/chainguard/static:latest@sha256:"+hex64("1")+" AS ko-default\n"+
		"FROM cgr.dev/chainguard/git:latest@sha256:"+hex64("2")+" AS ko-git\n"+
		"FROM gcr.io/distroless/static:nonroot@sha256:"+hex64("3")+" AS goreleaser-kos\n")
	t.write(".goreleaser.yaml", "kos:\n  - id: x\n    base_image: \"{{ .Env.KOINON_KOS_BASE_IMAGE }}\" # the pin is in hack/base-images\n")
	t.write("hack/sub/build.sh", "#!/usr/bin/env bash\nko_base_setup\nko build --bare ./cmd/x\n")
	t.append("hack/versions.env", "UV_VERSION=0.13.14\nUV_SHA256_AMD64="+hex64("e")+"\nUV_SHA256_ARM64="+hex64("f")+"\n")
	t.write(uvClients, "FROM x AS clients-amd64\n"+
		"ADD --checksum=sha256:"+hex64("e")+" \\\n"+
		"    https://files.example.invalid/p/uv-0.13.14-py3-none-musllinux_1_1_x86_64.whl /tmp/uv.whl\n"+
		"FROM x AS clients-arm64\n"+
		"ADD --checksum=sha256:"+hex64("f")+" \\\n"+
		"    https://files.example.invalid/p/uv-0.13.14-py3-none-manylinux2014_aarch64.whl /tmp/uv.whl\n"+
		"RUN unzip -j -o /tmp/uv.whl 'uv-0.13.14.data/scripts/uv' -d /usr/local/bin \\\n"+
		" && case \"$(uv --version)\" in \"uv 0.13.14 \"*) ;; *) exit 1 ;; esac\n")
	return t
}

func (t *vtree) write(rel, content string) {
	p := filepath.Join(t.root, rel)
	Expect(os.MkdirAll(filepath.Dir(p), 0o755)).To(Succeed())
	Expect(os.WriteFile(p, []byte(content), 0o644)).To(Succeed())
}

func (t *vtree) read(rel string) string {
	b, err := os.ReadFile(filepath.Join(t.root, rel))
	Expect(err).NotTo(HaveOccurred())
	return string(b)
}

// sub replaces the first occurrence, and fails the spec when there is none (a stale fixture).
func (t *vtree) sub(rel, from, to string) {
	s := t.read(rel)
	Expect(s).To(ContainSubstring(from), rel)
	t.write(rel, strings.Replace(s, from, to, 1))
}

func (t *vtree) append(rel, content string) {
	old, _ := os.ReadFile(filepath.Join(t.root, rel))
	t.write(rel, string(old)+content)
}

// mise writes a mise.toml and a mise.lock that agree with hack/versions.env.
func (t *vtree) mise() {
	var toml, lock strings.Builder
	toml.WriteString("min_version = \"2026.11.10\"\n\n[tools]\n")
	for i, p := range miseTools {
		fmt.Fprintf(&toml, "\"aqua:%s\" = \"1.%d.0\"\n", p[1], i)
		fmt.Fprintf(&lock, "[[tools.\"aqua:%s\"]]\nversion = \"1.%d.0\"\nbackend = \"aqua:%s\"\n\n", p[1], i, p[1])
		fmt.Fprintf(&lock, "[tools.\"aqua:%s\".\"platforms.linux-x64\"]\nchecksum = \"sha256:%s\"\nurl = \"https://example.invalid/x64\"\n\n", p[1], hex64(string("56789"[i])))
		fmt.Fprintf(&lock, "[tools.\"aqua:%s\".\"platforms.linux-arm64\"]\nchecksum = \"sha256:%s\"\n\n", p[1], hex64("1"))
		fmt.Fprintf(&lock, "[tools.\"aqua:%s\".\"platforms.macos-arm64\"]\nchecksum = \"sha256:%s\"\n\n", p[1], hex64("2"))
	}
	t.write("mise.toml", toml.String())
	t.write("mise.lock", lock.String())
}

type vrun struct {
	rc       int
	out, err string
}

func (t *vtree) check() vrun {
	var out, errb bytes.Buffer
	rc := run(context.Background(), []string{"versions"}, deps{
		dir: repoRoot(), getenv: func(k string) string {
			if k == "VERSIONS_CHECK_ROOT" {
				return t.root
			}
			return ""
		},
		stdout: &out, stderr: &errb,
	})
	return vrun{rc, out.String(), errb.String()}
}

func (t *vtree) fails(msg string) {
	v := t.check()
	ExpectWithOffset(1, v.rc).To(Equal(1), v.err)
	ExpectWithOffset(1, v.err).To(ContainSubstring(msg))
}

// The loader of every workflow (`hack/versions-env.sh >> "$GITHUB_ENV"`) drops a name that is no <TOOL>_VERSION or
// <TOOL>_SHA256_*, the same name rule as the check above, so a line of hack/versions.env cannot set BASH_ENV or PATH.
var _ = Describe("hack/versions-env.sh (seam: a copy of the script next to a hostile versions.env)", func() {
	It("keeps FOO_VERSION and drops BASH_ENV and PATH", func() {
		dir := GinkgoT().TempDir()
		real, err := os.ReadFile(filepath.Join(repoRoot(), "hack/versions-env.sh"))
		Expect(err).NotTo(HaveOccurred())
		Expect(os.MkdirAll(filepath.Join(dir, "hack"), 0o755)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(dir, "hack/versions-env.sh"), real, 0o755)).To(Succeed())
		Expect(os.WriteFile(filepath.Join(dir, "hack/versions.env"), []byte("KO_VERSION=v1.0.0\nBASH_ENV=evil.sh\nPATH=/x\nFOO_VERSION=1.0\n"), 0o644)).To(Succeed())
		out, err := exec.Command("bash", filepath.Join(dir, "hack/versions-env.sh")).Output() //nolint:gosec // the copy of the repository's own script
		Expect(err).NotTo(HaveOccurred())
		Expect(string(out)).To(Equal("KO_VERSION=v1.0.0\nFOO_VERSION=1.0\n"))
	})
})

var _ = Describe("depcheck versions (seam: a temporary tree; the real hack/ko-config.sh)", func() {
	var t *vtree
	BeforeEach(func() { t = newVTree() })

	It("passes a tree that agrees, and counts the names of the file", func() {
		v := t.check()
		Expect(v.rc).To(Equal(0), v.err)
		Expect(v.out).To(Equal("versions-check: ok (26 names)\n"))
		Expect(v.err).To(BeEmpty())
	})
	It("runs the ko-config.sh of its own checkout, not the one of the tree it checks", func() {
		t.write("hack/ko-config.sh", "#!/usr/bin/env bash\necho 'ko-config: a copy of the checked tree' >&2\nexit 1\n")
		Expect(os.Chmod(filepath.Join(t.root, "hack/ko-config.sh"), 0o755)).To(Succeed())
		v := t.check()
		Expect(v.rc).To(Equal(0), v.err)
	})
	It("names the cause when hack/ko-config.sh cannot start (empty output)", func() {
		// The checkout of the working directory has no hack/ko-config.sh: the exec fails and prints nothing.
		var out, errb bytes.Buffer
		rc := run(context.Background(), []string{"versions"}, deps{
			dir: GinkgoT().TempDir(), getenv: func(k string) string {
				if k == "VERSIONS_CHECK_ROOT" {
					return t.root
				}
				return ""
			},
			stdout: &out, stderr: &errb,
		})
		Expect(rc).To(Equal(1))
		Expect(errb.String()).To(ContainSubstring("hack/ko-config.sh: no such file or directory"))
		Expect(errb.String()).NotTo(ContainSubstring("hack/base-images/Dockerfile:  ("))
	})
	It("fails with a message of its own when hack/versions.env is missing", func() {
		Expect(os.Remove(filepath.Join(t.root, "hack/versions.env"))).To(Succeed())
		v := t.check()
		Expect(v.rc).To(Equal(1))
		Expect(v.err).To(Equal("versions-check: hack/versions.env missing\n"))
	})
	It("passes the repository's own tree", func() {
		var out, errb bytes.Buffer
		root := repoRoot()
		rc := run(context.Background(), []string{"versions"}, deps{dir: root, getenv: func(k string) string {
			if k == "VERSIONS_CHECK_ROOT" {
				return root
			}
			return ""
		}, stdout: &out, stderr: &errb})
		Expect(rc).To(Equal(0), errb.String())
		Expect(out.String()).To(HavePrefix("versions-check: ok ("))
	})
	It("ends with the count of mismatches and where to fix them", func() {
		t.append("hack/versions.env", "BAD_VERSION=\"1.0\"\n")
		v := t.check()
		Expect(v.rc).To(Equal(1))
		Expect(v.err).To(HaveSuffix("versions-check: 1 mismatches. Fix the copy, or bump hack/versions.env with its checksums (CONTRIBUTING.md, 'Tool versions').\n"))
	})

	Describe("the format of hack/versions.env", func() {
		It("rejects a quoted value", func() {
			t.append("hack/versions.env", "BAD_VERSION=\"1.0\"\n")
			t.fails("versions-check: FAIL hack/versions.env: not <TOOL>_VERSION or <TOOL>_SHA256_AMD64/ARM64 = value (no quotes or spaces): BAD_VERSION=\"1.0\"")
		})
		It("rejects a short checksum", func() {
			t.append("hack/versions.env", "X_SHA256_AMD64=abc\n")
			t.fails("not a sha256: X_SHA256_AMD64=abc")
		})
		It("rejects a name that a workflow loader would pass on as BASH_ENV", func() {
			t.append("hack/versions.env", "BASH_ENV=evil.sh\n")
			t.fails("not <TOOL>_VERSION")
		})
		It("checks a last line that has no newline", func() {
			t.append("hack/versions.env", "BAD=x")
			t.fails("BAD=x")
		})
	})

	Describe("the toolchain Dockerfile", func() {
		It("fails on a version that differs", func() {
			t.sub("hack/e2e-toolchain/Dockerfile", "ARG KIND_VERSION=", "ARG KIND_VERSION=x")
			t.fails("hack/e2e-toolchain/Dockerfile: ARG KIND_VERSION is 'xv1.0.0', hack/versions.env has 'v1.0.0'")
		})
		It("fails on an arm64 checksum that differs", func() {
			t.sub("hack/e2e-toolchain/Dockerfile", "ARG KO_SHA256_arm64=1", "ARG KO_SHA256_arm64=9")
			t.fails("hack/e2e-toolchain/Dockerfile: ARG KO_SHA256_arm64 differs from KO_SHA256_ARM64 in hack/versions.env")
		})
		It("fails on an ARG that is missing", func() {
			t.sub("hack/e2e-toolchain/Dockerfile", "ARG KUBECTL_VERSION=", "ARG OTHER=")
			t.fails("ARG KUBECTL_VERSION is '', hack/versions.env has 'v4.0.0'")
		})
	})

	Describe("version inputs of actions that cannot read the file", func() {
		It("fails on setup-helm with another version, naming the file and line", func() {
			t.sub(".github/workflows/ci.yml", "version: v3.0.0", "version: v3.0.1")
			t.fails(".github/workflows/ci.yml:6: version 'v3.0.1' for azure/setup-helm, hack/versions.env has HELM_VERSION=v3.0.0")
		})
		It("passes the literal in the file and the env expression, with a comment after it", func() {
			Expect(t.check().rc).To(Equal(0))
		})
		It("fails on golangci-lint-action with another version", func() {
			t.sub(".github/workflows/ci.yml", "version: ${{ env.GOLANGCI_LINT_VERSION }}", "version: v2.15.1")
			t.fails("version 'v2.15.1' for golangci/golangci-lint-action")
		})
	})

	Describe("a second literal of a name of the file", func() {
		It("fails on a workflow env entry", func() {
			t.append(".github/workflows/e2e-kind.yml", "env:\n  KIND_VERSION: v0.1.0\n")
			t.fails("KIND_VERSION is set outside hack/versions.env (read the file instead): .github/workflows/e2e-kind.yml:2:  KIND_VERSION: v0.1.0")
		})
		It("fails on an assignment in a script of hack, test/e2e or a folder of it", func() {
			for _, rel := range []string{"hack/x.sh", "test/e2e/x.sh", "test/e2e/sub/x.sh"} {
				t = newVTree()
				t.write(rel, "KO_VERSION=0.1.0\n")
				t.fails("KO_VERSION is set outside hack/versions.env (read the file instead): " + rel + ":1:KO_VERSION=0.1.0")
			}
		})
		It("fails on an assignment of GOFUMPT_VERSION in a script", func() {
			t.append("hack/versions.env", "GOFUMPT_VERSION=v0.12.0\n")
			t.write("hack/x.sh", "GOFUMPT_VERSION=v0.1.0\n")
			t.fails("GOFUMPT_VERSION is set outside hack/versions.env (read the file instead): hack/x.sh:1:GOFUMPT_VERSION=v0.1.0")
		})
	})

	Describe("a literal version of a Go tool", func() {
		It("fails for govulncheck, gofumpt and crane in a script or a workflow", func() {
			t.write("hack/x.sh", "go run mvdan.cc/gofumpt@v0.12.0 -l x\n")
			t.fails("a literal govulncheck/gofumpt/crane version (read GOVULNCHECK_VERSION/GOFUMPT_VERSION/CRANE_VERSION from hack/versions.env): hack/x.sh:1:go run mvdan.cc/gofumpt@v0.12.0 -l x")
			t = newVTree()
			t.append(".github/workflows/release.yml", "      - run: go run github.com/google/go-containerregistry/cmd/crane@v0.22.1\n")
			t.fails("a literal govulncheck/gofumpt/crane version")
		})
		It("fails for govulncheck in a script", func() {
			t.write("hack/govulncheck.sh", "go run golang.org/x/vuln/cmd/govulncheck@v1.9.0 ./...\n")
			t.fails("a literal govulncheck/gofumpt/crane version (read GOVULNCHECK_VERSION/GOFUMPT_VERSION/CRANE_VERSION from hack/versions.env): hack/govulncheck.sh:1:")
		})
		It("does not read hack/preflight-test.sh, and accepts a variable", func() {
			t.write("hack/preflight-test.sh", "gofumpt@v0.1.0\n")
			t.write("hack/g.sh", "go run \"mvdan.cc/gofumpt@${GOFUMPT_VERSION}\"\n")
			Expect(t.check().rc).To(Equal(0))
		})
	})

	Describe("sha256sum -c", func() {
		It("fails for a hash variable with one space or none", func() {
			t.append(".github/workflows/ci.yml", "      - run: echo \"${X_SHA256_AMD64} f\" | sha256sum -c -\n")
			t.fails("sha256sum -c line without two spaces after the hash variable: .github/workflows/ci.yml:10:")
			t = newVTree()
			t.append(".github/workflows/ci.yml", "      - run: echo \"${X_SHA256_AMD64}f\" | sha256sum -c -\n")
			t.fails("two spaces")
		})
		It("passes two spaces, and a line that holds no SHA256", func() {
			t.append(".github/workflows/ci.yml", "      - run: echo \"${X_SHA256_AMD64}  f\" | sha256sum -c -\n      - run: sha256sum -c sums\n")
			Expect(t.check().rc).To(Equal(0))
		})
	})

	Describe("the tool table of CONTRIBUTING.md", func() {
		It("fails for a row that differs", func() {
			t.sub("CONTRIBUTING.md", "| Helm | v3.0.0 |", "| Helm | v2.9.0 |")
			t.fails("CONTRIBUTING.md: the 'Helm' row does not contain v3.0.0 (HELM_VERSION in hack/versions.env)")
		})
		It("wants the whole version token: v3.0.00 is not v3.0.0", func() {
			t.sub("CONTRIBUTING.md", "| Helm | v3.0.0 |", "| Helm | v3.0.00 |")
			t.fails("the 'Helm' row")
		})
		It("accepts the version inside a longer cell", func() {
			t.sub("CONTRIBUTING.md", "| Helm | v3.0.0 |", "| Helm | v3.0.0 (pinned in ci) |")
			Expect(t.check().rc).To(Equal(0))
		})
	})

	Describe("the mise trial (ADR 0124)", func() {
		BeforeEach(func() { t.mise() })
		It("passes when mise.toml and mise.lock agree with the file, and when neither exists", func() {
			Expect(t.check().rc).To(Equal(0))
			Expect(os.Remove(filepath.Join(t.root, "mise.toml"))).To(Succeed())
			Expect(os.Remove(filepath.Join(t.root, "mise.lock"))).To(Succeed())
			Expect(t.check().rc).To(Equal(0))
		})
		It("fails for one file without the other", func() {
			Expect(os.Remove(filepath.Join(t.root, "mise.lock"))).To(Succeed())
			t.fails("mise.toml exists but mise.lock is missing: run 'mise lock --platform linux-x64,linux-arm64,macos-arm64' (ADR 0124)")
			t = newVTree()
			t.mise()
			Expect(os.Remove(filepath.Join(t.root, "mise.toml"))).To(Succeed())
			t.fails("mise.lock exists but mise.toml is missing (ADR 0124)")
		})
		It("fails for a version that differs in either file", func() {
			t.sub("mise.toml", `"aqua:rhysd/actionlint" = "1.1.0"`, `"aqua:rhysd/actionlint" = "9.1.0"`)
			t.fails("mise.toml: rhysd/actionlint is '9.1.0', hack/versions.env has ACTIONLINT_VERSION=1.1.0")
			t = newVTree()
			t.mise()
			t.sub("mise.lock", `version = "1.0.0"`, `version = "1.0.1"`)
			t.fails("mise.lock: koalaman/shellcheck is '1.0.1', hack/versions.env has SHELLCHECK_VERSION=1.0.0")
		})
		It("fails for a linux-x64 checksum that differs, and for a platform without a checksum", func() {
			t.sub("mise.lock", "sha256:"+hex64("8"), "sha256:"+hex64("9"))
			t.fails("mise.lock: hadolint/hadolint linux-x64 checksum is 'sha256:" + hex64("9") + "', hack/versions.env has HADOLINT_SHA256_AMD64=" + hex64("8"))
			t = newVTree()
			t.mise()
			t.sub("mise.lock", `[tools."aqua:gitleaks/gitleaks"."platforms.macos-arm64"]`, `[tools."aqua:gitleaks/gitleaks"."platforms.macos-x64"]`)
			t.fails("mise.lock: gitleaks/gitleaks has no sha256 checksum for macos-arm64 (run 'mise lock --platform linux-x64,linux-arm64,macos-arm64')")
		})
		It("fails for a tool outside the five, in either file", func() {
			t.append("mise.toml", "\"aqua:kubernetes-sigs/kind\" = \"0.33.0\"\n")
			t.fails("mise.toml: line 9 'kubernetes-sigs/kind' is not one of the five trial tools (a new tool is a new decision, ADR 0124)")
			t = newVTree()
			t.mise()
			t.append("mise.lock", "[[tools.\"aqua:kubernetes-sigs/kind\"]]\nversion = \"0.33.0\"\n")
			t.fails("mise.lock: 'aqua:kubernetes-sigs/kind' is not one of the five trial tools (a new tool is a new decision, ADR 0124)")
		})
		It("accepts an indented tool line with a trailing comment, and a comment", func() {
			t.sub("mise.toml", `"aqua:rhysd/actionlint" = "1.1.0"`, `  "aqua:rhysd/actionlint" = "1.1.0" # lint`)
			t.append("mise.toml", "# a comment\n\n")
			Expect(t.check().rc).To(Equal(0))
		})
		DescribeTable("allows tool versions only (decision 5): every other line fails",
			func(extra, want string) {
				t.append("mise.toml", extra)
				t.fails(want)
			},
			Entry("[env] and a key", "[env]\nFOO = \"bar\"\n", "is not allowed: '[env]'"),
			Entry("an indented key under [env]", "[env]\n  FOO = \"bar\"\n", "is not allowed: '  FOO = \"bar\"'"),
			Entry("a tab-indented hook", "[hooks]\n\tenter = \"echo hi\"\n", "is not allowed: '[hooks]'"),
			Entry("a task", "[tasks.lint]\n  run = \"make lint\"\n", "is not allowed: '[tasks.lint]'"),
			Entry("experimental at the top", "experimental = true\n", "is not allowed: 'experimental = true'"),
			Entry("an env table", "env = { FOO = \"bar\" }\n", "is not allowed: 'env = "),
			Entry("an indented key under [env] with its header removed", "  FOO = \"bar\"\n", "is not allowed: '  FOO"),
			Entry("an empty [env]", "[env]\n", "is not allowed: '[env]'"),
			Entry("a tab-indented hook line", "\tenter = \"echo hi\"\n", "is not allowed"),
			Entry("an indented task run line", "  run = \"make lint\"\n", "is not allowed: '  run"),
			Entry("[settings] with experimental", "[settings]\nexperimental = true\n", "is not allowed: '[settings]'"),
			Entry("an indented env table", "  env = { FOO = \"bar\" }\n", "is not allowed"),
		)
		It("reads a last line without a newline", func() {
			t.append("mise.toml", "[env]")
			t.fails("is not allowed: '[env]'")
		})
	})

	Describe("the base images of the Go images (#1224, #1579)", func() {
		It("fails when the source is missing", func() {
			Expect(os.Remove(filepath.Join(t.root, "hack/base-images/Dockerfile"))).To(Succeed())
			t.fails("hack/base-images/Dockerfile is missing: it is the one source of the base images of the Go images (#1579)")
		})
		It("fails for a stage that is a tag, and says how to re-pin", func() {
			t.sub("hack/base-images/Dockerfile", "@sha256:"+hex64("1"), "")
			t.fails("hack/base-images/Dockerfile: stage ko-default of ")
			t.fails("not pinned by digest")
			t.fails("(re-pin: crane digest <image>; the digest must be 3 days old, ADR 0079, `go tool depcheck age`)")
		})
		It("fails for the stages ko-git and goreleaser-kos that are a tag", func() {
			t.sub("hack/base-images/Dockerfile", "@sha256:"+hex64("2"), "")
			t.fails("stage ko-git of ")
			t = newVTree()
			t.sub("hack/base-images/Dockerfile", "@sha256:"+hex64("3"), "")
			t.fails("stage goreleaser-kos of ")
		})
		It("fails for a stage that is missing", func() {
			t.sub("hack/base-images/Dockerfile", " AS ko-git", " AS other")
			t.fails("no 'FROM ... AS ko-git'")
		})
		It("fails for a stage from another image", func() {
			t.sub("hack/base-images/Dockerfile", "cgr.dev/chainguard/static:latest@", "docker.io/library/busybox:latest@")
			t.fails("hack/base-images/Dockerfile: ko-default is 'docker.io/library/busybox@sha256:" + hex64("1") + "', want cgr.dev/chainguard/static@sha256:<64 hex>")
		})
		It("wants the tag nonroot on the goreleaser stage", func() {
			t.sub("hack/base-images/Dockerfile", "gcr.io/distroless/static:nonroot@", "gcr.io/distroless/static:debug@")
			t.fails("must be gcr.io/distroless/static:nonroot@sha256")
		})
		It("passes a new digest in the source alone", func() {
			t.sub("hack/base-images/Dockerfile", hex64("1"), hex64("7"))
			Expect(t.check().rc).To(Equal(0))
		})
		It("fails for a .ko.yaml, which would be a second copy", func() {
			t.write(".ko.yaml", "defaultBaseImage: x\n")
			t.fails(".ko.yaml exists: it would be a second copy of the ko base pins. Delete it; hack/ko-config.sh writes ko's config from hack/base-images/Dockerfile (#1579)")
		})
		It("fails for a digest copy in .goreleaser.yaml, and for no base_image", func() {
			t.sub(".goreleaser.yaml", "{{ .Env.KOINON_KOS_BASE_IMAGE }}", "gcr.io/distroless/static:nonroot@sha256:"+hex64("3"))
			t.fails(".goreleaser.yaml: base_image 'gcr.io/distroless/static:nonroot@sha256:" + hex64("3") + "' must be '{{ .Env.KOINON_KOS_BASE_IMAGE }}': the pin lives in hack/base-images/Dockerfile only")
			t = newVTree()
			t.write(".goreleaser.yaml", "kos: []\n")
			t.fails(".goreleaser.yaml: no kos base_image")
			t = newVTree()
			Expect(os.Remove(filepath.Join(t.root, ".goreleaser.yaml"))).To(Succeed())
			t.fails(".goreleaser.yaml is missing")
		})
		It("fails for a ko build without ko_base_setup, in a script or the Tiltfile, but not in a test script", func() {
			t.write("hack/sub/build.sh", "#!/usr/bin/env bash\nko build --bare ./cmd/x\n")
			t.fails("hack/sub/build.sh runs 'ko build' without ko_base_setup (hack/ko-base-lib.sh): ko would build on its unpinned default base")
			t = newVTree()
			t.write("Tiltfile", "local('ko build --bare ./x')\n")
			t.fails("Tiltfile runs 'ko build' without ko_base_setup")
			t = newVTree()
			t.write("hack/sub/build-test.sh", "ko build --bare ./cmd/x\n")
			t.write("hack/sub/commented.sh", "# ko build --bare ./cmd/x\n")
			Expect(t.check().rc).To(Equal(0))
		})
	})

	Describe("the uv wheels of the e2e client layer (#1932)", func() {
		const pre = "versions-check: FAIL " + uvClients
		It("fails for an x86_64 checksum that differs, naming the wheel and both values", func() {
			t.sub("hack/versions.env", "UV_SHA256_AMD64="+hex64("e"), "UV_SHA256_AMD64="+hex64("9"))
			t.fails(pre + ": the x86_64 uv wheel is '" + hex64("e") + " uv-0.13.14-py3-none-musllinux_1_1_x86_64.whl', hack/versions.env has UV_VERSION=0.13.14 and UV_SHA256_AMD64=" + hex64("9") + "\n")
		})
		It("fails for an aarch64 checksum that differs in the Dockerfile", func() {
			t.sub(uvClients, "sha256:"+hex64("f"), "sha256:"+hex64("8"))
			t.fails(pre + ": the aarch64 uv wheel is '" + hex64("8") + " uv-0.13.14-py3-none-manylinux2014_aarch64.whl', hack/versions.env has UV_VERSION=0.13.14 and UV_SHA256_ARM64=" + hex64("f") + "\n")
		})
		It("fails for a wheel that is not there, as 'none'", func() {
			t.sub(uvClients, "uv-0.13.14-py3-none-manylinux2014_aarch64.whl", "other.whl")
			t.fails(pre + ": the aarch64 uv wheel is 'none', hack/versions.env has UV_VERSION=0.13.14 and UV_SHA256_ARM64=" + hex64("f") + "\n")
		})
		It("fails for a version that differs, in the wheels and in each place of the RUN step", func() {
			t.sub("hack/versions.env", "UV_VERSION=0.13.14", "UV_VERSION=0.0.1")
			v := t.check()
			Expect(v.rc).To(Equal(1))
			Expect(v.err).To(ContainSubstring(pre + ": the x86_64 uv wheel is '" + hex64("e") + " uv-0.13.14-py3-none-musllinux_1_1_x86_64.whl', hack/versions.env has UV_VERSION=0.0.1 and"))
			Expect(v.err).To(ContainSubstring(pre + ": the aarch64 uv wheel is '" + hex64("f") + " uv-0.13.14-py3-none-manylinux2014_aarch64.whl', hack/versions.env has UV_VERSION=0.0.1 and"))
			Expect(strings.Count(v.err, pre+": uv version '0.13.14' in its RUN step, hack/versions.env has UV_VERSION=0.0.1\n")).To(Equal(2))
			Expect(v.err).To(HaveSuffix("versions-check: 4 mismatches. Fix the copy, or bump hack/versions.env with its checksums (CONTRIBUTING.md, 'Tool versions').\n"))
		})
		It("fails for a version in the RUN step that differs", func() {
			t.sub(uvClients, `"uv 0.13.14 "`, `"uv 0.0.1 "`)
			t.fails(pre + ": uv version '0.0.1' in its RUN step, hack/versions.env has UV_VERSION=0.13.14\n")
		})
		It("fails when the RUN step names no uv version", func() {
			t.sub(uvClients, "'uv-0.13.14.data/scripts/uv'", "'*/scripts/uv'")
			t.sub(uvClients, `"uv 0.13.14 "*`, `"uv "*`)
			t.fails(pre + ": no uv version in its RUN step, hack/versions.env has UV_VERSION=0.13.14\n")
		})
		It("pairs a wheel only with the checksum of its own ADD instruction", func() {
			// An unrelated ADD with the right sum comes before the aarch64 wheel's ADD, which has no checksum.
			t.sub(uvClients, "ADD --checksum=sha256:"+hex64("f")+" \\\n", "ADD --checksum=sha256:"+hex64("f")+" https://files.example.invalid/other.tar.gz /tmp/other.tar.gz\nADD \\\n")
			t.fails(pre + ": the aarch64 uv wheel is 'none', hack/versions.env has UV_VERSION=0.13.14 and UV_SHA256_ARM64=" + hex64("f") + "\n")
		})
		It("reads no comment line: a commented-out wheel or version is not a pin", func() {
			t.sub(uvClients, "FROM x AS clients-amd64\n", "# was ADD --checksum=sha256:"+hex64("9")+" \\\n"+
				"#   https://files.example.invalid/p/uv-0.12.0-py3-none-musllinux_1_1_x86_64.whl, \"uv 0.12.0 \" and 'uv-0.12.0.data/scripts/uv'\n"+
				"FROM x AS clients-amd64\n")
			t.sub(uvClients, "RUN unzip", "  # \"uv 0.12.0 \" before the re-pin\nRUN unzip")
			v := t.check()
			Expect(v.rc).To(Equal(0), v.err)
		})
		It("takes the RUN step's version from the RUN instruction alone, not from an ADD", func() {
			t.sub(uvClients, "'uv-0.13.14.data/scripts/uv'", "'*/scripts/uv'")
			t.sub(uvClients, `"uv 0.13.14 "*`, `"uv "*`)
			t.sub(uvClients, "x86_64.whl /tmp/uv.whl", "x86_64.whl /tmp/uv-0.13.14.data")
			t.fails(pre + ": no uv version in its RUN step, hack/versions.env has UV_VERSION=0.13.14\n")
		})
		It("fails when the client layer is missing", func() {
			Expect(os.Remove(filepath.Join(t.root, uvClients))).To(Succeed())
			t.fails(pre + " is missing: it holds the uv pin that UV_VERSION and UV_SHA256_* in hack/versions.env describe\n")
		})
	})
})
