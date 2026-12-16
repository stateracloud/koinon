// SPDX-License-Identifier: Apache-2.0

package main

// stories-issue: the nightly run-1 story suite (test/e2e/stories_test.go) is advisory on the schedule event,
// so a red pass leaves the run green and sends no notice (#1926). The `stories issue` job of e2e-kind.yml
// runs `go tool releasegate stories-issue` after the quickstart job and keeps ONE issue with the label
// `stories-red`:
//
//   - a red pass and no open issue: it opens one. The title counts the red nights in a row.
//   - a red pass and an open issue: it comments there and counts one more red night in the title.
//   - a green pass and an open issue: it closes the issue with a comment that names the run.
//   - no story result (the quickstart failed first, the stories did not run, or the result could not be
//     downloaded): it says so in the log and does nothing.
//
// The count lives in the open issue's title. An issue that a person closes while the stories are still red ends
// the count: the next red night opens a new issue at 1 red night.
//
// The verdict comes from the files the quickstart job left in STORIES_OUT (its $OUT of test/e2e/run.sh, as the
// artifact `stories-result`): stories-red (an advisory red pass) is red; stories-green (a passed suite) is
// green; stories-junit.xml with no marker is red (a blocking pass, on a dispatch with stories=true, that
// failed); nothing, or no folder, is none.
//
// A re-run of a night (GITHUB_RUN_ATTEMPT above 1) writes nothing: it would count the night twice, or close the
// issue out of order after a later red night. It prints what it would do, as --dry-run does.
//
// The label is not `e2e-regression`: that one belongs to the quickstart bisect, which opens a new issue only
// when none with its label is open. So an open story issue never stops a quickstart bisect.
//
// The issue names the failed specs from the Ginkgo JUnit report (stories-junit.xml). The spec names are
// untrusted text (a pull request can change them): each one is cut to maxSpecName runes, put in a code span
// with no backquote and no control character, and at most maxSpecs of them are listed.
//
// Environment: STORIES_OUT (the folder above; a missing or unreadable report is said in the issue),
// GITHUB_RUN_ATTEMPT, STORIES_COMMIT (the head commit the pass tested,
// default GITHUB_SHA), GITHUB_RUN_URL, GH (the gh command, default gh; GH_REPO and GH_TOKEN go to gh as
// they are). --dry-run reads the open issue but writes nothing: it prints what it would do, and for a pass
// that is not red it also prints the issue a red pass would open. Exit 0 done, 1 a gh call failed, 2 a
// bad argument.

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"unicode"
)

const (
	storiesLabel = "stories-red"
	// maxSpecs and maxSpecName bound the untrusted text in one issue body.
	maxSpecs    = 20
	maxSpecName = 200
	// maxJUnit bounds the report this reads (it carries each spec's captured output).
	maxJUnit = 32 << 20
)

var (
	storiesTitleRe = regexp.MustCompile(`^Story suite red on main: ([0-9]+) red nights?`)
	commitRe       = regexp.MustCompile(`^[0-9a-f]{7,64}$`)
	runURLRe       = regexp.MustCompile(`^https://[A-Za-z0-9.-]+/[A-Za-z0-9._/-]+$`)
)

type storiesIssue struct {
	ctx      context.Context
	getenv   func(string) string
	run      runFunc
	readFile func(string) ([]byte, error)
	stdout   io.Writer
	stderr   io.Writer

	gh ghReader
}

func (s *storiesIssue) main(args []string) int {
	err := s.do(args)
	var st exitStatus
	switch {
	case err == nil:
		return 0
	case errors.As(err, &st):
		return int(st)
	}
	_, _ = fmt.Fprintln(s.stderr, "stories-issue:", err)
	return 1
}

func (s *storiesIssue) do(args []string) error {
	dry := false
	for _, a := range args {
		if a != "--dry-run" {
			_, _ = fmt.Fprintf(s.stderr, "stories-issue: unknown argument %s\n", a)
			return exitStatus(2)
		}
		dry = true
	}
	verdict := storiesVerdict(s.getenv("STORIES_OUT"))
	if verdict == "none" {
		_, _ = fmt.Fprintln(s.stdout, "no story result: the story suite did not run, or its result could not be downloaded; nothing to do")
		return nil
	}
	if a := s.getenv("GITHUB_RUN_ATTEMPT"); a != "" && a != "1" && !dry {
		_, _ = fmt.Fprintf(s.stdout, "run attempt %s: a re-run writes nothing; what the first attempt did stands\n", a)
		dry = true
	}
	bin := s.getenv("GH")
	if bin == "" {
		bin = "gh"
	}
	s.gh = ghReader{ctx: s.ctx, run: s.run, bin: bin, env: []string{"GH_PAGER=cat", "PAGER=cat"}, stderr: s.stderr}

	commit := s.getenv("STORIES_COMMIT")
	if commit == "" {
		commit = s.getenv("GITHUB_SHA")
	}
	if !commitRe.MatchString(commit) {
		commit = "unknown"
	}
	runURL := s.getenv("GITHUB_RUN_URL")
	if !runURLRe.MatchString(runURL) {
		runURL = "unknown"
	}

	open, nights, err := s.openIssue()
	if err != nil {
		return err
	}
	if verdict == "green" {
		return s.green(dry, open, nights, commit, runURL)
	}
	return s.red(dry, open, nights, commit, runURL)
}

// storiesVerdict is red, green or none for the folder the quickstart job left (see the comment above).
func storiesVerdict(dir string) string {
	if dir == "" {
		return "none"
	}
	has := func(name string) bool {
		_, err := os.Stat(filepath.Join(dir, name))
		return err == nil
	}
	switch {
	case has("stories-red"):
		return "red"
	case has("stories-green"):
		return "green"
	case has("stories-junit.xml"):
		return "red"
	}
	return "none"
}

// openIssue is the number and red-night count of the open stories-red issue; "" when none is open.
func (s *storiesIssue) openIssue() (string, int, error) {
	docs, err := s.gh.docs("issue", "list", "--label", storiesLabel, "--state", "open", "--limit", "1", "--json", "number,title")
	if err != nil {
		return "", 0, fmt.Errorf("cannot list the open %s issues: %w", storiesLabel, err)
	}
	if len(docs) != 1 {
		return "", 0, fmt.Errorf("gh issue list: %d JSON documents, want 1", len(docs))
	}
	items, ok := docs[0].([]any)
	if !ok {
		return "", 0, fmt.Errorf("gh issue list: a %s, want an array", jqType(docs[0]))
	}
	if len(items) == 0 {
		return "", 0, nil
	}
	n, err := field(items[0], "number")
	num, isNum := n.(json.Number)
	if err != nil || !isNum || !digitsRe.MatchString(num.String()) {
		return "", 0, errors.New("gh issue list: the issue has no number")
	}
	t, _ := field(items[0], "title")
	title, _ := t.(string)
	nights := 1
	if m := storiesTitleRe.FindStringSubmatch(title); m != nil {
		nights, _ = strconv.Atoi(m[1])
	} else {
		_, _ = fmt.Fprintf(s.stderr, "stories-issue: warning: the title of #%s has no red-night count; counting from 1\n", num)
	}
	return num.String(), nights, nil
}

func storiesTitle(nights int) string {
	if nights == 1 {
		return "Story suite red on main: 1 red night"
	}
	return fmt.Sprintf("Story suite red on main: %d red nights", nights)
}

func (s *storiesIssue) red(dry bool, open string, nights int, commit, runURL string) error {
	n := 1
	if open != "" {
		n = nights + 1
	}
	body := s.body(n, commit, runURL)
	title := storiesTitle(n)
	if dry {
		if open != "" {
			_, _ = fmt.Fprintf(s.stdout, "would comment on #%s and set its title to %q:\n%s\n", open, title, body)
		} else {
			_, _ = fmt.Fprintf(s.stdout, "--- would open an issue (label %s) ---\n%s\n%s\n", storiesLabel, title, body)
		}
		return nil
	}
	if open != "" {
		// The title first: when the comment then fails, the night is still counted (the job is
		// continue-on-error, and a re-run writes nothing).
		if err := s.ghRun("issue", "edit", open, "--title", title); err != nil {
			return err
		}
		if err := s.ghRun("issue", "comment", open, "--body", body); err != nil {
			return err
		}
		_, _ = fmt.Fprintf(s.stdout, "commented on #%s (%d red nights)\n", open, n)
		return nil
	}
	_ = s.ghRun("label", "create", storiesLabel, "--color", "D93F0B", "--description", "The nightly story suite is red on main")
	out, err := s.run(s.ctx, cmdSpec{name: s.gh.bin, args: []string{"issue", "create", "--title", title, "--body", body, "--label", storiesLabel}, env: s.gh.env, err: s.stderr})
	if err != nil {
		return asExit(err)
	}
	_, _ = fmt.Fprintf(s.stdout, "opened %s\n", strings.TrimSpace(string(out)))
	return nil
}

func (s *storiesIssue) green(dry bool, open string, nights int, commit, runURL string) error {
	if open == "" {
		_, _ = fmt.Fprintln(s.stdout, "the story suite is green and no "+storiesLabel+" issue is open; nothing to do")
	} else {
		night := "nights"
		if nights == 1 {
			night = "night"
		}
		msg := fmt.Sprintf("The story suite passed on main at %s (run: %s) after %d red %s. This closes the issue.", commit, runURL, nights, night)
		if dry {
			_, _ = fmt.Fprintf(s.stdout, "would close #%s with the comment:\n%s\n", open, msg)
		} else {
			if err := s.ghRun("issue", "close", open, "--reason", "completed", "--comment", msg); err != nil {
				return err
			}
			_, _ = fmt.Fprintf(s.stdout, "closed #%s\n", open)
		}
	}
	if dry {
		// The manual dry run (a dispatch) shows the issue text even when the pass was green.
		_, _ = fmt.Fprintf(s.stdout, "--- a red pass would open (label %s) ---\n%s\n%s\n", storiesLabel, storiesTitle(1), s.body(1, commit, runURL))
	}
	return nil
}

func (s *storiesIssue) ghRun(args ...string) error {
	_, err := s.run(s.ctx, cmdSpec{name: s.gh.bin, args: args, env: s.gh.env, out: io.Discard, err: s.stderr})
	return asExit(err)
}

// body is the text of a new issue or of a comment for the n-th red night.
func (s *storiesIssue) body(n int, commit, runURL string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "The run-1 story suite (`test/e2e/stories_test.go`) was red on the nightly run of main.\n\n")
	fmt.Fprintf(&b, "- Run: %s\n- Head commit: %s\n- Red nights in a row: %d\n\n", runURL, commit, n)
	b.WriteString(s.failedSpecs())
	b.WriteString("\nThe story suite is advisory: it does not change the run result, and it does not block a release candidate tag. " +
		"The logs are in the `e2e-kind-logs` artifact of the run (`stories.log`, `stories-junit.xml`). " +
		"This issue stays open while the nightly story pass is red. A later red night comments here. The first green night closes it.\n")
	return b.String()
}

// failedSpecs is the list of failed specs, or a line that says why there is none.
func (s *storiesIssue) failedSpecs() string {
	path := ""
	if dir := s.getenv("STORIES_OUT"); dir != "" {
		path = filepath.Join(dir, "stories-junit.xml")
	}
	names, err := s.readJUnit(path)
	if err != nil {
		_, _ = fmt.Fprintln(s.stderr, "stories-issue: warning:", err)
		return "Failed specs: the report `stories-junit.xml` is missing or cannot be read (the pass can have timed out). Read `stories.log`.\n"
	}
	if len(names) == 0 {
		return "Failed specs: the report names no failed spec. Read `stories.log`.\n"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Failed specs (%d, from `stories-junit.xml`):\n", len(names))
	for i, n := range names {
		if i == maxSpecs {
			fmt.Fprintf(&b, "- and %d more\n", len(names)-maxSpecs)
			break
		}
		fmt.Fprintf(&b, "- `%s`\n", cleanSpecName(n))
	}
	return b.String()
}

type junitCase struct {
	Name    string    `xml:"name,attr"`
	Failure *struct{} `xml:"failure"`
	Error   *struct{} `xml:"error"`
}

type junitSuite struct {
	Cases []junitCase `xml:"testcase"`
}

type junitReport struct {
	Suites []junitSuite `xml:"testsuite"`
}

// readJUnit is the names of the failed test cases (a <failure> or an <error>) of a Ginkgo JUnit report.
func (s *storiesIssue) readJUnit(path string) ([]string, error) {
	if path == "" {
		return nil, errors.New("STORIES_OUT is not set")
	}
	data, err := s.readFile(path)
	if err != nil {
		return nil, err
	}
	if len(data) > maxJUnit {
		return nil, fmt.Errorf("%s is larger than %d bytes", path, maxJUnit)
	}
	var r junitReport
	if err := xml.Unmarshal(data, &r); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	var names []string
	for _, su := range r.Suites {
		for _, c := range su.Cases {
			if c.Failure != nil || c.Error != nil {
				names = append(names, c.Name)
			}
		}
	}
	return names, nil
}

// cleanSpecName makes an untrusted spec name safe in a Markdown code span: no backquote, no control or
// invisible character, one line, at most maxSpecName runes.
func cleanSpecName(n string) string {
	var b strings.Builder
	count := 0
	space := false
	for _, r := range n {
		switch {
		case r == '`':
			r = '\''
		case unicode.IsSpace(r) || !unicode.IsPrint(r):
			r = ' '
		}
		if r == ' ' {
			if space || count == 0 {
				continue
			}
			space = true
		} else {
			space = false
		}
		if count == maxSpecName {
			b.WriteString("...")
			break
		}
		b.WriteRune(r)
		count++
	}
	out := strings.TrimRight(b.String(), " ")
	if out == "" {
		return "(no name)"
	}
	return out
}

// newStoriesIssue is the command's stories-issue with the process's environment.
func newStoriesIssue(ctx context.Context, stdout, stderr io.Writer) *storiesIssue {
	return &storiesIssue{ctx: ctx, getenv: os.Getenv, run: execRun, readFile: readCapped, stdout: stdout, stderr: stderr}
}

// readCapped reads at most maxJUnit+1 bytes, so a larger file is refused without reading all of it.
func readCapped(path string) ([]byte, error) {
	f, err := os.Open(path) //nolint:gosec // the report path the workflow gives
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	return io.ReadAll(io.LimitReader(f, maxJUnit+1))
}
