// SPDX-License-Identifier: Apache-2.0

package pathrules

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

func TestPathrules(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "pathrules")
}

const good = "everything - ^Makefile$\njob go .\n"

func mustParse(s string) *Rules {
	r, err := Parse(strings.NewReader(s), "test.rules")
	Expect(err).NotTo(HaveOccurred())
	return r
}

var _ = Describe("Parse", func() {
	// The cases of the deleted hack/paths-test.sh section 1: a bad rules file is an error, never "no rule".
	DescribeTable("rejects a bad file",
		func(content, msg string) {
			_, err := Parse(strings.NewReader(content), "x.rules")
			Expect(err).To(MatchError(ContainSubstring(msg)))
		},
		Entry("unknown kind", good+"frobnicate x y", "x.rules:3: unknown kind 'frobnicate'"),
		Entry("bad regular expression", good+"job web ^(web/", "x.rules:3: bad regular expression: ^(web/"),
		Entry("no pattern", good+"job web", "x.rules:3: want '<kind> <name> <rest>': job web"),
		Entry("no everything rule", "job go .", "has no job rules or no everything rule"),
		Entry("no job rule", "everything - ^Makefile$", "has no job rules or no everything rule"),
		Entry("an everything rule of another name only", "everything ci ^x$\njob go .", "has no job rules or no everything rule"),
	)

	It("loads a good file, skips comments and blank lines, trims blanks", func() {
		r := mustParse("# c\n\n  \t" + good + "job web ^web/  \r\njob go ^other$\n")
		Expect(r.Jobs()).To(Equal([]string{"go", "web"}))
		Expect(r.Match("job", "web", "web/x")).To(BeTrue())
	})

	It("reads a last line without a newline", func() {
		r := mustParse("everything - ^Makefile$\njob go ^a$")
		Expect(r.Match("job", "go", "a")).To(BeTrue())
	})

	It("fails on a file it cannot read", func() {
		_, err := Load(filepath.Join(GinkgoT().TempDir(), "missing.rules"))
		Expect(err).To(MatchError(ContainSubstring("paths: cannot read")))
	})

	It("loads the repository's rules file", func() {
		r, err := Load("../../paths.rules")
		Expect(err).NotTo(HaveOccurred())
		Expect(r.Jobs()).To(ContainElements("go", "web", "harnesses", "chartsmoke"))
	})
})

var _ = Describe("Triggers", func() {
	r := func() *Rules {
		return mustParse(good + "except go \\.md$\nexcept go ^web/\nkeep go \\.go$\njob web ^web/\n")
	}
	DescribeTable("job, except and keep",
		func(job, path string, want bool) { Expect(r().Triggers(job, path)).To(Equal(want)) },
		Entry("a path no rule mentions runs the catch-all job", "go", "new-file", true),
		Entry("except drops a path", "go", "README.md", false),
		Entry("except drops web/", "go", "web/src/app.ts", false),
		Entry("keep brings a Go file back", "go", "web/webui.go", true),
		Entry("no job rule matches", "web", "internal/x.go", false),
		Entry("an unknown job runs for nothing", "nope", "x", false),
	)
	It("alternatives of one kind and name all count", func() {
		rr := mustParse(good + "job web ^web/\njob web ^api/proto/\n")
		Expect(rr.Triggers("web", "api/proto/a.proto")).To(BeTrue())
		Expect(rr.Triggers("web", "web/a")).To(BeTrue())
		Expect(rr.Triggers("web", "api/a")).To(BeFalse())
	})
})

var _ = Describe("Raw and ScriptChecks", func() {
	It("keeps text lines in file order", func() {
		r := mustParse(good + "lane go - preflight\ne2e-binary - ./cmd/a\ne2e-binary - ./cmd/b\n")
		Expect(r.Raw("lane", "go")).To(Equal([]string{"- preflight"}))
		Expect(r.Raw("e2e-binary", "-")).To(Equal([]string{"./cmd/a", "./cmd/b"}))
		Expect(r.Raw("lane", "web")).To(BeEmpty())
	})
	It("splits inputs= from the command", func() {
		r := mustParse(good + "script-check - inputs=hack/a.sh,hack/d/   hack/a.sh --x\nscript-check - hack/b.sh\nscript-check - inputs=guard hack/c.sh\n")
		Expect(r.ScriptChecks()).To(Equal([]ScriptCheck{
			{Inputs: "hack/a.sh,hack/d/", Command: "hack/a.sh --x"},
			{Inputs: "-", Command: "hack/b.sh"},
			{Inputs: "guard", Command: "hack/c.sh"},
		}))
	})
})

var _ = Describe("ScriptSkips and Selected", func() {
	It("reads the script-skip lines as the script-check lines", func() {
		r := mustParse(good + "script-skip - inputs=hack/a.sh,hack/d/ hack/a.sh # why\nscript-skip - hack/b.sh\n")
		Expect(r.ScriptSkips()).To(Equal([]ScriptCheck{
			{Inputs: "hack/a.sh,hack/d/", Command: "hack/a.sh # why"},
			{Inputs: "-", Command: "hack/b.sh"},
		}))
	})
	DescribeTable("a line is selected by",
		func(inputs string, changed []string, want bool) {
			Expect(ScriptCheck{Inputs: inputs, Command: "x"}.Selected(changed)).To(Equal(want))
		},
		Entry("a changed input", "hack/a.sh,hack/d/", []string{"docs/x.md", "hack/d/y"}, true),
		Entry("no changed input", "hack/a.sh,hack/d/", []string{"docs/x.md", "hack/b.sh"}, false),
		Entry("a guard, whatever changed", "guard", []string{"docs/x.md"}, true),
		Entry("a guard, nothing changed", "guard", nil, true),
		Entry("no inputs (fail closed)", "-", []string{"docs/x.md"}, true),
	)
})

var _ = Describe("StepKey", func() {
	DescribeTable("names the step of a command",
		func(command, want string) { Expect(StepKey(command)).To(Equal(want)) },
		Entry("a script", "hack/a.sh", "hack/a.sh"),
		Entry("a script with arguments", "hack/a.sh --self-test", "hack/a.sh"),
		Entry("a ported check", "go tool cirules runner-lint", "go tool cirules runner-lint"),
		Entry("a ported check with a trailing comment", "go tool depcheck age # why", "go tool depcheck age"),
		Entry("a ported check with an argument", "go tool depcheck age origin/main", "go tool depcheck age"),
		Entry("nothing", "  ", ""),
	)
})

var _ = Describe("ScriptSteps", func() {
	rules := func() *Rules {
		return mustParse("everything ci ^(ci\\.yml|hack/paths\\.rules)$\neverything - ^go\\.mod$\njob go .\n" +
			"script-check - inputs=hack/a-test.sh,hack/a.sh hack/a-test.sh\n" +
			"script-check - inputs=hack/d/ hack/b.sh --self-test\n" +
			"script-check - inputs=guard hack/b.sh\n" + // one key, two lines: guard wins
			"script-check - inputs=guard go tool x lint\n" +
			"script-skip - inputs=hack/slow.sh,docs/ hack/slow-test.sh\n")
	}
	all := []string{"go tool x lint", "hack/a-test.sh", "hack/b.sh", "hack/slow-test.sh"}

	DescribeTable("the steps a change selects",
		func(changed []string, want []string) {
			Expect(rules().ScriptSteps(changed, ScriptStepOptions{})).To(Equal(want))
		},
		Entry("an input of one step: that step and the guards", []string{"hack/a.sh"}, []string{"go tool x lint", "hack/a-test.sh", "hack/b.sh"}),
		Entry("an input of a skip line selects its step", []string{"docs/y.md"}, []string{"go tool x lint", "hack/b.sh", "hack/slow-test.sh"}),
		Entry("a change that no input names: the guards only", []string{"web/src/a.ts"}, []string{"go tool x lint", "hack/b.sh"}),
		Entry("the plumbing selects every step", []string{"web/src/a.ts", "hack/paths.rules"}, all),
		Entry("the workflow selects every step", []string{"ci.yml"}, all),
		Entry("a workflow other than ci.yml with a script: such a pull request may skip the merge queue", []string{"hack/a.sh", ".github/workflows/e2e-kind.yml"}, all),
		Entry("a file of .github/ that is no workflow", []string{".github/CODEOWNERS"}, all),
		Entry("a path that only looks like .github/", []string{"docs/.github/x.md", "hack/.github/y"}, []string{"go tool x lint", "hack/b.sh", "hack/slow-test.sh"}),
		Entry("no change list selects every step", nil, all),
		Entry("a list of blanks selects every step", []string{"", ""}, all),
		Entry("a build input is not plumbing", []string{"go.mod"}, []string{"go tool x lint", "hack/b.sh"}),
	)

	It("is a subset of the full set, which is every key of the rules", func() {
		r := rules()
		full := r.ScriptSteps(nil, ScriptStepOptions{})
		Expect(full).To(Equal(all))
		Expect(full).To(ContainElements(r.ScriptSteps([]string{"hack/a.sh"}, ScriptStepOptions{})))
	})

	It("lets a caller drop the plumbing rule", func() {
		Expect(rules().ScriptSteps([]string{"hack/paths.rules"}, ScriptStepOptions{IgnorePlumbing: true})).
			To(Equal([]string{"go tool x lint", "hack/b.sh"}))
	})

	It("selects every step for a change under .github/ also when the caller drops the plumbing rule (such a pull request may skip the merge queue)", func() {
		Expect(rules().ScriptSteps([]string{".github/CODEOWNERS"}, ScriptStepOptions{IgnorePlumbing: true})).To(Equal(all))
	})
})

var _ = DescribeTable("InputsHit",
	func(inputs, path string, want bool) { Expect(InputsHit(inputs, path)).To(Equal(want)) },
	Entry("guard always", "guard", "anything", true),
	Entry("a file input", "hack/a.sh,hack/b.sh", "hack/b.sh", true),
	Entry("a file input is not a prefix", "hack/a.sh", "hack/a.sh.bak", false),
	Entry("a directory input", "hack/d/", "hack/d/x/y", true),
	Entry("a directory needs its slash", "hack/d/", "hack/d", false),
	Entry("no input matches", "hack/a.sh", "hack/c.sh", false),
)

var _ = DescribeTable("InGraph",
	func(path string, want bool) {
		Expect(InGraph([]string{"internal/db", "test/harnesses", "web"}, path)).To(Equal(want))
	},
	Entry("a file of a package", "internal/db/x.go", true),
	Entry("a file below a package (embedded)", "internal/db/migrations/1.sql", true),
	Entry("a sibling directory", "internal/dbx/a.go", false),
	Entry("a parent directory", "internal/a.go", false),
	Entry("a root file", "web", false),
	Entry("a top-level package", "web/a.go", true),
	Entry("a relative dot path", "./web", false),
)

var _ = Describe("CIJobs", func() {
	rules := func() *Rules {
		return mustParse("everything ci ^ci\\.yml$\neverything - ^go\\.mod$\njob go .\nexcept go \\.md$\nexcept go ^web/\nkeep go ^web/.*\\.go$\njob web ^web/\njob harnesses ^test/harnesses/\nexcept harnesses _test\\.go$\nkeep harnesses ^internal/keep_test\\.go$\n")
	}
	graphs := func(dirs []string, err error) CIOptions {
		return CIOptions{Graphs: map[string]Graph{"harnesses": func() ([]string, error) { return dirs, err }}}
	}
	runs := func(ds []Decision) string {
		var on []string
		for _, d := range ds {
			if d.Run {
				on = append(on, d.Job)
			}
		}
		return strings.Join(on, " ")
	}
	It("lists every job in file order", func() {
		ds := rules().CIJobs([]string{"README.md"}, CIOptions{})
		Expect(ds).To(Equal([]Decision{{"go", false}, {"web", false}, {"harnesses", false}}))
	})
	DescribeTable("decides",
		func(changed []string, opt CIOptions, want string) {
			Expect(runs(rules().CIJobs(changed, opt))).To(Equal(want))
		},
		Entry("an empty list runs everything", []string{""}, CIOptions{}, "go web harnesses"),
		Entry("a list of blanks runs everything", []string{" ", "\t", ""}, CIOptions{}, "go web harnesses"),
		Entry("a build input runs everything", []string{"go.mod"}, CIOptions{}, "go web harnesses"),
		Entry("CI plumbing runs everything", []string{"ci.yml"}, CIOptions{}, "go web harnesses"),
		Entry("IgnorePlumbing drops the ci rule", []string{"ci.yml"}, CIOptions{IgnorePlumbing: true}, "go"),
		Entry("IgnorePlumbing keeps the build inputs", []string{"go.mod"}, CIOptions{IgnorePlumbing: true}, "go web harnesses"),
		Entry("path rules", []string{"web/a.ts", "x.md"}, CIOptions{}, "web"),
		Entry("graph: a file in a package dir", []string{"internal/db/a.sql"}, graphs([]string{"internal/db"}, nil), "go harnesses"),
		Entry("graph: except drops a foreign test", []string{"internal/db/a_test.go"}, graphs([]string{"internal/db"}, nil), "go"),
		Entry("graph: keep brings one back", []string{"internal/keep_test.go"}, graphs([]string{"internal"}, nil), "go harnesses"),
		Entry("graph: outside the graph", []string{"internal/x/a.go"}, graphs([]string{"internal/db"}, nil), "go"),
		Entry("graph: an error runs the job (fail closed)", []string{"README.md"}, graphs(nil, errors.New("go list failed")), "harnesses"),
	)
	It("asks a graph only when the path rules leave its job off", func() {
		asked := 0
		opt := CIOptions{Graphs: map[string]Graph{"harnesses": func() ([]string, error) { asked++; return nil, nil }}}
		rules().CIJobs([]string{"test/harnesses/a.go"}, opt)
		Expect(asked).To(Equal(0))
		rules().CIJobs([]string{"README.md"}, opt)
		Expect(asked).To(Equal(1))
	})
})

var _ = Describe("E2E", func() {
	rules := func() *Rules {
		return mustParse(good + "e2e-forced - ^test/e2e/\ne2e-forced - ^hack/versions\\.env$\ne2e-ignored - ^hack/\ne2e-ignored - \\.md$\ne2e-needed - ^charts/\ne2e-needed - ^hack/\n")
	}
	DescribeTable("matched paths",
		func(changed []string, forcedOnly bool, want []string) {
			Expect(rules().E2E(changed, []string{"internal/db"}, forcedOnly)).To(Equal(want))
		},
		Entry("forced wins over ignored", []string{"hack/versions.env"}, false, []string{"hack/versions.env"}),
		Entry("ignored wins over needed", []string{"hack/board.sh"}, false, nil),
		Entry("needed", []string{"charts/a.yaml"}, false, []string{"charts/a.yaml"}),
		Entry("the build graph", []string{"internal/db/a.go"}, false, []string{"internal/db/a.go"}),
		Entry("ignored wins over the build graph", []string{"internal/db/README.md"}, false, nil),
		Entry("nothing matches", []string{"docs/x", ""}, false, nil),
		Entry("forced only skips needed and graph", []string{"charts/a.yaml", "internal/db/a.go", "test/e2e/run.sh"}, true, []string{"test/e2e/run.sh"}),
		Entry("input order", []string{"test/e2e/b", "charts/a", "test/e2e/a"}, false, []string{"test/e2e/b", "charts/a", "test/e2e/a"}),
	)
})

var _ = Describe("ScriptRefs", func() {
	It("names the existing repository paths a script mentions", func() {
		dir := GinkgoT().TempDir()
		wd, err := os.Getwd()
		Expect(err).NotTo(HaveOccurred())
		Expect(os.Chdir(dir)).To(Succeed())
		DeferCleanup(os.Chdir, wd)
		Expect(os.MkdirAll("hack/lib", 0o755)).To(Succeed())
		Expect(os.WriteFile("hack/lib/x.env", nil, 0o644)).To(Succeed())
		Expect(os.WriteFile("hack/near.env", nil, 0o644)).To(Succeed())
		Expect(os.WriteFile("go.mod", nil, 0o644)).To(Succeed())
		body := ". hack/lib/x.env; cat ./go.mod hack/lib ../up/x near.env lib/x.env /abs/p .git/hooks missing/x gone.env hack/lib/"
		Expect(os.WriteFile("hack/s.sh", []byte(body), 0o644)).To(Succeed())
		refs, err2 := ScriptRefs("hack/s.sh")
		Expect(err2).NotTo(HaveOccurred())
		Expect(refs).To(Equal([]string{"hack/lib/", "hack/lib/x.env", "hack/lib/x.env", "hack/near.env"}))
	})

	It("finds a path behind a variable: the variable is not part of the token", func() {
		dir := GinkgoT().TempDir()
		wd, err := os.Getwd()
		Expect(err).NotTo(HaveOccurred())
		Expect(os.Chdir(dir)).To(Succeed())
		DeferCleanup(os.Chdir, wd)
		Expect(os.MkdirAll("hack/lib", 0o755)).To(Succeed())
		Expect(os.WriteFile("hack/t.tsv", nil, 0o644)).To(Succeed())
		Expect(os.WriteFile("hack/lib/x.sh", nil, 0o644)).To(Succeed())
		body := `read <"$repo/hack/t.tsv"; "$here/lib/x.sh"; "$nowhere/gone.tsv"`
		Expect(os.WriteFile("hack/s.sh", []byte(body), 0o644)).To(Succeed())
		refs, err2 := ScriptRefs("hack/s.sh")
		Expect(err2).NotTo(HaveOccurred())
		Expect(refs).To(Equal([]string{"hack/lib/x.sh", "hack/t.tsv"}))
	})

	// A tail is a guess. As an input, the root or a top-level directory selects almost every step, so a guess
	// never comes to one; the word as written always wins over its tails.
	It("takes a word that exists as written, and never takes the root or a top-level directory from a tail", func() {
		dir := GinkgoT().TempDir()
		wd, err := os.Getwd()
		Expect(err).NotTo(HaveOccurred())
		Expect(os.Chdir(dir)).To(Succeed())
		DeferCleanup(os.Chdir, wd)
		Expect(os.MkdirAll("hack/cmd/changes", 0o755)).To(Succeed())
		Expect(os.MkdirAll(".github", 0o755)).To(Succeed())
		Expect(os.WriteFile("hack/cmd/changes/main.go", nil, 0o644)).To(Succeed())
		Expect(os.WriteFile("go.mod", nil, 0o644)).To(Succeed())
		body := `go run hack/cmd/changes/main.go; cp -r "$sim/.github" x; ls "$tmp/hack/."; cat "$repo/go.mod"; ls "$here/../"`
		Expect(os.WriteFile("hack/s.sh", []byte(body), 0o644)).To(Succeed())
		refs, err2 := ScriptRefs("hack/s.sh")
		Expect(err2).NotTo(HaveOccurred())
		Expect(refs).To(ConsistOf("go.mod", "hack/cmd/changes/main.go"))
	})
})

var _ = Describe("patterns that POSIX ERE and RE2 read differently", func() {
	DescribeTable("are rejected",
		func(re string) {
			_, err := Parse(strings.NewReader(good+"job web "+re+"\n"), "x.rules")
			Expect(err).To(MatchError(ContainSubstring("x.rules:3: pattern uses syntax that POSIX ERE and Go read differently")))
		},
		Entry("a Perl class", `^web/\d`),
		Entry("an escaped plus", `a\+`),
		Entry("a trailing backslash", `a\`),
		Entry("a flag group", `(?i)^web/`),
		Entry("a non-capturing group", `(?:a|b)`),
		Entry("a backslash in brackets", `^[\.]x`),
		Entry("an unclosed character class", `[[:alpha`),
		Entry("a non-greedy star", `^web/.*?x`),
		Entry("a non-greedy plus", `^web/a+?`),
		Entry("a non-greedy question mark", `^web/a??`),
		Entry("a non-greedy bound", `^web/a{1,3}?`),
	)
	DescribeTable("are kept",
		func(re, path string) {
			r := mustParse(good + "job web " + re + "\n")
			Expect(r.Match("job", "web", path)).To(BeTrue())
		},
		Entry("an escaped dot", `^web/a\.ts$`, "web/a.ts"),
		Entry("a named class", `^[[:alpha:]]+/x$`, "web/x"),
		Entry("a leading ] in brackets", `^[]a]$`, "]"),
		Entry("a negated class", `^[^/]+$`, "README"),
		Entry("a ( that is a group", `^(web|api)/`, "api/x"),
		Entry("an optional escaped dot", `^web/a\.?ts$`, "web/ats"),
		Entry("an optional group", `^(web/)?x$`, "x"),
		Entry("a bound", `^a{1,3}$`, "aa"),
	)
})
