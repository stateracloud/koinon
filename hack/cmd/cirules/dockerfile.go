// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// dockerfile-lint is the Go form of hack/dockerfile-lint.sh (#175): the digest and secret rules on every
// Dockerfile, then hadolint. Same arguments, output and exit codes: 0 clean, 1 findings, 2 usage, 3 hadolint
// is not installed (the rules ran).
//
// The rules are the awk pass of the bash form, line for line, and not the BuildKit parser (ADR 0118
// decision 8). Reason: the two rules need the instruction text with its continuation lines joined, the
// ARG defaults before the first FROM and the heredoc skip, and nothing else; the parser would add a
// module of BuildKit (and its dependency tree) to go.mod for that. The parser stays the better choice
// when a rule needs the AST (a later issue). Deliberate differences: with FILE arguments the module root is looked for only after the rules, when the pin or the config is needed, so a finding is printed outside the module too (the bash form always has its script's root); a file that cannot be read exits 2
// with `dockerfile-lint: cannot read FILE` (awk's own message in the bash form); the version of hadolint
// is read from the HADOLINT_VERSION line of hack/versions.env, not by sourcing the file.

func dockerfileCommand(args []string, getenv func(string) string, stdout, stderr io.Writer) int {
	d := &dockerLint{getenv: getenv, stdout: stdout, stderr: stderr} // the root is looked for when a step needs it
	return d.main(args)
}

// needRoot finds the module root when it was not given. The bash form always has its script's root; here
// FILE arguments with a finding need none, as the pin and the config are read only after the rules.
func (d *dockerLint) needRoot() bool {
	if d.root != "" {
		return true
	}
	root, err := findRoot()
	if err != nil {
		_, _ = fmt.Fprintln(d.stderr, "cirules:", err)
		return false
	}
	d.root = root
	return true
}

// dockerLint is one run. hadolint is $HADOLINT, else the one on the PATH.
type dockerLint struct {
	root           string
	getenv         func(string) string
	stdout, stderr io.Writer
}

func (d *dockerLint) main(files []string) int {
	// dir is "" (the CWD) for FILE arguments, as in the bash form: it does not cd, so the rules, hadolint (cmd.Dir)
	// and the relative FILE paths all use the CWD, and only --config points at the root. The bash form runs
	// `cd $root` just before it lists the tracked files: their names are relative to it.
	dir := ""
	if len(files) == 0 {
		if !d.needRoot() {
			return 2
		}
		dir = d.root
		files = d.trackedDockerfiles() // a failing `git ls-files` is no list, as in the bash form
		if len(files) == 0 {
			_, _ = fmt.Fprintln(d.stderr, "dockerfile-lint: found no Dockerfiles")
			return 2
		}
	}
	bad := false
	for _, f := range files {
		text, err := os.ReadFile(filepath.Join(dir, f)) //nolint:gosec // a path named on the command line or by git ls-files
		if err != nil {
			_, _ = fmt.Fprintln(d.stderr, "dockerfile-lint: cannot read "+f)
			return 2
		}
		if out := checkDockerfile(f, string(text)); len(out) > 0 {
			_, _ = fmt.Fprintln(d.stderr, strings.Join(out, "\n"))
			bad = true
		}
	}

	hl := d.getenv("HADOLINT")
	if hl == "" {
		hl = "hadolint"
	}
	if path, err := exec.LookPath(hl); err == nil {
		if !d.needRoot() {
			return 2
		}
		pin, _ := d.hadolintPin()
		have := hadolintVersion(path)
		if have != pin {
			if have == "" {
				have = "unknown"
			}
			_, _ = fmt.Fprintf(d.stderr, "dockerfile-lint: warn: CI pins hadolint %s (hack/versions.env), this is %s; findings can differ\n", pin, have)
		}
		cmd := exec.CommandContext(context.Background(), path, append([]string{"--config", d.root + "/.hadolint.yaml"}, files...)...) //nolint:gosec // the hadolint of $HADOLINT or the PATH
		cmd.Dir = dir
		cmd.Stdout, cmd.Stderr = d.stdout, d.stderr
		if err := cmd.Run(); err != nil {
			bad = true
		}
		if bad {
			return 1
		}
		_, _ = fmt.Fprintf(d.stdout, "dockerfile-lint: ok (%d Dockerfiles)\n", len(files))
		return 0
	}

	if bad {
		return 1
	}
	for _, r := range strings.Split(d.getenv("KOINON_REQUIRE"), ",") {
		if r == "hadolint" {
			_, _ = fmt.Fprintln(d.stderr, "dockerfile-lint: hadolint is required (KOINON_REQUIRE) and not installed")
			return 1
		}
	}
	if !d.needRoot() {
		return 2
	}
	_, raw := d.hadolintPin()
	_, _ = fmt.Fprintf(d.stderr, "dockerfile-lint: INCOMPLETE (missing hadolint): the digest and secret rules passed on %d Dockerfiles; CI pins hadolint %s (hack/versions.env)\n", len(files), raw)
	return 3
}

func (d *dockerLint) trackedDockerfiles() []string {
	cmd := exec.CommandContext(context.Background(), "git", "ls-files", "-z", "--", "*Dockerfile", "*Dockerfile.*", "*.Dockerfile", ":!:hack/testdata/*")
	cmd.Dir = d.root
	out, err := cmd.Output()
	if err != nil {
		return nil
	}
	var files []string
	for _, f := range strings.Split(string(out), "\x00") {
		if f != "" {
			files = append(files, f)
		}
	}
	return files
}

// hadolintPin reads HADOLINT_VERSION from hack/versions.env: the value as the shell reads it (the last
// assignment, quotes taken off) and the text after the `=` of the last such line as sed prints it.
func (d *dockerLint) hadolintPin() (value, raw string) {
	text, err := os.ReadFile(d.root + "/hack/versions.env")
	if err != nil {
		return "", ""
	}
	for _, l := range strings.Split(string(text), "\n") {
		if v, ok := strings.CutPrefix(l, "HADOLINT_VERSION="); ok {
			raw = v
			value = v
			if len(v) >= 2 && (v[0] == '"' || v[0] == '\'') && v[len(v)-1] == v[0] {
				value = v[1 : len(v)-1]
			}
		}
	}
	return value, raw
}

var reHadolintVersion = regexp.MustCompile(`^.*[ v]([0-9][0-9.]*).*$`)

// hadolintVersion is the first version number of `hadolint --version`, as the sed of the bash form took it.
func hadolintVersion(path string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var out bytes.Buffer
	cmd := exec.CommandContext(ctx, path, "--version")
	cmd.Stdout = &out
	_ = cmd.Run()
	for _, l := range strings.Split(out.String(), "\n") {
		if m := reHadolintVersion.FindStringSubmatch(l); m != nil {
			return m[1]
		}
	}
	return ""
}

var (
	reInstrHead  = regexp.MustCompile(`^[A-Za-z]+[ \t]+`)
	reFirstWord  = regexp.MustCompile(`[ \t].*$`)
	reSplitWS    = regexp.MustCompile(`[ \t]+`)
	reDfComment  = regexp.MustCompile(`^[ \t]*#`)
	reAllow      = regexp.MustCompile(`dockerfile-lint:[ \t]*allow=[a-z]+[ \t]+[^ \t]`)
	reAllowHead  = regexp.MustCompile(`^.*dockerfile-lint:[ \t]*allow=`)
	reContinue   = regexp.MustCompile(`\\[ \t]*$`)
	reLeadWS     = regexp.MustCompile(`^[ \t]+`)
	reArgRef     = regexp.MustCompile(`^\$\{[A-Za-z_][A-Za-z0-9_]*\}$`)
	reAtArg      = regexp.MustCompile(`@\$\{[A-Za-z_][A-Za-z0-9_]*\}`)
	reSecretName = regexp.MustCompile(`(TOKEN|SECRET|PASSW(OR)?D|(^|_)(PAT|AUTH)(_|$)|API_?KEY|PRIVATE_?KEY|ACCESS_?KEY|CREDENTIAL)`)
	reFilePath   = regexp.MustCompile(`_(FILE|PATH)$`)
	reEnvPair    = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*=`)
	reSha256Arg  = regexp.MustCompile(`^sha256:[0-9a-f]+$`)
	reNonHex     = regexp.MustCompile(`[^0-9a-f].*$`)
)

// noDefault marks an ARG without a default: the caller supplies it.
const noDefault = "\x01"

// dfState is the state of the awk pass over one file.
type dfState struct {
	name       string
	out        []string
	instr      string
	start      int
	allow      string
	argdef     map[string]string
	stages     map[string]bool
	seenFrom   bool
	pending    string
	heredoc    string
	newHeredoc string
}

// checkDockerfile returns one line for each violation of the digest and secret rules in text.
func checkDockerfile(name, text string) []string {
	s := &dfState{name: name, argdef: map[string]string{}, stages: map[string]bool{}}
	for i, line := range fileLines(text) {
		s.line(i+1, line)
	}
	s.flush()
	return s.out
}

func (s *dfState) line(nr int, raw string) {
	// a heredoc body (RUN <<EOF ... EOF) is shell or data, not instructions: skip to its terminator
	if s.heredoc != "" {
		if strings.TrimLeft(raw, "\t") == s.heredoc {
			s.heredoc = ""
		}
		return
	}
	if reDfComment.MatchString(raw) {
		if s.instr == "" && reAllow.MatchString(raw) {
			a := reAllowHead.ReplaceAllString(raw, "")
			a = reFirstWord.ReplaceAllString(a, "")
			s.pending += " " + a
		}
		return
	}
	if strings.Trim(raw, " \t") == "" {
		if s.instr == "" {
			s.pending = ""
		}
		return
	}
	if s.instr == "" {
		s.start = nr
		s.allow = s.pending
		s.pending = ""
	}
	cont := reContinue.MatchString(raw)
	line := reContinue.ReplaceAllString(raw, "")
	line = reLeadWS.ReplaceAllString(line, "")
	if s.instr == "" {
		s.instr = line
	} else {
		s.instr += " " + line
	}
	// a delimiter found on a continued line stands until the instruction ends
	if dl := heredocDelim(line); dl != "" {
		s.newHeredoc = dl
	}
	if !cont {
		s.flush()
		s.heredoc = s.newHeredoc
		s.newHeredoc = ""
	}
}

// awkSplit is awk's split(s, a, /[ \t]+/): no element for an empty string.
func awkSplit(s string) []string {
	if s == "" {
		return nil
	}
	return reSplitWS.Split(s, -1)
}

func (s *dfState) flush() {
	if s.instr == "" {
		return
	}
	rest := reInstrHead.ReplaceAllString(s.instr, "")
	kw := asciiUpper(reFirstWord.ReplaceAllString(s.instr, ""))
	w := awkSplit(rest)
	switch kw {
	case "ARG":
		for _, word := range w {
			k, v, hasEq := strings.Cut(word, "=")
			// Docker resolves FROM ${X} from the global ARGs only (before the first FROM)
			if !s.seenFrom {
				if hasEq {
					s.argdef[k] = v
				} else {
					s.argdef[k] = noDefault
				}
			}
			s.secretCheck(k)
		}
	case "ENV":
		first := ""
		if len(w) > 0 {
			first = w[0]
		}
		if !strings.Contains(first, "=") {
			s.secretCheck(first)
		} else {
			for _, word := range w {
				if reEnvPair.MatchString(word) {
					s.secretCheck(word[:strings.Index(word, "=")])
				}
			}
		}
	case "FROM":
		i := 0
		for i < len(w) && strings.HasPrefix(w[i], "--") {
			i++
		}
		at := func(j int) string {
			if j < len(w) {
				return w[j]
			}
			return ""
		}
		img, name := at(i), ""
		if asciiUpper(at(i+1)) == "AS" {
			name = asciiLower(at(i + 2))
		}
		s.digestCheck(img)
		s.seenFrom = true
		if name != "" {
			s.stages[name] = true
		}
	}
	s.instr = ""
}

func (s *dfState) allowed(rule string) bool {
	return regexp.MustCompile("(^| )" + rule + "( |$)").MatchString(s.allow)
}

func (s *dfState) secretCheck(k string) {
	up := asciiUpper(k)
	if reSecretName.MatchString(up) && !reFilePath.MatchString(up) && !s.allowed("secret") {
		s.out = append(s.out, fmt.Sprintf("%s:%d: secret: %s is named like a secret; its value would be in the image history (use a BuildKit secret mount, or # dockerfile-lint: allow=secret <reason>)", s.name, s.start, k))
	}
}

// isDigest: @sha256: followed by exactly 64 hex digits.
func isDigest(ref string) bool {
	p := strings.Index(ref, "@sha256:")
	if p < 0 {
		return false
	}
	return len(reNonHex.ReplaceAllString(ref[p+8:], "")) == 64
}

// stagePattern is the pattern of a stage name that has a variable in it: the literal text of the
// reference in lower case, each ${X} as one name segment. A segment holds letters, digits and underscores
// (x86_64), but no dash: the dash separates the segments of a stage name, so the reference decides where
// they are. BuildKit looks a stage up without regard to case.
func stagePattern(ref string) *regexp.Regexp {
	var b strings.Builder
	b.WriteString("^")
	for i := 0; i < len(ref); {
		if ref[i] == '$' && i+1 < len(ref) && ref[i+1] == '{' {
			if j := strings.IndexByte(ref[i+2:], '}'); j >= 0 {
				b.WriteString(`[^.-]+`)
				i += 2 + j + 1
				continue
			}
		}
		c := ref[i]
		if strings.IndexByte(".^$*+?()[]{}|\\", c) >= 0 {
			b.WriteByte('\\')
			b.WriteByte(c)
		} else if c >= 'A' && c <= 'Z' {
			b.WriteByte(c + 'a' - 'A')
		} else {
			b.WriteByte(c)
		}
		i++
	}
	b.WriteString("$")
	return regexp.MustCompile(b.String())
}

func (s *dfState) digestCheck(img string) {
	if lc := asciiLower(img); lc == "scratch" || s.stages[lc] {
		return
	}
	ref := img
	// an image held in an ARG: judge the ARG default; no default means the caller supplies it
	if reArgRef.MatchString(ref) {
		d := ref[2 : len(ref)-1]
		def, ok := s.argdef[d]
		if !ok || def == noDefault {
			return
		}
		ref = def
	}
	// a stage name with a variable in it (fetch-${TARGETARCH}): the stage name must match the reference in
	// full, so the reference decides where the name segments are. A reference that starts with the
	// variable is left to the ARG rule above.
	if strings.Contains(ref, "${") && !strings.HasPrefix(ref, "${") {
		pat := stagePattern(ref)
		for k := range s.stages {
			if pat.MatchString(k) {
				return
			}
		}
	}
	if isDigest(ref) {
		return
	}
	if reAtArg.MatchString(ref) {
		d := ref[strings.LastIndex(ref, "@${")+3:]
		if j := strings.IndexByte(d, '}'); j >= 0 {
			d = d[:j]
		}
		def, ok := s.argdef[d]
		if !ok || def == noDefault || (reSha256Arg.MatchString(def) && len(def) == 71) {
			return
		}
	}
	if !s.allowed("digest") {
		s.out = append(s.out, fmt.Sprintf("%s:%d: digest: base image %s is not pinned by @sha256:<digest> (or # dockerfile-lint: allow=digest <reason>)", s.name, s.start, img))
	}
}

// heredocDelim is the delimiter of a heredoc (RUN <<EOF ... EOF): BuildKit splits the line into words and
// reads a word that starts with <<, so a << inside a quoted string is not a heredoc, and a word that holds
// only << is not one either: it has no name.
func heredocDelim(s string) string {
	n := len(s)
	at := func(i int) byte {
		if i < n {
			return s[i]
		}
		return 0
	}
	var q byte
	esc, wordstart := false, true
	for i := 0; i < n; {
		c := s[i]
		switch {
		case esc:
			esc, wordstart = false, false
			i++
			continue
		case c == '\\' && q != '\'':
			esc = true
			i++
			continue
		case q != 0:
			if c == q {
				q = 0
			}
			wordstart = false
			i++
			continue
		case c == '"' || c == '\'':
			q, wordstart = c, false
			i++
			continue
		case c == ' ' || c == '\t':
			wordstart = true
			i++
			continue
		case wordstart && c == '<' && at(i+1) == '<':
			wordstart = false
			i += 2
			if at(i) == '-' {
				i++
			}
			var rest []byte
			if at(i) == '"' || at(i) == '\'' {
				dq := at(i)
				i++
				for i < n && s[i] != dq {
					rest = append(rest, s[i])
					i++
				}
				i++
			} else {
				for i < n && s[i] != ' ' && s[i] != '\t' && s[i] != '<' {
					rest = append(rest, s[i])
					i++
				}
			}
			if len(rest) == 0 || at(i) == '<' {
				continue
			}
			return string(rest)
		}
		wordstart = false
		i++
	}
	return ""
}
