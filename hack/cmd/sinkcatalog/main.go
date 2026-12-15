// SPDX-License-Identifier: Apache-2.0

// Command sinkcatalog computes and checks the pin hashes of the sink catalog
// (internal/sinkcatalog, ADR 0092 amendment 2026-12-14, #1065).
//
// A hash is never written by hand. It comes from a recorded tools/list response of a server
// release (internal/sinkcatalog/toollists/), through the same functions the sync uses
// (mcpservers.PinHashesOfToolList).
//
//	go run ./hack/cmd/sinkcatalog hash FILE
//	    Prints "<tool> <pin hash>" for each tool of a recorded tools/list response.
//	go run ./hack/cmd/sinkcatalog check
//	    Checks the built-in catalog: each reviewed hash of a tool comes from a recorded list of one
//	    of the entry's releases, and each release's list is in the repository. Exits 1 on a problem.
//	go run ./hack/cmd/sinkcatalog diff -entry ID FILE
//	    Compares a new tools/list response of a server with the entry: prints each catalogued tool
//	    whose hash is not reviewed, and each tool the entry does not name. Exits 1 when a catalogued
//	    tool's hash is not reviewed: a scheduled job uses this to open an issue.
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"sort"

	"github.com/stateracloud/koinon/internal/mcpservers"
	"github.com/stateracloud/koinon/internal/sinkcatalog"
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		_, _ = fmt.Fprintln(stderr, "usage: sinkcatalog hash FILE | check | diff -entry ID FILE")
		return 2
	}
	switch args[0] {
	case "hash":
		if len(args) != 2 {
			_, _ = fmt.Fprintln(stderr, "usage: sinkcatalog hash FILE")
			return 2
		}
		raw, err := os.ReadFile(args[1]) // #nosec G304 G703 -- a maintainer's own file
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "sinkcatalog: %v\n", err)
			return 1
		}
		hashes, err := mcpservers.PinHashesOfToolList(raw)
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "sinkcatalog: %s: %v\n", args[1], err)
			return 1
		}
		for _, name := range sortedKeys(hashes) {
			_, _ = fmt.Fprintf(stdout, "%s %s\n", name, hashes[name])
		}
		return 0
	case "check":
		if err := Check(sinkcatalog.Default(), readEmbedded); err != nil {
			_, _ = fmt.Fprintf(stderr, "sinkcatalog: %v\n", err)
			return 1
		}
		_, _ = fmt.Fprintln(stdout, "sinkcatalog: every reviewed hash comes from a recorded tool list")
		return 0
	case "diff":
		fs := flag.NewFlagSet("diff", flag.ContinueOnError)
		fs.SetOutput(stderr)
		entry := fs.String("entry", "", "the catalog id of the server")
		if err := fs.Parse(args[1:]); err != nil || *entry == "" || fs.NArg() != 1 {
			_, _ = fmt.Fprintln(stderr, "usage: sinkcatalog diff -entry ID FILE")
			return 2
		}
		s, ok := sinkcatalog.Default().Entry(*entry)
		if !ok {
			_, _ = fmt.Fprintf(stderr, "sinkcatalog: no entry %q\n", *entry)
			return 2
		}
		raw, err := os.ReadFile(fs.Arg(0)) // #nosec G304 G703 -- a maintainer's own file
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "sinkcatalog: %v\n", err)
			return 1
		}
		hashes, err := mcpservers.PinHashesOfToolList(raw)
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "sinkcatalog: %s: %v\n", fs.Arg(0), err)
			return 1
		}
		changed := Diff(s, hashes, stdout)
		if changed {
			return 1
		}
		return 0
	}
	_, _ = fmt.Fprintf(stderr, "sinkcatalog: unknown command %q\n", args[0])
	return 2
}

func readEmbedded(name string) ([]byte, error) {
	return sinkcatalog.ToolLists.ReadFile("toollists/" + name)
}

// Check reports each reviewed hash that no recorded list of the entry's releases yields, and each
// release whose list cannot be read or hashed.
func Check(c sinkcatalog.Catalog, read func(string) ([]byte, error)) error {
	var errs []error
	for _, s := range c.Servers {
		recorded := map[string][]string{}
		for _, r := range s.Releases {
			raw, err := read(r.ToolList)
			if err != nil {
				errs = append(errs, fmt.Errorf("entry %s release %s: %w", s.ID, r.Version, err))
				continue
			}
			hashes, err := mcpservers.PinHashesOfToolList(raw)
			if err != nil {
				errs = append(errs, fmt.Errorf("entry %s release %s: %s: %w", s.ID, r.Version, r.ToolList, err))
				continue
			}
			for name, h := range hashes {
				recorded[name] = append(recorded[name], h)
			}
		}
		for _, t := range s.Tools {
			if len(recorded[t.Name]) == 0 {
				errs = append(errs, fmt.Errorf("entry %s tool %s: no recorded list of the entry has the tool", s.ID, t.Name))
				continue
			}
			for _, h := range t.Hashes {
				if !slices.Contains(recorded[t.Name], h) {
					errs = append(errs, fmt.Errorf("entry %s tool %s: hash %s comes from no recorded list", s.ID, t.Name, h))
				}
			}
		}
	}
	return errors.Join(errs...)
}

// Diff writes how a server's current tool hashes differ from the entry and reports whether a
// catalogued tool has a hash that is not reviewed (or is gone).
func Diff(s sinkcatalog.Server, hashes map[string]string, w io.Writer) bool {
	changed := false
	for _, t := range s.Tools {
		h, ok := hashes[t.Name]
		switch {
		case !ok:
			_, _ = fmt.Fprintf(w, "gone      %s\n", t.Name)
			changed = true
		case !slices.Contains(t.Hashes, h):
			_, _ = fmt.Fprintf(w, "changed   %s %s\n", t.Name, h)
			changed = true
		}
	}
	for _, name := range sortedKeys(hashes) {
		if !slices.ContainsFunc(s.Tools, func(t sinkcatalog.Tool) bool { return t.Name == name }) {
			_, _ = fmt.Fprintf(w, "unlisted  %s %s\n", name, hashes[name])
		}
	}
	return changed
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
