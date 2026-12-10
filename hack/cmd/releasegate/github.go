// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
)

// cmdSpec is one child process: gh, git, go or the change tool.
type cmdSpec struct {
	name  string
	args  []string
	dir   string    // the working directory; empty: this process's
	env   []string  // added to the environment of this process (later entries win)
	stdin string    // the whole standard input; empty: none
	out   io.Writer // nil: stdout is returned
	err   io.Writer // nil: stderr is dropped
}

// runFunc runs one child and returns its stdout (when spec.out is nil). A non-zero exit is an
// *exec.ExitError. The tests give a fake.
type runFunc func(ctx context.Context, spec cmdSpec) ([]byte, error)

// execRun runs the child as a process. The run's context stops it (SIGKILL), so no child outlives a
// stop signal (main.go).
func execRun(ctx context.Context, spec cmdSpec) ([]byte, error) {
	c := exec.CommandContext(ctx, spec.name, spec.args...) //nolint:gosec // gh, git, go and the change tool; arguments are built here
	c.Dir = spec.dir
	if len(spec.env) > 0 {
		c.Env = append(os.Environ(), spec.env...)
	}
	if spec.stdin != "" {
		c.Stdin = strings.NewReader(spec.stdin)
	}
	var buf bytes.Buffer
	c.Stdout = &buf
	if spec.out != nil {
		c.Stdout = spec.out
	}
	c.Stderr = spec.err
	err := c.Run()
	return buf.Bytes(), err
}

// exitCode is the exit code of a finished child (an *exec.ExitError, or a test's error with an ExitCode
// method), or 127 when it could not start (as a shell says for a command it cannot run).
func exitCode(err error) int {
	var ee interface{ ExitCode() int }
	if errors.As(err, &ee) {
		return ee.ExitCode()
	}
	if err == nil {
		return 0
	}
	return 127
}

// ghReader runs gh and decodes its JSON. The gate, the route guard and the bisect share it.
type ghReader struct {
	ctx    context.Context
	run    runFunc
	bin    string    // the gh command; empty: gh
	env    []string  // added to gh's environment
	stderr io.Writer // gh's stderr; nil: dropped (the bash form's 2>/dev/null)
}

// docs runs `gh <args>` and decodes its output: one JSON document per page (gh writes the pages one
// after the other), as jq reads its input stream. The bash forms filtered each page with `--jq`; here
// the filters are Go code.
func (r ghReader) docs(args ...string) ([]any, error) {
	bin := r.bin
	if bin == "" {
		bin = "gh"
	}
	out, err := r.run(r.ctx, cmdSpec{name: bin, args: args, env: r.env, err: r.stderr})
	if err != nil {
		return nil, err
	}
	return decodeStream(out)
}

// api runs `gh api [--paginate] <path>` (docs).
func (r ghReader) api(paginate bool, path string) ([]any, error) {
	args := []string{"api"}
	if paginate {
		args = append(args, "--paginate")
	}
	return r.docs(append(args, path)...)
}

// one is api for an endpoint that is not paginated: exactly one document.
func (r ghReader) one(path string) (any, error) {
	docs, err := r.api(false, path)
	if err != nil {
		return nil, err
	}
	if len(docs) != 1 {
		return nil, fmt.Errorf("gh api %s: %d JSON documents, want 1", path, len(docs))
	}
	return docs[0], nil
}

func (g *gate) gh() ghReader { return ghReader{ctx: g.ctx, run: g.run, stderr: g.stderr} }

// ghJSON is api of the gate's reader (gh's stderr goes to the gate's).
func (g *gate) ghJSON(paginate bool, path string) ([]any, error) { return g.gh().api(paginate, path) }

// ghOne is one of the gate's reader.
func (g *gate) ghOne(path string) (any, error) { return g.gh().one(path) }

// decodeStream reads every JSON value of b. Numbers stay as their literal (json.Number), as jq prints them.
func decodeStream(b []byte) ([]any, error) {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	var docs []any
	for {
		var v any
		err := dec.Decode(&v)
		if errors.Is(err, io.EOF) {
			return docs, nil
		}
		if err != nil {
			return nil, err
		}
		docs = append(docs, v)
	}
}

// field is jq's `.k1.k2...`: null gives null, an object its member, anything else an error.
func field(v any, keys ...string) (any, error) {
	for _, k := range keys {
		switch m := v.(type) {
		case nil:
			return nil, nil
		case map[string]any:
			v = m[k]
		default:
			return nil, fmt.Errorf("cannot index %s with %q", jqType(v), k)
		}
	}
	return v, nil
}

// each is jq's `.k[]` (k empty: `.[]`): the elements of an array or the values of an object; null or
// another type is an error. With opt it is `.k[]?`: those give nothing.
func each(v any, k string, opt bool) ([]any, error) {
	if k != "" {
		var err error
		if v, err = field(v, k); err != nil {
			if opt {
				return nil, nil
			}
			return nil, err
		}
	}
	switch x := v.(type) {
	case []any:
		return x, nil
	case map[string]any:
		vals := make([]any, 0, len(x))
		for _, val := range x {
			vals = append(vals, val)
		}
		return vals, nil
	}
	if opt {
		return nil, nil
	}
	return nil, fmt.Errorf("cannot iterate over %s", jqType(v))
}

func jqType(v any) string {
	switch v.(type) {
	case nil:
		return "null"
	case bool:
		return "boolean"
	case json.Number:
		return "number"
	case string:
		return "string"
	case []any:
		return "array"
	}
	return "object"
}

// truthy is jq's truth: everything but null and false.
func truthy(v any) bool {
	b, isBool := v.(bool)
	return v != nil && (!isBool || b)
}

// alt is jq's `a // b`.
func alt(v, b any) any {
	if truthy(v) {
		return v
	}
	return b
}

// raw is how `jq -r` prints a scalar: a string as is, null as "null", a number as its literal.
func raw(v any) string {
	switch x := v.(type) {
	case nil:
		return "null"
	case string:
		return x
	case json.Number:
		return x.String()
	case bool:
		return strconv.FormatBool(x)
	}
	b, _ := json.Marshal(v)
	return string(b)
}

// interp is jq's string interpolation `\(v)`: a string as is, anything else as JSON.
func interp(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return raw(v)
}

// tsv is one field of jq's @tsv: null is empty, a string has its tab, newline, CR and backslash escaped.
func tsv(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return strings.NewReplacer(`\`, `\\`, "\t", `\t`, "\n", `\n`, "\r", `\r`).Replace(x)
	}
	return raw(v)
}

// scalar is true for a value that @tsv can print: null, a string, a number or a boolean.
func scalar(v any) bool {
	switch v.(type) {
	case []any, map[string]any:
		return false
	}
	return true
}

// str is a member that must be a string; "" for null, missing or another type.
func str(v any) string {
	s, _ := v.(string)
	return s
}

// runIDRe finds the workflow run id in a check run's details_url (jq `capture("/runs/(?<r>[0-9]+)")`).
var runIDRe = regexp.MustCompile(`/runs/([0-9]+)`)

// actionsRunRe is one `/actions/runs/<id>/` of a details_url.
var actionsRunRe = regexp.MustCompile(`/actions/runs/([0-9]+)/`)

// actionsApp is the id of the GitHub Actions app (integration 15368, as in hack/route-guard.sh).
const actionsApp = "15368"

// checkRun is the part of a check run the gate reads.
type checkRun struct {
	name       string
	started    string // started_at; empty when null
	conclusion string // "pending" while it has none
	detailsURL string
	app        string // app.id, as its literal
}

// checkRuns reads every check run of a commit (all pages).
func (g *gate) checkRuns(sha string) ([]checkRun, error) {
	pages, err := g.ghJSON(true, "repos/"+g.repo+"/commits/"+sha+"/check-runs?per_page=100")
	if err != nil {
		return nil, err
	}
	var runs []checkRun
	for _, p := range pages {
		items, err := each(p, "check_runs", false)
		if err != nil {
			return nil, err
		}
		for _, it := range items {
			if it != nil {
				if _, ok := it.(map[string]any); !ok {
					return nil, fmt.Errorf("a check run is a %s", jqType(it))
				}
			}
			name, _ := field(it, "name")
			started, _ := field(it, "started_at")
			concl, _ := field(it, "conclusion")
			details, _ := field(it, "details_url")
			app, err := field(it, "app", "id")
			if err != nil {
				return nil, err
			}
			appID := ""
			if n, ok := app.(json.Number); ok {
				appID = n.String()
			}
			runs = append(runs, checkRun{
				name: tsv(name), started: tsv(started), conclusion: tsv(alt(concl, "pending")),
				detailsURL: str(details), app: appID,
			})
		}
	}
	return runs, nil
}

// newest is the conclusion of the newest run that keep accepts: the greatest started_at, and of equal
// ones the last in the API's order (the awk `$2 >= t` of the bash form). Empty when none.
func newest(runs []checkRun, keep func(checkRun) bool) string {
	t, c := "", ""
	for _, r := range runs {
		if keep(r) && r.started >= t {
			t, c = r.started, r.conclusion
		}
	}
	return c
}

// conclusionOf is the conclusion of the newest check run of that name that started at or before until
// (when until is set), or empty.
func conclusionOf(runs []checkRun, name, until string) string {
	return newest(runs, func(r checkRun) bool { return r.name == name && (until == "" || r.started <= until) })
}

// conclusionInRun is the conclusion of the check run of that name that the Actions app reported for one
// of the workflow runs ids, or empty. A queue merge fast-forwards main to the queue commit, so one sha
// carries the merge_group run's result and the push run's later `skipped`: the queue build is read by
// run, never as the newest check run on the sha.
func conclusionInRun(runs []checkRun, name string, ids map[string]bool) string {
	return newest(runs, func(r checkRun) bool {
		if r.name != name || r.app != actionsApp {
			return false
		}
		for _, m := range actionsRunRe.FindAllStringSubmatch(r.detailsURL, -1) {
			if ids[m[1]] {
				return true
			}
		}
		return false
	})
}

// quickstartOf is the conclusion of the newest check run named quickstart that is not skipped and whose
// workflow run is not one of bisect, or empty.
func quickstartOf(runs []checkRun, bisect map[string]bool) string {
	return newest(runs, func(r checkRun) bool {
		id := ""
		if m := runIDRe.FindStringSubmatch(r.detailsURL); m != nil {
			id = m[1]
		}
		return r.name == "quickstart" && r.conclusion != "skipped" && (id == "" || !bisect[id])
	})
}
