// SPDX-License-Identifier: Apache-2.0

package pathrules

import (
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/testing/gitenv"
)

// The checks of the old hack/paths-test.sh sections 2, 3, 3b and 3c and its `vuln` and `fuzz` rule cases
// (#1690): the rules file of this repository against ci.yml, the Makefile and the scripts it names. Section 1
// (a bad rules file is an error) is the "rejects a bad file" table in pathrules_test.go; section 4 (example
// change sets) is hack/cmd/changes/repo_test.go.
var _ = Describe("the rules file of this repository", func() {
	var (
		r  *Rules
		ci string // .github/workflows/ci.yml
	)

	BeforeEach(func() {
		wd, err := os.Getwd()
		Expect(err).NotTo(HaveOccurred())
		Expect(os.Chdir(filepath.Join(wd, "..", "..", ".."))).To(Succeed()) // the repository root: ScriptRefs and the input checks read paths from it
		DeferCleanup(os.Chdir, wd)
		r, err = Load("hack/paths.rules")
		Expect(err).NotTo(HaveOccurred())
		b, err := os.ReadFile(".github/workflows/ci.yml")
		Expect(err).NotTo(HaveOccurred())
		ci = string(b)
	})

	// section returns the lines of ci.yml from the line that starts with from up to the next job header.
	section := func(from string) string {
		jobHeader := regexp.MustCompile(`^  [a-z][a-z-]*:$`)
		var out []string
		in := false
		for _, l := range strings.Split(ci, "\n") {
			if !in && strings.HasPrefix(l, from) {
				in = true
			} else if in && jobHeader.MatchString(l) {
				break
			}
			if in {
				out = append(out, l)
			}
		}
		return strings.Join(out, "\n")
	}

	// Section 2.
	Describe("the jobs", func() {
		It("are the path outputs of the changes job of ci.yml", func() {
			out := regexp.MustCompile(`(?m)^      ([a-z]+): \$\{\{ steps\.paths\.outputs\.([a-z]+) \}\}$`)
			var have []string
			for _, m := range out.FindAllStringSubmatch(section("  changes:"), -1) {
				if m[1] == m[2] {
					have = append(have, m[1])
				}
			}
			want := r.Jobs()
			sort.Strings(have)
			sort.Strings(want)
			Expect(have).To(Equal(want), "jobs in hack/paths.rules against the paths outputs of ci.yml")
		})

		It("each have a lane line (`gates lane` would report it as not run)", func() {
			for _, j := range r.Jobs() {
				Expect(r.Raw("lane", j)).NotTo(BeEmpty(), "job %s has no lane line", j)
			}
		})
	})

	// Section 3.
	Describe("the script steps of ci.yml", func() {
		listed := func() (checks, skips []string) {
			for _, c := range r.ScriptChecks() {
				checks = append(checks, StepKey(c.Command))
			}
			for _, c := range r.ScriptSkips() {
				skips = append(skips, StepKey(c.Command))
			}
			return checks, skips
		}

		It("are each a script-check or a script-skip line", func() {
			checks, skips := listed()
			in := map[string]bool{}
			for _, s := range append(append([]string{}, checks...), skips...) {
				in[s] = true
			}
			runStep := regexp.MustCompile(`(?m)^ +(?:- )?run: (hack/[A-Za-z0-9_./-]+)(?: [^$"\n]*)?$`)
			blockLine := regexp.MustCompile(`(?m)^ {10,}(hack/[A-Za-z0-9_./-]+\.sh)(?: .*)?$`)              // also the lines of a `run: |` block
			goToolStep := regexp.MustCompile(`(?m)^ +(?:- )?run: (go tool [a-z0-9-]+ [a-z0-9-]+)(?: .*)?$`) // a one-line ported check
			steps := map[string]bool{}
			for _, sec := range []string{section("  quick-checks:"), section("  scripts:")} {
				for _, m := range runStep.FindAllStringSubmatch(sec, -1) {
					steps[m[1]] = true
				}
				for _, m := range blockLine.FindAllStringSubmatch(sec, -1) {
					steps[m[1]] = true
				}
				for _, m := range goToolStep.FindAllStringSubmatch(sec, -1) {
					steps[m[1]] = true
				}
			}
			Expect(len(steps)).To(BeNumerically(">=", 30), "the parser found too few script steps in ci.yml (it is stale)")
			for st := range steps {
				Expect(in).To(HaveKey(st), "ci.yml runs %s; add it to hack/paths.rules as script-check or script-skip", st)
			}
		})

		It("every listed script is an executable file", func() {
			checks, skips := listed()
			for _, c := range append(checks, skips...) {
				if strings.HasPrefix(c, "go tool ") { // a ported check (ADR 0118): the tool is in go.mod and `go tool` checks it
					continue
				}
				st, err := os.Stat(c)
				Expect(err).NotTo(HaveOccurred(), "script-check/script-skip names %s", c)
				Expect(st.Mode().IsRegular() && st.Mode()&0o111 != 0).To(BeTrue(), "%s is not an executable file", c)
			}
		})

		It("is in the checks or in the skips, not both", func() {
			checks, skips := listed()
			for _, s := range skips {
				Expect(checks).NotTo(ContainElement(s), "%s is in both script-check and script-skip", s)
			}
		})
	})

	// Section 3b. A script-skip line is selected in CI like a script-check line (#1701), so it names its inputs too.
	Describe("each script-check and script-skip line", func() {
		lines := func() []ScriptCheck { return append(r.ScriptChecks(), r.ScriptSkips()...) }

		It("names its inputs (#990, #1701): the local gate (a script-check line) and the scripts job of CI (both) run a step only when one of them changed", func() {
			for _, c := range lines() {
				Expect(c.Inputs).NotTo(BeElementOf("-", ""), "script line has no inputs= annotation: %s", c.Command)
			}
		})

		It("names inputs that exist, its own script among them, and every repository path its script names", func() {
			for _, c := range lines() {
				if c.Inputs == "guard" {
					continue
				}
				f := strings.Fields(c.Command)
				sc := f[0]
				for _, i := range strings.Split(c.Inputs, ",") {
					_, err := os.Stat(i)
					Expect(err).NotTo(HaveOccurred(), "script-check %s: input %s does not exist", sc, i)
				}
				if sc == "go" && len(f) >= 3 && f[1] == "tool" { // no script of its own, none to read for names: the source of the tool is the input
					Expect(InputsHit(c.Inputs, "hack/cmd/"+f[2]+"/x.go")).To(BeTrue(), "script-check go tool %s: hack/cmd/%s/ is not among its inputs", f[2], f[2])
					continue
				}
				Expect(InputsHit(c.Inputs, sc)).To(BeTrue(), "script-check %s: its own script is not among its inputs", sc)
				// Tripwire: a repository path the script names (a file it sources or reads) must be an input, or a
				// change to it would not select the check. Names built from variables are invisible here: add them by hand.
				refs, err := ScriptRefs(sc)
				Expect(err).NotTo(HaveOccurred())
				for _, ref := range refs {
					Expect(InputsHit(c.Inputs, ref)).To(BeTrue(), "script-check %s names %s, which is not in its inputs (add it, or mark the line inputs=guard)", sc, ref)
				}
			}
		})

		// Second-hand reads (#1701). The tripwire above sees only the paths a script names itself. A script also reads
		// what the scripts it runs read: the libraries they source (transitively), the Go tools they run (`go tool
		// <name>` builds the packages the tool imports), what those libraries name, and the data files that a script it
		// only runs names (not its docs or sibling scripts). So for a line's script and for every hack/*.sh or
		// hack/lib/*.sh file it names, the inputs must hold the libraries it sources, their own names, the data files of
		// the scripts it runs, and the build graph of every `go tool` it runs. (Following every name transitively would
		// pull in the whole of hack/: the scripts name each other in comments, usage lines and example lists.)
		It("names what the scripts it runs source, and the packages of the Go tools they run", func() {
			out, err := exec.Command("go", "list", "-m").Output()
			Expect(err).NotTo(HaveOccurred())
			mod := strings.TrimSpace(string(out)) + "/"
			shScript := regexp.MustCompile(`^hack/(lib/)?[^/]+\.sh$`)
			goTool := regexp.MustCompile(`\bgo tool ([a-z0-9]+)`)
			sourceLine := regexp.MustCompile(`(?m)^[ \t]*(?:\.|source)[ \t]+(.+)$`)
			word := regexp.MustCompile(`[A-Za-z0-9_.@+/-]+`)
			read := func(file string) string {
				b, err := os.ReadFile(file)
				Expect(err).NotTo(HaveOccurred())
				return string(b)
			}
			// sourced: the hack scripts that file sources, as `. "$here/lib/x.sh"` or `source x.sh`: a word of the line
			// is tried by ResolveRef (whole and by each tail after a slash, from the root and the script's directory).
			sourced := func(file string) []string {
				var out []string
				for _, m := range sourceLine.FindAllStringSubmatch(read(file), -1) {
					for _, w := range word.FindAllString(m[1], -1) {
						hit, ok := ResolveRef(strings.TrimPrefix(w, "./"), path.Dir(file), func(p string) bool {
							st, err := os.Stat(p)
							return err == nil && st.Mode().IsRegular() && shScript.MatchString(p)
						})
						if ok {
							out = append(out, hit)
						}
					}
				}
				return out
			}
			graph := map[string][]string{} // tool -> the directories of this module it builds
			toolDirs := func(tool string) []string {
				if d, ok := graph[tool]; ok {
					return d
				}
				graph[tool] = nil
				if _, err := os.Stat("hack/cmd/" + tool); err != nil { // not a tool of this repository (`go tool cover`)
					return nil
				}
				out, err := exec.Command("go", "list", "-deps", "-f", "{{if not .Standard}}{{.ImportPath}}{{end}}", "./hack/cmd/"+tool).Output()
				Expect(err).NotTo(HaveOccurred(), "go list for go tool %s", tool)
				for _, pkg := range strings.Fields(string(out)) {
					if dir, ok := strings.CutPrefix(pkg, mod); ok {
						graph[tool] = append(graph[tool], dir)
					}
				}
				return graph[tool]
			}
			var problems []string
			n := 0
			for _, c := range lines() {
				f := strings.Fields(c.Command)
				if c.Inputs == "guard" || len(f) == 0 {
					continue
				}
				need := func(p, why string) {
					if !InputsHit(c.Inputs, p) {
						problems = append(problems, fmt.Sprintf("%s: add %s (%s)", StepKey(c.Command), p, why))
					}
				}
				needDir := func(d, why string) { // a package directory: the input is the directory
					if !InputsHit(c.Inputs, d+"/x.go") {
						problems = append(problems, fmt.Sprintf("%s: add %s/ (%s)", StepKey(c.Command), d, why))
					}
				}
				tools := map[string]string{} // tool -> the file that runs it
				var files []string           // the scripts to look at: the line's own, and those it names
				if f[0] == "go" && len(f) >= 3 && f[1] == "tool" {
					tools[f[2]] = c.Command
				} else {
					files = append(files, f[0])
					refs, err := ScriptRefs(f[0])
					Expect(err).NotTo(HaveOccurred())
					for _, ref := range refs {
						if shScript.MatchString(ref) {
							files = append(files, ref)
							// A script that is only run (not sourced) reads its own files: one level, not transitive. The
							// docs and the sibling scripts it names in comments and usage lines are noise; the data files
							// (tables, Dockerfiles, charts, tool sources) are real reads.
							named, err := ScriptRefs(ref)
							Expect(err).NotTo(HaveOccurred())
							for _, n := range named {
								if strings.HasSuffix(n, ".md") || (strings.HasPrefix(n, "hack/") && strings.HasSuffix(n, ".sh")) {
									continue
								}
								need(n, "named by "+ref+", run by "+f[0])
							}
						}
					}
				}
				seen := map[string]bool{}
				for len(files) > 0 {
					file := files[0]
					files = files[1:]
					if seen[file] {
						continue
					}
					seen[file] = true
					for _, m := range goTool.FindAllStringSubmatch(read(file), -1) {
						if _, ok := tools[m[1]]; !ok {
							tools[m[1]] = file
						}
					}
					for _, lib := range sourced(file) {
						need(lib, "sourced by "+file)
						refs, err := ScriptRefs(lib) // what the library names: the files it reads
						Expect(err).NotTo(HaveOccurred())
						for _, ref := range refs {
							if !shScript.MatchString(ref) { // a library names scripts in its comments and usage lines
								need(ref, "named by "+lib+", sourced by "+file)
							}
						}
						files = append(files, lib) // its own sources and go tools; its names are not followed
					}
				}
				for tool, by := range tools {
					dirs := toolDirs(tool)
					if len(dirs) == 0 {
						continue
					}
					n++
					needDir("hack/cmd/"+tool, "go tool "+tool+", run by "+by)
					for _, d := range dirs {
						needDir(d, "built by go tool "+tool+", run by "+by)
					}
				}
			}
			Expect(n).To(BeNumerically(">", 0), "no go tool checked: the parser is stale")
			sort.Strings(problems)
			Expect(problems).To(BeEmpty(), "inputs missing from hack/paths.rules:\n%s", strings.Join(problems, "\n"))
		})

		It("names every Dockerfile that the Dockerfile lint reads, so a new one in a new directory fails here and not in the merge queue", func(ctx SpecContext) {
			var in string
			for _, c := range lines() {
				if StepKey(c.Command) == "go tool cirules dockerfile-lint" {
					in = c.Inputs
				}
			}
			Expect(in).NotTo(BeEmpty())
			// The same pathspec as hack/dockerfile-lint.sh and `cirules dockerfile-lint`.
			out, err := gitenv.Command(ctx, GinkgoT().TempDir(), ".", "ls-files", "--", "*Dockerfile", "*Dockerfile.*", "*.Dockerfile", ":!:hack/testdata/*").Output()
			Expect(err).NotTo(HaveOccurred())
			files := strings.Fields(string(out))
			Expect(files).NotTo(BeEmpty())
			for _, f := range files {
				Expect(InputsHit(in, f)).To(BeTrue(), "the Dockerfile lint reads %s, which is not among its inputs (add its directory to the three Dockerfile-lint lines)", f)
			}
		})

		It("is selected by a change of the preflight code, through a line that is not a guard (a change that selects nothing is a green gate with no check behind it)", func() {
			n := 0
			for _, c := range r.ScriptChecks() {
				if c.Inputs != "guard" && InputsHit(c.Inputs, "hack/cmd/gates/preflight.go") {
					n++
				}
			}
			Expect(n).To(BeNumerically(">=", 1))
		})

		It("selects the paths rules test (hack/paths-rules-test.sh, the old paths-test.sh) for a change of any hack script, of ci.yml, the Makefile and docs/dev/ci.md", func() {
			for _, changed := range []string{"hack/board.sh", ".github/workflows/ci.yml", "Makefile", "docs/dev/ci.md", "hack/paths.rules", "hack/internal/pathrules/pathrules.go", "hack/cmd/changes/ci.go"} {
				hit := false
				for _, c := range r.ScriptChecks() {
					if strings.HasPrefix(c.Command, "hack/paths-rules-test.sh") && InputsHit(c.Inputs, changed) {
						hit = true
					}
				}
				Expect(hit).To(BeTrue(), "a change to %s does not select hack/paths-rules-test.sh", changed)
			}
		})

		It("selects the agentsmd lint for a docs-only change, and ci.yml runs it in the always-on quick checks job (issue 1045)", func() {
			var line string
			for _, c := range r.ScriptChecks() {
				if strings.HasPrefix(c.Command, "hack/agentsmd-lint.sh") {
					line = c.Inputs
				}
			}
			Expect(line).NotTo(BeEmpty())
			Expect(InputsHit(line, "docs/maintainers/agent-workflow.md")).To(BeTrue(), "inputs=%s", line)
			Expect(section("  quick-checks:")).To(ContainSubstring("run: hack/agentsmd-lint.sh"))
		})
	})

	// #1701: on a pull request the scripts job runs the steps whose inputs a change hits.
	Describe("the scripts job of ci.yml", func() {
		var steps []string // one text per step
		BeforeEach(func() {
			steps = nil
			var cur []string
			for _, l := range strings.Split(section("  scripts:"), "\n") {
				if strings.HasPrefix(l, "      - ") && len(cur) > 0 {
					steps = append(steps, strings.Join(cur, "\n"))
					cur = nil
				}
				if strings.HasPrefix(l, "      - ") || len(cur) > 0 {
					cur = append(cur, l)
				}
			}
			if len(cur) > 0 {
				steps = append(steps, strings.Join(cur, "\n"))
			}
		})

		guard := regexp.MustCompile(`(?m)^ +(?:- )?if: contains\(steps\.select\.outputs\.run, ',(.+),'\)$`)
		command := regexp.MustCompile(`(?m)^ +(?:- )?run: (go tool [a-z0-9-]+ [a-z0-9-]+|hack/[A-Za-z0-9_./-]+)|^ {10,}(hack/[A-Za-z0-9_./-]+\.sh)`)
		always := func(step string) bool { // the steps that run whatever is selected
			return strings.Contains(step, "uses: actions/checkout") || strings.Contains(step, "./.github/actions/setup-go-cache") || strings.Contains(step, "id: select")
		}

		It("has a guard on every step except the setup and the selection, and the guard names a key of the script lines", func() {
			keys := map[string]bool{}
			for _, k := range r.ScriptSteps(nil, ScriptStepOptions{}) {
				keys[k] = true
			}
			Expect(len(steps)).To(BeNumerically(">=", 70), "the parser found too few steps in the scripts job (it is stale)")
			guarded := 0
			// A step that runs a script with a line of its own has that line's key. A setup step (the hadolint install)
			// runs no such script: it has the key of the next step that does, the step it serves.
			scriptKey := func(st string) string {
				if c := command.FindStringSubmatch(st); c != nil && keys[StepKey(c[1]+c[2])] {
					return StepKey(c[1] + c[2])
				}
				return ""
			}
			for i, st := range steps {
				if always(st) {
					continue
				}
				m := guard.FindStringSubmatch(st)
				Expect(m).NotTo(BeNil(), "a step of the scripts job has no `if: contains(steps.select.outputs.run, ',<key>,')`:\n%s", st)
				Expect(keys).To(HaveKey(m[1]), "the guard names %q, which is no key of a script-check or script-skip line", m[1])
				want := scriptKey(st)
				for j := i + 1; want == "" && j < len(steps); j++ {
					want = scriptKey(steps[j])
				}
				Expect(want).NotTo(BeEmpty(), "no step after this one runs a listed script, so it serves none:\n%s", st)
				Expect(m[1]).To(Equal(want), "the guard names %s, but the step (or the next step that runs a listed script) has the key %s:\n%s", m[1], want, st)
				guarded++
			}
			Expect(guarded).To(BeNumerically(">=", 70))
		})

		It("selects every script step when the rules change (a change of the selection is tested by all of them) and when .github/ changes (such a pull request may merge with --break-glass and skip the merge queue)", func() {
			full := r.ScriptSteps(nil, ScriptStepOptions{})
			for _, changed := range []string{"hack/paths.rules", "hack/cmd/changes/scripts.go", "hack/internal/pathrules/pathrules.go", ".github/workflows/ci.yml", ".github/workflows/e2e-kind.yml", ".github/CODEOWNERS"} {
				Expect(r.ScriptSteps([]string{"hack/board.sh", changed}, ScriptStepOptions{})).To(Equal(full), "a change to %s", changed)
			}
		})

		It("reads the list of the changes job, and the changes job exports it", func() {
			Expect(section("  changes:")).To(ContainSubstring("scripts_steps: ${{ steps.scriptsteps.outputs.scripts_steps }}"))
			Expect(section("  scripts:")).To(ContainSubstring("SELECTED: ${{ needs.changes.outputs.scripts_steps }}"))
		})
	})

	// Section 3c.
	Describe("the harness timeout (#990, #980)", func() {
		It("is one value: the Makefile target has -timeout 30m and ci.yml runs that target", func() {
			b, err := os.ReadFile("Makefile")
			Expect(err).NotTo(HaveOccurred())
			target := regexp.MustCompile(`(?s)\nharness-suite:.*?\n\n`).FindString(string(b))
			Expect(target).To(MatchRegexp(`-timeout 30m`), "Makefile harness-suite has no -timeout 30m (Go's default is 10m; #980)")
			Expect(section("  harnesses:")).To(MatchRegexp(`make (harness-suite|test-harnesses)`),
				"the ci.yml harnesses job must run make harness-suite (or make test-harnesses), so the Makefile's -timeout 30m applies in CI (#990)")
		})
	})

	// The `vuln` rule itself (`everything` turns every job on for go.mod and go.sum, so the changes-level tests
	// cannot see a narrowed rule) and the `fuzz` rule (#684).
	DescribeTable("the vuln and fuzz rules",
		func(job, path string, want bool) {
			Expect(r.Triggers(job, path)).To(Equal(want), "%s rule for %s", job, path)
		},
		Entry("vuln: go.mod", "vuln", "go.mod", true),
		Entry("vuln: go.sum", "vuln", "go.sum", true),
		Entry("vuln: the script", "vuln", "hack/govulncheck.sh", true),
		Entry("vuln: the nightly workflow", "vuln", ".github/workflows/govulncheck.yml", true),
		Entry("vuln: the tool pins", "vuln", "hack/versions.env", true),
		Entry("vuln: a nested go.mod is deliberately not scanned", "vuln", "internal/foo/go.mod", false),
		Entry("vuln: a nested go.sum", "vuln", "docs/go.sum", false),
		Entry("vuln: a Go file", "vuln", "internal/x.go", false),
		Entry("vuln: the script's test", "vuln", "hack/govulncheck-test.sh", false),
		Entry("fuzz: a fuzzed package", "fuzz", "internal/leakguard/taint.go", true),
		Entry("fuzz: a test of a fuzzed package", "fuzz", "internal/mcpsanitize/mcpsanitize_test.go", true),
		Entry("fuzz: the scrub package", "fuzz", "internal/tracing/scrub/jsonscrub.go", true),
		Entry("fuzz: the script", "fuzz", "hack/go-fuzz.sh", true),
		Entry("fuzz: a package that is not fuzzed", "fuzz", "internal/mcpguard/result.go", false),
		Entry("fuzz: the parent of a fuzzed package", "fuzz", "internal/tracing/tracing.go", false),
		Entry("fuzz: a package whose name starts like a fuzzed one", "fuzz", "internal/leakguardx/a.go", false),
		Entry("fuzz: the script's test", "fuzz", "hack/go-fuzz-test.sh", false),
	)
})
