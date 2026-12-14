// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

// ci-rules-check is the Go form of hack/ci-rules-check.sh (ADR 0111, docs/dev/ci-rules.md): the CI rules
// that a text scan can decide, one `rule=<ID> verdict=pass|fail|report detail="..."` line each; exit 1 when
// a rule fails, 2 when the root has no workflow. W1 W2 W5 Q1 Q6 T1 T2 T7 T11 are the rules of the bash form,
// in its order, with its text scans (the regular expressions are the bash form's). Usage:
// `cirules ci-rules-check [root]`; CI_RULES_TODAY=YYYY-MM-DD overrides today's date.
//
// Deliberate differences from the bash form:
//   - T7 is decided in the process by the runner-lint check of this tool (runner.go), always; the bash form
//     runs hack/runner-lint.sh of the root and, when the tree has none, only reports from a count of the
//     ci.yml jobs (the `report` verdict). Here a tree always has the check, so T7 is pass or fail.
//   - The source of this tool (hack/cmd/cirules/) is not scanned by T1, T2 and T11: it holds the patterns
//     of the rules as text, and so do its fixtures. The bash form has the same exclusion (added with this
//     port), as it has for itself and its test.
//   - The last line of hack/ci-required.txt counts when it has no newline (the bash `read` loop drops it).
//   - Without git, the file list is sorted by path; `find` listed in directory order.
//   - A file is binary for T1 when it holds a NUL byte (grep -I decides by its first buffer).

const ciRulesToolDir = "hack/cmd/cirules/"

func ciRulesCommand(args []string, getenv func(string) string, stdout, stderr io.Writer) int {
	root, ok := rootArg(args, stderr)
	if !ok {
		return 2
	}
	today := getenv("CI_RULES_TODAY")
	if today == "" {
		today = time.Now().Format("2006-01-02")
	}
	return ciRulesCheck(root, today, stdout, stderr)
}

type ciRules struct {
	root   string
	today  string
	stdout io.Writer
	failed bool
	wfdir  string
}

func ciRulesCheck(root, today string, stdout, stderr io.Writer) int {
	c := &ciRules{root: root, today: today, stdout: stdout, wfdir: root + "/.github/workflows"}
	workflows := workflowFiles(root)
	if len(workflows) == 0 {
		_, _ = fmt.Fprintf(stderr, "ci-rules-check: no workflow under %s\n", c.wfdir)
		return 2
	}
	wfs := make([]workflow, len(workflows))
	for i, f := range workflows {
		text, _ := os.ReadFile(f) //nolint:gosec // a workflow file under the root
		wfs[i] = workflow{base: filepath.Base(f), code: codeLines(string(text))}
	}
	c.w1(wfs)
	c.w2(wfs)
	c.w5(wfs)
	c.q1q6(wfs)
	files := c.listFiles()
	raw := c.t1(files)
	c.t2(raw)
	c.t7()
	c.t11(files)
	if c.failed {
		return 1
	}
	return 0
}

// verdict prints one rule line.
func (c *ciRules) verdict(id, v, detail string) {
	_, _ = fmt.Fprintf(c.stdout, "rule=%s verdict=%s detail=\"%s\"\n", id, v, detail)
	if v == "fail" {
		c.failed = true
	}
}

// workflow is a workflow file without its comment-only lines, so a comment cannot satisfy or break a rule.
type workflow struct {
	base string
	code []string
}

func codeLines(text string) []string {
	var out []string
	for _, l := range fileLines(text) {
		if !reComment.MatchString(l) {
			out = append(out, l)
		}
	}
	return out
}

// --- W1 ----------------------------------------------------------------------------------------------

func (c *ciRules) w1(wfs []workflow) {
	var bad []string
	for _, w := range wfs {
		found := false
		for _, l := range w.code {
			if strings.HasPrefix(l, "permissions:") {
				found = true
				break
			}
		}
		if !found {
			bad = append(bad, w.base)
		}
	}
	if len(bad) == 0 {
		c.verdict("W1", "pass", fmt.Sprintf("%d workflows set top-level permissions", len(wfs)))
	} else {
		c.verdict("W1", "fail", "no top-level permissions: "+strings.Join(bad, " "))
	}
}

// --- W2 ----------------------------------------------------------------------------------------------

var (
	reUsesLine = regexp.MustCompile(`^[ \t\n\v\f\r-]*uses:[ \t\n\v\f\r]`)
	rePinned   = regexp.MustCompile(`@[0-9a-f]{40}$`)
)

func (c *ciRules) w2(wfs []workflow) {
	var bad []string
	for _, w := range wfs {
		for _, l := range w.code {
			if !reUsesLine.MatchString(l) {
				continue
			}
			spec := l[strings.Index(l, "uses:")+len("uses:"):]
			spec = strings.TrimLeft(spec, " \t\n\v\f\r")
			if i := strings.IndexAny(spec, " \t\n\v\f\r#"); i >= 0 {
				spec = spec[:i]
			}
			spec = strings.NewReplacer(`"`, "", `'`, "").Replace(spec)
			if strings.HasPrefix(spec, "./") || strings.HasPrefix(spec, "docker://") {
				continue
			}
			if !rePinned.MatchString(spec) {
				bad = append(bad, w.base+": "+spec)
			}
		}
	}
	if len(bad) == 0 {
		c.verdict("W2", "pass", "every action is pinned by a full commit SHA")
	} else {
		c.verdict("W2", "fail", "not pinned by SHA: "+strings.Join(bad, " "))
	}
}

// --- W5 ----------------------------------------------------------------------------------------------

// Every way to reach the secrets context in a workflow: `secrets.NAME`, `secrets['NAME']`,
// `secrets["NAME"]` (any `secrets[...]`), any scalar after a `secrets:` key (`inherit` quoted or not,
// `>`/`|` block scalars, a `{...}` flow map), and the bare object (`toJSON(secrets)`, `fromJSON(secrets)`,
// `format(..., secrets)`). Only a literal GITHUB_TOKEN passes. A YAML key `secrets:` followed by a map is not
// a read: its values are expressions and are scanned on their own lines.
var (
	reW5       = regexp.MustCompile(`(?i)(^|[^[:alnum:]_.-])secrets(\.[[:alnum:]_*]+|\[[^]]*\]|[[:space:]]*[,)}])`)
	reW5Scalar = regexp.MustCompile(`^[[:space:]-]*secrets:[[:space:]]*[^[:space:]#]`)
	reW5Space  = regexp.MustCompile(`[[:space:]]`)
)

func (c *ciRules) w5(wfs []workflow) {
	var bad []string
	for _, w := range wfs {
		for _, l := range w.code {
			for _, name := range reW5.FindAllString(l, -1) {
				if name != "" && !isW5Name(name[0]) {
					name = name[1:]
				}
				switch strings.ToLower(name) {
				case "secrets.github_token", "secrets['github_token']", `secrets["github_token"]`:
				default:
					bad = append(bad, w.base+": "+name)
				}
			}
		}
		for _, l := range w.code {
			if reW5Scalar.MatchString(l) {
				bad = append(bad, w.base+": "+reW5Space.ReplaceAllString(l, " "))
			}
		}
	}
	if len(bad) == 0 {
		c.verdict("W5", "pass", "no workflow reads a secret besides GITHUB_TOKEN")
	} else {
		c.verdict("W5", "fail", strings.Join(bad, " "))
	}
}

func isW5Name(b byte) bool {
	return b == '_' || (b >= '0' && b <= '9') || (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

// --- Q1 and Q6 ---------------------------------------------------------------------------------------

// requiredNames: every non-comment line of the list except `advisory ...`; the first word is a kind
// (`aggregator`, `external`) only when it is one of those two.
func (c *ciRules) requiredNames() []string {
	text, err := os.ReadFile(c.root + "/hack/ci-required.txt")
	if err != nil {
		return nil
	}
	var req []string
	for _, line := range fileLines(string(text)) {
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "advisory ") {
			continue
		}
		line = strings.TrimPrefix(line, "aggregator ")
		line = strings.TrimPrefix(line, "external ")
		req = append(req, line)
	}
	return req
}

// yamlScalar: a plain or quoted YAML scalar as text. A quoted value ends at its closing quote (so a
// trailing comment is dropped); a plain one loses a trailing ` # comment` and trailing blanks.
func yamlScalar(v string) string {
	v = strings.TrimLeft(v, " \t\n\v\f\r")
	switch {
	case strings.HasPrefix(v, `"`):
		v = v[1:]
		if i := strings.IndexByte(v, '"'); i >= 0 {
			v = v[:i]
		}
	case strings.HasPrefix(v, "'"):
		v = v[1:]
		if i := strings.IndexByte(v, '\''); i >= 0 {
			v = v[:i]
		}
	default:
		for i := 0; i+1 < len(v); i++ {
			if strings.IndexByte(" \t\n\v\f\r", v[i]) >= 0 && v[i+1] == '#' {
				v = v[:i]
				break
			}
		}
		v = strings.TrimRight(v, " \t\n\v\f\r")
	}
	return v
}

var reJobKey = regexp.MustCompile(`^  [^[:space:]#][^:]*:[[:space:]]*(#.*)?$`)

// definesRequired: a job of the workflow has a `name:` (4 spaces, plain or quoted) or an id (2 spaces; the
// check name when the job has no `name:`) that is in the list.
func definesRequired(w workflow, required []string) bool {
	for _, l := range w.code {
		var v string
		if rest, ok := strings.CutPrefix(l, "    name:"); ok {
			v = yamlScalar(rest)
		} else if reJobKey.MatchString(l) {
			v = l[2:]
			if i := strings.IndexByte(v, ':'); i >= 0 {
				v = v[:i]
			}
			v = yamlScalar(v)
		} else {
			continue
		}
		for _, n := range required {
			if v == n || v == n+":" {
				return true
			}
		}
	}
	return false
}

var rePathsKey = regexp.MustCompile(`^    paths(-ignore)?:`)

func hasWorkflowLevelPaths(w workflow) bool {
	inon := false
	for _, l := range w.code {
		switch {
		case strings.HasPrefix(l, "on:"):
			inon = true
		case l != "" && l[0] != ' ' && l[0] != '\t':
			inon = false
		case inon && rePathsKey.MatchString(l):
			return true
		}
	}
	return false
}

func (c *ciRules) q1q6(wfs []workflow) {
	required := c.requiredNames()
	var producers []workflow
	for _, w := range wfs {
		if definesRequired(w, required) {
			producers = append(producers, w)
		}
	}
	if len(required) == 0 {
		c.verdict("Q1", "fail", "no required check names found in hack/ci-required.txt")
		c.verdict("Q6", "fail", "no required check names found in hack/ci-required.txt")
		return
	}
	var bad []string
	for _, w := range producers {
		if hasWorkflowLevelPaths(w) {
			bad = append(bad, w.base)
		}
	}
	if len(bad) == 0 {
		c.verdict("Q1", "pass", fmt.Sprintf("%d workflows with a required check have no workflow-level paths filter", len(producers)))
	} else {
		c.verdict("Q1", "fail", "workflow-level paths filter on a workflow with a required check: "+strings.Join(bad, " "))
	}

	bad = nil
	for _, w := range producers {
		for _, l := range w.code {
			t := strings.TrimLeft(l, " \t")
			if len(t) == len(l) || !strings.HasPrefix(t, "cancel-in-progress:") {
				continue
			}
			val := strings.TrimLeft(strings.TrimPrefix(t, "cancel-in-progress:"), " \t\n\v\f\r")
			if strings.HasPrefix(val, "true") {
				bad = append(bad, w.base+": cancel-in-progress: true")
			} else if strings.HasPrefix(val, "${{") && !strings.Contains(val, "github.event_name == 'pull_request'") {
				bad = append(bad, w.base+": cancel-in-progress expression without github.event_name == 'pull_request'")
			}
		}
	}
	if len(bad) == 0 {
		c.verdict("Q6", "pass", "no workflow with a required check cancels a queue or main run")
	} else {
		c.verdict("Q6", "fail", strings.Join(bad, " "))
	}
}

// --- the file list -------------------------------------------------------------------------------------

var reSkipDir = regexp.MustCompile(`(^|/)(node_modules|docs|testdata)/`)

// listFiles: tracked and untracked files that git does not ignore (else every file under the root), without
// node_modules, docs and testdata, and without the source of this tool. Docs are excluded because they
// explain the rules.
func (c *ciRules) listFiles() []string {
	var all []string
	if c.gitRoot() {
		cmd := exec.CommandContext(context.Background(), "git", "-C", c.root, "ls-files", "-z", "--cached", "--others", "--exclude-standard") //nolint:gosec // fixed arguments; the root is the one named on the command line
		out, err := cmd.Output()
		if err == nil {
			all = strings.Split(string(out), "\x00")
		}
	} else {
		_ = filepath.WalkDir(c.root, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			if d.IsDir() {
				if n := d.Name(); n == ".git" || n == "node_modules" || n == "docs" || n == "testdata" {
					return filepath.SkipDir
				}
				return nil
			}
			if d.Type().IsRegular() {
				rel, _ := filepath.Rel(c.root, p)
				all = append(all, filepath.ToSlash(rel))
			}
			return nil
		})
		sort.Strings(all)
	}
	var out []string
	for _, f := range all {
		if f == "" || reSkipDir.MatchString(f) || strings.HasPrefix(f, ciRulesToolDir) {
			continue
		}
		out = append(out, f)
	}
	return out
}

// gitRoot: the root is the top level of a git work tree.
func (c *ciRules) gitRoot() bool {
	out, err := exec.CommandContext(context.Background(), "git", "-C", c.root, "rev-parse", "--show-toplevel").Output() //nolint:gosec // fixed arguments; the root is the one named on the command line
	if err != nil {
		return false
	}
	top, _ := filepath.EvalSymlinks(strings.TrimSpace(string(out)))
	here, _ := filepath.EvalSymlinks(c.root)
	return top == here
}

// --- T1 ----------------------------------------------------------------------------------------------

// t1Needles are the words of the one grep over the candidate files; any of them on a line selects it.
var t1Needles = []string{"flake-attempts", "FlakeAttempts", "rerun-fails", "retry-action", "wretry", "/retry", "retries", "retry", "flaky-waiver:"}

var (
	reFlakeCLI   = regexp.MustCompile(`(^|[^-[:alnum:]])-{1,2}(ginkgo\.)?flake-attempts[=[:space:]]+([2-9]|[1-9][0-9]|\$)`)
	reFlakeOff   = regexp.MustCompile(`FlakeAttempts\([[:space:]]*[01][[:space:]]*\)`)
	reFlakeSet   = regexp.MustCompile(`FlakeAttempts[[:space:]]*[:=][[:space:]]*([2-9]|[1-9][0-9])`)
	reRetryAct   = regexp.MustCompile(`nick-fields/retry|nick-invision/retry|Wandalen/wretry|wretry\.action|retry-action`)
	reRetriesCLI = regexp.MustCompile(`--retries[=[:space:]]+([1-9]|\$\{\{)`)
	reRetryCLI   = regexp.MustCompile(`--retry[=[:space:]]+([1-9]|\$\{\{)`)
	reRetriesKey = regexp.MustCompile(`retries["']?[[:space:]]*:[[:space:]]*[^0[:space:]]`)
	reRetryKey   = regexp.MustCompile(`(^|[^a-zA-Z])retry["']?[[:space:]]*:[[:space:]]*[^0[:space:]]`)
	reRetryOff   = regexp.MustCompile(`retry["']?[[:space:]]*:[[:space:]]*(false|0)([^a-zA-Z0-9]|$)`)
	reRetryNum   = regexp.MustCompile(`(^|[^a-zA-Z])retry["']?[[:space:]]*:[[:space:]]*[1-9]`)
	reShebang    = regexp.MustCompile(`^#!.*(sh|bash)`)
)

// grepLine is one line of the grep output: file:line:text.
type grepLine struct {
	file string
	ln   int
	text string
}

func (g grepLine) String() string { return fmt.Sprintf("%s:%d:%s", g.file, g.ln, g.text) }

func (c *ciRules) candidates(files []string) []string {
	var cand []string
	for _, f := range files {
		base := path.Base(f)
		switch {
		case base == "ci-rules-check.sh" || base == "ci-rules-check-test.sh":
		case hasAnySuffix(base, ".go", ".sh", ".yml", ".yaml", ".mk", ".ts", ".tsx", ".mts", ".cts", ".js", ".mjs", ".cjs"),
			base == "Makefile", base == "Tiltfile", strings.HasPrefix(base, "Dockerfile"), base == "package.json":
			cand = append(cand, f)
		case strings.Contains(base, "."):
		default: // no extension: a script when the first line is a shell shebang
			if first, ok := c.firstLine(f); ok && reShebang.MatchString(first) {
				cand = append(cand, f)
			}
		}
	}
	return cand
}

func hasAnySuffix(s string, suffixes ...string) bool {
	for _, x := range suffixes {
		if strings.HasSuffix(s, x) {
			return true
		}
	}
	return false
}

func (c *ciRules) firstLine(f string) (string, bool) {
	file, err := os.Open(filepath.Join(c.root, f)) //nolint:gosec // a file of the tree
	if err != nil {
		return "", false
	}
	defer func() { _ = file.Close() }()
	buf := make([]byte, 4096)
	n, _ := file.Read(buf)
	line, _, _ := bytes.Cut(buf[:n], []byte("\n"))
	return string(line), true
}

// grep is the one pass over the candidates: the lines that hold a needle, in file order, binary files left out.
func (c *ciRules) grep(cand []string) []grepLine {
	var raw []grepLine
	for _, f := range cand {
		data, err := os.ReadFile(filepath.Join(c.root, f)) //nolint:gosec // a file of the tree
		if err != nil || bytes.IndexByte(data, 0) >= 0 {
			continue
		}
		for i, l := range fileLines(string(data)) {
			for _, n := range t1Needles {
				if strings.Contains(l, n) {
					raw = append(raw, grepLine{f, i + 1, l})
					break
				}
			}
		}
	}
	return raw
}

func (c *ciRules) t1(files []string) []grepLine {
	raw := c.grep(c.candidates(files))
	var hits strings.Builder
	for _, g := range raw {
		if t1Bad(g) {
			fmt.Fprintf(&hits, "%s:%d: %s\n", g.file, g.ln, g.text)
		}
	}
	if hits.Len() == 0 {
		c.verdict("T1", "pass", "no automatic test retry")
		return raw
	}
	// `tr '\n' ' ' <<<"$hits" | cut -c1-400`: the here-string adds one more newline
	s := strings.ReplaceAll(hits.String()+"\n", "\n", " ")
	if len(s) > 400 { // cut -c1-400 in the C locale (the parity tests run in it): 400 bytes, even inside a UTF-8 sequence
		s = s[:400]
	}
	c.verdict("T1", "fail", "automatic test retry (rule T1; file:line): "+s)
	return raw
}

func t1Bad(g grepLine) bool {
	base := path.Base(g.file)
	text := g.text
	trimmed := strings.TrimLeft(text, " \t\n\v\f\r")
	kind := "shell"
	switch {
	case strings.HasSuffix(base, ".go"):
		kind = "go"
	case hasAnySuffix(base, ".ts", ".tsx", ".mts", ".cts", ".js", ".mjs", ".cjs"):
		kind = "js"
	case base == "package.json":
		kind = "json"
	}
	var code string
	switch kind {
	case "go":
		if strings.HasPrefix(trimmed, "//") {
			return false
		}
		code = cutBefore(text, `[ \t\n\v\f\r]//`)
	case "js":
		if strings.HasPrefix(trimmed, "//") || strings.HasPrefix(trimmed, "*") || strings.HasPrefix(trimmed, "/*") {
			return false
		}
		code = cutBefore(text, `[ \t\n\v\f\r]//`)
	case "shell":
		if strings.HasPrefix(trimmed, "#") {
			return false
		}
		// cut a trailing ` #` comment, unless the cut-off part holds a quote (the `#` may be inside a string)
		code = cutBefore(text, `[ \t\n\v\f\r]#`)
		if strings.ContainsAny(text[len(code):], `"'`) {
			code = text
		}
	default:
		code = text
	}
	bad := kind != "js" && reFlakeCLI.MatchString(code)
	switch kind {
	case "go":
		if strings.Contains(code, "FlakeAttempts(") && !reFlakeOff.MatchString(code) {
			bad = true
		}
		if reFlakeSet.MatchString(code) {
			bad = true
		}
	case "shell", "json":
		if strings.Contains(code, "--rerun-fails") {
			bad = true
		}
		if strings.Contains(code, "playwright") && reRetriesCLI.MatchString(code) {
			bad = true
		}
		if strings.Contains(code, "vitest") && reRetryCLI.MatchString(code) {
			bad = true
		}
		if kind == "shell" && reRetryAct.MatchString(code) {
			bad = true
		}
	case "js":
		switch {
		case globMatch("playwright*.config.*", base):
			if reRetriesKey.MatchString(code) {
				bad = true
			}
		case globMatch("vite.config.*", base), globMatch("vitest.config.*", base), globMatch("vitest.workspace.*", base),
			globMatch("vite.*.config.*", base), globMatch("vitest.*.config.*", base):
			if reRetryKey.MatchString(code) && !reRetryOff.MatchString(code) {
				bad = true
			}
		}
		if strings.Contains(g.file, "/e2e/") || strings.HasPrefix(g.file, "e2e/") || globMatch("*.spec.*", base) || globMatch("*.test.*", base) {
			if reRetriesKey.MatchString(code) || reRetryNum.MatchString(code) {
				bad = true
			}
		}
	}
	return bad
}

func globMatch(pattern, name string) bool {
	ok, _ := path.Match(pattern, name)
	return ok
}

var cutRes = map[string]*regexp.Regexp{}

// cutBefore is `${text%%PATTERN*}`: the text up to the first match of the pattern.
func cutBefore(text, pattern string) string {
	re, ok := cutRes[pattern]
	if !ok {
		re = regexp.MustCompile(pattern)
		cutRes[pattern] = re
	}
	if loc := re.FindStringIndex(text); loc != nil {
		return text[:loc[0]]
	}
	return text
}

// --- T2 ----------------------------------------------------------------------------------------------

var (
	reWaiverFile = regexp.MustCompile(`^[^:]+\.(go|ts|tsx|sh|yml|yaml):`)
	reWaiver     = regexp.MustCompile(`flaky-waiver:[[:space:]]+#([0-9]+)[[:space:]]+until[[:space:]]+([0-9]{4}-[0-9]{2}-[0-9]{2})`)
)

func (c *ciRules) t2(raw []grepLine) {
	var bad []string
	n := 0
	for _, g := range raw {
		line := g.String()
		if !strings.Contains(line, "flaky-waiver:") || !reWaiverFile.MatchString(line) {
			continue
		}
		n++
		if m := reWaiver.FindStringSubmatch(line); m != nil {
			if m[2] < c.today {
				bad = append(bad, fmt.Sprintf("%s: waiver for #%s expired %s", g.file, m[1], m[2]))
			}
		} else {
			bad = append(bad, g.file+": malformed waiver (want: flaky-waiver: #<issue> until <YYYY-MM-DD>)")
		}
	}
	if len(bad) == 0 {
		c.verdict("T2", "pass", fmt.Sprintf("%d flaky-test waivers, none past its date", n))
	} else {
		c.verdict("T2", "fail", strings.Join(bad, " "))
	}
}

// --- T7 ----------------------------------------------------------------------------------------------

func (c *ciRules) t7() {
	missing := 0
	for _, f := range workflowFiles(c.root) {
		text, err := os.ReadFile(f) //nolint:gosec // a workflow file under the root
		if err != nil {
			continue
		}
		missing += len(timeoutHits(".github/workflows/"+filepath.Base(f), string(text)))
	}
	if missing == 0 {
		c.verdict("T7", "pass", "hack/runner-lint.sh finds a timeout-minutes on every workflow job")
	} else {
		c.verdict("T7", "fail", fmt.Sprintf("%d job(s) have no timeout-minutes (hack/runner-lint.sh lists them)", missing))
	}
}

// --- T11 ---------------------------------------------------------------------------------------------

// An Eventually window in a Go test is a literal duration (`time.Second`, "5s") only inside racescale.D(...)
// or with a `// t11-ok: <reason>` comment on its line. The window is the time that tells a hang from a slow
// machine; under -race and -p it must grow with the machine. A file that has not moved yet is in
// hack/ci-rules-t11-baseline.txt (one path per line): the list only shrinks, so a new or migrated file is
// checked. A text scan of one line: a window on another line than the Eventually( call is found by its
// `).WithTimeout(`. Consistently is exempt (it tests that time passes); so is a window that is a variable.
var (
	reT11      = regexp.MustCompile(`(Eventually\(|[)}]\.WithTimeout\(|^[[:space:]]*\}\)?,[[:space:]]*[^,]+\)\.(Should|ShouldNot)\()`)
	reT11Dur   = regexp.MustCompile(`(time\.(Nanosecond|Microsecond|Millisecond|Second|Minute|Hour)|"[0-9.]+(ms|s|m|h)")`)
	reT11Skip  = regexp.MustCompile(`racescale\.D\(|t11-ok:|Consistently\(`)
	reT11Polls = regexp.MustCompile(`WithPolling\([^)]*\)`)
)

func (c *ciRules) t11(files []string) {
	baseline := map[string]bool{}
	if text, err := os.ReadFile(c.root + "/hack/ci-rules-t11-baseline.txt"); err == nil {
		for _, l := range fileLines(string(text)) {
			baseline[l] = true
		}
	}
	var bad []string
	known := 0
	for _, f := range files {
		if !strings.HasSuffix(f, "_test.go") {
			continue
		}
		st, err := os.Stat(filepath.Join(c.root, f))
		if err != nil || !st.Mode().IsRegular() {
			continue
		}
		data, err := os.ReadFile(filepath.Join(c.root, f)) //nolint:gosec // a file of the tree
		if err != nil {
			continue
		}
		first := 0
		for i, l := range fileLines(string(data)) {
			if !reT11.MatchString(l) {
				continue
			}
			l = reT11Polls.ReplaceAllString(l, "")
			if reT11Dur.MatchString(l) && !reT11Skip.MatchString(l) {
				first = i + 1
				break
			}
		}
		if first == 0 {
			continue
		}
		if baseline[f] {
			known++
		} else {
			bad = append(bad, fmt.Sprintf("%s:%d", f, first))
		}
	}
	if len(bad) == 0 {
		c.verdict("T11", "pass", fmt.Sprintf("no unscaled Eventually window outside the baseline (%d files still in hack/ci-rules-t11-baseline.txt)", known))
	} else {
		if len(bad) > 12 {
			bad = bad[:12]
		}
		c.verdict("T11", "fail", "Eventually window not in racescale.D (rule T11; file:line): "+strings.Join(bad, " "))
	}
}
