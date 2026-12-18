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

const pin = "0123456789abcdef0123456789abcdef01234567"

// goodTree is a passing tree: one workflow with a required job, permissions, a pinned action and a timeout.
func goodTree(root string) {
	write(root, "hack/ci-required.txt", "# SPDX-License-Identifier: Apache-2.0\naggregator go\nquick checks\nadvisory harnesses\n")
	write(root, ".github/workflows/ci.yml", `name: ci
on:
  pull_request:
    types: [opened]
  merge_group:
    types: [checks_requested]
permissions:
  contents: read
concurrency:
  group: ci-${{ github.sha }}
  cancel-in-progress: false
jobs:
  go:
    name: go
    runs-on: ubuntu-latest
    timeout-minutes: 5
    steps:
      - uses: actions/checkout@`+pin+` # v7.0.1
      - uses: ./.github/actions/local
  quick-checks:
    name: quick checks
    runs-on: ubuntu-latest
    timeout-minutes: 5
    steps:
      - run: true
`)
	write(root, "web/playwright.config.ts", "export default {\n  retries: 0,\n};\n")
}

func appendTo(root, rel, text string) {
	p := filepath.Join(root, rel)
	old, _ := os.ReadFile(p)
	write(root, rel, string(old)+text)
}

func replaceIn(root, rel, from, to string) {
	p := filepath.Join(root, rel)
	old, err := os.ReadFile(p)
	Expect(err).NotTo(HaveOccurred())
	Expect(string(old)).To(ContainSubstring(from))
	write(root, rel, strings.Replace(string(old), from, to, 1))
}

const optional = "name: o\non:\n  pull_request:\n    paths:\n      - x\npermissions:\n  contents: read\njobs:\n  o:\n    name: optional thing\n    runs-on: ubuntu-latest\n    timeout-minutes: 5\n    steps:\n      - run: true\n"

func escapeWorkflow(name string) string {
	return "name: e\non:\n  pull_request:\n    paths:\n      - x\npermissions:\n  contents: read\njobs:\n  e:\n    " + name + "\n    runs-on: ubuntu-latest\n    timeout-minutes: 5\n    steps:\n      - run: true\n"
}

func gitInit(root string) {
	Expect(run1("git", "-C", root, "init", "-q")).To(Succeed())
	Expect(run1("git", "-C", root, "add", "-A")).To(Succeed())
}

// The seam is ciRulesCheck(root, today, stdout, stderr): a fixture tree in, one `rule=` line each out. The
// cases are those of the bash test of the script this tool replaced (#1692); docs/dev/ci.md maps the old names.
var _ = Describe("ci-rules-check", func() {
	check := func(mutate func(root string)) result {
		root := GinkgoT().TempDir()
		goodTree(root)
		mutate(root)
		return capture(func(o, e *bytes.Buffer) int { return ciRulesCheck(root, "2026-12-14", o, e) })
	}
	table := func(rc int, line string, mutate func(root string)) {
		r := check(mutate)
		Expect(r.rc).To(Equal(rc), r.all())
		Expect(r.stdout).To(ContainSubstring(line+" detail="), r.all())
	}
	none := func(string) {}
	ws := func(rel, text string) func(string) { return func(r string) { write(r, rel, text) } }
	other := func(text string) func(string) { return ws(".github/workflows/other.yml", text) }
	ci := func(text string) func(string) {
		return func(r string) { appendTo(r, ".github/workflows/ci.yml", text) }
	}
	sub := func(from, to string) func(string) {
		return func(r string) { replaceIn(r, ".github/workflows/ci.yml", from, to) }
	}

	It("prints one rule line each, in order, with the detail text of the bash form", func() {
		r := check(none)
		Expect(r.rc).To(Equal(0))
		Expect(r.stderr).To(BeEmpty())
		Expect(r.stdout).To(Equal(`rule=W1 verdict=pass detail="1 workflows set top-level permissions"
rule=W2 verdict=pass detail="every action is pinned by a full commit SHA"
rule=W5 verdict=pass detail="no workflow reads a secret besides GITHUB_TOKEN"
rule=Q1 verdict=pass detail="1 workflows with a required check have no workflow-level paths filter"
rule=Q6 verdict=pass detail="no workflow with a required check cancels a queue or main run"
rule=T1 verdict=pass detail="no automatic test retry"
rule=T2 verdict=pass detail="0 flaky-test waivers, none past its date"
rule=T7 verdict=pass detail="runner-lint finds a timeout-minutes on every workflow job"
rule=T11 verdict=pass detail="no unscaled Eventually window outside the baseline (0 files still in hack/ci-rules-t11-baseline.txt)"
`))
	})

	It("exits 2 when there is no workflow", func() {
		root := GinkgoT().TempDir()
		r := capture(func(o, e *bytes.Buffer) int { return ciRulesCheck(root, "2026-12-14", o, e) })
		Expect(r.rc).To(Equal(2))
		Expect(r.stderr).To(Equal("ci-rules-check: no workflow under " + root + "/.github/workflows\n"))
	})

	DescribeTable("W1 top-level permissions",
		func(rc int, line string, m func(string)) { table(rc, line, m) },
		Entry("a workflow without them fails", 1, "rule=W1 verdict=fail", other("name: x\non: push\njobs:\n  a:\n    runs-on: ubuntu-latest\n    timeout-minutes: 5\n    steps:\n      - run: true\n")),
		Entry("a job-level key is not top-level", 1, "rule=W1 verdict=fail", other("name: x\non: push\njobs:\n  a:\n    permissions:\n      contents: read\n    runs-on: ubuntu-latest\n    timeout-minutes: 5\n    steps:\n      - run: true\n")),
		Entry("permissions: {} counts", 0, "rule=W1 verdict=pass", other("name: x\non: push\npermissions: {}\njobs:\n  a:\n    runs-on: ubuntu-latest\n    timeout-minutes: 5\n    steps:\n      - run: true\n")),
	)

	DescribeTable("W2 pinned actions",
		func(rc int, line string, m func(string)) { table(rc, line, m) },
		Entry("a tag fails", 1, "rule=W2 verdict=fail", sub("actions/checkout@"+pin, "actions/checkout@v4")),
		Entry("a short sha fails", 1, "rule=W2 verdict=fail", sub("actions/checkout@"+pin, "actions/checkout@0123456")),
		Entry("a commented unpinned action is ignored", 0, "rule=W2 verdict=pass", ci("      # - uses: actions/checkout@v4\n")),
		Entry("a docker:// action needs no pin", 0, "rule=W2 verdict=pass", ci("      - uses: docker://alpine:3\n")),
		Entry("a quoted action is read without its quotes", 1, "rule=W2 verdict=fail", ci("      - uses: \"actions/cache@v4\"\n")),
	)

	It("W2 names the file and the spec of an unpinned action", func() {
		r := check(sub("actions/checkout@"+pin, "actions/checkout@v4"))
		Expect(r.stdout).To(ContainSubstring(`rule=W2 verdict=fail detail="not pinned by SHA: ci.yml: actions/checkout@v4"`))
	})

	DescribeTable("W5 secrets",
		func(rc int, line string, m func(string)) { table(rc, line, m) },
		Entry("a secret besides GITHUB_TOKEN fails", 1, "rule=W5 verdict=fail", ci("      - run: echo\n        env:\n          K: ${{ secrets.OPENROUTER_API_KEY }}\n")),
		Entry("secrets: inherit fails", 1, "rule=W5 verdict=fail", ci("  call:\n    uses: ./.github/workflows/x.yml\n    secrets: inherit\n")),
		Entry("secrets: double-quoted inherit fails", 1, "rule=W5 verdict=fail", ci("  call:\n    uses: ./.github/workflows/x.yml\n    secrets: \"inherit\"\n")),
		Entry("secrets: single-quoted inherit fails", 1, "rule=W5 verdict=fail", ci("  call:\n    uses: ./.github/workflows/x.yml\n    secrets: 'inherit'\n")),
		Entry("secrets: > block scalar fails", 1, "rule=W5 verdict=fail", ci("  call:\n    uses: ./.github/workflows/x.yml\n    secrets: >\n      inherit\n")),
		Entry("secrets: >- block scalar fails", 1, "rule=W5 verdict=fail", ci("  call:\n    uses: ./.github/workflows/x.yml\n    secrets: >-\n      inherit\n")),
		Entry("secrets: | block scalar fails", 1, "rule=W5 verdict=fail", ci("  call:\n    uses: ./.github/workflows/x.yml\n    secrets: |\n      inherit\n")),
		Entry("a flow map with a secret fails", 1, "rule=W5 verdict=fail", ci("  call:\n    uses: ./.github/workflows/x.yml\n    secrets: { K: ${{ secrets.OPENROUTER_API_KEY }} }\n")),
		Entry("a flow map with only GITHUB_TOKEN fails too", 1, "rule=W5 verdict=fail", ci("  call:\n    uses: ./.github/workflows/x.yml\n    secrets: { T: x }\n")),
		Entry("a block map with only GITHUB_TOKEN passes", 0, "rule=W5 verdict=pass", ci("  call:\n    uses: ./.github/workflows/x.yml\n    secrets:\n      T: ${{ secrets.GITHUB_TOKEN }}\n")),
		Entry("secrets: with a comment then a map passes", 0, "rule=W5 verdict=pass", ci("  call:\n    uses: ./.github/workflows/x.yml\n    secrets:  # explicit\n      T: ${{ secrets.GITHUB_TOKEN }}\n")),
		Entry("GITHUB_TOKEN passes", 0, "rule=W5 verdict=pass", ci("      - run: echo\n        env:\n          T: ${{ secrets.GITHUB_TOKEN }}\n")),
		Entry("secrets['NAME'] fails", 1, "rule=W5 verdict=fail", ci("      - run: echo\n        env:\n          K: ${{ secrets['OPENROUTER_API_KEY'] }}\n")),
		Entry(`secrets["NAME"] fails`, 1, "rule=W5 verdict=fail", ci("      - run: echo\n        env:\n          K: ${{ secrets[\"OPENROUTER_API_KEY\"] }}\n")),
		Entry("secrets[expression] fails", 1, "rule=W5 verdict=fail", ci("      - run: echo\n        env:\n          K: ${{ secrets[env.NAME] }}\n")),
		Entry("toJSON(secrets) fails", 1, "rule=W5 verdict=fail", ci("      - run: echo\n        env:\n          K: ${{ toJSON(secrets) }}\n")),
		Entry("toJson(secrets) fails", 1, "rule=W5 verdict=fail", ci("      - run: echo\n        env:\n          K: ${{ toJson(secrets) }}\n")),
		Entry("a bare secrets object passed to a function fails", 1, "rule=W5 verdict=fail", ci("      - run: echo\n        env:\n          K: ${{ format('{0}', secrets) }}\n")),
		Entry("secrets['GITHUB_TOKEN'] passes", 0, "rule=W5 verdict=pass", ci("      - run: echo\n        env:\n          T: ${{ secrets['GITHUB_TOKEN'] }}\n")),
	)

	It("W5 names the file and the read, with the first character of the match dropped", func() {
		r := check(ci("      - run: echo\n        env:\n          K: ${{ secrets.OPENROUTER_API_KEY }}\n"))
		Expect(r.stdout).To(ContainSubstring(`rule=W5 verdict=fail detail="ci.yml: secrets.OPENROUTER_API_KEY"`))
	})

	DescribeTable("Q1 paths filters on a workflow with a required check",
		func(rc int, line string, m func(string)) { table(rc, line, m) },
		Entry("a workflow-level paths filter fails", 1, "rule=Q1 verdict=fail", sub("    types: [opened]", "    types: [opened]\n    paths:\n      - \"**.go\"")),
		Entry("paths-ignore fails too", 1, "rule=Q1 verdict=fail", sub("    types: [opened]", "    types: [opened]\n    paths-ignore:\n      - \"docs/**\"")),
		Entry("a workflow with no required check is fine", 0, "rule=Q1 verdict=pass", ws(".github/workflows/o.yml", optional)),
		Entry("a required name with parentheses is plain text", 1, "rule=Q1 verdict=fail", func(r string) {
			appendTo(r, "hack/ci-required.txt", "escape (admission)\n")
			write(r, ".github/workflows/e.yml", escapeWorkflow("name: escape (admission)"))
		}),
		Entry("a double-quoted name is matched", 1, "rule=Q1 verdict=fail", func(r string) {
			appendTo(r, "hack/ci-required.txt", "escape (admission)\n")
			write(r, ".github/workflows/e.yml", escapeWorkflow(`name: "escape (admission)"  # note`))
		}),
		Entry("a single-quoted name is matched", 1, "rule=Q1 verdict=fail", func(r string) {
			appendTo(r, "hack/ci-required.txt", "escape (admission)\n")
			write(r, ".github/workflows/e.yml", escapeWorkflow(`name: 'escape (admission)'`))
		}),
		Entry("a job with no name is matched by its id", 1, "rule=Q1 verdict=fail", func(r string) {
			appendTo(r, "hack/ci-required.txt", "escape-admission\n")
			write(r, ".github/workflows/e.yml", strings.Replace(escapeWorkflow("name: x"), "  e:\n    name: x\n", "  escape-admission:\n", 1))
		}),
		Entry("a job-level if is fine", 0, "rule=Q1 verdict=pass", sub("    name: go\n", "    name: go\n    if: ${{ github.event_name == 'push' }}\n")),
		Entry("a missing required list fails Q1", 1, "rule=Q1 verdict=fail", func(r string) { Expect(os.Remove(filepath.Join(r, "hack/ci-required.txt"))).To(Succeed()) }),
		Entry("a missing required list fails Q6", 1, "rule=Q6 verdict=fail", func(r string) { Expect(os.Remove(filepath.Join(r, "hack/ci-required.txt"))).To(Succeed()) }),
	)

	DescribeTable("Q6 cancel-in-progress on a workflow with a required check",
		func(rc int, line string, m func(string)) { table(rc, line, m) },
		Entry("true fails", 1, "rule=Q6 verdict=fail", sub("cancel-in-progress: false", "cancel-in-progress: true")),
		Entry("an expression without pull_request fails", 1, "rule=Q6 verdict=fail", sub("cancel-in-progress: false", "cancel-in-progress: ${{ github.ref != 'refs/heads/main' }}")),
		Entry("an expression naming pull_request passes", 0, "rule=Q6 verdict=pass", sub("cancel-in-progress: false", "cancel-in-progress: ${{ github.event_name == 'pull_request' }}")),
		Entry("a pull_request not-equal expression fails the text rule", 1, "rule=Q6 verdict=fail", sub("cancel-in-progress: false", "cancel-in-progress: ${{ github.event_name != 'pull_request' }}")),
		Entry("pull_request inside a longer expression passes", 0, "rule=Q6 verdict=pass", sub("cancel-in-progress: false", "cancel-in-progress: ${{ github.event_name == 'pull_request' && github.ref != 'refs/heads/main' }}")),
		Entry("true on a workflow without a required check passes", 0, "rule=Q6 verdict=pass",
			ws(".github/workflows/o.yml", "name: o\non: push\npermissions:\n  contents: read\nconcurrency:\n  group: g\n  cancel-in-progress: true\njobs:\n  o:\n    name: optional thing\n    runs-on: ubuntu-latest\n    timeout-minutes: 5\n    steps:\n      - run: true\n")),
		Entry("true on a double-quoted required name fails", 1, "rule=Q6 verdict=fail", func(r string) {
			appendTo(r, "hack/ci-required.txt", "escape (admission)\n")
			write(r, ".github/workflows/e.yml", "name: e\non: push\npermissions:\n  contents: read\nconcurrency:\n  group: g\n  cancel-in-progress: true\njobs:\n  e:\n    name: \"escape (admission)\"\n    runs-on: ubuntu-latest\n    timeout-minutes: 5\n    steps:\n      - run: true\n")
		}),
		Entry("true on a single-quoted required name fails", 1, "rule=Q6 verdict=fail", func(r string) {
			appendTo(r, "hack/ci-required.txt", "escape (admission)\n")
			write(r, ".github/workflows/e.yml", "name: e\non: push\npermissions:\n  contents: read\nconcurrency:\n  group: g\n  cancel-in-progress: true\njobs:\n  e:\n    name: 'escape (admission)'\n    runs-on: ubuntu-latest\n    timeout-minutes: 5\n    steps:\n      - run: true\n")
		}),
	)

	DescribeTable("T1 automatic test retry",
		func(rc int, line string, m func(string)) { table(rc, line, m) },
		Entry("ginkgo flake attempts in a script fail", 1, "rule=T1 verdict=fail", ws("hack/go-test.sh", "go tool ginkgo --flake-attempts=3 ./...\n")),
		Entry("FlakeAttempts in Go code fails", 1, "rule=T1 verdict=fail", ws("internal/x/x_test.go", "var _ = It(\"x\", FlakeAttempts(2), func() {})\n")),
		Entry("a retry action in a workflow fails", 1, "rule=T1 verdict=fail", ci("      - uses: nick-fields/retry@"+pin+"\n")),
		Entry("Playwright retries above 0 fail", 1, "rule=T1 verdict=fail", ws("web/playwright.config.ts", "export default {\n  retries: process.env.CI ? 1 : 0,\n};\n")),
		Entry("Playwright retries 0 pass", 0, "rule=T1 verdict=pass", ws("web/playwright.config.ts", "export default {\n  retries: 0,\n};\n")),
		Entry("Playwright retries 0 with a trailing // comment and no comma pass", 0, "rule=T1 verdict=pass", ws("web/playwright.config.ts", "export default {\n  retries: 0 // none\n};\n")),
		Entry("Playwright retries inline in an object fail", 1, "rule=T1 verdict=fail", ws("web/playwright.config.ts", "export default { retries: 2 }\n")),
		Entry("Playwright retries inside projects fail", 1, "rule=T1 verdict=fail", ws("web/playwright.config.ts", "export default {\n  projects: [{ name: \"a\", retries: 2 }],\n};\n")),
		Entry("a .mts Playwright config fails", 1, "rule=T1 verdict=fail", ws("web/playwright.extra.config.mts", "export default { retries: 1 }\n")),
		Entry("a Playwright config outside web fails", 1, "rule=T1 verdict=fail", ws("apps/x/playwright.config.js", "export default { retries: 1 }\n")),
		Entry("test.describe.configure retries in a spec fail", 1, "rule=T1 verdict=fail", ws("web/e2e/a.spec.ts", "test.describe.configure({ retries: 2 })\n")),
		Entry("a commented-out retries passes", 0, "rule=T1 verdict=pass", ws("web/e2e/a.spec.ts", "// test.describe.configure({ retries: 2 })\n")),
		Entry("--retries=2 in package.json fails", 1, "rule=T1 verdict=fail", ws("web/package.json", "{\"scripts\":{\"e2e\":\"playwright test --retries=2\"}}\n")),
		Entry("--retries N in a workflow fails", 1, "rule=T1 verdict=fail", ci("      - run: pnpm exec playwright test --retries 3\n")),
		Entry("--retries=0 passes", 0, "rule=T1 verdict=pass", ci("      - run: pnpm exec playwright test --retries=0\n")),
		Entry("gotestsum --rerun-fails fails", 1, "rule=T1 verdict=fail", ws("hack/go-test.sh", "gotestsum --rerun-fails=2 ./...\n")),
		Entry("Vitest retry in a config fails", 1, "rule=T1 verdict=fail", ws("web/vitest.config.ts", "export default { test: { retry: 2 } }\n")),
		Entry("react-query retry in web/src passes", 0, "rule=T1 verdict=pass", ws("web/src/lib/query.ts", "export const q = { retry: 2, retry: (n) => n < 3 };\n")),
		Entry("download retries pass", 0, "rule=T1 verdict=pass", ws("hack/fetch.sh", "curl --retry 5 --retry-all-errors -fsSL x\napt-get -o Acquire::Retries=5 update\n")),
		Entry("Vitest per-test retry option fails", 1, "rule=T1 verdict=fail", ws("web/src/a.test.ts", "it(\"a\", { retry: 3 }, () => {})\n")),
		Entry("vitest --retry=2 in package.json fails", 1, "rule=T1 verdict=fail", ws("web/package.json", "{\"scripts\":{\"test\":\"vitest run --retry=2\"}}\n")),
		Entry("pnpm vitest run --retry 2 in a workflow fails", 1, "rule=T1 verdict=fail", ci("      - run: pnpm vitest run --retry 2\n")),
		Entry("retry false in a Vitest config passes", 0, "rule=T1 verdict=pass", ws("web/vitest.config.ts", "export default { test: { retry: false } }\n")),
		Entry("retry 0 in a Vitest config passes", 0, "rule=T1 verdict=pass", ws("web/vitest.config.ts", "export default { test: { retry: 0 } }\n")),
		Entry("retry false in a test helper passes", 0, "rule=T1 verdict=pass", ws("web/src/test-utils.tsx", "const c = { retry: false }\n")),
		Entry("retry false in a test file passes", 0, "rule=T1 verdict=pass", ws("web/src/a.test.tsx", "const c = { retry: false }\n")),
		Entry("FlakeAttempts set through a pointer in Go code fails", 1, "rule=T1 verdict=fail", ws("internal/x/x.go", "func f() {\n\t*cfg = types.SuiteConfig{FlakeAttempts: 2}\n}\n")),
		Entry("FlakeAttempts(1) passes", 0, "rule=T1 verdict=pass", ws("internal/x/x_test.go", "var _ = It(\"x\", FlakeAttempts(1), func() {})\n")),
		Entry("a Go string and a Go comment that name FlakeAttempts pass", 0, "rule=T1 verdict=pass", ws("internal/x/x.go", "var s = \"FlakeAttempts\"\n// FlakeAttempts(3) is banned\n")),
		Entry("a shell comment that names --rerun-fails passes", 0, "rule=T1 verdict=pass", ws("hack/go-test.sh", "go test ./... # never use --rerun-fails\n")),
		Entry("retries in an API client in web/src pass", 0, "rule=T1 verdict=pass", ws("web/src/lib/api.ts", "export const c = createClient({ retries: 3 })\n")),
		Entry("a quoted retries key fails", 1, "rule=T1 verdict=fail", ws("web/playwright.config.ts", "export default { \"retries\": 2 }\n")),
		Entry("a retries key with a space before the colon fails", 1, "rule=T1 verdict=fail", ws("web/playwright.config.ts", "export default { retries : 2 }\n")),
		Entry("playwright.config.cjs fails", 1, "rule=T1 verdict=fail", ws("web/playwright.config.cjs", "module.exports = { retries: 2 }\n")),
		Entry("playwright.config.cts fails", 1, "rule=T1 verdict=fail", ws("web/playwright.config.cts", "export default { retries: 2 }\n")),
		Entry("--retries with a workflow expression fails", 1, "rule=T1 verdict=fail", ci("      - run: pnpm exec playwright test --retries ${{ vars.N }}\n")),
		Entry("pip install --retries passes", 0, "rule=T1 verdict=pass", ws("hack/fetch.sh", "pip install --retries 5 x\noras pull --retries 3 y\n")),
		Entry("an extensionless script with a shell shebang fails", 1, "rule=T1 verdict=fail", ws("hack/runtests", "#!/usr/bin/env bash\ngotestsum --rerun-fails=2 ./...\n")),
		Entry("an extensionless file without a shebang is not read as a script", 0, "rule=T1 verdict=pass", ws("hack/notes", "gotestsum --rerun-fails=2 ./...\n")),
		Entry("a Tiltfile fails", 1, "rule=T1 verdict=fail", ws("Tiltfile", "local(\"go tool ginkgo --flake-attempts=2\")\n")),
		Entry("a Dockerfile fails", 1, "rule=T1 verdict=fail", ws("Dockerfile.test", "RUN gotestsum --rerun-fails=2 ./...\n")),
		Entry("ginkgo -flake-attempts 2 in a Makefile fails", 1, "rule=T1 verdict=fail", ws("Makefile", "test:\n\tginkgo -flake-attempts 2 ./...\n")),
		Entry("ginkgo -flake-attempts=3 in a workflow fails", 1, "rule=T1 verdict=fail", ci("      - run: ginkgo -flake-attempts=3 ./...\n")),
		Entry("go test -ginkgo.flake-attempts=3 fails", 1, "rule=T1 verdict=fail", ws("hack/go-test.sh", "go test ./... -ginkgo.flake-attempts=3\n")),
		Entry("go test --ginkgo.flake-attempts 2 fails", 1, "rule=T1 verdict=fail", ws("hack/go-test.sh", "go test ./... --ginkgo.flake-attempts 2\n")),
		Entry("--flake-attempts=1 passes", 0, "rule=T1 verdict=pass", ws("hack/go-test.sh", "go tool ginkgo --flake-attempts=1 ./...\n")),
		Entry("a # inside a quoted string does not hide a retry", 1, "rule=T1 verdict=fail", ci("      - run: echo \"step #1\" && npx playwright test --retries 2\n")),
		Entry("the word in docs is ignored", 0, "rule=T1 verdict=pass", ws("docs/x.md", "no flake-attempts please\n")),
		Entry("testdata is ignored", 0, "rule=T1 verdict=pass", ws("hack/testdata/x.sh", "gotestsum --rerun-fails=2\n")),
		Entry("the port's own source holds the patterns as text and is not scanned", 0, "rule=T1 verdict=pass", ws("hack/cmd/cirules/x.go", "var re = `FlakeAttempts\\(`\nvar s = FlakeAttempts(3)\n")),
		Entry("git mode sees a tracked file", 1, "rule=T1 verdict=fail", func(r string) {
			write(r, "hack/go-test.sh", "gotestsum --rerun-fails=2 ./...\n")
			gitInit(r)
		}),
		Entry("git mode sees an untracked file", 1, "rule=T1 verdict=fail", func(r string) {
			gitInit(r)
			write(r, "hack/new.sh", "gotestsum --rerun-fails=2 ./...\n")
		}),
		Entry("git mode ignores a git-ignored file", 0, "rule=T1 verdict=pass", func(r string) {
			write(r, ".gitignore", "build/\n")
			gitInit(r)
			write(r, "build/x.sh", "gotestsum --rerun-fails=2\n")
		}),
	)

	It("T1 names file:line and the line, and cuts the detail at 400 characters", func() {
		r := check(ws("hack/go-test.sh", "ok\ngotestsum --rerun-fails=2 ./...\n"))
		Expect(r.stdout).To(ContainSubstring(`rule=T1 verdict=fail detail="automatic test retry (rule T1; file:line): hack/go-test.sh:2: gotestsum --rerun-fails=2 ./...  "`))
		r = check(ws("hack/go-test.sh", strings.Repeat("gotestsum --rerun-fails=2 ./...\n", 40)))
		var detail string
		for _, l := range strings.Split(r.stdout, "\n") {
			if strings.HasPrefix(l, "rule=T1 ") {
				detail = strings.TrimSuffix(strings.TrimPrefix(l, `rule=T1 verdict=fail detail="automatic test retry (rule T1; file:line): `), `"`)
			}
		}
		Expect(len(detail)).To(Equal(400)) // bytes, as `cut -c1-400` in the C locale
	})

	It("T1 cuts the detail at 400 bytes, not characters, when the lines hold non-ASCII text", func() {
		r := check(ws("hack/go-test.sh", strings.Repeat("gotestsum --rerun-fails=2 ./... # é\n", 30)))
		var detail string
		for _, l := range strings.Split(r.stdout, "\n") {
			if strings.HasPrefix(l, "rule=T1 ") {
				detail = strings.TrimSuffix(strings.TrimPrefix(l, `rule=T1 verdict=fail detail="automatic test retry (rule T1; file:line): `), `"`)
			}
		}
		Expect(len(detail)).To(Equal(400))
	})

	DescribeTable("T2 flaky-test waivers",
		func(rc int, line string, m func(string)) { table(rc, line, m) },
		Entry("a waiver in its date passes", 0, "rule=T2 verdict=pass", ws("internal/x/x_test.go", "// flaky-waiver: #123 until 2999-01-01\n")),
		Entry("a waiver on its last day passes", 0, "rule=T2 verdict=pass", ws("internal/x/x_test.go", "// flaky-waiver: #123 until 2026-12-14\n")),
		Entry("a waiver past its date fails", 1, "rule=T2 verdict=fail", ws("internal/x/x_test.go", "// flaky-waiver: #123 until 2000-01-01\n")),
		Entry("a waiver without a date fails", 1, "rule=T2 verdict=fail", ws("internal/x/x_test.go", "// flaky-waiver: #123\n")),
		Entry("a waiver without an issue fails", 1, "rule=T2 verdict=fail", ws("internal/x/x_test.go", "// flaky-waiver: until 2999-01-01\n")),
		Entry("git mode sees an expired waiver in an untracked file", 1, "rule=T2 verdict=fail", func(r string) {
			gitInit(r)
			write(r, "internal/x/x_test.go", "// flaky-waiver: #123 until 2000-01-01\n")
		}),
	)

	It("T2 names the file and the reason", func() {
		r := check(ws("internal/x/x_test.go", "// flaky-waiver: #123 until 2000-01-01\n// flaky-waiver: #5\n"))
		Expect(r.stdout).To(ContainSubstring(`rule=T2 verdict=fail detail="internal/x/x_test.go: waiver for #123 expired 2000-01-01 internal/x/x_test.go: malformed waiver (want: flaky-waiver: #<issue> until <YYYY-MM-DD>)"`))
	})

	DescribeTable("T7 a timeout on every workflow job",
		func(rc int, line string, m func(string)) { table(rc, line, m) },
		Entry("a job without timeout-minutes fails", 1, "rule=T7 verdict=fail", sub("    timeout-minutes: 5\n    steps:\n      - run: true\n", "    steps:\n      - run: true\n")),
		Entry("a job without one in another workflow fails", 1, "rule=T7 verdict=fail", other("name: x\non: push\npermissions: {}\njobs:\n  a:\n    runs-on: ubuntu-latest\n")),
		Entry("a reusable-workflow job needs none", 0, "rule=T7 verdict=pass", other("name: x\non: push\npermissions: {}\njobs:\n  a:\n    uses: ./.github/workflows/y.yml\n")),
		Entry("another runner-lint finding does not fail T7", 0, "rule=T7 verdict=pass", sub("runs-on: ubuntu-latest\n    timeout-minutes: 5\n    steps:\n      - uses:", "runs-on: self-hosted\n    timeout-minutes: 5\n    steps:\n      - uses:")),
	)

	It("the source of this tool is not scanned by T2 and T11 either", func() {
		r := check(ws("hack/cmd/cirules/x_test.go", "// flaky-waiver: #1\nEventually(f).WithTimeout(10 * time.Second)\n"))
		Expect(r.rc).To(Equal(0), r.all())
		Expect(r.stdout).To(ContainSubstring("rule=T2 verdict=pass detail="))
		Expect(r.stdout).To(ContainSubstring("rule=T11 verdict=pass detail="))
	})

	It("a script outside hack/cmd/cirules/ that is named like the tool is scanned: the exclusion is the directory, not a file name", func() {
		r := check(ws("hack/cirules.sh", "go tool ginkgo --flake-attempts=3 ./...\n"))
		Expect(r.rc).To(Equal(1), r.all())
		Expect(r.stdout).To(ContainSubstring("rule=T1 verdict=fail"))
	})

	DescribeTable("T11 Eventually windows",
		func(rc int, line string, m func(string)) { table(rc, line, m) },
		Entry("a planted unscaled window fails", 1, "rule=T11 verdict=fail", ws("internal/x/x_test.go", "Eventually(f).WithTimeout(10 * time.Second).Should(BeTrue())\n")),
		Entry("an unscaled window on a continuation line fails", 1, "rule=T11 verdict=fail", ws("internal/x/x_test.go", "Eventually(f).\n\tWithPolling(time.Second).Should(Succeed())\n}).WithTimeout(5 * time.Second)\n")),
		Entry("a positional string window fails", 1, "rule=T11 verdict=fail", ws("internal/x/x_test.go", "Eventually(f, \"5s\").Should(BeTrue())\n")),
		Entry("a window in racescale.D passes", 0, "rule=T11 verdict=pass", ws("internal/x/x_test.go", "Eventually(f).WithTimeout(racescale.D(10 * time.Second)).Should(BeTrue())\n")),
		Entry("a t11-ok comment passes", 0, "rule=T11 verdict=pass", ws("internal/x/x_test.go", "Eventually(f).WithTimeout(time.Second).Should(BeTrue()) // t11-ok: the time is the subject\n")),
		Entry("a Consistently window passes", 0, "rule=T11 verdict=pass", ws("internal/x/x_test.go", "Consistently(f).WithTimeout(time.Second).Should(BeZero())\n")),
		Entry("a window in a file that is not a test passes", 0, "rule=T11 verdict=pass", ws("internal/x/x.go", "Eventually(f).WithTimeout(10 * time.Second)\n")),
		Entry("a file in the baseline passes", 0, "rule=T11 verdict=pass", func(r string) {
			write(r, "internal/x/x_test.go", "Eventually(f).WithTimeout(10 * time.Second)\n")
			write(r, "hack/ci-rules-t11-baseline.txt", "internal/x/x_test.go\n")
		}),
		Entry("a positional window on the closing line fails", 1, "rule=T11 verdict=fail", ws("internal/x/x_test.go", "Eventually(func() bool {\n\treturn true\n}, 20*time.Second).Should(BeTrue())\n")),
		Entry("a polling interval alone is not a window", 0, "rule=T11 verdict=pass", ws("internal/x/x_test.go", "Eventually(f).WithPolling(100*time.Millisecond).Should(BeTrue())\n")),
		Entry("a context deadline is not an Eventually window", 0, "rule=T11 verdict=pass", ws("internal/x/x_test.go", "ctx, cancel := context.WithTimeout(ctx, 10*time.Second)\n")),
	)

	It("T11 names file:line of the first window of each file, and counts the baseline", func() {
		r := check(func(root string) {
			write(root, "internal/x/x_test.go", "package x\nEventually(f).WithTimeout(10 * time.Second)\nEventually(g, \"5s\")\n")
			write(root, "internal/y/y_test.go", "Eventually(f).WithTimeout(10 * time.Second)\n")
			write(root, "hack/ci-rules-t11-baseline.txt", "internal/y/y_test.go\n")
		})
		Expect(r.stdout).To(ContainSubstring(`rule=T11 verdict=fail detail="Eventually window not in racescale.D (rule T11; file:line): internal/x/x_test.go:2"`))
		r = check(func(root string) {
			write(root, "internal/y/y_test.go", "Eventually(f).WithTimeout(10 * time.Second)\n")
			write(root, "hack/ci-rules-t11-baseline.txt", "internal/y/y_test.go\n")
		})
		Expect(r.stdout).To(ContainSubstring(`(1 files still in hack/ci-rules-t11-baseline.txt)`))
	})

	It("the repository itself passes", func() {
		root, err := findRoot()
		Expect(err).NotTo(HaveOccurred())
		r := capture(func(o, e *bytes.Buffer) int { return ciRulesCheck(root, "2026-12-14", o, e) })
		Expect(r.rc).To(Equal(0), r.all())
		Expect(strings.Count(r.stdout, "\nrule=") + 1).To(Equal(9))
	})
})
