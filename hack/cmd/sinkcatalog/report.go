// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"

	"github.com/stateracloud/koinon/internal/mcpservers"
	"github.com/stateracloud/koinon/internal/sinkcatalog"
)

// The report of the scheduled check (#1929) has one block for each entry whose newest release changed a reviewed
// tool, and nothing for an unchanged entry:
//
//	entry <id> <version> <digest>
//	changed <tool> <new pin hash>
//	gone <tool>
//
// The job that writes it runs upstream code, so the job that reads it takes it as untrusted data (ParseReport).

// Change is one catalogued tool of an entry that the newest release changed (Hash set) or no longer lists.
type Change struct {
	Tool string
	Hash string // empty: gone
}

// EntryReport is the block of one entry.
type EntryReport struct {
	Entry   string
	Version string
	Digest  string
	Changes []Change
}

// Changes compares a release's pin hashes with an entry: each catalogued tool whose hash is not reviewed, or that
// is gone, in the order of the entry. A tool the entry does not name is not a change: it keeps the default.
func Changes(s sinkcatalog.Server, hashes map[string]string) []Change {
	var out []Change
	for _, t := range s.Tools {
		h, ok := hashes[t.Name]
		switch {
		case !ok:
			out = append(out, Change{Tool: t.Name})
		case !slices.Contains(t.Hashes, h):
			out = append(out, Change{Tool: t.Name, Hash: h})
		}
	}
	return out
}

// Watch checks the newest release of each entry: it asks the registry for it, records its tools/list response and
// writes a block for each entry with a change. It stops at the first entry it cannot check, so a broken recipe
// fails the job and is seen.
func Watch(ctx context.Context, c sinkcatalog.Catalog, latest func(context.Context, sinkcatalog.Upstream) (Release, error),
	record func(context.Context, sinkcatalog.Server, Release) ([]byte, error), w io.Writer,
) error {
	for _, s := range c.Servers {
		rel, err := latest(ctx, s.Upstream)
		if err != nil {
			return fmt.Errorf("entry %s: %w", s.ID, err)
		}
		raw, err := record(ctx, s, rel)
		if err != nil {
			return fmt.Errorf("entry %s release %s: %w", s.ID, rel.Version, err)
		}
		hashes, err := mcpservers.PinHashesOfToolList(raw)
		if err != nil {
			return fmt.Errorf("entry %s release %s: %w", s.ID, rel.Version, err)
		}
		changes := Changes(s, hashes)
		if len(changes) == 0 {
			continue
		}
		if err := writeBlock(w, EntryReport{Entry: s.ID, Version: rel.Version, Digest: rel.Digest, Changes: changes}); err != nil {
			return err
		}
	}
	return nil
}

func writeBlock(w io.Writer, r EntryReport) error {
	if _, err := fmt.Fprintf(w, "entry %s %s %s\n", r.Entry, r.Version, r.Digest); err != nil {
		return err
	}
	for _, c := range r.Changes {
		var err error
		if c.Hash == "" {
			_, err = fmt.Fprintf(w, "gone %s\n", c.Tool)
		} else {
			_, err = fmt.Fprintf(w, "changed %s %s\n", c.Tool, c.Hash)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// Bounds of a report: a real one has a few lines for each of a few entries.
const (
	maxReportBytes = 64 << 10
	maxReportLines = 500
)

var (
	entryLineRE   = regexp.MustCompile(`^entry ([a-z0-9][a-z0-9-]{0,62}) (\S{1,80}) (\S{1,100})$`)
	changedLineRE = regexp.MustCompile(`^changed ([A-Za-z0-9_.-]{1,128}) ([0-9a-f]{64})$`)
	goneLineRE    = regexp.MustCompile(`^gone ([A-Za-z0-9_.-]{1,128})$`)
)

// ParseReport reads a report as untrusted data. Each line must match its pattern exactly, each entry must be an
// entry of c (the catalog of the reading job's own checkout), each tool a tool of that entry, the version a release
// version and the digest a digest; an entry comes once and has at least one change. Anything else refuses the
// whole report.
func ParseReport(r io.Reader, c sinkcatalog.Catalog) ([]EntryReport, error) {
	raw, err := io.ReadAll(io.LimitReader(r, maxReportBytes+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > maxReportBytes {
		return nil, fmt.Errorf("the report is larger than %d bytes", maxReportBytes)
	}
	if n := strings.Count(string(raw), "\n"); n > maxReportLines {
		return nil, fmt.Errorf("the report has more than %d lines", maxReportLines)
	}
	var out []EntryReport
	var cur *EntryReport
	var entry sinkcatalog.Server
	seen := map[string]bool{}
	sc := bufio.NewScanner(strings.NewReader(string(raw)))
	sc.Buffer(make([]byte, 0, 4096), 4096)
	n := 0
	for sc.Scan() {
		n++
		line := sc.Text()
		if m := entryLineRE.FindStringSubmatch(line); m != nil {
			e, ok := c.Entry(m[1])
			if !ok {
				return nil, fmt.Errorf("line %d: %q is not an entry of the catalog", n, m[1])
			}
			if seen[m[1]] {
				return nil, fmt.Errorf("line %d: the entry %s comes twice", n, m[1])
			}
			if !releaseVersionRE.MatchString(m[2]) || !digestRE.MatchString(m[3]) {
				return nil, fmt.Errorf("line %d: not a release version and a digest", n)
			}
			if cur != nil && len(cur.Changes) == 0 {
				return nil, fmt.Errorf("line %d: the entry %s has no change", n, cur.Entry)
			}
			seen[m[1]] = true
			out = append(out, EntryReport{Entry: m[1], Version: m[2], Digest: m[3]})
			cur, entry = &out[len(out)-1], e
			continue
		}
		var ch Change
		switch m1, m2 := changedLineRE.FindStringSubmatch(line), goneLineRE.FindStringSubmatch(line); {
		case m1 != nil:
			ch = Change{Tool: m1[1], Hash: m1[2]}
		case m2 != nil:
			ch = Change{Tool: m2[1]}
		default:
			return nil, fmt.Errorf("line %d does not match the report format", n)
		}
		if cur == nil {
			return nil, fmt.Errorf("line %d: a change before any entry", n)
		}
		if !slices.ContainsFunc(entry.Tools, func(t sinkcatalog.Tool) bool { return t.Name == ch.Tool }) {
			return nil, fmt.Errorf("line %d: %q is not a reviewed tool of %s", n, ch.Tool, cur.Entry)
		}
		if slices.ContainsFunc(cur.Changes, func(x Change) bool { return x.Tool == ch.Tool }) {
			return nil, fmt.Errorf("line %d: the tool %s comes twice", n, ch.Tool)
		}
		cur.Changes = append(cur.Changes, ch)
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("line %d: %w", n+1, err)
	}
	if cur != nil && len(cur.Changes) == 0 {
		return nil, fmt.Errorf("the entry %s has no change", cur.Entry)
	}
	return out, nil
}

// IssueTitle is the title of the open issue of an entry; the workflow finds the open issue by it.
func IssueTitle(entry string) string { return "Sink catalog: " + entry + " changed upstream" }

// Marker is a line of the issue text that names one report of an entry: the workflow adds no comment when the
// issue already has it, so a weekly run does not repeat itself.
func Marker(r EntryReport) string {
	h := sha256.New()
	_ = writeBlock(h, r)
	return "<!-- sinkcatalog-report " + r.Entry + " " + hex.EncodeToString(h.Sum(nil))[:16] + " -->"
}

// IssueBody is the text of the issue (or comment) of an entry: fixed text, the fields ParseReport accepted, and the
// reviewed hashes from the reading job's own catalog.
func IssueBody(c sinkcatalog.Catalog, r EntryReport) (string, error) {
	e, ok := c.Entry(r.Entry)
	if !ok {
		return "", errors.New("no such entry")
	}
	var b strings.Builder
	fmt.Fprintf(&b, "The newest release of the server of the sink catalog entry `%s` changes reviewed tools.\n\n", r.Entry)
	fmt.Fprintf(&b, "- Release: `%s` (%s `%s`)\n", r.Version, e.Upstream.Registry, e.Upstream.Package)
	if r.Digest != "-" {
		fmt.Fprintf(&b, "- Registry digest: `%s`\n", r.Digest)
	}
	fmt.Fprintf(&b, "- Catalog version: `%s`\n\n", c.Version)
	b.WriteString("| Tool | Change | Reviewed hashes | New hash |\n| --- | --- | --- | --- |\n")
	for _, ch := range r.Changes {
		var reviewed []string
		for _, t := range e.Tools {
			if t.Name == ch.Tool {
				reviewed = t.Hashes
			}
		}
		kind, newHash := "changed", "`"+ch.Hash+"`"
		if ch.Hash == "" {
			kind, newHash = "gone", "-"
		}
		fmt.Fprintf(&b, "| `%s` | %s | `%s` | %s |\n", ch.Tool, kind, strings.Join(reviewed, "`, `"), newHash)
	}
	b.WriteString("\nUntil the catalog has the new hash, these tools keep the default on a linked server: `external-high`, the server's legs, `ask`. ")
	b.WriteString("Record the release's tool list, read the new text and update the entry as `docs/dev/sink-catalog.md` says (\"When upstream changes\"). ")
	b.WriteString("The scheduled workflow `sink-catalog-watch` opened this issue.\n\n")
	b.WriteString(Marker(r) + "\n")
	return b.String(), nil
}
