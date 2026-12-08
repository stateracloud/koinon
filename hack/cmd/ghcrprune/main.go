// SPDX-License-Identifier: Apache-2.0

// Command ghcrprune applies the GHCR retention rule of ADR 0138 to the container packages of
// this repository (issue 1627). It reads every package version from the GitHub REST packages API
// and every manifest from the registry (the per-platform children of an index, the referrers by
// their subject field, and the cosign sha256-<hex>.sig/.att/.sbom tags), applies the rule, and
// prints one line per version: delete or keep, with the reason.
//
// A dry run is the default. Only --delete deletes, and it reads every package (no --package).
// Before the first delete it reads the version lists again; a new version, a gone version or a
// changed tag stops the run with nothing deleted (a release landed after the plan). A public
// version with more than 5000 downloads cannot be deleted (GHCR refuses); the tool logs it and
// goes on. The last line counts the deleted, refused, failed and kept versions.
//
// "A tag that main references" is read from the checkout: one `git grep -w -F` over the tree
// of --main-ref (default origin/main) for the dev, probe and go tags. The tool never deletes when a read fails.
//
//	ghcrprune [--repo OWNER/NAME] [--package NAME]... [--checkout DIR] [--main-ref REF] [--delete]
//
// The token comes from GITHUB_TOKEN or GH_TOKEN: read:packages for a dry run, delete:packages
// to delete. Exit 0: done. 1: a read failed, or a delete failed for another reason than the
// download count. 2: usage error.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/stateracloud/koinon/internal/project"
)

type config struct {
	repo     string   // owner/name
	packages []string // short package names; empty: every container package linked to repo
	delete   bool
	checkout string
	mainRef  string
	workers  int
}

// deps are the outside world of run: the two HTTP clients, the main-tags reader and the clock.
type deps struct {
	gh       *GitHub
	reg      *Registry
	mainTags func(ctx context.Context, tags []string) (map[string]bool, error)
	now      time.Time
	out, log io.Writer
}

// Summary counts the outcome of a run.
type Summary struct{ Delete, Deleted, Refused, Failed, Kept int }

type listFlag []string

func (l *listFlag) String() string     { return strings.Join(*l, ",") }
func (l *listFlag) Set(v string) error { *l = append(*l, v); return nil }

func main() {
	def := os.Getenv("GITHUB_REPOSITORY")
	if def == "" {
		def = strings.TrimPrefix(project.ModulePath, "github.com/")
	}
	var cfg config
	var pkgs listFlag
	flag.StringVar(&cfg.repo, "repo", def, "the repository OWNER/NAME whose packages to prune")
	flag.Var(&pkgs, "package", "a package to prune, without the repository prefix (repeat; default: every package linked to the repository)")
	flag.BoolVar(&cfg.delete, "delete", false, "delete the versions; without it the run is a dry run")
	flag.StringVar(&cfg.checkout, "checkout", ".", "the checkout to read main's tag references from")
	flag.StringVar(&cfg.mainRef, "main-ref", "origin/main", "the commit of main in the checkout")
	flag.IntVar(&cfg.workers, "workers", 8, "parallel registry reads")
	api := flag.String("api", "https://api.github.com", "the GitHub REST API base")
	registry := flag.String("registry", "https://ghcr.io", "the registry base")
	user := flag.Bool("user-owner", false, "the owner is a user account, not an org")
	flag.Parse()
	cfg.packages = pkgs
	owner, _, ok := strings.Cut(cfg.repo, "/")
	if !ok || owner == "" || flag.NArg() != 0 || cfg.workers < 1 {
		say(os.Stderr, "%s\n", "usage: ghcrprune [--repo OWNER/NAME] [--package NAME]... [--checkout DIR] [--main-ref REF] [--delete]")
		os.Exit(2)
	}
	token := os.Getenv("GITHUB_TOKEN")
	if token == "" {
		token = os.Getenv("GH_TOKEN")
	}
	client := &http.Client{Timeout: 60 * time.Second}
	d := deps{
		gh:  &GitHub{API: *api, Token: token, Owner: owner, User: *user, Client: client},
		reg: &Registry{Base: *registry, User: "ghcrprune", Token: token, Client: client},
		mainTags: func(ctx context.Context, tags []string) (map[string]bool, error) {
			return MainTags(ctx, cfg.checkout, cfg.mainRef, tags)
		},
		now: time.Now(),
		out: os.Stdout,
		log: os.Stderr,
	}
	sum, err := run(context.Background(), cfg, d)
	if err != nil {
		say(os.Stderr, "ghcrprune: %v\n", err)
		os.Exit(1)
	}
	if sum.Failed > 0 {
		os.Exit(1)
	}
}

func run(ctx context.Context, cfg config, d deps) (Summary, error) {
	if cfg.delete && len(cfg.packages) > 0 {
		// A delete run reads every package, so that it sees every pin of a kept chart.
		return Summary{}, errors.New("--package cannot go with --delete: a delete run reads every package")
	}
	owner, name, _ := strings.Cut(cfg.repo, "/")
	prefix := name + "/"
	full := map[string]string{} // short package name -> full package name
	if len(cfg.packages) > 0 {
		for _, p := range cfg.packages {
			full[p] = prefix + p
		}
	} else {
		all, err := d.gh.Packages(ctx)
		if err != nil {
			return Summary{}, err
		}
		for _, p := range all {
			if strings.EqualFold(p.Repo, cfg.repo) {
				full[strings.TrimPrefix(p.Name, prefix)] = p.Name
			}
		}
	}
	versions, err := listVersions(ctx, d, full)
	if err != nil {
		return Summary{}, err
	}
	repoPath := func(short string) string { return strings.ToLower(owner + "/" + full[short]) }

	manifests, err := readManifests(ctx, d, versions, repoPath, cfg.workers)
	if err != nil {
		return Summary{}, err
	}
	pinned := map[string]bool{}
	var devTags []string
	for _, v := range versions {
		if v.Package == chartPackage && firstTag(v.Tags, ReleaseTag) != "" {
			pins, err := d.reg.ChartPins(ctx, repoPath(v.Package), v.Digest)
			if err != nil {
				return Summary{}, err
			}
			for _, p := range pins {
				pinned[p] = true
			}
		}
		for _, t := range v.Tags {
			if DevTag(t) {
				devTags = append(devTags, t)
			}
		}
	}
	mainTags, err := d.mainTags(ctx, devTags)
	if err != nil {
		return Summary{}, err
	}

	plan := Plan(Input{Now: d.now, Versions: versions, Manifests: manifests, Pinned: pinned, MainTags: mainTags})
	var sum Summary
	for _, p := range plan {
		verb := "keep"
		if p.Delete {
			verb = "delete"
			sum.Delete++
		} else {
			sum.Kept++
		}
		tags := strings.Join(p.Tags, ",")
		if tags == "" {
			tags = "-"
		}
		say(d.out, "%-6s %s %d %s tags=%s age=%dd: %s\n", verb, p.Package, p.ID, p.Digest, tags,
			int(d.now.Sub(p.Created).Hours()/24), p.Reason)
	}
	if !cfg.delete {
		note := ""
		if _, ok := full[chartPackage]; !ok {
			// Only --package can leave the chart out: a pinned digest can then show as delete.
			note = "; chart pins not read (--package)"
		}
		say(d.out, "dry run: %d to delete, %d kept%s; nothing deleted (use --delete)\n", sum.Delete, sum.Kept, note)
		return sum, nil
	}
	// A release that lands after the plan can tag a planned version, or push an index that names
	// an old untagged child (a reproducible build gives the same digest). So read the lists again
	// and stop on any change, a new version included, before the first delete.
	again, err := listVersions(ctx, d, full)
	if err != nil {
		return sum, err
	}
	if diff := changedVersions(versions, again); len(diff) > 0 {
		return sum, fmt.Errorf("the package versions changed after the plan, nothing deleted; run again: %s",
			strings.Join(diff, "; "))
	}
	for _, p := range plan {
		if !p.Delete {
			continue
		}
		err := d.gh.Delete(ctx, full[p.Package], p.ID)
		switch {
		case err == nil:
			sum.Deleted++
		case errors.Is(err, ErrRefused):
			sum.Refused++
			say(d.log, "refused: %s %d %s: %v\n", p.Package, p.ID, p.Digest, err)
		default:
			sum.Failed++
			say(d.log, "failed: %s %d %s: %v\n", p.Package, p.ID, p.Digest, err)
		}
	}
	say(d.out, "deleted %d, refused %d, failed %d, kept %d\n", sum.Deleted, sum.Refused, sum.Failed, sum.Kept+sum.Refused+sum.Failed)
	return sum, nil
}

// listVersions reads the versions of every package in full (short name -> full name).
func listVersions(ctx context.Context, d deps, full map[string]string) ([]Version, error) {
	var versions []Version
	for short, f := range full {
		vs, err := d.gh.Versions(ctx, f)
		if err != nil {
			return nil, err
		}
		for _, v := range vs {
			v.Package = short
			versions = append(versions, v)
		}
	}
	return versions, nil
}

// changedVersions compares two reads of the version lists. It names each version that is new,
// gone, or has another digest or other tags, in a fixed order.
func changedVersions(before, after []Version) []string {
	type key struct {
		pkg string
		id  int64
	}
	state := func(v Version) string {
		tags := slices.Clone(v.Tags)
		slices.Sort(tags)
		return v.Digest + " tags=" + strings.Join(tags, ",")
	}
	was := map[key]string{}
	for _, v := range before {
		was[key{v.Package, v.ID}] = state(v)
	}
	var diff []string
	for _, v := range after {
		k := key{v.Package, v.ID}
		old, ok := was[k]
		switch {
		case !ok:
			diff = append(diff, fmt.Sprintf("new %s %d %s", v.Package, v.ID, state(v)))
		case old != state(v):
			diff = append(diff, fmt.Sprintf("changed %s %d %s -> %s", v.Package, v.ID, old, state(v)))
		}
		delete(was, k)
	}
	for k, old := range was {
		diff = append(diff, fmt.Sprintf("gone %s %d %s", k.pkg, k.id, old))
	}
	slices.Sort(diff)
	return diff
}

// readManifests reads the manifest of every version, a few at a time. Any failure, a 404
// included, stops the run: a missing manifest hides the children of an index or the subject of
// a referrer, and a missing edge could delete a kept version.
func readManifests(ctx context.Context, d deps, versions []Version, repoPath func(string) string, workers int) (map[Key]Manifest, error) {
	out := map[Key]Manifest{}
	var mu sync.Mutex
	var first error
	sem := make(chan struct{}, workers)
	var wg sync.WaitGroup
	for _, v := range versions {
		wg.Add(1)
		sem <- struct{}{}
		go func(v Version) {
			defer wg.Done()
			defer func() { <-sem }()
			m, err := d.reg.Manifest(ctx, repoPath(v.Package), v.Digest)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				if first == nil {
					first = fmt.Errorf("%s %s: %w", v.Package, v.Digest, err)
				}
				return
			}
			out[Key{v.Package, v.Digest}] = m
		}(v)
	}
	wg.Wait()
	return out, first
}

// say writes one formatted line; a failed write of the report has nowhere else to go.
func say(w io.Writer, format string, a ...any) { _, _ = fmt.Fprintf(w, format, a...) }
