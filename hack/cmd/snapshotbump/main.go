// SPDX-License-Identifier: Apache-2.0

// Command snapshotbump is the Ubuntu snapshot bump (issue 33), the Go form of hack/ubuntu-snapshot-bump.sh
// (ADR 0118, #1697). It moves UBUNTU_SNAPSHOT and the exact apt pins of the harness apt base image
// (harnesses/base/Dockerfile, #1578) to the newest versions of a snapshot.ubuntu.com snapshot. The
// arguments, the output, the file edits and the exit codes are those of the script; harness-base.yml and
// ubuntu-snapshot.yml run `go tool snapshotbump`. The script stays until #1698 deletes it, and
// hack/ubuntu-snapshot-bump_test.sh runs every case against both forms.
//
// What it does
//  1. Picks the snapshot ID: midnight UTC of (today - 3 days), YYYYMMDDT000000Z. A snapshot ID resolves to
//     the latest publication at or before it, so every package in it was published at least 3 days ago:
//     ADR 0079's cooldown holds by construction. An explicit --snapshot younger than 3 days is refused.
//     The security fast path of ADR 0079 stays a human act; this tool never takes it.
//  2. For each Suite of the Dockerfile's deb822 source (noble, noble-updates, noble-security) x each
//     Component x amd64 and arm64 it reads InRelease and the Packages index.
//  3. For every package the Dockerfile pins (`name=version \` lines of the apt install) it takes the
//     highest version across all suites and components (Debian version order, epochs and `~` as dpkg
//     sorts them). The two architectures must agree. The dependency closure of the pins (Depends and
//     Pre-Depends, first alternative, highest version) is resolved in the current and in the new snapshot,
//     and a dependency that is newer in the new one counts as a change on its own. The ca-bootstrap stage
//     fetches the pinned ca-certificates .deb by URL and sha256; both move with the pin.
//  4. --check prints pinned vs candidate; --write rewrites UBUNTU_SNAPSHOT, the changed pins and the
//     ca-bootstrap ADD in the Dockerfile and the snapshot ID in harnesses/opencode/README.md, and nothing
//     else.
//  5. Best effort: the Ubuntu Security Notices that fix a binary version in (pinned, candidate]. "No USN
//     found" is a finding, not an error; a lookup that could not run is FAILED, never "none".
//
// What is verified: InRelease with gpgv against the Ubuntu archive keyring (--keyring) and the pinned
// signing keys (--signer replaces them, for tests); without a keyring the run fails unless --no-gpg. Every
// Packages index against the SHA256 the verified InRelease lists. Not verified: the .deb files (apt does
// that at build time) and a USN's claim of which version fixes what.
//
// Difference from the script that is a bug of the script, not an error path: a provider with a Provides line but no
// Depends or Pre-Depends line (a virtual package's only provider, say) is resolved here and was not there. The
// script reads its records with `IFS=$'\t' read`, which collapses the empty deps field, so the Provides land in
// the deps column and the provider never joins the closure. The tool keeps the intent: such a provider counts, so
// a newer one is a dependency change (exit 10 where the script says 0).
//
// Differences from the script on error paths: a Packages index that passes its hash but cannot be
// decompressed fails the run (the script went on with an empty index); the usage text is complete (the
// script cuts it at line 60); a USN record the parser cannot read says "FAILED: jq over DIR: " and then
// the Go parser's own text. The tool needs gpgv and xz on the PATH, not dpkg, gzip, sha256sum or jq.
//
// Exit codes: 0 ok / nothing to change, 1 error, 2 usage, 10 pins change.
package main

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/stateracloud/koinon/internal/project"
)

const usageText = `Usage
  go tool snapshotbump --check [options]     exit 0: nothing changes, 10: a pin or a dependency would change
  go tool snapshotbump --write [options]     edit the files; exit 10 when it changed them, 0 when not
  go tool snapshotbump --print-snapshot [--snapshot ID] [--today D]   print the ID that would be used
Options
  --snapshot ID        use this snapshot instead of today-3d (refused when younger than 3 days)
  --today YYYY-MM-DD   treat this day (00:00 UTC) as now (tests)
  --base-url URL|DIR   snapshot root, <base>/<ID>/dists/... (default https://snapshot.ubuntu.com/ubuntu)
  --dockerfile FILE    default harnesses/base/Dockerfile
  --readme FILE        default harnesses/opencode/README.md
  --keyring FILE       archive keyring for gpgv      --no-gpg   skip the signature check (says so)
  --signer FPR         accept only this primary key fingerprint (repeatable; default ARCHIVE_SIGNERS)
  --usn-dir DIR        a checkout of canonical/ubuntu-security-notices (or its osv/usn directory)
  --usn-commit SHA     the commit of that checkout, for the report
  --report FILE        write the markdown report (table, USNs, snapshot, USN commit)
`

// archiveSigners are the primary keys that sign Ubuntu archive InRelease files: "Ubuntu Archive Automatic
// Signing Key" (2012) and (2018), as in /usr/share/keyrings/ubuntu-archive-keyring.gpg of ubuntu-keyring
// 2023.11.28.1. The CD image key in the same keyring is deliberately not accepted.
var archiveSigners = []string{"790BC7277767219C42C86F933B4FE6ACC0B21F32", "F6ECB3762474EDA9D21B7022871920D1991BC93C"}

var arches = []string{"amd64", "arm64"}

var signerRe = regexp.MustCompile(`^[0-9A-F]{40}$`)

func main() {
	os.Exit(runMain())
}

// runMain runs the tool on the process: a stop signal cancels the run, which kills the running child.
func runMain() int {
	signal.Ignore(syscall.SIGQUIT)
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()
	t := &tool{
		stdout: os.Stdout, stderr: os.Stderr,
		newFetcher: newFetcher, verify: gpgvVerify, decompress: execDecompress,
		clock: time.Now, root: findRoot, keyringOK: keyringUsable,
	}
	return t.run(ctx, os.Args[1:])
}

// tool holds the seams of one run: the network, gpgv, xz, the clock and the repository root.
type tool struct {
	stdout, stderr io.Writer
	newFetcher     func(base string) fetcher
	verify         verifyFunc
	decompress     decompressFunc
	clock          func() time.Time
	root           func() (string, error) // nil: stay in the working directory
	keyringOK      func(keyring string) bool
}

// options are the arguments of one run.
type options struct {
	mode, snapshot, today, base, dockerfile, readme string
	keyring, usnDir, usnCommit, report              string
	noGPG                                           bool
	signers                                         []string
}

func (t *tool) errf(format string, a ...any) { _, _ = fmt.Fprintf(t.stderr, format+"\n", a...) }
func (t *tool) outf(format string, a ...any) { _, _ = fmt.Fprintf(t.stdout, format+"\n", a...) }

// parseArgs reads the arguments as the script does. A missing or empty value ends the run with 1 (the
// script's `${2:?}`), an unknown argument or no mode with 2.
func (t *tool) parseArgs(args []string) (o options, rc int, done bool) {
	o = options{
		base: "https://snapshot.ubuntu.com/ubuntu", dockerfile: "harnesses/base/Dockerfile",
		readme: "harnesses/opencode/README.md", keyring: "/usr/share/keyrings/ubuntu-archive-keyring.gpg",
	}
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch a {
		case "--check", "--write", "--print-snapshot":
			o.mode = strings.TrimPrefix(a, "--")
			continue
		case "--no-gpg":
			o.noGPG = true
			continue
		}
		dst := map[string]*string{
			"--snapshot": &o.snapshot, "--today": &o.today, "--base-url": &o.base, "--dockerfile": &o.dockerfile,
			"--readme": &o.readme, "--keyring": &o.keyring, "--usn-dir": &o.usnDir, "--usn-commit": &o.usnCommit,
			"--report": &o.report,
		}[a]
		if dst == nil && a != "--signer" {
			_, _ = io.WriteString(t.stderr, usageText)
			return o, 2, true
		}
		if i+1 >= len(args) || args[i+1] == "" {
			t.errf("ubuntu-snapshot-bump: %s needs a value", a)
			return o, 1, true
		}
		i++
		if a == "--signer" {
			o.signers = append(o.signers, args[i])
		} else {
			*dst = args[i]
		}
	}
	if o.mode == "" {
		_, _ = io.WriteString(t.stderr, usageText)
		return o, 2, true
	}
	o.base = strings.TrimSuffix(o.base, "/")
	if len(o.signers) == 0 {
		o.signers = archiveSigners
	}
	for _, f := range o.signers {
		if !signerRe.MatchString(f) {
			t.errf("ubuntu-snapshot-bump: --signer wants a 40-digit upper-case fingerprint, got '%s'", f)
			return o, 2, true
		}
	}
	return o, 0, false
}

func (t *tool) run(ctx context.Context, args []string) int {
	o, rc, done := t.parseArgs(args)
	if done {
		return rc
	}
	if t.root != nil {
		root, err := t.root()
		if err != nil {
			t.errf("ubuntu-snapshot-bump: %v", err)
			return 1
		}
		if err := os.Chdir(root); err != nil {
			t.errf("ubuntu-snapshot-bump: %v", err)
			return 1
		}
	}
	now, err := nowEpoch(o.today, t.clock)
	if err != nil {
		t.errf("%v", err)
		return 1
	}

	// The snapshot: today - 3 days, or an explicit one that is at least that old.
	pick := pickSnapshot(now)
	snapshot := pick
	if o.snapshot != "" {
		ts, ok := snapshotEpoch(o.snapshot)
		if !ok {
			t.errf("ubuntu-snapshot-bump: bad snapshot '%s' (want YYYYMMDDTHHMMSSZ)", o.snapshot)
			return 1
		}
		if now-ts < minAgeDays*86400 {
			t.errf("ubuntu-snapshot-bump: snapshot %s is younger than %d days (ADR 0079); the newest allowed today is %s. The security fast path is a human PR with the dependency-age waiver.", o.snapshot, minAgeDays, pick)
			return 1
		}
		snapshot = o.snapshot
	}
	if o.mode == "print-snapshot" {
		t.outf("%s", snapshot)
		return 0
	}
	return (&bump{tool: t, o: o, snapshot: snapshot, releases: map[string]string{}}).run(ctx)
}

// bump is one --check or --write run.
type bump struct {
	*tool
	o        options
	snapshot string
	cur      string
	fetcher  fetcher
	suites   []string
	comps    []string
	releases map[string]string // the signed Release text, by snapshot/suite
}

func (b *bump) read(path string) (string, bool) {
	data, err := os.ReadFile(path) //nolint:gosec // a --dockerfile or --readme option of the maintainer's own run
	return string(data), err == nil
}

func (b *bump) run(ctx context.Context) int {
	o := b.o
	dtext, ok := b.read(o.dockerfile)
	if !ok {
		b.errf("ubuntu-snapshot-bump: %s not found", o.dockerfile)
		return 1
	}
	b.cur = currentSnapshot(dtext)
	if b.cur == "" {
		b.errf("ubuntu-snapshot-bump: no 'ARG UBUNTU_SNAPSHOT=' in %s", o.dockerfile)
		return 1
	}
	if b.cur > b.snapshot {
		b.outf("snapshot %s in %s is newer than %s: nothing to do.", b.cur, o.dockerfile, b.snapshot)
		return 0
	}
	if b.cur == b.snapshot {
		b.outf("snapshot %s in %s is already the target: no pin changes.", b.cur, o.dockerfile)
		return 0
	}

	pins := parsePins(dtext)
	if len(pins) == 0 {
		b.errf("ubuntu-snapshot-bump: no apt pins found in %s", o.dockerfile)
		return 1
	}
	pinned := map[string]string{}
	var names []string
	for _, p := range pins {
		pinned[p.name] = p.version
		names = append(names, p.name)
	}
	b.suites, b.comps, ok = parseSources(dtext)
	if !ok {
		b.errf("ubuntu-snapshot-bump: cannot read the Suites and Components of the deb822 source in %s", o.dockerfile)
		return 1
	}

	b.outf("snapshot: %s -> %s (base %s)", b.cur, b.snapshot, o.base)
	if o.noGPG {
		b.errf("WARNING: --no-gpg: InRelease signatures are NOT verified (index hashes still are)")
	} else if !b.keyringOK(o.keyring) {
		b.errf("ubuntu-snapshot-bump: gpgv or the keyring %s is missing; refusing to trust unsigned indexes (--no-gpg for fixtures)", o.keyring)
		return 1
	}
	b.fetcher = b.newFetcher(o.base)

	newIdx, ok := b.loadSnapshot(ctx, b.snapshot)
	if !ok {
		return 1
	}
	curIdx, ok := b.loadSnapshot(ctx, b.cur)
	if !ok {
		b.errf("ubuntu-snapshot-bump: the current snapshot %s is needed to compare dependencies", b.cur)
		return 1
	}
	newVer, curVer := map[string]map[string]string{}, map[string]map[string]string{}
	for _, a := range arches {
		newVer[a] = newIdx[a].closure(names)
		curVer[a] = curIdx[a].closure(names)
	}

	// Every pin must exist on both architectures with the same version, and never go backwards.
	bad := false
	var changed []string
	cand := map[string]string{}
	for _, n := range names {
		a, c := newVer["amd64"][n], newVer["arm64"][n]
		switch {
		case a == "" || c == "":
			b.errf("ERROR: %s is missing from the snapshot (amd64: %s, arm64: %s)", n, orNone(a), orNone(c))
			bad = true
		case a != c:
			b.errf("ERROR: %s resolves to %s on amd64 and %s on arm64; a pin is one version for both platforms", n, a, c)
			bad = true
		case debGt(pinned[n], a):
			b.errf("ERROR: %s is pinned at %s, newer than the snapshot's %s: the snapshot is older than the pin", n, pinned[n], a)
			bad = true
		default:
			cand[n] = a
			if a != pinned[n] {
				changed = append(changed, n)
			}
		}
	}
	if bad {
		return 1
	}

	// The ca-bootstrap stage fetches the ca-certificates .deb by URL and sha256 (#1577): both come from the
	// verified index for the candidate version, and the .deb is one file for both architectures.
	caSumOld, caPathOld, ok := parseCaBootstrap(dtext)
	if !ok {
		b.errf("ubuntu-snapshot-bump: %s has no 'ADD --checksum=sha256:... https://snapshot.ubuntu.com/ubuntu/${UBUNTU_SNAPSHOT}/pool/.../ca-certificates_<version>_all.deb' (the ca-bootstrap stage)", o.dockerfile)
		return 1
	}
	if cand["ca-certificates"] == "" {
		b.errf("ubuntu-snapshot-bump: ca-certificates is not an apt pin in %s, but the ca-bootstrap stage fetches it", o.dockerfile)
		return 1
	}
	fnA, shaA, okA := newIdx["amd64"].debInfo("ca-certificates", cand["ca-certificates"])
	fnB, shaB, okB := newIdx["arm64"].debInfo("ca-certificates", cand["ca-certificates"])
	if !okA || fnA != fnB || shaA != shaB {
		b.errf("ubuntu-snapshot-bump: ca-certificates %s has no Filename and SHA256 in the index, or amd64 and arm64 disagree (amd64: %s, arm64: %s); the bootstrap .deb must be one file",
			cand["ca-certificates"], orNone(joinTab(fnA, shaA, okA)), orNone(joinTab(fnB, shaB, okB)))
		return 1
	}
	caPathNew, caSumNew := fnA, shaA
	caChanged := caPathNew != caPathOld || caSumNew != caSumOld

	// The dependencies the pins pull in are not pinned: apt takes them from whatever snapshot the ARG
	// names. So a dependency that is newer in the new snapshot than in the current one is a change on
	// its own. A dependency absent from the current snapshot is new (listed, no USN lookup).
	pinset := map[string]bool{}
	for _, n := range names {
		pinset[n] = true
	}
	depOld, depNew := map[string]string{}, map[string]string{}
	var depChanged []string
	for _, a := range arches {
		nw, cu := newVer[a], curVer[a]
		keys := make([]string, 0, len(nw))
		for n := range nw {
			keys = append(keys, n)
		}
		sort.Strings(keys)
		for _, n := range keys {
			if pinset[n] {
				continue
			}
			old := "none"
			if cu[n] != "" {
				if !debGt(nw[n], cu[n]) {
					continue
				}
				old = cu[n]
			}
			if depNew[n] == "" {
				depChanged = append(depChanged, n)
				depOld[n] = old
				depNew[n] = nw[n]
			} else if depNew[n] != nw[n] {
				depNew[n] += " (" + a + ": " + nw[n] + ")"
			}
		}
	}
	sort.Strings(depChanged)

	chgNames := append([]string(nil), changed...)
	for _, n := range depChanged {
		if depOld[n] != "none" {
			chgNames = append(chgNames, n)
		}
	}

	b.outf("%-18s %-34s %-34s", "package", "pinned", "candidate")
	for _, n := range names {
		star := ""
		if cand[n] != pinned[n] {
			star = "  *"
		}
		b.outf("%-18s %-34s %-34s%s", n, pinned[n], cand[n], star)
	}
	if caChanged {
		b.outf("")
		b.outf("ca-bootstrap .deb: %s sha256:%s... -> %s sha256:%s...", baseName(caPathOld), head(caSumOld, 12), baseName(caPathNew), head(caSumNew, 12))
	}
	if len(depChanged) > 0 {
		b.outf("")
		b.outf("%-34s %-34s %-34s", "dependency (not pinned)", "current snapshot", "new snapshot")
		for _, n := range depChanged {
			b.outf("%-34s %-34s %-34s", n, depOld[n], depNew[n])
		}
	}

	var rows []usnRow
	usnState := ""
	if len(chgNames) > 0 {
		rows, usnState = usnLookup(o.usnDir, chgNames)
		b.outf("USN lookup: %s", usnState)
	}
	if o.report != "" {
		rep := b.report(names, pinned, cand, depChanged, depOld, depNew, rows, usnState)
		if err := os.WriteFile(o.report, []byte(rep), 0o644); err != nil { //nolint:gosec // the --report option of the maintainer's own run
			b.errf("ubuntu-snapshot-bump: cannot write %s: %v", o.report, err)
			return 1
		}
	}

	if len(changed) == 0 && len(depChanged) == 0 && !caChanged {
		b.outf("no pin changes and no newer dependency: the snapshot stays %s.", b.cur)
		return 0
	}
	if o.mode == "check" {
		ca := "unchanged"
		if caChanged {
			ca = "changes"
		}
		b.outf("%d pin(s) and %d dependenc(ies) would change; pins: %s; ca-bootstrap .deb: %s", len(changed), len(depChanged), orNone(strings.Join(changed, " ")), ca)
		return 10
	}

	// --write: exactly the snapshot ARG, the changed pins, the ca-bootstrap ADD and the README's snapshot ID.
	rtext, ok := b.read(o.readme)
	if !ok {
		b.errf("ubuntu-snapshot-bump: %s not found", o.readme)
		return 1
	}
	if !strings.Contains(rtext, b.cur) {
		b.errf("ubuntu-snapshot-bump: %s does not mention %s", o.readme, b.cur)
		return 1
	}
	if err := writeKeepMode(o.readme, rewriteReadme(rtext, b.cur, b.snapshot)); err != nil {
		b.errf("ubuntu-snapshot-bump: %v", err)
		return 1
	}
	plan := bumpPlan{
		curSnapshot: b.cur, snapshot: b.snapshot, caSumOld: caSumOld, caSumNew: caSumNew,
		caPathOld: caPathOld, caPathNew: caPathNew, changed: changed, pinned: pinned, cand: cand,
	}
	if err := writeKeepMode(o.dockerfile, rewriteDockerfile(dtext, plan)); err != nil {
		b.errf("ubuntu-snapshot-bump: %v", err)
		return 1
	}
	b.outf("wrote %s and %s: snapshot %s; pins: %s; %d dependency change(s); ca-bootstrap .deb: %s",
		o.dockerfile, o.readme, b.snapshot, orNone(strings.Join(changed, " ")), len(depChanged), baseName(caPathNew))
	return 10
}

func writeKeepMode(path, content string) error {
	return os.WriteFile(path, []byte(content), 0o644) //nolint:gosec // an existing file keeps its mode
}

func orNone(s string) string {
	if s == "" {
		return "none"
	}
	return s
}

func joinTab(fn, sha string, ok bool) string {
	if !ok {
		return ""
	}
	return fn + "\t" + sha
}

func baseName(p string) string { return p[strings.LastIndexByte(p, '/')+1:] }

func head(s string, n int) string {
	if len(s) < n {
		return s
	}
	return s[:n]
}

// loadSnapshot verifies every InRelease and Packages index of the snapshot and returns one index per
// architecture (all suites and components).
func (b *bump) loadSnapshot(ctx context.Context, snap string) (map[string]*index, bool) {
	for _, suite := range b.suites {
		inrel, err := b.fetcher.fetch(ctx, snap, "dists/"+suite+"/InRelease")
		if err != nil {
			b.errf("ubuntu-snapshot-bump: cannot fetch dists/%s/InRelease at %s", suite, snap)
			return nil, false
		}
		if b.o.noGPG {
			// --no-gpg (fixtures only): nothing is verified, the file is read as it is.
			b.releases[snap+"/"+suite] = string(inrel)
			continue
		}
		rel, ok := b.verifyRelease(ctx, suite, inrel)
		if !ok {
			return nil, false
		}
		b.releases[snap+"/"+suite] = rel
	}
	out := map[string]*index{}
	for _, arch := range arches {
		idx := newIndex()
		for _, suite := range b.suites {
			for _, comp := range b.comps {
				recs, ok := b.fetchIndex(ctx, snap, suite, comp, arch)
				if !ok {
					return nil, false
				}
				idx.add(recs)
			}
		}
		out[arch] = idx
	}
	return out, true
}

// verifyRelease checks one InRelease with gpgv and returns the signed text. Only that text is read: the
// raw file could carry an unsigned SHA256 list before or after the clearsigned block.
func (b *bump) verifyRelease(ctx context.Context, suite string, inrel []byte) (string, bool) {
	rel, status, out, err := b.verify(ctx, b.o.keyring, inrel)
	if err != nil {
		_, _ = b.stderr.Write(out)
		b.errf("ubuntu-snapshot-bump: InRelease of %s does not verify", suite)
		return "", false
	}
	if !signedByPinned(status, b.o.signers) {
		b.errf("ubuntu-snapshot-bump: InRelease of %s is not signed by a pinned Ubuntu archive key (%s)", suite, strings.Join(b.o.signers, " "))
		return "", false
	}
	// A correctly signed InRelease of another suite (or release) must not stand in for this one.
	// Ubuntu: Suite is the suite name; Codename is the release (noble for noble-security).
	text := string(rel)
	rsuite, rcode := firstValue(text, "Suite"), firstValue(text, "Codename")
	if rsuite != suite {
		b.errf("ubuntu-snapshot-bump: InRelease of %s says Suite '%s', not '%s'; refusing a signed file of another suite", suite, rsuite, suite)
		return "", false
	}
	release, _, _ := strings.Cut(suite, "-")
	if rcode != "" && rcode != release {
		b.errf("ubuntu-snapshot-bump: InRelease of %s says Codename '%s', not '%s'; refusing a signed file of another release", suite, rcode, release)
		return "", false
	}
	return text, true
}

// fetchIndex reads one Packages index, checks its SHA256 against the verified InRelease and parses it.
func (b *bump) fetchIndex(ctx context.Context, snap, suite, comp, arch string) ([]pkgRec, bool) {
	rel := comp + "/binary-" + arch + "/Packages"
	release := b.releases[snap+"/"+suite]
	var ext, want string
	for _, e := range []string{".xz", ".gz", ""} {
		if want = releaseHash(release, rel+e); want != "" {
			ext = e
			break
		}
	}
	if want == "" {
		b.errf("%s: InRelease lists no %s{.xz,.gz,}", suite, rel)
		return nil, false
	}
	data, err := b.fetcher.fetch(ctx, snap, "dists/"+suite+"/"+rel+ext)
	if err != nil {
		b.errf("%s: cannot fetch %s%s", suite, rel, ext)
		return nil, false
	}
	sum := sha256.Sum256(data)
	if got := hex.EncodeToString(sum[:]); got != want {
		b.errf("%s: %s%s SHA256 %s does not match InRelease (%s)", suite, rel, ext, got, want)
		return nil, false
	}
	text, err := b.decompress(ctx, ext, data)
	if err != nil {
		b.errf("%s: cannot read %s%s: %v", suite, rel, ext, err)
		return nil, false
	}
	return parseIndex(text), true
}

// report is the markdown report of --report: the table, the USNs, the snapshot and the USN commit.
func (b *bump) report(names []string, pinned, cand map[string]string, depChanged []string, depOld, depNew map[string]string, rows []usnRow, state string) string {
	rows = sortedUnique(rows)
	high := false
	// usnFor lists the notices whose fixed binary version is in (old, new]; a high or critical Ubuntu
	// priority among them raises the banner.
	usnFor := func(pkg, old, newV string) string {
		var lines []string
		for _, r := range rows {
			if r.binary != pkg || !debGt(r.version, old) || debGt(r.version, newV) {
				continue
			}
			if p := strings.ToLower(r.priority); strings.Contains(p, "high") || strings.Contains(p, "critical") {
				high = true
			}
			s := r.id + " (" + beforeT(r.published) + ", fixes " + r.version
			if r.priority != "" {
				s += ", priority " + r.priority
			}
			if r.cves != "" {
				s += ", " + r.cves
			}
			lines = append(lines, s+")")
		}
		return strings.ReplaceAll(strings.Join(lines, ";"), ";", "<br>")
	}
	cell := func(pkg, old, newV string) string {
		u := usnFor(pkg, old, newV)
		switch {
		case state != "ok":
			return "lookup " + state
		case u == "":
			return "none found (noble-updates, or a security upload without a notice)"
		}
		return u
	}

	var w strings.Builder
	p := func(format string, a ...any) { fmt.Fprintf(&w, format+"\n", a...) }
	p("Ubuntu snapshot `%s` -> `%s` (midnight UTC, at least %d days old at the time of the run; ADR 0079).", b.cur, b.snapshot, minAgeDays)
	p("")
	p("| Package | Pinned | New | USNs fixed in between |")
	p("| --- | --- | --- | --- |")
	for _, n := range names {
		if cand[n] == pinned[n] {
			continue
		}
		p("| `%s` | `%s` | `%s` | %s |", n, pinned[n], cand[n], cell(n, pinned[n], cand[n]))
	}
	p("")
	if len(depChanged) > 0 {
		p("Dependencies the pins pull in (not pinned; apt takes them from the snapshot, so these moved with the ARG):")
		p("")
		p("| Package | Current snapshot | New snapshot | USNs fixed in between |")
		p("| --- | --- | --- | --- |")
		for _, n := range depChanged {
			u := "new dependency (no lookup)"
			if depOld[n] != "none" {
				first, _, _ := strings.Cut(depNew[n], " ")
				u = cell(n, depOld[n], first)
			}
			p("| `%s` | `%s` | `%s` | %s |", n, depOld[n], depNew[n], u)
		}
		p("")
	}
	var unchanged strings.Builder
	for _, n := range names {
		if cand[n] == pinned[n] {
			unchanged.WriteString(n + " ")
		}
	}
	p("Unchanged pins: %s", unchanged.String())
	p("")
	commit := b.o.usnCommit
	if commit == "" {
		commit = "unknown"
	}
	p("USN source: canonical/ubuntu-security-notices at `%s`; lookup: %s.", commit, state)
	sig := "verified with gpgv against the Ubuntu archive keyring"
	if b.o.noGPG {
		sig = "NOT verified (--no-gpg)"
	}
	p("InRelease signatures: %s; Packages indexes: SHA256 checked against InRelease.", sig)
	if state == "ok" && high {
		p("")
		p("**A matched USN carries an Ubuntu priority of high or critical** (check which package): the security fast path of ADR 0079 is a human decision and this PR does not take it.")
	}
	return w.String()
}

func beforeT(s string) string {
	before, _, _ := strings.Cut(s, "T")
	return before
}

// keyringUsable is `[[ -r $keyring ]] && command -v gpgv`.
func keyringUsable(keyring string) bool {
	f, err := os.Open(keyring) //nolint:gosec // the --keyring option of the maintainer's own run
	if err != nil {
		return false
	}
	_ = f.Close()
	_, err = exec.LookPath("gpgv")
	return err == nil
}

// findRoot is the nearest directory at or above the working directory whose go.mod declares the Koinon
// module (the script used the directory above its own).
func findRoot() (string, error) {
	dir, err := os.Getwd()
	if err != nil {
		return "", err
	}
	for {
		if moduleOf(filepath.Join(dir, "go.mod")) == project.ModulePath {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", errors.New("not inside the " + project.ModulePath + " module")
		}
		dir = parent
	}
}

func moduleOf(gomod string) string {
	f, err := os.Open(gomod) //nolint:gosec // a go.mod at or above the working directory
	if err != nil {
		return ""
	}
	defer func() { _ = f.Close() }()
	s := bufio.NewScanner(f)
	for s.Scan() {
		if m, ok := strings.CutPrefix(strings.TrimSpace(s.Text()), "module "); ok {
			return strings.Trim(strings.TrimSpace(m), `"`)
		}
	}
	return ""
}
