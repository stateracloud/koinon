// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
)

// The versions check, the Go form of hack/versions-check.sh (#1696). It fails on drift between
// hack/versions.env (the one place tool versions live, old issue 544) and the copies that cannot read it:
//   - hack/e2e-toolchain/Dockerfile: ARG <TOOL>_VERSION and <TOOL>_SHA256_<arch> for kind, ko, helm, kubectl
//   - every `version:` input of azure/setup-helm (HELM_VERSION) and golangci-lint-action
//     (GOLANGCI_LINT_VERSION) in .github/workflows
//   - the tool table in CONTRIBUTING.md
//   - test/e2e/kind/clients/Dockerfile: the uv wheels (UV_VERSION, UV_SHA256_AMD64/ARM64; #1932)
//   - mise.toml and mise.lock (ADR 0124): the five lint tools, their versions and linux-x64 checksums
//   - hack/base-images/Dockerfile (#1224, #1579): the one source of the Go base images, each a digest pin; no
//     .ko.yaml and no digest in .goreleaser.yaml (a copy would fail every Dependabot update); every `ko build`
//     script calls ko_base_setup
//
// and on a second literal of any versions.env name where a consumer should read the file instead: a
// `NAME: value` workflow env entry or a `NAME=value` assignment in hack/*.sh or test/e2e/**/*.sh. It also
// checks the file's own format. Go itself is not here (go.mod is its source).
//
// VERSIONS_CHECK_ROOT=<dir> checks another tree (the tests' fixtures). The messages go to stderr; success
// prints one line to stdout. The base images are read by hack/ko-config.sh, which stays bash.

const (
	envFile = "hack/versions.env"
	mirror  = "hack/base-images/Dockerfile"
	// uvClients is the e2e client layer: it adds uv's PyPI wheels by URL and sha256 (#1932).
	uvClients = "test/e2e/kind/clients/Dockerfile"
)

var (
	reEnvLine    = regexp.MustCompile(`^[A-Z][A-Z0-9_]*_(VERSION|SHA256_(AMD64|ARM64))=[A-Za-z0-9._+-]+$`)
	reShaLine    = regexp.MustCompile(`^[A-Z0-9_]*_SHA256_[A-Z0-9]+=(.*)$`)
	reSha64      = regexp.MustCompile(`^[0-9a-f]{64}$`)
	reEnvName    = regexp.MustCompile(`^([A-Z][A-Z0-9_]*)=`)
	reGoToolLit  = regexp.MustCompile(`(govulncheck|gofumpt|crane)@v?[0-9]`)
	reSha256Line = regexp.MustCompile(`SHA256`)
	reSpaced     = regexp.MustCompile(`\$\{[A-Za-z0-9_]*SHA256[A-Za-z0-9_]*\}  [^ ]`)
	reMiseSkip   = regexp.MustCompile(`^[[:space:]]*(#.*)?$`)
	reMiseMinL   = regexp.MustCompile(`^[[:space:]]*min_version[[:space:]]*=[[:space:]]*"[^"]+"[[:space:]]*(#.*)?$`)
	reMiseHdr    = regexp.MustCompile(`^[[:space:]]*\[tools\][[:space:]]*(#.*)?$`)
	reMiseTool   = regexp.MustCompile(`^[[:space:]]*"aqua:([A-Za-z0-9._-]+/[A-Za-z0-9._-]+)"[[:space:]]*=[[:space:]]*"([^"]+)"[[:space:]]*(#.*)?$`)
	reLockHdr    = regexp.MustCompile(`^\[\[tools\.`)
	reLockPlat   = regexp.MustCompile(`^\[tools\..*platforms\.`)
	reLockVer    = regexp.MustCompile(`^version[[:space:]]*=`)
	reLockSum    = regexp.MustCompile(`^checksum[[:space:]]*=`)
	reLockQuoted = regexp.MustCompile(`^[^=]*=[[:space:]]*"`)
	reLockShaVal = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	reKoBuild    = regexp.MustCompile(`^[^#]*(^|[^[:alnum:]_.-])(ko|"\$\{KO:-ko\}") build[[:space:]]+(-|\./)`)
	reTiltKo     = regexp.MustCompile(`ko build[[:space:]]+--`)
	reKoSetup    = regexp.MustCompile(`ko_base_setup|ko-config\.sh`)
	reKoExcluded = regexp.MustCompile(`(-test\.sh|_test\.sh|ko-base-lib\.sh|ko-config\.sh|versions-check\.sh)$`)
	reKoDefault  = regexp.MustCompile(`^cgr\.dev/chainguard/static@sha256:[0-9a-f]{64}$`)
	reKoGit      = regexp.MustCompile(`^cgr\.dev/chainguard/git@sha256:[0-9a-f]{64}$`)
	reKoKos      = regexp.MustCompile(`^gcr\.io/distroless/static@sha256:[0-9a-f]{64}$`)
	reBaseImage  = regexp.MustCompile(`^[[:space:]]*base_image:[[:space:]]*`)
	reBaseTail   = regexp.MustCompile(`[[:space:]]#.*$`)
	reTrailWS    = regexp.MustCompile(`[[:space:]]*$`)
	reUVSum      = regexp.MustCompile(`--checksum=sha256:[0-9a-f]+`)
	reUVWheel    = regexp.MustCompile(`/uv-[^/ ]+\.whl`)
	reUVRun      = regexp.MustCompile(`(uv-|"uv )([0-9]+\.[0-9]+\.[0-9]+)(\.data| )`)
)

// miseTools are the five lint tools of the trial: the name of the *_VERSION of hack/versions.env and the
// repository that mise.toml and mise.lock name.
var miseTools = [][2]string{
	{"SHELLCHECK", "koalaman/shellcheck"},
	{"ACTIONLINT", "rhysd/actionlint"},
	{"ZIZMOR", "zizmorcore/zizmor"},
	{"HADOLINT", "hadolint/hadolint"},
	{"GITLEAKS", "gitleaks/gitleaks"},
}

type versionsCheck struct {
	root          string
	stderr        func(format string, a ...any)
	fails         int
	cache         map[string][]string // file -> lines
	koconf        string
	runKoconf     func(ctx context.Context, args ...string) (string, error)
	envVals       []string // the lines of hack/versions.env
	ctx           context.Context
	workflowFiles []string
	scriptFiles   []string
}

func (v *versionsCheck) fail(format string, a ...any) {
	v.stderr("versions-check: FAIL %s\n", fmt.Sprintf(format, a...))
	v.fails++
}

// lines is the lines of a file of the tree, nil when it does not exist. Text with no newline at its end still
// has its last line.
func (v *versionsCheck) lines(rel string) ([]string, bool) {
	if l, ok := v.cache[rel]; ok {
		return l, l != nil
	}
	b, err := os.ReadFile(filepath.Join(v.root, rel)) //nolint:gosec // a file of the checkout
	if err != nil {
		v.cache[rel] = nil
		return nil, false
	}
	l := strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
	if len(b) == 0 {
		l = []string{}
	}
	v.cache[rel] = l
	return l, true
}

func (v *versionsCheck) exists(rel string) bool {
	_, err := os.Lstat(filepath.Join(v.root, rel))
	return err == nil
}

// globs are in byte order (the bash form's follow the locale; the parity test runs both with LC_ALL=C).
func (v *versionsCheck) glob(pattern string) []string {
	m, _ := filepath.Glob(filepath.Join(v.root, pattern))
	var rel []string
	for _, p := range m {
		r, _ := filepath.Rel(v.root, p)
		rel = append(rel, filepath.ToSlash(r))
	}
	return rel
}

// val is the value of the first `NAME=` line of hack/versions.env.
func (v *versionsCheck) val(name string) string {
	for _, l := range v.envVals {
		if strings.HasPrefix(l, name+"=") {
			return l[len(name)+1:]
		}
	}
	return ""
}

// grep is the lines of the files that match, as `file:line:text` (grep -n with several files).
func (v *versionsCheck) grep(files []string, re *regexp.Regexp) []string {
	var hits []string
	for _, f := range files {
		l, _ := v.lines(f)
		for i, t := range l {
			if re.MatchString(t) {
				hits = append(hits, fmt.Sprintf("%s:%d:%s", f, i+1, t))
			}
		}
	}
	return hits
}

func runVersions(ctx context.Context, d deps) int {
	// The checkout of the working directory: its ko-config.sh runs, not the one of the tree it checks. A deliberate
	// difference: the bash form uses the copy next to its own file (a `go tool` binary has no such place).
	self := d.dir
	if out, err := gitRunner(d.dir)(ctx, "git", "rev-parse", "--show-toplevel"); err == nil {
		self = strings.TrimSpace(string(out))
	}
	root := d.getenv("VERSIONS_CHECK_ROOT")
	if root == "" {
		root = self
	}
	v := &versionsCheck{
		root: root, ctx: ctx, cache: map[string][]string{},
		stderr: func(format string, a ...any) { _, _ = fmt.Fprintf(d.stderr, format, a...) },
		koconf: filepath.Join(self, "hack", "ko-config.sh"),
	}
	v.runKoconf = func(ctx context.Context, args ...string) (string, error) {
		cmd := exec.CommandContext(ctx, v.koconf, args...) //nolint:gosec // the repository's own script
		cmd.Dir = root
		cmd.Env = append(os.Environ(), "KO_BASE_IMAGES_FILE="+filepath.Join(root, mirror))
		out, err := cmd.CombinedOutput()
		text := strings.TrimRight(string(out), "\n")
		if err != nil && text == "" {
			text = err.Error() // the script did not start: the error is the only cause there is
		}
		return text, err
	}
	names, ok := v.loadEnv()
	if !ok {
		return 1
	}
	v.workflowFiles = v.glob(".github/workflows/*.yml")
	v.scriptFiles = append(append(v.glob("hack/*.sh"), v.glob("test/e2e/*.sh")...), v.glob("test/e2e/*/*.sh")...)

	v.toolchainDockerfile()
	v.versionInputs()
	v.secondLiterals(names)
	v.contributing()
	v.mise()
	v.baseImages()
	v.uvWheels()

	if v.fails > 0 {
		v.stderr("versions-check: %d mismatches. Fix the copy, or bump hack/versions.env with its checksums (CONTRIBUTING.md, 'Tool versions').\n", v.fails)
		return 1
	}
	_, _ = fmt.Fprintf(d.stdout, "versions-check: ok (%d names)\n", len(names))
	return 0
}

// loadEnv reads hack/versions.env and checks its format: NAME=value lines, comments and blank lines only.
func (v *versionsCheck) loadEnv() (names []string, ok bool) {
	lines, found := v.lines(envFile)
	if !found {
		v.stderr("versions-check: %s missing\n", envFile)
		return nil, false
	}
	v.envVals = lines
	for _, line := range lines {
		if m := reEnvName.FindStringSubmatch(line); m != nil {
			names = append(names, m[1])
		}
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		// The same name rule as hack/versions-env.sh, the filter every workflow loads the file through.
		if !reEnvLine.MatchString(line) {
			v.fail("%s: not <TOOL>_VERSION or <TOOL>_SHA256_AMD64/ARM64 = value (no quotes or spaces): %s", envFile, line)
		}
		if m := reShaLine.FindStringSubmatch(line); m != nil && !reSha64.MatchString(m[1]) {
			v.fail("%s: not a sha256: %s", envFile, line)
		}
	}
	return names, true
}

// toolchainDockerfile: the toolchain Dockerfile's ARGs.
func (v *versionsCheck) toolchainDockerfile() {
	const df = "hack/e2e-toolchain/Dockerfile"
	lines, _ := v.lines(df)
	arg := func(name string) string {
		for _, l := range lines {
			if strings.HasPrefix(l, "ARG "+name+"=") {
				return l[len("ARG "+name+"="):]
			}
		}
		return ""
	}
	for _, t := range []string{"KIND", "KO", "HELM", "KUBECTL"} {
		want := v.val(t + "_VERSION")
		if want == "" || arg(t+"_VERSION") != want {
			v.fail("%s: ARG %s_VERSION is '%s', %s has '%s'", df, t, arg(t+"_VERSION"), envFile, want)
		}
		for _, a := range []string{"AMD64", "ARM64"} {
			low := strings.ToLower(a)
			want := v.val(t + "_SHA256_" + a)
			if want == "" || arg(t+"_SHA256_"+low) != want {
				v.fail("%s: ARG %s_SHA256_%s differs from %s_SHA256_%s in %s", df, t, low, t, a, envFile)
			}
		}
	}
}

var (
	reUsesLine = regexp.MustCompile(`uses:`)
	reVersion  = regexp.MustCompile(`^[[:space:]]*version:[[:space:]]*`)
	reComment  = regexp.MustCompile(`[[:space:]]*#.*`)
)

// versionInputs: `version:` inputs that cannot read the file: setup-helm and golangci-lint-action. A `version:`
// line counts when it follows a `uses:` line of the action, before the next `uses:` line.
func (v *versionsCheck) versionInputs() {
	for _, wf := range v.workflowFiles {
		lines, _ := v.lines(wf)
		for _, p := range [][2]string{{"azure/setup-helm", "HELM_VERSION"}, {"golangci/golangci-lint-action", "GOLANGCI_LINT_VERSION"}} {
			act, key := p[0], p[1]
			want := v.val(key)
			on := false
			for i, l := range lines {
				if reUsesLine.MatchString(l) {
					on = strings.Contains(l, act)
					continue
				}
				if on && reVersion.MatchString(l) {
					got := reComment.ReplaceAllString(reVersion.ReplaceAllString(l, ""), "")
					on = false
					if got != want && got != "${{ env."+key+" }}" {
						v.fail("%s:%d: version '%s' for %s, %s has %s=%s", wf, i+1, got, act, envFile, key, want)
					}
				}
			}
		}
	}
}

// secondLiterals: no second literal where the consumer should read the file (4, 4a and 4b of the bash form).
func (v *versionsCheck) secondLiterals(names []string) {
	for _, n := range names {
		hits := v.grep(v.workflowFiles, regexp.MustCompile(`^[[:space:]]*`+regexp.QuoteMeta(n)+`:`))
		for _, h := range v.grep(v.scriptFiles, regexp.MustCompile(`^[[:space:]]*`+regexp.QuoteMeta(n)+`=`)) {
			if !strings.HasPrefix(h, "hack/versions-check-test.sh:") {
				hits = append(hits, h)
			}
		}
		if len(hits) > 0 {
			v.fail("%s is set outside %s (read the file instead): %s", n, envFile, hits[0])
		}
	}
	// Go tools run by version (`go run <module>@vX`): a literal version of govulncheck, gofumpt or crane
	// anywhere in workflows or scripts is a second copy.
	all := append(append([]string{}, v.workflowFiles...), v.scriptFiles...)
	var hits []string
	for _, h := range v.grep(all, reGoToolLit) {
		if !strings.HasPrefix(h, "hack/versions-check") && !strings.HasPrefix(h, "hack/preflight-test.sh:") {
			hits = append(hits, h)
		}
	}
	if len(hits) > 0 {
		v.fail("a literal govulncheck/gofumpt/crane version (read GOVULNCHECK_VERSION/GOFUMPT_VERSION/CRANE_VERSION from %s): %s", envFile, hits[0])
	}
	// `sha256sum -c` input needs two spaces between hash and file ("HASH  FILE"); GNU sha256sum rejects one
	// space or none as a malformed line, and only the CI run would show it.
	hits = nil
	for _, h := range v.grep(all, regexp.MustCompile(`sha256sum -c`)) {
		if reSha256Line.MatchString(h) && !reSpaced.MatchString(h) && !strings.HasPrefix(h, "hack/versions-check") {
			hits = append(hits, h)
		}
	}
	if len(hits) > 0 {
		v.fail("sha256sum -c line without two spaces after the hash variable: %s", hits[0])
	}
}

// contributing: CONTRIBUTING.md's tool table. A row must hold the whole version token: v4.3.10 is not v4.3.1.
func (v *versionsCheck) contributing() {
	const doc = "CONTRIBUTING.md"
	lines, _ := v.lines(doc)
	rowHas := func(label, name string) {
		want := v.val(name)
		re, err := regexp.Compile(`(^|[^A-Za-z0-9._+-])` + strings.ReplaceAll(want, ".", `\.`) + `([^A-Za-z0-9._+-]|$)`)
		for _, l := range lines {
			if strings.HasPrefix(l, "| "+label+" ") && err == nil && re.MatchString(l) {
				return
			}
		}
		v.fail("%s: the '%s' row does not contain %s (%s in %s)", doc, label, want, name, envFile)
	}
	rowHas("Helm", "HELM_VERSION")
	rowHas("kind", "KIND_VERSION")
	rowHas("ko", "KO_VERSION")
	rowHas("gitleaks", "GITLEAKS_VERSION")
	rowHas("golangci-lint", "GOLANGCI_LINT_VERSION")
}

type lockFact struct{ kind, tool, plat, val string }

// lockFacts is what the awk program of the bash form prints for mise.lock: a table per tool (T), the version
// of a tool (V) and the checksum of a platform (C).
func lockFacts(lines []string) []lockFact {
	var facts []lockFact
	tool, plat := "", ""
	quoted := func(line string) string {
		s := line
		if loc := reLockQuoted.FindStringIndex(s); loc != nil {
			s = s[loc[1]:]
		}
		if i := strings.Index(s, `"`); i >= 0 {
			s = s[:i]
		}
		return s
	}
	for _, line := range lines {
		switch {
		case reLockHdr.MatchString(line):
			t := strings.TrimPrefix(line, "[[tools.")
			t = strings.TrimSuffix(t, "]]")
			tool, plat = strings.ReplaceAll(t, `"`, ""), ""
			facts = append(facts, lockFact{kind: "T", tool: tool})
		case reLockPlat.MatchString(line):
			t := strings.TrimPrefix(line, "[tools.")
			t = strings.TrimSuffix(t, "]")
			t = strings.ReplaceAll(t, `"`, "")
			if i := strings.Index(t, ".platforms."); i >= 0 {
				tool, plat = t[:i], t[i+len(".platforms."):]
			} else {
				tool, plat = "", ""
				if len(t) >= 11 {
					plat = t[10:]
				}
			}
			facts = append(facts, lockFact{kind: "T", tool: tool})
		case strings.HasPrefix(line, "["):
			tool, plat = "", ""
		case tool != "" && plat == "" && reLockVer.MatchString(line):
			facts = append(facts, lockFact{kind: "V", tool: tool, val: quoted(line)})
		case tool != "" && plat != "" && reLockSum.MatchString(line):
			facts = append(facts, lockFact{kind: "C", tool: tool, plat: plat, val: quoted(line)})
		}
	}
	return facts
}

// mise: the trial of ADR 0124. mise.toml and mise.lock pin the five lint tools at the versions of
// hack/versions.env, and the lock's linux-x64 checksum is the *_SHA256_AMD64 of the file. Both files are
// optional until the trial starts: with neither there is nothing to compare. mise.toml without mise.lock (or
// the reverse) fails, because a version without a checksum is not a pin.
func (v *versionsCheck) mise() {
	hasToml, hasLock := v.exists("mise.toml"), v.exists("mise.lock")
	if hasToml || hasLock {
		if !hasToml {
			v.fail("mise.lock exists but mise.toml is missing (ADR 0124)")
		}
		if !hasLock {
			v.fail("mise.toml exists but mise.lock is missing: run 'mise lock --platform linux-x64,linux-arm64,macos-arm64' (ADR 0124)")
		}
	}
	if !hasToml || !hasLock {
		return
	}
	isFive := func(repo string) bool {
		for _, p := range miseTools {
			if p[1] == repo {
				return true
			}
		}
		return false
	}
	// mise.toml is an allow-list (ADR 0124 decision 5: tool versions only, no [env], [settings], [hooks] or
	// tasks). Every line that is not blank and not a comment is `min_version = "..."`, the `[tools]` header or
	// `"aqua:<owner>/<repo>" = "<version>"`, with whitespace around it and an optional trailing comment.
	toml, _ := v.lines("mise.toml")
	tomlTools := map[string]string{}
	for i, line := range toml {
		if reMiseSkip.MatchString(line) || reMiseMinL.MatchString(line) || reMiseHdr.MatchString(line) {
			continue
		}
		if m := reMiseTool.FindStringSubmatch(line); m != nil {
			if !isFive(m[1]) {
				v.fail("mise.toml: line %d '%s' is not one of the five trial tools (a new tool is a new decision, ADR 0124)", i+1, m[1])
			}
			if _, dup := tomlTools[m[1]]; !dup {
				tomlTools[m[1]] = m[2]
			}
			continue
		}
		v.fail("mise.toml: line %d is not allowed: '%s' (only min_version, [tools] and \"aqua:owner/repo\" = \"version\" lines; ADR 0124 decision 5)", i+1, line)
	}
	lock, _ := v.lines("mise.lock")
	facts := lockFacts(lock)
	for _, f := range facts {
		if f.kind != "T" {
			continue
		}
		ok := false
		for _, p := range miseTools {
			ok = ok || f.tool == "aqua:"+p[1]
		}
		if !ok {
			v.fail("mise.lock: '%s' is not one of the five trial tools (a new tool is a new decision, ADR 0124)", f.tool)
		}
	}
	for _, p := range miseTools {
		t, repo := p[0], p[1]
		want := v.val(t + "_VERSION")
		have := ""
		for _, f := range facts {
			if f.kind == "V" && strings.Contains(f.tool, repo) {
				have = f.val
				break
			}
		}
		haveToml := tomlTools[repo]
		if haveToml == "" || haveToml != want {
			v.fail("mise.toml: %s is '%s', %s has %s_VERSION=%s", repo, haveToml, envFile, t, want)
		}
		if have == "" || have != want {
			v.fail("mise.lock: %s is '%s', %s has %s_VERSION=%s", repo, have, envFile, t, want)
		}
		sumwant := v.val(t + "_SHA256_AMD64")
		sum := ""
		for _, f := range facts {
			if f.kind == "C" && strings.Contains(f.tool, repo) && f.plat == "linux-x64" {
				sum = f.val
				break
			}
		}
		if sum != "sha256:"+sumwant {
			v.fail("mise.lock: %s linux-x64 checksum is '%s', %s has %s_SHA256_AMD64=%s", repo, sum, envFile, t, sumwant)
		}
		for _, plat := range []string{"linux-arm64", "macos-arm64"} {
			found := false
			for _, f := range facts {
				found = found || (f.kind == "C" && strings.Contains(f.tool, repo) && f.plat == plat && reLockShaVal.MatchString(f.val))
			}
			if !found {
				v.fail("mise.lock: %s has no sha256 checksum for %s (run 'mise lock --platform linux-x64,linux-arm64,macos-arm64')", repo, plat)
			}
		}
	}
}

// baseImages: the base images of the Go images (#1224, #1579). hack/base-images/Dockerfile is the ONE source,
// and Dependabot updates it alone. Its three stages (ko-default, ko-git, goreleaser-kos) are digest pins, so
// one registry fault on a tag lookup cannot fail an image build and the base only changes in a reviewed
// commit. No other file holds a copy: there is no .ko.yaml (hack/ko-config.sh writes ko's config from the
// source), and .goreleaser.yaml reads the kos base from KOINON_KOS_BASE_IMAGE. A copy would make each
// Dependabot update fail this check.
func (v *versionsCheck) baseImages() {
	const gr = ".goreleaser.yaml"
	if !v.exists(mirror) {
		v.fail("%s is missing: it is the one source of the base images of the Go images (#1579)", mirror)
		return
	}
	for _, stage := range []string{"ko-default", "ko-git", "goreleaser-kos"} {
		out, err := v.runKoconf(v.ctx, "--stage", stage)
		if err != nil {
			v.fail("%s: %s (re-pin: crane digest <image>; the digest must be 3 days old, ADR 0079, hack/dep-age-check.sh)", mirror, strings.TrimPrefix(out, "ko-config: "))
			continue
		}
		switch stage {
		case "ko-default":
			if !reKoDefault.MatchString(out) {
				v.fail("%s: ko-default is '%s', want cgr.dev/chainguard/static@sha256:<64 hex>", mirror, out)
			}
		case "ko-git":
			if !reKoGit.MatchString(out) {
				v.fail("%s: ko-git is '%s', want cgr.dev/chainguard/git@sha256:<64 hex>", mirror, out)
			}
		case "goreleaser-kos":
			if !reKoKos.MatchString(out) {
				v.fail("%s: goreleaser-kos is '%s', want gcr.io/distroless/static:nonroot@sha256:<64 hex>", mirror, out)
			}
			// --stage drops the tag, so it also takes static:debug@sha256:.... The release reads this stage
			// with --kos-base (hack/release-base-mirror.sh), which needs the tag nonroot: check it the same way.
			if out, err := v.runKoconf(v.ctx, "--kos-base"); err != nil {
				v.fail("%s: %s", mirror, strings.TrimPrefix(out, "ko-config: "))
			}
		}
	}
	if v.exists(".ko.yaml") {
		v.fail(".ko.yaml exists: it would be a second copy of the ko base pins. Delete it; hack/ko-config.sh writes ko's config from %s (#1579)", mirror)
	}
	if !v.exists(gr) {
		v.fail("%s is missing", gr)
	} else {
		var refs []string
		lines, _ := v.lines(gr)
		for _, l := range lines {
			if reBaseImage.MatchString(l) {
				r := reBaseImage.ReplaceAllString(l, "")
				r = reBaseTail.ReplaceAllString(r, "")
				r = strings.NewReplacer(`"`, "", "'", "").Replace(r)
				refs = append(refs, reTrailWS.ReplaceAllString(r, ""))
			}
		}
		joined := strings.TrimRight(strings.Join(refs, "\n"), "\n")
		if joined == "" {
			v.fail("%s: no kos base_image", gr)
		} else {
			for _, ref := range strings.Split(joined, "\n") {
				if ref != "" && ref != "{{ .Env.KOINON_KOS_BASE_IMAGE }}" {
					v.fail("%s: base_image '%s' must be '{{ .Env.KOINON_KOS_BASE_IMAGE }}': the pin lives in %s only", gr, ref, mirror)
				}
			}
		}
	}
	// Every `ko build` of a script runs on the config of that source: the script calls ko_base_setup
	// (hack/ko-base-lib.sh). Without it, ko would build on its own unpinned default base.
	for _, f := range v.koBuildFiles() {
		if l, _ := v.lines(f); !anyMatch(l, reKoSetup) {
			v.fail("%s runs 'ko build' without ko_base_setup (hack/ko-base-lib.sh): ko would build on its unpinned default base", f)
		}
	}
}

// uvWheels: the e2e client layer (#1932) adds uv's PyPI wheels by URL and sha256 (an ADD --checksum line, then
// the URL line), and checks the version in its RUN step. The go-test job reads the same pin from
// hack/versions.env. It reads the Dockerfile as instructions (dockerInstructions): a pin is one ADD instruction
// with both a checksum and a uv wheel, and the RUN step's version comes from RUN instructions only.
func (v *versionsCheck) uvWheels() {
	lines, ok := v.lines(uvClients)
	if !ok {
		v.fail("%s is missing: it holds the uv pin that UV_VERSION and UV_SHA256_* in %s describe", uvClients, envFile)
		return
	}
	want := v.val("UV_VERSION")
	instrs := dockerInstructions(lines)
	// pins are "<sha256> <wheel>", both from one ADD instruction; an ADD without a checksum pins nothing.
	var pins []string
	for _, in := range instrs {
		if dockerVerb(in) != "ADD" {
			continue
		}
		sum, wheel := reUVSum.FindString(in), reUVWheel.FindString(in)
		if sum != "" && wheel != "" {
			pins = append(pins, strings.TrimPrefix(sum, "--checksum=sha256:")+" "+wheel[1:])
		}
	}
	for _, a := range [][2]string{{"AMD64", "x86_64"}, {"ARM64", "aarch64"}} {
		pin := ""
		for _, p := range pins {
			if _, wheel, _ := strings.Cut(p, " "); strings.Contains(wheel, a[1]) {
				pin = p
				break
			}
		}
		sumWant := v.val("UV_SHA256_" + a[0])
		if !strings.HasPrefix(pin, sumWant+" uv-"+want+"-") {
			shown := pin
			if shown == "" {
				shown = "none"
			}
			v.fail("%s: the %s uv wheel is '%s', %s has UV_VERSION=%s and UV_SHA256_%s=%s", uvClients, a[1], shown, envFile, want, a[0], sumWant)
		}
	}
	runs := 0
	for _, in := range instrs {
		if dockerVerb(in) != "RUN" {
			continue
		}
		for _, m := range reUVRun.FindAllStringSubmatch(in, -1) {
			runs++
			if m[2] != want {
				v.fail("%s: uv version '%s' in its RUN step, %s has UV_VERSION=%s", uvClients, m[2], envFile, want)
			}
		}
	}
	// No version at all would check nothing: the RUN step must name the version it unpacks and checks.
	if runs == 0 {
		v.fail("%s: no uv version in its RUN step, %s has UV_VERSION=%s", uvClients, envFile, want)
	}
}

// dockerInstructions joins a Dockerfile's lines into its instructions, as Docker reads them: a line whose first
// non-blank character is '#' is a comment, also inside a continuation, and a line that ends with '\' continues on
// the next line. hack/versions-check.sh step 8 has the same rule in awk.
func dockerInstructions(lines []string) []string {
	var out []string
	cur := ""
	for _, l := range lines {
		if strings.HasPrefix(strings.TrimLeft(l, " \t"), "#") {
			continue
		}
		if cur != "" {
			cur += " "
		}
		cur += l
		if t := strings.TrimRight(cur, " \t"); strings.HasSuffix(t, `\`) {
			cur = strings.TrimSuffix(t, `\`)
			continue
		}
		out = append(out, cur)
		cur = ""
	}
	if cur != "" {
		out = append(out, cur)
	}
	return out
}

// dockerVerb is the instruction's keyword in upper case (Docker reads it case-insensitively), or "".
func dockerVerb(instr string) string {
	if f := strings.Fields(instr); len(f) > 0 {
		return strings.ToUpper(f[0])
	}
	return ""
}

func anyMatch(lines []string, re *regexp.Regexp) bool {
	for _, l := range lines {
		if re.MatchString(l) {
			return true
		}
	}
	return false
}

// koBuildFiles are the scripts of hack and test that run `ko build` (in byte order; grep -r lists them in the
// order of the directory), and the Tiltfile when it does.
func (v *versionsCheck) koBuildFiles() []string {
	var files []string
	for _, dir := range []string{"hack", "test"} {
		_ = filepath.WalkDir(filepath.Join(v.root, dir), func(p string, d fs.DirEntry, err error) error {
			if err != nil || !d.Type().IsRegular() || !strings.HasSuffix(p, ".sh") {
				return nil // a symlink is not followed, as grep -r does not
			}
			rel, _ := filepath.Rel(v.root, p)
			rel = filepath.ToSlash(rel)
			if l, _ := v.lines(rel); anyMatch(l, reKoBuild) {
				files = append(files, rel)
			}
			return nil
		})
	}
	if l, ok := v.lines("Tiltfile"); ok && anyMatch(l, reTiltKo) {
		files = append(files, "Tiltfile")
	}
	var kept []string
	for _, f := range files {
		if !reKoExcluded.MatchString(f) {
			kept = append(kept, f)
		}
	}
	return kept
}
