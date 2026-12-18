// SPDX-License-Identifier: Apache-2.0

package main

import (
	"path/filepath"
	"sort"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// The example change sets of the old hack/paths-test.sh section 4 (#1690), run through `ci` and `e2e`
// over the real hack/paths.rules and the real `go list` build graphs of this checkout (the specs of
// main_test.go use a frozen copy of the rules, so a change of the real rules is not seen there).
var _ = Describe("the rules of this repository", func() {
	root, err := filepath.Abs("../../..")
	if err != nil {
		panic(err)
	}
	everything := "chart chartsmoke escape harnesses fuzz generate go opencodeplugin scripts shell tidy vuln web"

	// dirs: the build graphs, from `go list`, once for all examples (as the old test did for harnesses).
	var env map[string]string
	BeforeEach(func() {
		if env != nil {
			return
		}
		env = map[string]string{}
		for flag, name := range map[string]string{"--harnesses-dirs": "CI_CHANGES_HARNESSES_DIRS", "--chartsmoke-dirs": "CI_CHANGES_CHARTSMOKE_DIRS"} {
			a, out := newApp(map[string]string{}, "", execRunner{})
			Expect(run([]string{"--root", root, "ci", flag}, a)).To(Equal(0))
			env[name] = strings.TrimRight(out.String(), "\n")
		}
	})

	jobsFor := func(paths ...string) string {
		a, out := newApp(env, strings.Join(paths, "\n")+"\n", execRunner{})
		Expect(run([]string{"--root", root, "ci", "--stdin"}, a)).To(Equal(0))
		var jobs []string
		for _, l := range strings.Split(out.String(), "\n") {
			if j, ok := strings.CutSuffix(l, "=true"); ok {
				jobs = append(jobs, j)
			}
		}
		sort.Strings(jobs)
		return strings.Join(jobs, " ")
	}
	e2eFor := func(paths ...string) int {
		a, _ := newApp(env, strings.Join(paths, "\n")+"\n", execRunner{})
		return run([]string{"--root", root, "e2e", "--stdin"}, a)
	}

	DescribeTable("a change set turns on exactly these jobs, and the kind e2e as stated (exit 0: needed, 1: not)",
		func(jobs string, e2e int, paths ...string) {
			want := strings.Fields(jobs)
			sort.Strings(want)
			Expect(jobsFor(paths...)).To(Equal(strings.Join(want, " ")))
			Expect(e2eFor(paths...)).To(Equal(e2e))
		},
		Entry("one hack script", "scripts shell", 1, "hack/board.sh"),
		Entry("a workflow other than ci.yml", "scripts shell", 1, ".github/workflows/secrets.yml"),
		Entry("the cached download runs the chart job, which fetches promtool with it (#1878)", "chart scripts shell", 1, ".github/actions/fetch-pinned/action.yml"),
		Entry("the download helper runs the chart job, which fetches promtool with it (#1878)", "chart scripts shell", 0, "hack/fetch-pinned.sh"),
		Entry("the Go lint wrapper, a script the Go jobs run", "go scripts shell", 1, "hack/golangci-lint.sh"),
		Entry("the loader of versions.env is read by a Go spec of depcheck (#1698)", "go scripts shell", 0, "hack/versions-env.sh"),
		Entry("e2e driver script", "go scripts shell", 0, "test/e2e/run.sh"),
		Entry("a chart template", "chart chartsmoke escape go scripts", 0, "charts/koinon/templates/api.yaml"),
		Entry("the probe values tool runs the chart check", "chart go scripts tidy", 1, "hack/cmd/probevalues/main.go"),
		Entry("the gateway lease constants run the chart check", "chart chartsmoke go harnesses scripts tidy", 0, "internal/gateway/staterev/probes.go"),
		Entry("the Playwright image pin alone runs web-e2e (#1399)", "go scripts web", 1, "hack/playwright-image.env"),
		Entry("a web source file", "web", 1, "web/src/app.ts"),
		Entry("a Go test file of the reconciler", "go scripts tidy", 1, "internal/reconciler/reconcile_test.go"),
		Entry("the rules themselves", everything, 1, "hack/paths.rules"),
		Entry("go.mod runs govulncheck", everything, 0, "go.mod"),
		Entry("a Go file alone does not run govulncheck", "chartsmoke go scripts tidy", 0, "internal/reconciler/reconcile.go"),
		Entry("documentation", "", 1, "docs/design.md"),
		Entry("a change detection test", "scripts shell", 1, "hack/changes-e2e-test.sh"),
		Entry("the Go change detection runs everything (CI plumbing)", everything, 1, "hack/cmd/changes/e2edecide.go"),
		Entry("the rules reader runs everything (CI plumbing)", everything, 1, "hack/internal/pathrules/pathrules.go"),
		Entry("another hack Go tool", "go scripts tidy", 1, "hack/cmd/dashboardmetrics/main.go"),
		Entry("the CI documentation, an input of script checks", "scripts", 1, "docs/dev/ci.md"),
		Entry("the local gate tool, a Go tool of hack/", "go scripts tidy", 1, "hack/cmd/gates/lane.go"),
	)

	// #1701: the steps of the scripts job that a pull request runs, over the real rules, on fixture diffs.
	Describe("the script steps a change selects", func() {
		stepsFor := func(args []string, paths ...string) []string {
			a, out := newApp(env, strings.Join(paths, "\n")+"\n", execRunner{})
			Expect(run(append([]string{"--root", root, "scripts"}, args...), a)).To(Equal(0))
			list, ok := strings.CutPrefix(strings.TrimSpace(out.String()), "scripts_steps=,")
			Expect(ok).To(BeTrue(), out.String())
			return strings.Split(strings.TrimSuffix(list, ","), ",")
		}
		var full []string
		BeforeEach(func() { full = stepsFor(nil) })

		It("lists every step with no base: the merge queue and a push to main", func() {
			Expect(len(full)).To(BeNumerically(">=", 70))
			Expect(full).To(ContainElements("hack/ci-changes-test.sh", "hack/lane-gates-test.sh", "hack/go-test-test.sh", "go tool cirules runner-lint"))
		})

		It("selects a subset of the full set on a pull request, and the step of a hit input", func() {
			got := stepsFor([]string{"--stdin"}, "hack/board.sh")
			Expect(got).To(ContainElements("hack/board-test.sh", "hack/e2e-commands-check.sh")) // its own test, and a guard
			Expect(got).NotTo(ContainElements("hack/go-test-test.sh", "hack/ci-changes-test.sh", "hack/lane-gates-test.sh"))
			Expect(full).To(ContainElements(got))
			Expect(len(got)).To(BeNumerically("<", len(full)/2))
		})

		It("selects a slow step that a script-skip line names, by its inputs", func() {
			Expect(stepsFor([]string{"--stdin"}, "hack/testverdict/verdict.go")).To(ContainElement("hack/go-test-test.sh"))
			Expect(stepsFor([]string{"--stdin"}, "hack/board.sh")).NotTo(ContainElement("hack/go-test-test.sh"))
		})

		It("selects only the guards for a change that no step reads", func() {
			got := stepsFor([]string{"--stdin"}, "docs/adr/0001-x.md")
			Expect(full).To(ContainElements(got))
			Expect(got).NotTo(ContainElements("hack/go-test-test.sh", "hack/board-test.sh"))
		})

		DescribeTable("selects every step for a change to the selection itself",
			func(path string) { Expect(stepsFor([]string{"--stdin"}, "hack/board.sh", path)).To(Equal(full)) },
			Entry("the rules", "hack/paths.rules"),
			Entry("the change detection", "hack/cmd/changes/scripts.go"),
			Entry("the rules reader", "hack/internal/pathrules/pathrules.go"),
			Entry("the workflow", ".github/workflows/ci.yml"),
			Entry("another workflow: the pull request may merge with --break-glass and skip the queue", ".github/workflows/e2e-kind.yml"),
		)
	})
})
