// SPDX-License-Identifier: Apache-2.0

package main

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"
)

// The numbers of the retention rule (ADR 0138).
const (
	youngAge       = 14 * 24 * time.Hour // every version younger than this is kept
	devAge         = 30 * 24 * time.Hour // a dev-* / probe-* / go*-<hash> tag older than this can go
	keepUntagged   = 10                  // the newest untagged versions of a package that stay
	keepDevTags    = 5                   // the newest dev-class versions of a package that stay
	sandboxPackage = "sandbox"
	chartPackage   = "charts/koinon"
)

// untouched are the packages that the tool never changes: other images pin them by digest.
var untouched = map[string]bool{
	"harness-base":           true,
	"harness-base-fetch":     true,
	"base/distroless-static": true,
}

var (
	// releaseRE matches a final release tag and a release candidate tag, with or without "v". It
	// keeps every rc, not only 0.1.0-rc.*: keeping more is the safe side.
	releaseRE = regexp.MustCompile(`^v?[0-9]+\.[0-9]+\.[0-9]+(-rc\.[0-9]+)?$`)
	// devRE matches the short-lived build tags: dev-*, probe-*, go<version>-<hash> and the
	// e2e-toolchain-web form go<version>-<hash>-web-<hash>.
	devRE = regexp.MustCompile(`^(dev-.+|probe-.+|go[0-9.]*-[0-9a-f]{7,64}(-web-[0-9a-f]{7,64})?)$`)
	// cosignRE matches a cosign artifact tag (sha256-<hex>.sig, .att, .sbom) and the OCI referrers
	// fallback tag (sha256-<hex>). The group is the hex of the subject digest.
	cosignRE = regexp.MustCompile(`^sha256-([0-9a-f]{64})(\.(sig|att|sbom))?$`)
)

// ReleaseTag reports whether tag names a release or a release candidate.
func ReleaseTag(tag string) bool { return releaseRE.MatchString(tag) }

// DevTag reports whether tag is a dev-*, probe-* or go*-<hash> tag.
func DevTag(tag string) bool { return devRE.MatchString(tag) }

// Version is one GHCR package version: one manifest digest in one package.
type Version struct {
	Package string // the package name without the repository prefix: "api", "charts/koinon"
	ID      int64  // the GitHub package version id, used for the delete
	Digest  string // sha256:<hex>
	Tags    []string
	Created time.Time
}

// Manifest is what the registry says about one digest: the manifests an index names and the
// subject of a referrer (a cosign or BuildKit attestation pushed with the OCI subject field).
type Manifest struct {
	Children []string
	Subject  string
}

// Key names one digest in one package. A digest means one manifest only inside its repository.
type Key struct{ Package, Digest string }

// Input is everything the rule reads. It has no I/O: the caller reads the registry first.
type Input struct {
	Now       time.Time
	Versions  []Version
	Manifests map[Key]Manifest
	// Pinned holds the digests that a kept chart names (its values pin the sandbox images).
	Pinned map[string]bool
	// MainTags holds the dev-class tags that the main branch references.
	MainTags map[string]bool
}

// Decision is the verdict on one version, with the reason in words.
type Decision struct {
	Version
	Delete bool
	Reason string
}

// Plan applies the retention rule of ADR 0138. It returns one decision per version, sorted by
// package and then newest first. A version is deleted only when a delete line of the rule names it
// and no keep line does; every version that no line names is kept.
func Plan(in Input) []Decision {
	byPkg := map[string][]int{}
	for i, v := range in.Versions {
		byPkg[v.Package] = append(byPkg[v.Package], i)
	}
	decisions := make([]Decision, len(in.Versions))
	kept := map[Key]bool{}
	var queue []Key
	var cosign []int // cosign-only versions: decided after the walk, so a kept subject names the reason
	keep := func(i int, reason string) {
		v := in.Versions[i]
		decisions[i] = Decision{Version: v, Reason: reason}
		k := Key{v.Package, v.Digest}
		if !kept[k] {
			kept[k] = true
			queue = append(queue, k)
		}
	}
	drop := func(i int, reason string) {
		decisions[i] = Decision{Version: in.Versions[i], Delete: true, Reason: reason}
	}

	for pkg, idx := range byPkg {
		sort.SliceStable(idx, func(a, b int) bool {
			return in.Versions[idx[a]].Created.After(in.Versions[idx[b]].Created)
		})
		untagged, dev := 0, 0
		for _, i := range idx {
			v := in.Versions[i]
			age := in.Now.Sub(v.Created)
			class := classify(v.Tags)
			if class == classDev {
				dev++ // counted before the other keep lines: "the newest 5" is by age alone
			}
			if class == classUntagged {
				untagged++
			}
			switch {
			case untouched[pkg]:
				keep(i, "package is pinned by digest; the tool does not touch it")
			case firstTag(v.Tags, ReleaseTag) != "":
				keep(i, "release tag "+firstTag(v.Tags, ReleaseTag))
			case in.Pinned[v.Digest]:
				keep(i, "a kept chart pins this digest")
			case pkg == sandboxPackage && firstTag(v.Tags, buildcache) != "":
				keep(i, "sandbox build cache tag "+firstTag(v.Tags, buildcache))
			case firstTag(v.Tags, func(t string) bool { return in.MainTags[t] }) != "":
				keep(i, "main references tag "+firstTag(v.Tags, func(t string) bool { return in.MainTags[t] }))
			case age < youngAge:
				keep(i, "younger than 14 days")
			case class == classOther:
				keep(i, "tag "+firstTag(v.Tags, func(t string) bool { return !DevTag(t) && !cosignRE.MatchString(t) })+" is not named by a delete line")
			case class == classUntagged && untagged <= keepUntagged:
				keep(i, fmt.Sprintf("one of the newest %d untagged versions", keepUntagged))
			case class == classUntagged:
				drop(i, "untagged, older than 14 days, and no kept version names it")
			case class == classDev && dev <= keepDevTags:
				keep(i, fmt.Sprintf("one of the newest %d dev, probe or go tags of the package", keepDevTags))
			case class == classDev && age < devAge:
				keep(i, "dev, probe or go tag younger than 30 days")
			case class == classDev:
				drop(i, "dev, probe or go tag older than 30 days, not among the newest 5, not referenced by main")
			default: // classCosign: the walk keeps it when its subject is kept
				cosign = append(cosign, i)
			}
		}
	}

	// Walk from every kept version to what it names: the children of an index, the referrers
	// whose subject it is, and the cosign tags of its digest. They are kept too.
	edges := map[Key][]edge{}
	for _, v := range in.Versions {
		k := Key{v.Package, v.Digest}
		m := in.Manifests[k]
		for _, c := range m.Children {
			edges[k] = append(edges[k], edge{to: Key{v.Package, c}, reason: "child manifest of kept index "})
		}
		if m.Subject != "" {
			s := Key{v.Package, m.Subject}
			edges[s] = append(edges[s], edge{to: k, reason: "referrer of kept "})
		}
		for _, t := range v.Tags {
			if g := cosignRE.FindStringSubmatch(t); g != nil {
				s := Key{v.Package, "sha256:" + g[1]}
				edges[s] = append(edges[s], edge{to: k, reason: "cosign artifact of kept "})
			}
		}
	}
	where := map[Key][]int{}
	for i, v := range in.Versions {
		k := Key{v.Package, v.Digest}
		where[k] = append(where[k], i)
	}
	walk := func() {
		for len(queue) > 0 {
			k := queue[0]
			queue = queue[1:]
			for _, e := range edges[k] {
				if kept[e.to] {
					continue
				}
				for _, i := range where[e.to] {
					keep(i, e.reason+k.Digest)
				}
				if len(where[e.to]) == 0 { // a child that has no version: nothing to keep or delete
					kept[e.to] = true
					queue = append(queue, e.to)
				}
			}
		}
	}
	walk()
	// A cosign artifact whose subject is not kept is still tagged, and no delete line names it.
	for _, i := range cosign {
		if !kept[Key{in.Versions[i].Package, in.Versions[i].Digest}] {
			keep(i, "cosign artifact of a version that is not kept; the rule names no delete for it")
		}
	}
	walk()

	sort.SliceStable(decisions, func(a, b int) bool {
		x, y := decisions[a], decisions[b]
		if x.Package != y.Package {
			return x.Package < y.Package
		}
		if !x.Created.Equal(y.Created) {
			return x.Created.After(y.Created)
		}
		return x.ID < y.ID
	})
	return decisions
}

type edge struct {
	to     Key
	reason string
}

type tagClass int

const (
	classUntagged tagClass = iota
	classOther             // a tag that no delete line names: always kept
	classDev               // only dev-class tags (and maybe cosign tags)
	classCosign            // only cosign artifact tags
)

func classify(tags []string) tagClass {
	if len(tags) == 0 {
		return classUntagged
	}
	dev := false
	for _, t := range tags {
		switch {
		case DevTag(t):
			dev = true
		case cosignRE.MatchString(t):
		default:
			return classOther
		}
	}
	if dev {
		return classDev
	}
	return classCosign
}

func buildcache(tag string) bool { return strings.HasPrefix(tag, "buildcache-") }

func firstTag(tags []string, ok func(string) bool) string {
	for _, t := range tags {
		if ok(t) {
			return t
		}
	}
	return ""
}
