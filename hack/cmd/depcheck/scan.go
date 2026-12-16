// SPDX-License-Identifier: Apache-2.0

package main

import (
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"

	"go.yaml.in/yaml/v3"
)

// The diff scan of the age check: it looks at the lines that the change adds, compared with the merge base,
// and dates what they name. The order of the sections is the order of the output (the parity test compares
// it with the bash form).

// dockerfileSpecs select every Dockerfile, including named ones such as hack/e2e-toolchain/web.Dockerfile
// and Dockerfile.mcp.
var dockerfileSpecs = []string{"**/Dockerfile*", "Dockerfile*", "**/*.Dockerfile", "*.Dockerfile"}

// addedLine is one line that the change adds, with the file it is in.
type addedLine struct{ file, line string }

type scanner struct {
	*checker
	mergebase string
	err       error // the first git error of the scan
}

func (s *scanner) git(args ...string) ([]byte, error) { return s.o.git(s.ctx, "git", args...) }

// addedLines is `git diff -U0` of the merge base against HEAD, for the pathspecs: every line that the change
// adds. A file name that git quotes is not followed: the lines then belong to the file before it.
func (s *scanner) addedLines(specs ...string) []addedLine {
	out, err := s.git(append([]string{"diff", "-U0", "--no-color", "--diff-filter=AMR", s.mergebase, "HEAD", "--"}, specs...)...)
	if err != nil && s.err == nil {
		s.err = fmt.Errorf("git diff: %w", err)
	}
	return parseAdded(string(out))
}

func parseAdded(diff string) []addedLine {
	var res []addedLine
	file := ""
	for _, l := range strings.Split(diff, "\n") {
		switch {
		case strings.HasPrefix(l, "+++ b/"):
			file = l[6:]
		case strings.HasPrefix(l, "+++ "):
		case strings.HasPrefix(l, "+"):
			// bash `IFS=$'\t' read -r file line` strips the tabs at both ends of the line
			res = append(res, addedLine{file, strings.Trim(l[1:], "\t")})
		}
	}
	return res
}

var (
	reGoDirective  = regexp.MustCompile(`^go[[:space:]]+([0-9]+\.[0-9]+\.[0-9]+)[[:space:]]*$`)
	reGoRequire    = regexp.MustCompile(`^[[:space:]]*(require[[:space:]]+|tool[[:space:]]+)?([A-Za-z0-9._~/-]+\.[A-Za-z0-9._~/-]+)[[:space:]]+(v[0-9][^[:space:]]*)`)
	reUses         = regexp.MustCompile(`uses:[[:space:]]*([A-Za-z0-9._-]+/[A-Za-z0-9._/-]+)@([0-9a-f]{40})([[:space:]]*#[[:space:]]*([^[:space:]]+))?`)
	reImage        = regexp.MustCompile(`([a-z0-9][a-z0-9._-]*(:[0-9]+)?/)*[a-z0-9][a-z0-9._-]*(:[A-Za-z0-9._-]+)?@sha256:[0-9a-f]{64}`)
	reImageSkip    = regexp.MustCompile(`^[[:space:]]*#[[:space:]]*(checked|computed|sha256)`)
	reEnvExpr      = regexp.MustCompile(`\$\{\{ *env\.([A-Za-z_][A-Za-z0-9_]*) *\}\}`)
	reDownloadURL  = regexp.MustCompile(`https://(github\.com/[^/ ]+/[^/ ]+/releases/download/[^ ]+|raw\.githubusercontent\.com/[^ ]+|registry\.npmjs\.org/[^ ]+\.tgz)`)
	reToolVersion  = regexp.MustCompile(`^([A-Z][A-Z0-9_]*)_VERSION=([^[:space:]#]+)`)
	reHex40        = regexp.MustCompile(`^[0-9a-f]{40}$`)
	reUpPin        = regexp.MustCompile(`^([A-Z_]+_VERSION)=([^[:space:]#]+)`)
	reMarker       = regexp.MustCompile(`dep-age:[[:space:]]*github=([A-Za-z0-9._-]+/[A-Za-z0-9._-]+)([[:space:]]+tag-prefix=([^[:space:]]*))?`)
	reMarkerVer    = regexp.MustCompile(`[^0-9.]v?([0-9]+\.[0-9]+\.[0-9]+[A-Za-z0-9.+-]*)`)
	reTrailingJunk = regexp.MustCompile(`[\\"]*$`)
)

// toolRepo is the GitHub repository of the release that each <TOOL>_VERSION of hack/versions.env names. An
// unknown name fails: a tool whose release cannot be dated would skip the cooldown (ADR 0079).
var toolRepo = map[string]string{
	"KIND": "kubernetes-sigs/kind", "KO": "ko-build/ko", "HELM": "helm/helm", "KUBECTL": "kubernetes/kubernetes",
	"GITLEAKS": "gitleaks/gitleaks", "SHELLCHECK": "koalaman/shellcheck", "ACTIONLINT": "rhysd/actionlint",
	"ZIZMOR": "zizmorcore/zizmor", "HADOLINT": "hadolint/hadolint", "GORELEASER": "goreleaser/goreleaser",
	"COSIGN": "sigstore/cosign", "KUBECONFORM": "yannh/kubeconform", "GOLANGCI_LINT": "golangci/golangci-lint",
	"BUF": "bufbuild/buf", "GOVULNCHECK": "golang/vuln", "GOFUMPT": "mvdan/gofumpt", "CRANE": "google/go-containerregistry",
	"BUILDX":      "docker/buildx",
	"ATE_ENV":     "agent-substrate/env",       // a commit pin: dated by the commit's date
	"GVISOR":      "google/gvisor",             // tag release-<version> (issue 1157)
	"CARGO_ABOUT": "EmbarkStudios/cargo-about", // #63
	"UV":          "astral-sh/uv",              // #1932: the wheels on PyPI come from this release
}

// upPins are the ADR 0077 platform pins of test/e2e/kind/up.sh.
var upPins = map[string]string{
	"KNP_VERSION":  "kubernetes-sigs/kube-network-policies",
	"CNPG_VERSION": "cloudnative-pg/cloudnative-pg",
}

// scan dates everything that the change since the merge base adds. It returns the exit code.
func (s *scanner) scan(base string) int {
	mb, err := s.git("merge-base", base, "HEAD")
	if err != nil {
		return gitFail(s.o.errw, err)
	}
	s.mergebase = strings.TrimSpace(string(mb))
	short, err := s.git("rev-parse", "--short", s.mergebase)
	if err != nil {
		return gitFail(s.o.errw, err)
	}
	s.printf("dependency age check (ADR 0079): minimum %s days, changes since %s\n", s.o.minAge, strings.TrimSpace(string(short)))

	s.goModules()
	s.actions()
	s.images()
	s.downloads()
	s.packageManager()
	s.toolVersions()
	s.miseToml()
	s.snapshots()
	s.platformPins()
	s.charts()
	s.lockfiles()
	if s.err != nil {
		_, _ = fmt.Fprintf(s.o.errw, "dependency age check: %v\n", s.err)
		return 1
	}

	s.printf("\n")
	if s.fails > 0 {
		s.printf("%d of %d checked versions are younger than %s days (or could not be dated).\n", s.fails, s.checked, s.o.minAge)
		s.printf("Wait, or take the security fast path or a recorded waiver (ADR 0079, CONTRIBUTING.md).\n")
		return 1
	}
	if s.o.waiver != "" {
		s.printf("%d versions checked; young versions are WAIVED by %s (label dependency-age-waiver).\n", s.checked, s.o.waiver)
	} else {
		s.printf("%d versions checked; none younger than %s days.\n", s.checked, s.o.minAge)
	}
	return 0
}

// gitFail reports a failed git command with its own message and exit code (the bash form stops with it).
func gitFail(errw interface{ Write([]byte) (int, error) }, err error) int {
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		_, _ = errw.Write(ee.Stderr)
		return ee.ExitCode()
	}
	_, _ = fmt.Fprintf(errw, "dependency age check: %v\n", err)
	return 1
}

// 1. Go modules and the toolchain.
func (s *scanner) goModules() {
	for _, a := range s.addedLines("go.mod", "**/go.mod") {
		if m := reGoDirective.FindStringSubmatch(a.line); m != nil {
			if s.once("gotool " + m[1]) {
				s.checkGoToolchain(m[1])
			}
		} else if m := reGoRequire.FindStringSubmatch(a.line); m != nil {
			if s.once("go " + m[2] + " " + m[3]) {
				s.checkGo(m[2], m[3])
			}
		}
	}
}

// 2. GitHub Actions pinned by SHA.
func (s *scanner) actions() {
	for _, a := range s.addedLines(".github/workflows/*.yml", ".github/workflows/*.yaml", ".github/actions/**") {
		m := reUses.FindStringSubmatch(a.line)
		if m == nil || strings.HasPrefix(m[1], "./") || strings.HasPrefix(m[1], "docker://") {
			continue
		}
		if s.once("action " + m[1] + " " + m[2]) {
			s.checkAction(m[1], m[2], m[4])
		}
	}
}

// 3. Images pinned by digest, in any file that is not documentation or a lockfile.
func (s *scanner) images() {
	for _, a := range s.addedLines(".", ":!*.md", ":!*.lock", ":!*pnpm-lock.yaml", ":!go.sum", ":!docs/", ":!**/testdata/**", ":!.github/dependabot.yml", ":!*.json") {
		if reImageSkip.MatchString(a.line) {
			continue
		}
		// `ADD --checksum=sha256:...` and `sha256:` alone are not images (the regexp wants a name before the @).
		// docker/dockerfile:1.19@sha256 is a real image (the BuildKit frontend) and is checked too.
		for _, ref := range reImage.FindAllString(a.line, -1) {
			if s.once("image " + ref) {
				s.checkImage(ref)
			}
		}
	}
}

// 4. Release assets, raw tags and npm tarballs fetched by Dockerfiles and scripts.
func (s *scanner) downloads() {
	specs := append(append([]string{}, dockerfileSpecs...), "hack/*.sh", "test/e2e/**/*.sh", ".github/workflows/*.yml", ".github/workflows/*.yaml", ":!hack/pinned-download-lint.sh")
	for _, a := range s.addedLines(specs...) {
		// A workflow's ${{ env.NAME }} reads like a shell ${NAME} (expandVars finds it in hack/versions.env).
		line := reEnvExpr.ReplaceAllString(a.line, "$${$1}")
		for _, raw := range reDownloadURL.FindAllString(line, -1) {
			for _, u := range strings.Fields(reTrailingJunk.ReplaceAllString(raw, "")) {
				u = expandVars(s.o.readRel, a.file, u)
				if s.once("url " + u) {
					s.checkURL(u)
				}
			}
		}
	}
}

// 4a. The pnpm binary (ADR 0079 amendment, issue 450): `"packageManager": "pnpm@X"` in a package.json and the
// e2e toolchain's `ARG PNPM_VERSION=X` are npm releases of `pnpm`. pnpm's own bootConfig applies the cooldown
// when pnpm installs itself; this dates the pin at review time, so a hand-written bump is checked as well.
func (s *scanner) packageManager() {
	specs := append([]string{"**/package.json", "package.json"}, dockerfileSpecs...)
	for _, a := range s.addedLines(specs...) {
		if pkg, ver, ok := pmPin(a.line); ok && s.once("npm "+pkg+" "+ver) {
			s.checkNPM(pkg, ver)
		}
	}
}

// 4b. The tool versions of hack/versions.env (old issue 544): the release each <TOOL>_VERSION names. The file
// is also what the workflows, Dockerfile and CONTRIBUTING copies are checked against (`depcheck versions`), so
// dating it dates the release assets they download.
func (s *scanner) toolVersions() {
	for _, a := range s.addedLines("hack/versions.env") {
		m := reToolVersion.FindStringSubmatch(a.line)
		if m == nil {
			continue
		}
		tool, ver := m[1], m[2]
		repo := toolRepo[tool]
		if repo == "" {
			// Fail closed: a tool whose release cannot be dated would skip the cooldown (ADR 0079).
			s.report(tool+" "+ver+" (no entry in tool_repo of hack/dep-age-check.sh)", ageVal{}, a.file, "")
			continue
		}
		prefix := "v"
		if strings.HasPrefix(ver, "v") || reHex40.MatchString(ver) {
			prefix = ""
		}
		switch tool {
		case "GVISOR":
			prefix = "release-"
		case "CARGO_ABOUT":
			prefix = "" // cargo-about tags its releases "0.9.3", not "v0.9.3" (#63)
		case "UV":
			prefix = "" // uv tags its releases "0.13.14" (#1932)
		}
		if s.once("pin " + repo + " " + prefix + ver) {
			s.checkGithub(repo, prefix+ver)
		}
	}
}

// 4d. mise.toml (ADR 0124): the tool pins (`"aqua:<owner>/<repo>" = "<version>"`) and the pinned mise version
// (`min_version`, a plain string or a { hard, soft } table). mise's own `minimum_release_age` only filters
// fuzzy versions, so it is no gate (ADR 0079 stays this tool's job). A pin that is not an aqua or github pin
// of that shape cannot be dated and fails closed.
func (s *scanner) miseToml() {
	for _, a := range s.addedLines("mise.toml") {
		for _, p := range misePin(a.line) {
			if p.undatable {
				s.report("mise.toml "+p.repo+" (not an aqua: or github: pin)", ageVal{}, a.file, "")
				continue
			}
			tag := "v" + p.ver
			if _, _, ok := s.githubTagTime(p.repo, tag); !ok {
				tag = p.ver
			}
			if s.once("pin " + p.repo + " " + tag) {
				s.checkGithub(p.repo, tag)
			}
		}
	}
}

// 4c. The Ubuntu snapshot of the harness images (issue 33): the age of the ID itself.
// hack/ubuntu-snapshot-bump.sh picks today minus 3 days, so its PRs pass by construction; this catches a
// hand-edited ID.
func (s *scanner) snapshots() {
	for _, a := range s.addedLines(dockerfileSpecs...) {
		iso, ok := snapshotPin(a.line)
		if !ok {
			continue
		}
		id := strings.Join(strings.Fields(a.line[strings.Index(a.line, "=")+1:]), "")
		if s.once("snapshot " + id) {
			s.checkSnapshot(iso, id)
		}
	}
}

// 5. ADR 0077 platform pins: the variables in test/e2e/kind/up.sh, and marked lines anywhere.
func (s *scanner) platformPins() {
	for _, a := range s.addedLines("test/e2e/kind/up.sh") {
		m := reUpPin.FindStringSubmatch(a.line)
		if m == nil || a.file != "test/e2e/kind/up.sh" {
			continue
		}
		repo := upPins[m[1]]
		if repo == "" {
			s.printf("WARN    %s: %s has no entry in pin_repo (hack/dep-age-check.sh); its age is not checked\n", a.file, m[1])
			continue
		}
		prefix := "v"
		if strings.HasPrefix(m[2], "v") {
			prefix = ""
		}
		if s.once("pin " + repo + " " + prefix + m[2]) {
			s.checkGithub(repo, prefix+m[2])
		}
	}
	// The tool's own source describes the marker, as the bash form's does.
	for _, a := range s.addedLines(".", ":!hack/dep-age-check.sh", ":!hack/pinned-download-lint.sh", ":!hack/cmd/depcheck/", ":!docs/", ":!*.md") {
		m := reMarker.FindStringSubmatch(a.line)
		if m == nil {
			continue
		}
		repo, prefix := m[1], m[3]
		v := reMarkerVer.FindStringSubmatch(a.line)
		if v == nil {
			s.printf("WARN    %s: dep-age marker without a version on the line: %s\n", a.file, a.line)
			continue
		}
		if s.once("pin " + repo + " " + prefix + v[1]) {
			s.checkGithub(repo, prefix+v[1])
		}
	}
}

type chartDep struct {
	Name       string `yaml:"name"`
	Version    string `yaml:"version"`
	Repository string `yaml:"repository"`
}

func chartDeps(doc []byte) []string {
	var c struct {
		Dependencies []chartDep `yaml:"dependencies"`
	}
	if yaml.Unmarshal(doc, &c) != nil {
		return nil
	}
	var out []string
	for _, d := range c.Dependencies {
		out = append(out, strings.TrimRight(d.Name+" "+d.Version+" "+d.Repository, " "))
	}
	return out
}

// 6. Chart dependencies that the change adds or changes.
func (s *scanner) charts() {
	root, ok := s.root()
	charts, _ := filepath.Glob(filepath.Join(root, "charts", "*", "Chart.yaml"))
	if !ok {
		return
	}
	for _, abs := range charts {
		rel, _ := filepath.Rel(root, abs)
		rel = filepath.ToSlash(rel)
		if _, err := s.git("diff", "--quiet", s.mergebase, "HEAD", "--", rel); err == nil {
			continue
		}
		base := map[string]bool{}
		if b, err := s.git("show", s.mergebase+":"+rel); err == nil {
			for _, l := range chartDeps(b) {
				base[l] = true
			}
		}
		cur, err := s.o.readRel(rel)
		if err != nil {
			continue
		}
		for _, l := range chartDeps(cur) {
			f := strings.Fields(l)
			if len(f) == 0 || base[l] {
				continue
			}
			name, ver, repo := f[0], "", ""
			if len(f) > 1 {
				ver = f[1]
			}
			if len(f) > 2 {
				repo = f[2]
			}
			if s.once("chart " + name + " " + ver) {
				s.checkChartDep(name, ver, repo)
			}
		}
	}
}

func (s *scanner) root() (string, bool) {
	out, err := s.git("rev-parse", "--show-toplevel")
	if err != nil {
		return "", false
	}
	return strings.TrimSpace(string(out)), true
}

// 7. pnpm lockfiles (ADR 0079): every pnpm-lock.yaml in the tree, whichever directory it is in. pnpm's own
// minimumReleaseAge gates an install; this dates the versions a pull request puts in a lockfile, so a
// hand-edited lockfile or a project without the setting is checked as well. A package key is a line with two
// spaces of indent, `name@version:` or `'@scope/name@version(peers)':`, in `packages:` and `snapshots:`.
func (s *scanner) lockfiles() {
	for _, a := range s.addedLines("pnpm-lock.yaml", "**/pnpm-lock.yaml") {
		if name, ver, ok := lockPkg(a.line); ok && s.once("npm "+name+" "+ver) {
			s.checkNPM(name, ver)
		}
	}
}
