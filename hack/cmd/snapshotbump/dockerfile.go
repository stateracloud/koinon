// SPDX-License-Identifier: Apache-2.0

package main

import (
	"regexp"
	"strings"
)

type pin struct{ name, version string }

var (
	pinRe       = regexp.MustCompile(`^[[:space:]]+([a-z0-9][a-z0-9+.-]*)=([^[:space:]\\]+)([[:space:]]*\\)?$`)
	curSnapRe   = regexp.MustCompile(`^ARG UBUNTU_SNAPSHOT=([0-9]{8}T[0-9]{6}Z)[[:space:]]*$`)
	suitesRe    = regexp.MustCompile(`Suites: ([a-z -]+)\\nComponents: ([a-z ]+)\\n`)
	caAddRe     = regexp.MustCompile(`^ADD --checksum=sha256:([0-9a-f]{64}) \\$`)
	caURLRe     = regexp.MustCompile(`^[[:space:]]+https://snapshot\.ubuntu\.com/ubuntu/\$\{UBUNTU_SNAPSHOT\}/(pool/[^[:space:]]*/ca-certificates_([^[:space:]_]+)_all\.deb)[[:space:]]`)
	installLine = "install -y --no-install-recommends \\"
)

// readLines splits as `while read -r line` does: a last line without a newline is lost.
func readLines(text string) []string {
	lines := strings.Split(text, "\n")
	return lines[:len(lines)-1]
}

// readLinesKeep splits as `while read -r line || [[ -n $line ]]` does: a last line without a newline stays.
func readLinesKeep(text string) []string {
	lines := strings.Split(text, "\n")
	if lines[len(lines)-1] == "" {
		return lines[:len(lines)-1]
	}
	return lines
}

// parsePins reads the `name=version \` lines of the apt install list.
func parsePins(text string) []pin {
	var pins []pin
	in := false
	for _, line := range readLines(text) {
		if !in {
			in = strings.HasSuffix(line, installLine)
			continue
		}
		m := pinRe.FindStringSubmatch(line)
		if m == nil {
			break
		}
		pins = append(pins, pin{m[1], m[2]})
	}
	return pins
}

// currentSnapshot is the ID in the first `ARG UBUNTU_SNAPSHOT=ID` line, "" when there is none.
func currentSnapshot(text string) string {
	for _, line := range strings.Split(text, "\n") {
		if m := curSnapRe.FindStringSubmatch(line); m != nil {
			return m[1]
		}
	}
	return ""
}

// parseSources reads the Suites and Components of the deb822 source the Dockerfile writes with printf.
func parseSources(text string) (suites, comps []string, ok bool) {
	m := suitesRe.FindStringSubmatch(text)
	if m == nil {
		return nil, nil, false
	}
	return strings.Fields(m[1]), strings.Fields(m[2]), true
}

// parseCaBootstrap reads the ca-certificates .deb that the ca-bootstrap stage fetches: an
// `ADD --checksum=sha256:<64 hex> \` line and, on the next line, the snapshot URL of the .deb.
func parseCaBootstrap(text string) (sum, path string, ok bool) {
	for _, line := range readLines(text) {
		if sum != "" {
			if m := caURLRe.FindStringSubmatch(line); m != nil {
				return sum, m[1], true
			}
		}
		sum = ""
		if m := caAddRe.FindStringSubmatch(line); m != nil {
			sum = m[1]
		}
	}
	return "", "", false
}

// bumpPlan is what --write changes in the Dockerfile.
type bumpPlan struct {
	curSnapshot, snapshot string
	caSumOld, caSumNew    string
	caPathOld, caPathNew  string
	changed               []string          // the pins whose version moves
	pinned, cand          map[string]string // the version in the file and the new one, by name
}

// rewriteDockerfile moves the snapshot ARG, the ca-bootstrap checksum and URL and the changed pins, and
// nothing else. A pin line is rewritten only when it still holds the version the run read.
func rewriteDockerfile(text string, p bumpPlan) string {
	var out strings.Builder
	for _, line := range readLinesKeep(text) {
		switch {
		case line == "ARG UBUNTU_SNAPSHOT="+p.curSnapshot:
			line = "ARG UBUNTU_SNAPSHOT=" + p.snapshot
		case line == "ADD --checksum=sha256:"+p.caSumOld+" \\":
			line = "ADD --checksum=sha256:" + p.caSumNew + " \\"
		case hasPathThenSpace(line, p.caPathOld):
			line = strings.Replace(line, p.caPathOld, p.caPathNew, 1)
		default:
			for _, n := range p.changed {
				re := regexp.MustCompile(`^([[:space:]]+)` + regexp.QuoteMeta(n) + `=([^[:space:]\\]+)(.*)$`)
				if m := re.FindStringSubmatch(line); m != nil && m[2] == p.pinned[n] {
					line = m[1] + n + "=" + p.cand[n] + m[3]
					break
				}
			}
		}
		out.WriteString(line)
		out.WriteByte('\n')
	}
	return out.String()
}

// hasPathThenSpace is the glob *"/$path"[[:space:]]*: the path after a slash and before a white space.
func hasPathThenSpace(line, path string) bool {
	needle := "/" + path
	for i := 0; ; {
		j := strings.Index(line[i:], needle)
		if j < 0 {
			return false
		}
		k := i + j + len(needle)
		if k < len(line) && strings.ContainsRune(" \t\n\v\f\r", rune(line[k])) {
			return true
		}
		i += j + 1
	}
}

// rewriteReadme replaces the old snapshot ID in every line and ends the file with a newline.
func rewriteReadme(text, cur, snapshot string) string {
	var out strings.Builder
	for _, line := range readLinesKeep(text) {
		out.WriteString(strings.ReplaceAll(line, cur, snapshot))
		out.WriteByte('\n')
	}
	return out.String()
}
