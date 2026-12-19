// SPDX-License-Identifier: Apache-2.0

// Package pathrules reads hack/paths.rules, the one source of the path rules of Koinon's CI and local
// gates, and decides which jobs a change turns on. It replaced the bash reader (deleted in #1690); the tool
// hack/cmd/changes runs its decisions. The header of hack/paths.rules says what each kind of rule means.
//
// The interface is small on purpose: rules in (Load or Parse), changed paths in, decisions out
// (CIJobs, E2E). The matchers (Match, Triggers, InputsHit, InGraph) and the raw lines (Raw,
// ScriptChecks) are there for the local gates (`go tool gates preflight` and `lane`).
//
// Fail closed: a rules file that cannot be read or has a bad line is an error,
// never "no rule"; an empty change list runs every job; a build graph that cannot be read runs its job.
package pathrules

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// Kinds whose rest of the line is a regular expression.
var patternKinds = map[string]bool{
	"everything": true, "job": true, "except": true, "keep": true, "gate": true,
	"e2e-needed": true, "e2e-forced": true, "e2e-ignored": true,
}

// Kinds whose rest of the line is kept as text.
var rawKinds = map[string]bool{"lane": true, "e2e-binary": true, "script-check": true, "script-skip": true}

type key struct{ kind, name string }

// Rules is a parsed rules file. The zero value has no rules; use Load or Parse.
type Rules struct {
	re   map[key]*regexp.Regexp
	raw  map[key][]string
	jobs []string
}

// Load reads and parses the rules file at path.
func Load(path string) (*Rules, error) {
	b, err := os.ReadFile(path) //nolint:gosec // the rules file is the operator argument
	if err != nil {
		return nil, fmt.Errorf("paths: cannot read %s", path)
	}
	return Parse(bytes.NewReader(b), path)
}

// isSpace is the POSIX [[:space:]] class of the C locale.
func isSpace(r rune) bool {
	switch r {
	case ' ', '\t', '\n', '\v', '\f', '\r':
		return true
	}
	return false
}

// field splits s at its first blank: the field and the rest with its leading blanks removed.
func field(s string) (string, string) {
	i := strings.IndexFunc(s, isSpace)
	if i < 0 {
		return s, ""
	}
	return s[:i], strings.TrimLeftFunc(s[i:], isSpace)
}

// Parse parses a rules file; name is used in error messages. A bad line (a missing field, an unknown
// kind, a pattern that does not compile) or a file without a job rule or an `everything -` rule is an
// error.
func Parse(r io.Reader, name string) (*Rules, error) {
	alts := map[key][]string{}
	var order []key
	rules := &Rules{re: map[key]*regexp.Regexp{}, raw: map[key][]string{}}
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for n := 1; sc.Scan(); n++ {
		line := strings.TrimFunc(sc.Text(), isSpace)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		kind, rest := field(line)
		rname, rest := field(rest)
		if rname == "" || rest == "" {
			return nil, fmt.Errorf("paths: %s:%d: want '<kind> <name> <rest>': %s", name, n, line)
		}
		k := key{kind, rname}
		switch {
		case patternKinds[kind]:
			if !portable(rest) {
				return nil, fmt.Errorf("paths: %s:%d: pattern uses syntax that POSIX ERE and Go read differently (only `\\.` may be escaped, no `(?`, no non-greedy `*?`, no `\\` in brackets): %s", name, n, rest)
			}
			if _, err := regexp.Compile(rest); err != nil {
				return nil, fmt.Errorf("paths: %s:%d: bad regular expression: %s", name, n, rest)
			}
			if _, ok := alts[k]; !ok {
				order = append(order, k)
			}
			alts[k] = append(alts[k], "("+rest+")")
			if kind == "job" && !contains(rules.jobs, rname) {
				rules.jobs = append(rules.jobs, rname)
			}
		case rawKinds[kind]:
			rules.raw[k] = append(rules.raw[k], rest)
		default:
			return nil, fmt.Errorf("paths: %s:%d: unknown kind '%s'", name, n, kind)
		}
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("paths: cannot read %s: %w", name, err)
	}
	for _, k := range order {
		re, err := regexp.Compile(strings.Join(alts[k], "|"))
		if err != nil {
			return nil, fmt.Errorf("paths: %s: bad regular expression for %s %s: %w", name, k.kind, k.name, err)
		}
		rules.re[k] = re
	}
	if len(rules.jobs) == 0 || rules.re[key{"everything", "-"}] == nil {
		return nil, fmt.Errorf("paths: %s has no job rules or no everything rule", name)
	}
	return rules, nil
}

// portable reports whether a pattern means the same in POSIX ERE (bash `[[ =~ ]]`) and in Go's RE2:
// outside a bracket expression the only escape is `\.` and there is no `(?` (Perl syntax) and no
// non-greedy quantifier; inside one there is no backslash (literal in POSIX, an escape in RE2).
func portable(re string) bool {
	for i := 0; i < len(re); i++ {
		switch re[i] {
		case '\\':
			if i+1 >= len(re) || re[i+1] != '.' {
				return false
			}
			i++
		case '(':
			if i+1 < len(re) && re[i+1] == '?' {
				return false
			}
		case '*', '+', '?', '}':
			// A non-greedy quantifier (`*?`, `+?`, `??`, `{n,m}?`): RE2 accepts it, POSIX ERE does not.
			if i+1 < len(re) && re[i+1] == '?' {
				return false
			}
		case '[':
			j := i + 1
			if j < len(re) && re[j] == '^' {
				j++
			}
			if j < len(re) && re[j] == ']' { // a leading ] is literal
				j++
			}
			for ; j < len(re) && re[j] != ']'; j++ {
				if re[j] == '\\' {
					return false
				}
				if re[j] == '[' && j+1 < len(re) && re[j+1] == ':' { // [:class:]
					k := strings.Index(re[j+2:], ":]")
					if k < 0 {
						return false
					}
					j += k + 3
				}
			}
			i = j
		}
	}
	return true
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// Match reports whether the path matches some rule of that kind and name.
func (r *Rules) Match(kind, name, path string) bool {
	re := r.re[key{kind, name}]
	return re != nil && re.MatchString(path)
}

// Triggers reports whether a change to the path can affect the CI job: it matches a job rule, and
// no except rule unless also a keep rule.
func (r *Rules) Triggers(job, path string) bool {
	if !r.Match("job", job, path) {
		return false
	}
	if r.Match("except", job, path) {
		return r.Match("keep", job, path)
	}
	return true
}

// Jobs returns the CI job names, in file order.
func (r *Rules) Jobs() []string { return append([]string(nil), r.jobs...) }

// Raw returns the rest of every line of a text kind (lane, e2e-binary, script-check, script-skip),
// in file order.
func (r *Rules) Raw(kind, name string) []string {
	return append([]string(nil), r.raw[key{kind, name}]...)
}

// ScriptCheck is one script-check or script-skip line: Inputs is the comma list of `inputs=` (or
// "guard"), "-" when the line has no annotation.
type ScriptCheck struct {
	Inputs  string
	Command string
}

// ScriptChecks returns every script-check line, the checks the local gate `scripts` runs.
func (r *Rules) ScriptChecks() []ScriptCheck { return r.scriptLines("script-check") }

// ScriptSkips returns every script-skip line: a script step that the local gate does not run, but that CI
// runs, and that CI selects by the same `inputs=` as for a script-check line.
func (r *Rules) ScriptSkips() []ScriptCheck { return r.scriptLines("script-skip") }

func (r *Rules) scriptLines(kind string) []ScriptCheck {
	var out []ScriptCheck
	for _, l := range r.raw[key{kind, "-"}] {
		if l == "" {
			continue
		}
		if strings.HasPrefix(l, "inputs=") {
			inp, cmd, _ := strings.Cut(l, " ")
			out = append(out, ScriptCheck{Inputs: strings.TrimPrefix(inp, "inputs="), Command: strings.TrimLeft(cmd, " ")})
			continue
		}
		out = append(out, ScriptCheck{Inputs: "-", Command: l})
	}
	return out
}

// Selected reports whether the change selects the line: one of the changed files is among its inputs, or the
// line is a guard. A line with no inputs also counts as selected (fail closed; repo_test.go rejects such a line).
func (c ScriptCheck) Selected(changed []string) bool {
	if c.Inputs == "guard" || c.Inputs == "-" || c.Inputs == "" {
		return true
	}
	for _, f := range changed {
		if InputsHit(c.Inputs, f) {
			return true
		}
	}
	return false
}

// StepKey names the step of ci.yml that a command of a script line stands for: `go tool <name> <command>` for a
// ported check (ADR 0118), else the first word (the script). The key has no arguments: they differ between the
// local gate and CI (`@BASE@ HEAD`). A line and the steps with the same key are one unit: `hack/apt-retries-test.sh`
// and `hack/apt-retries-test.sh --self-test` share a key, so a change that selects one selects both. As the first is
// a guard, CI runs the `--self-test` step on every pull request.
func StepKey(command string) string {
	f := strings.Fields(command)
	switch {
	case len(f) == 0:
		return ""
	case len(f) >= 4 && f[0] == "go" && f[1] == "tool":
		return strings.Join(f[:4], " ")
	}
	return f[0]
}

// ScriptStepOptions are the inputs of ScriptSteps besides the changed paths.
type ScriptStepOptions struct {
	// IgnorePlumbing drops the `everything ci` rule, as for CIOptions. It keeps the select-all for a change under
	// `.github/`: that rule is not about the plumbing, but about the merge queue. Such a pull request may merge
	// with --break-glass and skip the queue (ADR 0135 decision 5, until decision 4 is live), so the steps it skips here
	// run nowhere. (The one caller that ignores the plumbing, hack/pr-merge.sh --break-glass of a `.github/**` pull
	// request, asks `changes ci` for harnesses, not for the script steps.)
	IgnorePlumbing bool
}

// ScriptSteps decides which script steps of CI (the `scripts` job of ci.yml) a change selects, as sorted step
// keys (StepKey) over the script-check and script-skip lines. A line selects its key when a changed file is
// among its inputs, or it is a guard. A change to the CI plumbing (`everything ci`: the rules, their readers
// and ci.yml) and an empty change list select every key: a diff that failed is not "no change", and a change of
// the selection itself cannot vouch for its result. A change under `.github/` selects every key too: such a
// pull request may merge with --break-glass and never reach the merge queue, the safety net of the selection. The
// merge queue and a push to main want every key and pass no change list.
func (r *Rules) ScriptSteps(changed []string, opt ScriptStepOptions) []string {
	all := true
	for _, f := range changed {
		if f == "" {
			continue
		}
		all = false
		// A pull request that changes `.github/**` may merge with --break-glass and skip the merge queue (ADR 0135
		// decision 5, until decision 4 is live), so nothing would run the steps it skipped: it runs every step.
		if strings.HasPrefix(f, ".github/") || (!opt.IgnorePlumbing && r.Match("everything", "ci", f)) {
			all = true
			break
		}
	}
	set := map[string]bool{}
	for _, c := range append(r.ScriptChecks(), r.ScriptSkips()...) {
		if k := StepKey(c.Command); k != "" && (all || c.Selected(changed)) {
			set[k] = true
		}
	}
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// InputsHit reports whether the changed path is one of the inputs (a comma list; a trailing `/` is a
// directory). The input "guard" is hit by every path.
func InputsHit(inputs, path string) bool {
	if inputs == "guard" {
		return true
	}
	for _, i := range strings.Split(inputs, ",") {
		if i == "" {
			continue
		}
		if strings.HasSuffix(i, "/") {
			if strings.HasPrefix(path, i) {
				return true
			}
		} else if path == i {
			return true
		}
	}
	return false
}

// InGraph reports whether the file's directory, or an ancestor of it, is one of the package
// directories dirs (repository-relative). A file in the repository root is never in a graph.
func InGraph(dirs []string, path string) bool {
	i := strings.LastIndexByte(path, '/')
	if i < 0 {
		return false
	}
	set := make(map[string]bool, len(dirs))
	for _, d := range dirs {
		set[d] = true
	}
	for d := path[:i]; d != "." && d != ""; {
		if set[d] {
			return true
		}
		j := strings.LastIndexByte(d, '/')
		if j < 0 {
			break
		}
		d = d[:j]
	}
	return false
}

var refToken = regexp.MustCompile(`[A-Za-z0-9_.@+/-]+`)

// ScriptRefs returns the existing repository paths a script names (its direct inputs; a directory
// ends in `/`), sorted. Paths are relative to the working directory, which must be the repository
// root; a name is also tried relative to the script's own directory. repo_test.go checks each
// against the inputs of the script's script-check line.
func ScriptRefs(file string) ([]string, error) {
	b, err := os.ReadFile(file) //nolint:gosec // a script of the checkout, named by the rules
	if err != nil {
		return nil, err
	}
	d := "."
	if i := strings.LastIndexByte(file, '/'); i >= 0 {
		d = file[:i]
	}
	seen := map[string]bool{}
	var toks []string
	for _, t := range refToken.FindAllString(string(b), -1) {
		if !seen[t] {
			seen[t] = true
			toks = append(toks, t)
		}
	}
	sort.Strings(toks)
	var out []string
	add := func(p string) {
		if st, err := os.Stat(p); err == nil && st.IsDir() { //nolint:gosec // only tests whether a repository path exists
			out = append(out, p+"/")
		} else {
			out = append(out, p)
		}
	}
	for _, t := range toks {
		t = strings.TrimPrefix(t, "./")
		// `"$here/../.github/CODEOWNERS"` reads as the token `here/../.github/CODEOWNERS` (a variable for the
		// script's directory, then a way up): the path is relative to the script's directory. The root alone
		// (`"$here/../"`) is no input: it would select every step.
		if i := strings.Index(t, "/../"); i > 0 && !strings.ContainsAny(t[:i], "./") {
			up := path.Clean(d + "/../" + t[i+4:])
			if up != "." && !strings.HasPrefix(up, "../") && exists(up) {
				add(up)
			}
			continue
		}
		if t == "" || strings.HasPrefix(t, "/") || strings.Contains(t, "..") || strings.HasSuffix(t, "/") {
			continue
		}
		if t == ".git" || strings.HasPrefix(t, ".git/") {
			continue
		}
		rel := d + "/" + t
		switch {
		case strings.Contains(t, "/"):
			// `"$repo/hack/x.tsv"` reads as the token `repo/hack/x.tsv`: the variable is not part of the path. A host
			// first (`github.com/org/x`: a URL or a Go import path) is no variable: only the whole name counts.
			if host, _, _ := strings.Cut(t, "/"); strings.Contains(host, ".") && !exists(t) && !exists(rel) {
				continue
			}
			if p, ok := ResolveRef(t, d, func(p string) bool { return p != "." && p != ".git" && !strings.HasPrefix(p, ".git/") && exists(p) }); ok {
				add(p)
			}
		case strings.Contains(t, "."):
			st, err := os.Stat(filepath.FromSlash(rel)) //nolint:gosec // only tests whether a repository path exists
			if err == nil && st.Mode().IsRegular() {
				out = append(out, rel)
			}
		}
	}
	return out, nil
}

// ResolveRef finds the repository path that a word of a script names. It tries the word whole and then each
// tail after a slash (`$repo/hack/x.tsv` read as `repo/hack/x.tsv` finds `hack/x.tsv`), each from the repository
// root and from dir, the script's directory, and returns the first the accept function takes (a cleaned path).
// So a word that exists as written always wins over its tails. A last name alone is tried only with an
// extension, and a tail never comes to the root or a top-level directory (wholeTree).
func ResolveRef(word, dir string, accept func(p string) bool) (string, bool) {
	for rest := word; rest != ""; {
		if rest != word && !strings.Contains(rest, "/") && !strings.Contains(rest, ".") {
			break // `$tmp/lib`: a bare last name is a directory or file only when it has an extension
		}
		for _, cand := range []string{rest, dir + "/" + rest} {
			c := path.Clean(cand)
			if rest != word && wholeTree(c) {
				continue
			}
			if accept(c) {
				return c, true
			}
		}
		i := strings.IndexByte(rest, '/')
		if i < 0 {
			break
		}
		rest = strings.TrimPrefix(rest[i+1:], "./")
		if rest == "." {
			break
		}
	}
	return "", false
}

// wholeTree reports whether p is the repository root or a top-level directory (`hack`, `.github`). A tail that
// comes to one names a copy of the tree in a temporary directory (`"$sim/.github"`, `"$tmp/hack/."`), not the
// repository's, and as an input it would select almost every step.
func wholeTree(p string) bool {
	if p == "." {
		return true
	}
	if strings.Contains(p, "/") {
		return false
	}
	st, err := os.Stat(p) //nolint:gosec // only tests whether a repository path exists
	return err == nil && st.IsDir()
}

func exists(p string) bool {
	_, err := os.Stat(p) //nolint:gosec // only tests whether a repository path exists
	return err == nil
}

// Graph returns the package directories a job's Go suite builds. An error makes the job run.
type Graph func() ([]string, error)

// CIOptions are the inputs of CIJobs besides the changed paths.
type CIOptions struct {
	// IgnorePlumbing drops the `everything ci` rule (CI_CHANGES_IGNORE_PLUMBING=1): only the build
	// inputs (`everything -`) turn every job on.
	IgnorePlumbing bool
	// Graphs are the jobs whose Go build graph also selects them (harnesses, chartsmoke). A graph is
	// asked only when the path rules leave its job off.
	Graphs map[string]Graph
}

// Decision says whether a job runs.
type Decision struct {
	Job string
	Run bool
}

// CIJobs decides, for each CI job in file order, whether the change can affect it. Empty entries of
// changed are skipped; a list with nothing but blanks runs every job (a diff that failed is not "no
// change").
func (r *Rules) CIJobs(changed []string, opt CIOptions) []Decision {
	everything := strings.TrimFunc(strings.Join(changed, "\n"), func(c rune) bool { return c == ' ' || c == '\t' || c == '\n' }) == ""
	for _, f := range changed {
		if f == "" {
			continue
		}
		if r.Match("everything", "-", f) || (!opt.IgnorePlumbing && r.Match("everything", "ci", f)) {
			everything = true
		}
	}
	out := make([]Decision, 0, len(r.jobs))
	for _, j := range r.jobs {
		run := everything || r.anyTriggers(j, changed)
		if !run {
			if g, ok := opt.Graphs[j]; ok {
				run = r.graphHit(g, j, changed)
			}
		}
		out = append(out, Decision{Job: j, Run: run})
	}
	return out
}

func (r *Rules) anyTriggers(job string, changed []string) bool {
	for _, f := range changed {
		if f != "" && r.Triggers(job, f) {
			return true
		}
	}
	return false
}

// graphHit: a changed file lies in (or below) a package directory of the graph and the job's
// except rules do not drop it (keep brings it back). A graph that cannot be read runs the job.
func (r *Rules) graphHit(g Graph, job string, changed []string) bool {
	dirs, err := g()
	if err != nil {
		return true
	}
	for _, f := range changed {
		if f == "" || !InGraph(dirs, f) {
			continue
		}
		if r.Match("except", job, f) && !r.Match("keep", job, f) {
			continue
		}
		return true
	}
	return false
}

// E2E returns the changed paths that need the kind e2e, in input order: a path matching e2e-forced;
// unless forcedOnly, also a path matching e2e-needed and no e2e-ignored, or one in the build graph of
// the e2e binaries and driver (buildDirs). An empty result means the e2e is not needed.
func (r *Rules) E2E(changed []string, buildDirs []string, forcedOnly bool) []string {
	var out []string
	for _, p := range changed {
		if p == "" {
			continue
		}
		switch {
		case r.Match("e2e-forced", "-", p):
			out = append(out, p)
		case forcedOnly, r.Match("e2e-ignored", "-", p):
		case r.Match("e2e-needed", "-", p), InGraph(buildDirs, p):
			out = append(out, p)
		}
	}
	return out
}
