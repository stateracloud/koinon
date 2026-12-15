// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"regexp"
	"sort"
	"strings"
)

// The line parsers of the age check. Each is one pure function, so a spec can give it a line.

// imageLocation maps an image name (no tag, no digest) to the host of its registry API and the repository.
// Docker Hub names, with or without a docker.io or index.docker.io prefix, go to registry-1.docker.io:
// docker.io itself serves no registry API.
func imageLocation(name string) (host, repo string) {
	first, _, _ := strings.Cut(name, "/")
	if strings.Contains(name, "/") && (strings.Contains(first, ".") || strings.Contains(first, ":") || first == "localhost") {
		host, repo = first, name[len(first)+1:]
	} else {
		host, repo = "docker.io", name
	}
	if host == "docker.io" || host == "index.docker.io" {
		host = "registry-1.docker.io"
		if !strings.Contains(repo, "/") {
			repo = "library/" + repo
		}
	}
	return host, repo
}

const ociCreated = "org.opencontainers.image.created"

// ociAnnotationCreated is org.opencontainers.image.created of a manifest, an index, and each descriptor of an
// index, in that order. Text that is no JSON object gives nothing.
func ociAnnotationCreated(doc []byte) []string {
	var d struct {
		Annotations map[string]any   `json:"annotations"`
		Manifests   []map[string]any `json:"manifests"`
	}
	if json.Unmarshal(doc, &d) != nil {
		return nil
	}
	var out []string
	add := func(a map[string]any) {
		if s, ok := a[ociCreated].(string); ok && s != "" {
			out = append(out, s)
		}
	}
	add(d.Annotations)
	for _, m := range d.Manifests {
		if a, ok := m["annotations"].(map[string]any); ok {
			add(a)
		}
	}
	return out
}

var (
	rePMPin       = regexp.MustCompile(`"packageManager"[[:space:]]*:[[:space:]]*"([a-z]+)@([0-9][0-9A-Za-z.-]*)(\+[^"]*)?"`)
	rePNPMArg     = regexp.MustCompile(`^[[:space:]]*ARG[[:space:]]+PNPM_VERSION=([0-9][0-9A-Za-z.-]*)[[:space:]]*$`)
	reSnapshotArg = regexp.MustCompile(`^[[:space:]]*ARG[[:space:]]+UBUNTU_SNAPSHOT=([0-9]{4})([0-9]{2})([0-9]{2})T([0-9]{2})([0-9]{2})([0-9]{2})Z[[:space:]]*$`)
	reLockKey     = regexp.MustCompile(`^  '?((@[^/@' ]+/)?[^/@' ]+)@([0-9][^(': ]*)`)
)

// pmPin is the package and version of a `"packageManager": "pnpm@X"` pin of a package.json or the
// `ARG PNPM_VERSION=X` default of a Dockerfile (ADR 0079 amendment, old issue 450).
func pmPin(line string) (pkg, ver string, ok bool) {
	if m := rePMPin.FindStringSubmatch(line); m != nil {
		return m[1], m[2], true
	}
	if m := rePNPMArg.FindStringSubmatch(line); m != nil {
		return "pnpm", m[1], true
	}
	return "", "", false
}

// snapshotPin is the ISO 8601 time of an `ARG UBUNTU_SNAPSHOT=YYYYMMDDTHHMMSSZ` line.
func snapshotPin(line string) (iso string, ok bool) {
	m := reSnapshotArg.FindStringSubmatch(line)
	if m == nil {
		return "", false
	}
	return m[1] + "-" + m[2] + "-" + m[3] + "T" + m[4] + ":" + m[5] + ":" + m[6] + "Z", true
}

// lockPkg is the package and version of a registry package key of a pnpm lockfile: two spaces of indent,
// `name@version:` or `'@scope/name@version(peers)':`. Any other line gives nothing.
func lockPkg(line string) (name, ver string, ok bool) {
	m := reLockKey.FindStringSubmatch(line)
	if m == nil {
		return "", "", false
	}
	return m[1], m[3], true
}

var (
	reMiseAqua    = regexp.MustCompile(`^"?(aqua|github):([A-Za-z0-9._-]+/[A-Za-z0-9._-]+)"?[[:space:]]*=[[:space:]]*"([^"[:space:]]+)"`)
	reMiseMin     = regexp.MustCompile(`^min_version[[:space:]]*=`)
	reMiseMinVer  = regexp.MustCompile(`"([0-9]{4}\.[0-9]+\.[0-9]+)"`)
	reMiseAnyTool = regexp.MustCompile(`^"?([A-Za-z0-9._:/@-]+)"?[[:space:]]*=[[:space:]]*("|\{)`)
)

// misePinResult is one pin of a mise.toml line: a repository and its version, or a tool that cannot be dated
// (repo then holds its name).
type misePinResult struct {
	repo, ver string
	undatable bool
}

// misePin lists the pins of a mise.toml line (ADR 0124): `"aqua:<owner>/<repo>" = "<version>"`, the pinned
// mise version of `min_version` (a plain string or a { hard, soft } table), and any other tool, which cannot
// be dated and fails closed. Another line gives nothing.
func misePin(line string) []misePinResult {
	if m := reMiseAqua.FindStringSubmatch(line); m != nil {
		return []misePinResult{{repo: m[2], ver: m[3]}}
	}
	if reMiseMin.MatchString(line) {
		var out []misePinResult
		for {
			m := reMiseMinVer.FindStringSubmatch(line)
			if m == nil {
				return out
			}
			out = append(out, misePinResult{repo: "jdx/mise", ver: m[1]})
			line = strings.Replace(line, `"`+m[1]+`"`, "", 1)
		}
	}
	if m := reMiseAnyTool.FindStringSubmatch(line); m != nil && m[1] != "experimental" {
		return []misePinResult{{repo: m[1], undatable: true}}
	}
	return nil
}

var reVarRef = regexp.MustCompile(`\$\{?([A-Za-z_][A-Za-z0-9_]*)\}?`)

// sedValues is what the three sed commands of the bash form print for the name over the text of a file: the
// default of `ARG NAME=`, `ENV NAME=`, `NAME=`, a YAML `NAME: ` entry (also a list item) and `${NAME:=...}`.
// Each command works on the output of the one before it, as sed does.
func sedValues(text, name string, extra *regexp.Regexp) []string {
	n := regexp.QuoteMeta(name)
	cmds := []struct {
		re  *regexp.Regexp
		grp string
	}{
		{regexp.MustCompile(`^[[:space:]]*(ARG|ENV)?[[:space:]]*` + n + `=["']?([^"' ]+)["']?.*`), "${2}"},
		{regexp.MustCompile(`^[[:space:]]*(-[[:space:]]*)?` + n + `:[[:space:]]+["']?([^"' #]+)["']?.*`), "${2}"},
		{regexp.MustCompile(`.*\$\{` + n + `:=([^}]+)\}.*`), "${1}"},
	}
	if extra != nil {
		cmds = []struct {
			re  *regexp.Regexp
			grp string
		}{{extra, "${1}"}}
	}
	set := map[string]bool{}
	for _, line := range strings.Split(text, "\n") {
		for _, cmd := range cmds {
			if cmd.re.MatchString(line) {
				line = cmd.re.ReplaceAllString(line, cmd.grp)
				set[line] = true
			}
		}
	}
	var out []string
	for v := range set {
		out = append(out, v)
	}
	sort.Strings(out)
	return out
}

// expandVars replaces ${NAME} and $NAME in a URL with the default the same file gives NAME (so a version kept
// in a variable is dated), else the value of hack/versions.env, which the workflows load as ${{ env.NAME }}.
// A name that neither defines, or that the file defines with two different values, is left as it is, and
// dating the URL then fails (fail closed). It stops at the first name it cannot expand.
func expandVars(read func(rel string) ([]byte, error), file, url string) string {
	for range 64 {
		m := reVarRef.FindStringSubmatch(url)
		if m == nil {
			break
		}
		name := m[1]
		var vals []string
		if b, err := read(file); err == nil {
			vals = sedValues(string(b), name, nil)
		}
		if len(vals) == 0 {
			if b, err := read("hack/versions.env"); err == nil {
				vals = sedValues(string(b), name, regexp.MustCompile(`^`+regexp.QuoteMeta(name)+`=([A-Za-z0-9._+-]+)$`))
			}
		}
		if len(vals) != 1 {
			break
		}
		url = strings.ReplaceAll(url, "${"+name+"}", vals[0])
		url = strings.ReplaceAll(url, "$"+name, vals[0])
	}
	return url
}
