// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// usnRow is one (notice, binary) pair of the Ubuntu:24.04:LTS records: the notice id, its date, the
// binary and the binary version the notice fixes, the CVEs and the Ubuntu priorities.
type usnRow struct{ id, published, binary, version, cves, priority string }

// line is the row as the bash form's TSV line; sorting these lines is what ordered its report.
func (r usnRow) line() string {
	return strings.Join([]string{r.id, r.published, r.binary, r.version, r.cves, r.priority}, "\t")
}

// usnLookup reads the canonical/ubuntu-security-notices checkout (or its osv/usn directory) for the
// binaries in names. state is "ok", or says why the lookup could not run: "skipped: ..." or "FAILED: ...".
// A lookup that could not run is reported as FAILED, never as "none found".
func usnLookup(usnDir string, names []string) (rows []usnRow, state string) {
	if usnDir == "" {
		return nil, "skipped: no --usn-dir given"
	}
	dir := usnDir
	if st, err := os.Stat(filepath.Join(dir, "osv", "usn")); err == nil && st.IsDir() {
		dir = filepath.Join(dir, "osv", "usn")
	}
	if st, err := os.Stat(dir); err != nil || !st.IsDir() {
		return nil, "FAILED: " + usnDir + " has no osv/usn directory"
	}
	entries, err := os.ReadDir(dir)
	var files []string
	for _, e := range entries {
		if ok, _ := filepath.Match("USN-*.json", e.Name()); ok && !e.IsDir() {
			files = append(files, filepath.Join(dir, e.Name()))
		}
	}
	if err != nil || len(files) == 0 {
		return nil, "FAILED: no USN-*.json under " + dir
	}
	want := map[string]bool{}
	for _, n := range names {
		want[n] = true
	}
	for _, f := range files {
		got, err := readUSN(f, want)
		if err != nil {
			// The bash form ran jq, so the text starts with "jq"; the rest is the parser's.
			msg := err.Error()
			if len(msg) > 300 {
				msg = msg[:300]
			}
			return nil, "FAILED: jq over " + dir + ": " + msg
		}
		rows = append(rows, got...)
	}
	return rows, "ok"
}

func readUSN(path string, want map[string]bool) ([]usnRow, error) {
	f, err := os.Open(path) //nolint:gosec // a record of the --usn-dir checkout
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	dec := json.NewDecoder(f)
	var rows []usnRow
	for {
		var v any
		if err := dec.Decode(&v); errors.Is(err, io.EOF) {
			return rows, nil
		} else if err != nil {
			return nil, fmt.Errorf("%s: %w", filepath.Base(path), err)
		}
		rows = append(rows, usnRows(v, want)...)
	}
}

func asMap(v any) map[string]any { m, _ := v.(map[string]any); return m }
func asList(v any) []any {
	switch t := v.(type) {
	case []any:
		return t
	case map[string]any:
		out := make([]any, 0, len(t))
		for _, x := range t {
			out = append(out, x)
		}
		return out
	}
	return nil
}

// text is jq's string form of a scalar as join and @tsv print it: null is empty.
func text(v any) string {
	switch t := v.(type) {
	case nil:
		return ""
	case string:
		return t
	}
	b, _ := json.Marshal(v)
	return string(b)
}

// usnRows is the jq program of the bash form for one record: the affected entries of the
// Ubuntu:24.04:LTS ecosystem, their binaries that are in want, with the CVE ids and the Ubuntu priorities.
func usnRows(rec any, want map[string]bool) []usnRow {
	r := asMap(rec)
	var rows []usnRow
	for _, a := range asList(r["affected"]) {
		am := asMap(a)
		if text(asMap(am["package"])["ecosystem"]) != "Ubuntu:24.04:LTS" {
			continue
		}
		cves := asList(asMap(asMap(am["database_specific"])["cves_map"])["cves"])
		var ids, sev []string
		for _, c := range cves {
			cm := asMap(c)
			ids = append(ids, text(cm["id"]))
			for _, s := range asList(cm["severity"]) {
				if sm := asMap(s); text(sm["type"]) == "Ubuntu" {
					sev = append(sev, text(sm["score"]))
				}
			}
		}
		sort.Strings(sev)
		var uniq []string
		for i, s := range sev {
			if i == 0 || s != sev[i-1] {
				uniq = append(uniq, s)
			}
		}
		for _, b := range asList(asMap(am["ecosystem_specific"])["binaries"]) {
			bm := asMap(b)
			name, _ := bm["binary_name"].(string)
			if !want[name] {
				continue
			}
			rows = append(rows, usnRow{
				id: text(r["id"]), published: text(r["published"]), binary: name, version: text(bm["binary_version"]),
				cves: strings.Join(ids, ","), priority: strings.Join(uniq, ","),
			})
		}
	}
	return rows
}

// sortedUnique is `sort -u` on the TSV lines of the rows.
func sortedUnique(rows []usnRow) []usnRow {
	sort.SliceStable(rows, func(i, j int) bool { return rows[i].line() < rows[j].line() })
	var out []usnRow
	for i, r := range rows {
		if i == 0 || r.line() != rows[i-1].line() {
			out = append(out, r)
		}
	}
	return out
}
