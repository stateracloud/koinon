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
//	    tool's hash is not reviewed.
//	go run ./hack/cmd/sinkcatalog latest -entry ID
//	    Prints the newest version of the entry's package and its registry digest.
//	go run ./hack/cmd/sinkcatalog record -entry ID -version V -out FILE
//	    Runs exactly that version of the entry's package over stdio in a container (docker run of a
//	    pinned Node or Python image, ContainerCommand) and writes its tools/list response.
//	go run ./hack/cmd/sinkcatalog watch -out FILE
//	    Records the newest release of every entry, each in its own container, and writes the report of
//	    the entries that changed a reviewed tool or could not be recorded (report.go). An unchanged
//	    catalog gives an empty file. The record job of the sink-catalog-watch workflow runs it (#1929).
//	go run ./hack/cmd/sinkcatalog issues -in FILE -out DIR
//	go run ./hack/cmd/sinkcatalog issues -failed -out DIR
//	    Reads a report as untrusted data and writes, for each entry, the title, the text and the
//	    marker of its issue, and DIR/index with the entry ids. With -failed it writes the one fixed
//	    issue of a run whose record job failed. The issue job of the workflow runs it.
package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/stateracloud/koinon/internal/mcpservers"
	"github.com/stateracloud/koinon/internal/sinkcatalog"
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		_, _ = fmt.Fprintln(stderr, "usage: sinkcatalog hash FILE | check | diff -entry ID FILE | latest -entry ID | record -entry ID -version V -out FILE | watch -out FILE | issues -in FILE -out DIR | issues -failed -out DIR")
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
	case "latest", "record", "watch", "issues":
		return runUpstream(args, stdout, stderr)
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

var httpClient = &http.Client{Timeout: time.Minute}

// runUpstream runs the subcommands of the scheduled check (#1929).
func runUpstream(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet(args[0], flag.ContinueOnError)
	fs.SetOutput(stderr)
	entry := fs.String("entry", "", "the catalog id of the server")
	version := fs.String("version", "", "the exact release version")
	in := fs.String("in", "", "the report to read")
	out := fs.String("out", "", "the file or directory to write")
	failed := fs.Bool("failed", false, "issues: write the issue of a run whose record job failed, in place of -in")
	if err := fs.Parse(args[1:]); err != nil || fs.NArg() != 0 {
		return 2
	}
	ctx := context.Background()
	c := sinkcatalog.Default()
	fail := func(err error) int {
		_, _ = fmt.Fprintf(stderr, "sinkcatalog %s: %v\n", args[0], err)
		return 1
	}
	switch args[0] {
	case "latest":
		s, ok := c.Entry(*entry)
		if !ok {
			return fail(fmt.Errorf("no entry %q", *entry))
		}
		rel, err := Latest(ctx, httpClient, defaultRegistries, s.Upstream)
		if err != nil {
			return fail(err)
		}
		_, _ = fmt.Fprintf(stdout, "%s %s\n", rel.Version, rel.Digest)
	case "record":
		s, ok := c.Entry(*entry)
		if !ok || *out == "" {
			return fail(errors.New("-entry ID -version V -out FILE are required"))
		}
		raw, err := recordRelease(ctx, s, Release{Version: *version}, stderr)
		if err != nil {
			return fail(err)
		}
		if err := os.WriteFile(*out, append(raw, '\n'), 0o600); err != nil { // #nosec G703 -- the maintainer's own path
			return fail(err)
		}
	case "watch":
		if *out == "" {
			return fail(errors.New("-out FILE is required"))
		}
		f, err := os.OpenFile(*out, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600) // #nosec G304 G703 -- the workflow's own path
		if err != nil {
			return fail(err)
		}
		err = Watch(ctx, c, func(ctx context.Context, u sinkcatalog.Upstream) (Release, error) {
			return Latest(ctx, httpClient, defaultRegistries, u)
		}, func(ctx context.Context, s sinkcatalog.Server, rel Release) ([]byte, error) {
			return recordRelease(ctx, s, rel, stderr)
		}, f, stderr)
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			return fail(err)
		}
	case "issues":
		if (*in == "") == !*failed || *out == "" {
			return fail(errors.New("-in FILE -out DIR, or -failed -out DIR, are required"))
		}
		if err := writeIssues(c, *in, *out); err != nil {
			return fail(err)
		}
	}
	return 0
}

// recordRelease records one release in a container (serverSpawn). The docker client runs in a new empty directory,
// its HOME and working directory, removed after.
func recordRelease(ctx context.Context, s sinkcatalog.Server, rel Release, stderr io.Writer) ([]byte, error) {
	home, err := os.MkdirTemp("", "sinkcatalog-"+s.ID+"-")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(home) }()
	sp, err := serverSpawn(s, rel, home)
	if err != nil {
		return nil, err
	}
	return Record(ctx, sp, stderr)
}

// serverSpawn is the only way the command starts an upstream server: in a container of its own name, removed by
// Kill when Record ends or times out.
func serverSpawn(s sinkcatalog.Server, rel Release, dir string) (Spawn, error) {
	var b [6]byte
	if _, err := rand.Read(b[:]); err != nil {
		return Spawn{}, err
	}
	name := "sinkcatalog-" + s.ID + "-" + hex.EncodeToString(b[:])
	argv, err := ContainerCommand(name, s.Upstream, rel.Version)
	if err != nil {
		return Spawn{}, err
	}
	return Spawn{Argv: argv, Dir: dir, Kill: []string{"docker", "rm", "--force", name}}, nil
}

// writeIssues reads the report at in and writes the issues into out, a directory it creates: index lists the
// entry ids, one a line, and <id>.title, <id>.md and <id>.marker hold each issue. Every name comes from the
// catalog, never from the report.
func writeIssues(c sinkcatalog.Catalog, in, out string) error {
	type issue struct{ name, title, body, marker string }
	var issues []issue
	if in == "" {
		issues = append(issues, issue{watchFailedName, watchFailedTitle, watchFailedBody, watchFailedMarker})
	} else {
		f, err := os.Open(in) // #nosec G304 G703 -- the workflow's own path
		if err != nil {
			return err
		}
		reports, err := ParseReport(f, c)
		_ = f.Close()
		if err != nil {
			return err
		}
		for _, r := range reports {
			e, _ := c.Entry(r.Entry)
			body, err := IssueBody(c, r)
			if err != nil {
				return err
			}
			issues = append(issues, issue{e.ID, IssueTitle(r), body, Marker(r)})
		}
	}
	if err := os.Mkdir(out, 0o700); err != nil { // #nosec G703 -- the workflow's own path; it must not exist
		return err
	}
	var index []byte
	for _, is := range issues {
		for name, text := range map[string]string{is.name + ".title": is.title, is.name + ".md": is.body, is.name + ".marker": is.marker} {
			// #nosec G703 -- out is the directory made above; name is a catalog id or a fixed name
			if err := os.WriteFile(filepath.Join(out, name), []byte(strings.TrimSuffix(text, "\n")+"\n"), 0o600); err != nil {
				return err
			}
		}
		index = append(index, is.name+"\n"...)
	}
	return os.WriteFile(filepath.Join(out, "index"), index, 0o600) // #nosec G703 -- the directory made above
}
