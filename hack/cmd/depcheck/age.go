// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// The age check (ADR 0079), the Go form of hack/dep-age-check.sh (#1696). Every version that a pull request
// adds or changes must have been published at least MIN_AGE_DAYS (3) days ago. The comment of
// hack/dep-age-check.sh holds the list of sources; scan.go reads the diff, this file dates one version.
//
// Timestamps are a guard against accidents (a bot or a person picking up yesterday's release), not proof.
// Only public endpoints are used. GITHUB_TOKEN, if set, only raises the GitHub API rate limit, and goes to
// api.github.com only.

// ageVal is an age in days, or unknown (a version that could not be dated fails, ADR 0079).
type ageVal struct {
	known bool
	days  float64
}

// String is the number as jq prints it ("3.3", "12", "0"), or "unknown".
func (a ageVal) String() string {
	if !a.known {
		return "unknown"
	}
	if a.days == 0 {
		return "0"
	}
	return strconv.FormatFloat(a.days, 'f', -1, 64)
}

// ageDays is the whole-and-tenth days between an ISO 8601 time and now (rounded down; a fractional second
// of the time is dropped, as the bash form does). Text that is no time is unknown.
func ageDays(now time.Time, iso string) ageVal {
	t, err := time.Parse(time.RFC3339, iso)
	if err != nil {
		return ageVal{}
	}
	secs := float64(now.UnixNano())/1e9 - float64(t.Unix())
	return ageVal{known: true, days: math.Floor(secs/86400*10) / 10}
}

// runner runs one child process in the repository (git, in the specs a real git in a temporary directory).
type runner func(ctx context.Context, name string, args ...string) ([]byte, error)

type options struct {
	minAge  string // MIN_AGE_DAYS as given; printed as it is
	waiver  string // DEP_AGE_WAIVER: the waiver's author; a failure is reported as WAIVED
	token   string // GITHUB_TOKEN
	out     io.Writer
	errw    io.Writer // messages that are no part of the report (a failed git command)
	fetch   fetcher
	now     func() time.Time
	git     runner
	readRel func(rel string) ([]byte, error) // a file of the repository, by its path from the root
}

// checker holds one run: the counts, the versions seen and the npm answers.
type checker struct {
	ctx            context.Context
	o              options
	min            float64
	fails, checked int
	seen           map[string]bool
	npmTimes       map[string]map[string]string // package -> publish time of each version
}

// parseMinAge reads MIN_AGE_DAYS; text that is no finite number is a usage error (the bash form lets awk read it as 0).
func parseMinAge(s string) (float64, error) {
	m, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
	if err == nil && (math.IsNaN(m) || math.IsInf(m, 0)) {
		err = fmt.Errorf("not finite")
	}
	return m, err
}

func newChecker(ctx context.Context, o options) *checker {
	m, _ := parseMinAge(o.minAge) // runAge has refused a bad value
	return &checker{ctx: ctx, o: o, min: m, seen: map[string]bool{}, npmTimes: map[string]map[string]string{}}
}

// once is true the first time a key is seen.
func (c *checker) once(key string) bool {
	if c.seen[key] {
		return false
	}
	c.seen[key] = true
	return true
}

func (c *checker) printf(format string, a ...any) { _, _ = fmt.Fprintf(c.o.out, format, a...) }

func (c *checker) ageOf(iso string) ageVal { return ageDays(c.o.now(), iso) }

// report prints the verdict of one version and counts it.
func (c *checker) report(what string, a ageVal, src, note string) {
	c.checked++
	status := "OK"
	if !a.known || a.days < c.min {
		status = "FAIL"
		if c.o.waiver != "" {
			status = "WAIVED"
		} else {
			c.fails++
		}
	}
	shown := "unknown"
	if a.known {
		shown = a.String() + "d"
	}
	if note != "" {
		note = " (" + note + ")"
	}
	c.printf("%-7s %-58s age=%-9s %s%s\n", status, what, shown, src, note)
	if status == "WAIVED" {
		c.printf("::warning::dependency age waived for %s (age %s, minimum %sd) by %s\n", what, shown, c.o.minAge, c.o.waiver)
	}
}

// --- sources ------------------------------------------------------------------------------------

func (c *checker) getJSON(u string, h http.Header, v any) bool {
	b, err := c.o.fetch.get(c.ctx, u, h)
	return err == nil && json.Unmarshal(b, v) == nil
}

func (c *checker) ghHeaders() http.Header {
	h := http.Header{"Accept": {"application/vnd.github+json"}}
	if c.o.token != "" {
		h.Set("Authorization", "Bearer "+c.o.token)
	}
	return h
}

func (c *checker) ghAPI(path string, v any) bool {
	return c.getJSON("https://api.github.com/"+path, c.ghHeaders(), v)
}

// goEscape is the module proxy's case encoding: an uppercase letter becomes ! and its lowercase.
func goEscape(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r >= 'A' && r <= 'Z' {
			b.WriteByte('!')
			r += 'a' - 'A'
		}
		b.WriteRune(r)
	}
	return b.String()
}

func (c *checker) proxyTime(u string) string {
	var doc struct{ Time *string }
	if c.getJSON(u, nil, &doc) && doc.Time != nil {
		return *doc.Time
	}
	return ""
}

func orNoAnswer(t string) string {
	if t == "" {
		return "no answer"
	}
	return t
}

// checkGo dates a module version by the `.info` Time of the Go module proxy.
func (c *checker) checkGo(mod, ver string) {
	t := c.proxyTime("https://proxy.golang.org/" + goEscape(mod) + "/@v/" + goEscape(ver) + ".info")
	c.report("go "+mod+" "+ver, c.ageOrUnknown(t), "proxy.golang.org "+orNoAnswer(t), "")
}

// checkGoToolchain dates the `go 1.x.y` directive by the toolchain release in the module proxy.
func (c *checker) checkGoToolchain(ver string) {
	t := c.proxyTime("https://proxy.golang.org/golang.org/toolchain/@v/v0.0.1-go" + ver + ".linux-amd64.info")
	c.report("go directive "+ver, c.ageOrUnknown(t), "proxy.golang.org toolchain "+orNoAnswer(t), "")
}

func (c *checker) ageOrUnknown(t string) ageVal {
	if t == "" {
		return ageVal{}
	}
	return c.ageOf(t)
}

// githubTagTime is the release date of a tag, else the commit date of the tag.
func (c *checker) githubTagTime(repo, tag string) (t, kind string, ok bool) {
	var rel struct {
		PublishedAt *string `json:"published_at"`
	}
	if c.ghAPI("repos/"+repo+"/releases/tags/"+tag, &rel) && rel.PublishedAt != nil && *rel.PublishedAt != "" {
		return *rel.PublishedAt, "release", true
	}
	var com ghCommit
	if c.ghAPI("repos/"+repo+"/commits/"+tag, &com) && com.date() != "" {
		return com.date(), "commit", true
	}
	return "", "", false
}

type ghCommit struct {
	SHA    string `json:"sha"`
	Commit struct {
		Committer struct {
			Date *string `json:"date"`
		} `json:"committer"`
	} `json:"commit"`
}

func (g ghCommit) date() string {
	if g.Commit.Committer.Date == nil {
		return ""
	}
	return *g.Commit.Committer.Date
}

func (c *checker) checkGithub(repo, tag string) {
	t, kind, ok := c.githubTagTime(repo, tag)
	if !ok {
		c.report("github "+repo+" "+tag, ageVal{}, "no release or tag found", "")
		return
	}
	c.report("github "+repo+" "+tag, c.ageOf(t), kind+" "+t, "")
}

// checkAction dates an action pinned by SHA: the commit, and the release of the trailing comment's tag; the
// younger counts. A tag that no longer points at the SHA warns.
func (c *checker) checkAction(spec, sha, tag string) {
	repo := spec
	if p := strings.SplitN(spec, "/", 3); len(p) >= 2 {
		repo = p[0] + "/" + p[1]
	}
	short := sha
	if len(short) > 12 {
		short = short[:12]
	}
	var com ghCommit
	if !c.ghAPI("repos/"+repo+"/commits/"+sha, &com) || com.date() == "" {
		c.report("action "+spec+"@"+short, ageVal{}, "commit not found in "+repo, "")
		return
	}
	t := com.date()
	age := c.ageOf(t)
	note := ""
	if tag != "" {
		if rt, _, ok := c.githubTagTime(repo, tag); ok {
			rage := c.ageOf(rt)
			if rage.known && age.known && rage.days < age.days {
				age, t = rage, rt
			}
		}
		var tc ghCommit
		if c.ghAPI("repos/"+repo+"/commits/"+tag, &tc) && tc.SHA != "" && tc.SHA != sha {
			tsha := tc.SHA
			if len(tsha) > 12 {
				tsha = tsha[:12]
			}
			note = "tag " + tag + " now points at " + tsha + ", not the pinned SHA: a moved tag?"
			c.printf("::warning::%s: %s\n", spec, note)
		}
	}
	what := "action " + spec + "@" + short
	if tag != "" {
		what += " (" + tag + ")"
	}
	c.report(what, age, "github "+t, note)
}

// checkNPM dates a version by the publish times of the package document. The document is asked for once per
// package, so a lockfile with many versions of one package asks once.
func (c *checker) checkNPM(pkg, ver string) {
	times, ok := c.npmTimes[pkg]
	if !ok {
		var doc struct{ Time map[string]string }
		if c.getJSON("https://registry.npmjs.org/"+strings.ReplaceAll(pkg, "/", "%2f"), nil, &doc) {
			times = doc.Time
			if times == nil {
				times = map[string]string{}
			}
			c.npmTimes[pkg] = times
		}
	}
	t := times[ver]
	c.report("npm "+pkg+" "+ver, c.ageOrUnknown(t), "registry.npmjs.org "+orNoAnswer(t), "")
}

var (
	reReleaseAsset = regexp.MustCompile(`^https://github\.com/([^/]+/[^/]+)/releases/download/([^/]+)/`)
	reRawTag       = regexp.MustCompile(`^https://raw\.githubusercontent\.com/([^/]+/[^/]+)/([A-Za-z0-9]*-?v?[0-9][^/]*)/`)
	reNPMTarball   = regexp.MustCompile(`^https://registry\.npmjs\.org/(.+)/-/[^/]+-([0-9][^/]*)\.tgz$`)
)

// checkURL dates GitHub release assets, raw.githubusercontent.com tags (a plain "v1.2.3" and a project
// prefixed tag such as "bun-v1.4.4") and npm tarballs. Any other URL cannot be dated and fails.
func (c *checker) checkURL(u string) {
	if m := reReleaseAsset.FindStringSubmatch(u); m != nil {
		c.checkGithub(m[1], m[2])
	} else if m := reRawTag.FindStringSubmatch(u); m != nil {
		c.checkGithub(m[1], m[2])
	} else if m := reNPMTarball.FindStringSubmatch(u); m != nil {
		c.checkNPM(m[1], m[2])
	} else {
		c.report("url "+u, ageVal{}, "no known source for this host", "")
	}
}

// checkSnapshot dates an Ubuntu snapshot by its own ID: a snapshot holds nothing published after its ID.
func (c *checker) checkSnapshot(iso, id string) {
	c.report("ubuntu snapshot "+id, c.ageOf(iso), "snapshot.ubuntu.com ID "+iso, "")
}
