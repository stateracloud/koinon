// SPDX-License-Identifier: Apache-2.0

package main

import (
	"sort"
	"strings"
)

// pkgRec is one stanza of a Packages index, reduced to what the bump reads.
type pkgRec struct {
	name, ver string
	deps      []string // the first alternative of every Depends and Pre-Depends group, no version, no :any
	provides  []string // the names of the Provides entries, no version
	filename  string
	sha256    string
}

// index holds the records of all suites and components of one architecture of one snapshot, in the order
// they were added (the order of the concatenated file of the bash form).
type index struct {
	recs   []pkgRec
	byName map[string][]int
	byProv map[string][]int
}

func newIndex() *index {
	return &index{byName: map[string][]int{}, byProv: map[string][]int{}}
}

func (x *index) add(recs []pkgRec) {
	for _, r := range recs {
		i := len(x.recs)
		x.recs = append(x.recs, r)
		x.byName[r.name] = append(x.byName[r.name], i)
		for _, p := range r.provides {
			x.byProv[p] = append(x.byProv[p], i)
		}
	}
}

// field is awk's $2: the second whitespace-separated word of a line.
func field(line string) string {
	f := strings.Fields(line)
	if len(f) < 2 {
		return ""
	}
	return f[1]
}

// afterColon is awk's substr($0, index($0, ": ") + 2).
func afterColon(line string) string {
	i := strings.Index(line, ": ")
	if i < 0 {
		return ""
	}
	return line[i+2:]
}

// splitList is awk's split(s, a, /, */) (an empty s gives no element).
func splitList(s, sep string) []string {
	if s == "" {
		return nil
	}
	var out []string
	for _, p := range strings.Split(s, sep) {
		out = append(out, strings.TrimLeft(p, " "))
	}
	return out
}

// trimAt is sub(/[chars].*/, "", k): everything from the first of chars on is dropped.
func trimAt(k, chars string) string {
	if i := strings.IndexAny(k, chars); i >= 0 {
		return k[:i]
	}
	return k
}

// parseIndex reads a decompressed Packages index. The rules are those of the awk programs of the bash
// form (index_records and deb_info): a stanza ends at a blank line, a Package line or the end of the data.
func parseIndex(data []byte) []pkgRec {
	var recs []pkgRec
	var p, v, dep, prov, fn, sha string
	flush := func() {
		if p == "" {
			return
		}
		r := pkgRec{name: p, ver: v, filename: fn, sha256: sha}
		for _, k := range splitList(prov, ",") {
			k = trimAt(strings.TrimSpace(k), " (")
			if k != "" {
				r.provides = append(r.provides, k)
			}
		}
		for _, g := range splitList(dep, ",") {
			k := trimAt(strings.SplitN(g, "|", 2)[0], " (")
			k = strings.TrimSpace(k)
			k = trimAt(k, ":")
			if k != "" {
				r.deps = append(r.deps, k)
			}
		}
		recs = append(recs, r)
		p, v, dep, prov, fn, sha = "", "", "", "", "", ""
	}
	for _, line := range strings.Split(string(data), "\n") {
		switch {
		case strings.HasPrefix(line, "Package: "):
			flush()
			p = field(line)
		case strings.HasPrefix(line, "Version: "):
			v = field(line)
		case strings.HasPrefix(line, "Depends: "), strings.HasPrefix(line, "Pre-Depends: "):
			if dep != "" {
				dep += ", "
			}
			dep += afterColon(line)
		case strings.HasPrefix(line, "Provides: "):
			prov = afterColon(line)
		case strings.HasPrefix(line, "Filename: "):
			fn = field(line)
		case strings.HasPrefix(line, "SHA256: "):
			sha = field(line)
		case line == "":
			flush()
		}
	}
	flush()
	return recs
}

// debInfo is the Filename and SHA256 of that exact package version: the first stanza that has both.
func (x *index) debInfo(name, ver string) (filename, sha string, ok bool) {
	for _, i := range x.byName[name] {
		if r := x.recs[i]; r.ver == ver && r.filename != "" && r.sha256 != "" {
			return r.filename, r.sha256, true
		}
	}
	return "", "", false
}

// closure is the version of the named packages and of everything they depend on: Depends and Pre-Depends,
// first alternative, highest version; a virtual name resolves to its first provider by name. apt installs
// the highest candidate of each, so this is what the snapshot decides for the image. It over-approximates
// (what the base image already has is included), which only means a snapshot move is proposed when a
// package the image may contain got newer.
func (x *index) closure(names []string) map[string]string {
	want := map[string]bool{}
	for _, n := range names {
		want[n] = true
	}
	for {
		grew := false
		ver := map[string]string{}
		deps := map[string][]string{}
		prov := map[string][]string{}
		for n := range want {
			for _, i := range x.byName[n] {
				r := x.recs[i]
				if ver[n] == "" || debGt(r.ver, ver[n]) {
					ver[n] = r.ver
					deps[n] = r.deps
				}
			}
			for _, i := range x.byProv[n] {
				prov[n] = append(prov[n], x.recs[i].name)
			}
		}
		for n := range ver {
			for _, d := range deps[n] {
				if !want[d] {
					want[d] = true
					grew = true
				}
			}
		}
		keys := make([]string, 0, len(want)) // the loop adds to want; a new key waits for the next round
		for k := range want {
			keys = append(keys, k)
		}
		for _, pv := range keys {
			if ver[pv] != "" || len(prov[pv]) == 0 {
				continue
			}
			sort.Strings(prov[pv])
			if first := prov[pv][0]; !want[first] {
				want[first] = true
				grew = true
			}
		}
		if !grew {
			return ver
		}
	}
}
