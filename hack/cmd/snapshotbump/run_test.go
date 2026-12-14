// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

const (
	fixtures = "../../testdata/ubuntu-snapshot"
	today    = "2026-11-11"
	newSnap  = "20261108T000000Z"
	curSnap  = "20261027T000000Z" // the ARG of the fixture Dockerfile
)

var (
	testSuites = []string{"noble", "noble-updates", "noble-security"}
	testComps  = []string{"main", "universe"}
)

// fakeRepo is the seam of the network: a snapshot tree in memory, served by <snapshot>/<path>.
type fakeRepo struct {
	files   map[string][]byte
	fetched []string
}

func newFakeRepo() *fakeRepo { return &fakeRepo{files: map[string][]byte{}} }

func (r *fakeRepo) fetch(_ context.Context, snap, rel string) ([]byte, error) {
	r.fetched = append(r.fetched, snap+"/"+rel)
	b, ok := r.files[snap+"/"+rel]
	if !ok {
		return nil, errors.New("not found: " + snap + "/" + rel)
	}
	return b, nil
}

func gz(text string) []byte {
	var b bytes.Buffer
	w := gzip.NewWriter(&b)
	_, _ = w.Write([]byte(text))
	_ = w.Close()
	return b.Bytes()
}

func sum(b []byte) string { h := sha256.Sum256(b); return hex.EncodeToString(h[:]) }

// addSnapshot builds <snap>/dists/<suite>/{InRelease,<comp>/binary-<arch>/Packages.gz} from the fixture
// stanzas src/<suite>.<comp>.Packages (an index with no stanzas when the file is absent).
func (r *fakeRepo) addSnapshot(snap, src string) {
	for _, suite := range testSuites {
		inrel := "-----BEGIN PGP SIGNED MESSAGE-----\nHash: SHA512\n\nOrigin: Ubuntu\nSuite: " + suite + "\nCodename: " + strings.SplitN(suite, "-", 2)[0] + "\nSHA256:\n"
		for _, comp := range testComps {
			text := ""
			if b, err := os.ReadFile(filepath.Join(fixtures, src, suite+"."+comp+".Packages")); err == nil {
				text = string(b)
			}
			for _, arch := range arches {
				rel := comp + "/binary-" + arch + "/Packages.gz"
				data := gz(text)
				r.files[snap+"/dists/"+suite+"/"+rel] = data
				inrel += fmt.Sprintf(" %s %d %s\n", sum(data), len(data), rel)
			}
		}
		r.files[snap+"/dists/"+suite+"/InRelease"] = []byte(inrel + "-----BEGIN PGP SIGNATURE-----\n")
	}
}

// setIndex replaces one index and re-lists it in the InRelease, as a consistent snapshot would.
func (r *fakeRepo) setIndex(snap, suite, comp, arch, text string) {
	rel := comp + "/binary-" + arch + "/Packages.gz"
	data := gz(text)
	r.files[snap+"/dists/"+suite+"/"+rel] = data
	ir := string(r.files[snap+"/dists/"+suite+"/InRelease"])
	var out []string
	for _, l := range strings.Split(ir, "\n") {
		if strings.HasSuffix(l, " "+rel) {
			l = fmt.Sprintf(" %s %d %s", sum(data), len(data), rel)
		}
		out = append(out, l)
	}
	r.files[snap+"/dists/"+suite+"/InRelease"] = []byte(strings.Join(out, "\n"))
}

func fixture(path string) string {
	b, err := os.ReadFile(filepath.Join(fixtures, path))
	Expect(err).NotTo(HaveOccurred())
	return string(b)
}

// harness is one run of the tool against fakes: files in a temporary directory, one buffer for stdout and
// stderr (the bash test reads them with 2>&1).
type harness struct {
	repo       *fakeRepo
	dir        string
	out        *bytes.Buffer
	verify     verifyFunc
	keyringOK  bool
	dockerfile string
	readme     string
	report     string
}

func newHarness() *harness {
	h := &harness{repo: newFakeRepo(), dir: GinkgoT().TempDir(), out: &bytes.Buffer{}, keyringOK: true}
	h.repo.addSnapshot(newSnap, "repo")
	h.repo.addSnapshot(curSnap, "repo-cur")
	h.dockerfile, h.readme, h.report = filepath.Join(h.dir, "Dockerfile"), filepath.Join(h.dir, "README.md"), filepath.Join(h.dir, "report.md")
	Expect(os.WriteFile(h.dockerfile, []byte(fixture("Dockerfile")), 0o600)).To(Succeed())
	Expect(os.WriteFile(h.readme, []byte(fixture("README.md")), 0o600)).To(Succeed())
	return h
}

// run runs the tool with the common flags (no gpg, the fake tree, the files of the harness) and more.
func (h *harness) run(args ...string) int {
	h.out.Reset()
	t := &tool{
		stdout: h.out, stderr: h.out,
		newFetcher: func(string) fetcher { return h.repo },
		verify:     h.verify, decompress: execDecompress,
		clock:     time.Now,
		keyringOK: func(string) bool { return h.keyringOK },
	}
	return t.run(context.Background(), args)
}

func (h *harness) common() []string {
	return []string{"--base-url", "https://fake.invalid/ubuntu", "--today", today, "--dockerfile", h.dockerfile, "--readme", h.readme}
}

func (h *harness) runNoGPG(args ...string) int {
	return h.run(append(append([]string{}, args...), append(h.common(), "--no-gpg")...)...)
}

func read(path string) string {
	b, err := os.ReadFile(path)
	Expect(err).NotTo(HaveOccurred())
	return string(b)
}

var _ = Describe("snapshotbump", func() {
	Describe("the command line", func() {
		It("prints the usage and exits 2 without a mode, and on an unknown argument", func() {
			h := newHarness()
			Expect(h.run()).To(Equal(2))
			Expect(h.out.String()).To(ContainSubstring("--print-snapshot [--snapshot ID] [--today D]"))
			Expect(h.out.String()).To(ContainSubstring("--report FILE"), "the whole usage, not the first 60 lines of the script")
			Expect(h.run("--check", "--frobnicate")).To(Equal(2))
		})

		It("exits 1 when an option has no value, as the script's ${2:?} does", func() {
			Expect(newHarness().run("--check", "--snapshot")).To(Equal(1))
			Expect(newHarness().run("--check", "--base-url", "")).To(Equal(1))
		})

		It("exits 2 for a --signer that is not a 40-digit upper-case fingerprint", func() {
			h := newHarness()
			Expect(h.run("--check", "--signer", "abc")).To(Equal(2))
			Expect(h.out.String()).To(ContainSubstring("--signer wants a 40-digit upper-case fingerprint, got 'abc'"))
		})
	})

	Describe("--print-snapshot", func() {
		It("prints the picked snapshot", func() {
			h := newHarness()
			Expect(h.run("--print-snapshot", "--today", "2026-03-02")).To(BeZero())
			Expect(h.out.String()).To(Equal("20260227T000000Z\n"))
		})

		It("allows an explicit snapshot that is exactly 3 days old", func() {
			h := newHarness()
			Expect(h.run("--print-snapshot", "--today", today, "--snapshot", "20261108T000000Z")).To(BeZero())
			Expect(h.out.String()).To(Equal("20261108T000000Z\n"))
		})

		It("refuses a snapshot that is younger than 3 days, also by one second, today or in the future, with ADR 0079 in the text", func() {
			for _, young := range []string{"20261108T000001Z", "20261111T000000Z", "20301110T000000Z"} {
				h := newHarness()
				Expect(h.run("--print-snapshot", "--today", today, "--snapshot", young)).To(Equal(1), young)
				Expect(h.out.String()).To(ContainSubstring("younger than 3 days (ADR 0079)"))
				Expect(h.out.String()).To(ContainSubstring("the newest allowed today is 20261108T000000Z"))
			}
		})

		It("refuses a malformed snapshot and a malformed --today", func() {
			h := newHarness()
			Expect(h.run("--print-snapshot", "--today", today, "--snapshot", "yesterday")).To(Equal(1))
			Expect(h.out.String()).To(ContainSubstring("bad snapshot 'yesterday'"))
			Expect(h.run("--print-snapshot", "--today", "2026-13-40")).To(Equal(1))
		})
	})

	Describe("--check", func() {
		It("exits 10 and lists the newest version of each pin across the pockets, epochs and tildes included", func() {
			h := newHarness()
			Expect(h.runNoGPG("--check")).To(Equal(10))
			out := h.out.String()
			Expect(out).To(ContainSubstring("1:2.43.0-1ubuntu7.5"), "git: the epoch version of noble-security beats 2.99.0-1")
			Expect(out).NotTo(ContainSubstring("2.99.0-1 "))
			Expect(out).To(ContainSubstring("20260816ubuntu0.24.04.2  "), "ca-certificates: .2 beats .2~rc1")
			Expect(out).To(ContainSubstring("2.1.1-2ubuntu3.24.04.3"), "tree comes from universe")
			Expect(out).To(ContainSubstring("python-is-python3"), "an unchanged pin is listed")
			Expect(out).To(ContainSubstring(curSnap + " -> " + newSnap))
			Expect(out).To(ContainSubstring("InRelease signatures are NOT verified"))
			Expect(read(h.dockerfile)).To(Equal(fixture("Dockerfile")), "--check writes nothing")
		})

		It("lists a newer dependency with both versions, and not one that did not change", func() {
			h := newHarness()
			Expect(h.runNoGPG("--check")).To(Equal(10))
			out := h.out.String()
			Expect(out).To(ContainSubstring("libdep1"))
			Expect(out).To(ContainSubstring("1.0-1ubuntu0.2"))
			Expect(out).NotTo(ContainSubstring("libprov "), "a virtual dependency whose provider did not change")
			Expect(out).NotTo(ContainSubstring("libc6 "))
		})

		It("exits 0 and says so when the written files are already the target", func() {
			h := newHarness()
			Expect(h.runNoGPG("--write")).To(Equal(10))
			Expect(h.runNoGPG("--check")).To(BeZero())
			Expect(h.out.String()).To(ContainSubstring("no pin changes"))
			Expect(h.runNoGPG("--write")).To(BeZero())
			Expect(read(h.dockerfile)).To(Equal(fixture("expected/Dockerfile")))
		})

		It("exits 0 and fetches nothing when the Dockerfile has a newer snapshot than the picked one", func() {
			h := newHarness()
			Expect(os.WriteFile(h.dockerfile, []byte(strings.Replace(fixture("Dockerfile"), curSnap, "20261109T000000Z", 1)), 0o600)).To(Succeed())
			Expect(h.runNoGPG("--check")).To(BeZero())
			Expect(h.out.String()).To(ContainSubstring("is newer than " + newSnap + ": nothing to do."))
			Expect(h.repo.fetched).To(BeEmpty())
		})

		It("exits 0 when the Dockerfile already has the target snapshot", func() {
			h := newHarness()
			Expect(os.WriteFile(h.dockerfile, []byte(strings.Replace(fixture("Dockerfile"), curSnap, newSnap, 1)), 0o600)).To(Succeed())
			Expect(h.runNoGPG("--check")).To(BeZero())
			Expect(h.out.String()).To(ContainSubstring("is already the target"))
		})
	})

	Describe("--write", func() {
		It("changes exactly the 3 pins, the ARG, the ca-bootstrap checksum and URL, and the README, and exits 10", func() {
			h := newHarness()
			Expect(h.runNoGPG("--write")).To(Equal(10))
			Expect(read(h.dockerfile)).To(Equal(fixture("expected/Dockerfile")))
			Expect(read(h.readme)).To(Equal(fixture("expected/README.md")))
			Expect(h.out.String()).To(ContainSubstring("wrote " + h.dockerfile + " and " + h.readme + ": snapshot " + newSnap))
			Expect(h.out.String()).To(ContainSubstring("ca-bootstrap .deb: ca-certificates_20260816ubuntu0.24.04.2_all.deb"))
		})

		It("writes nothing, not even the README, when a pin cannot be resolved", func() {
			h := newHarness()
			Expect(os.WriteFile(h.dockerfile, []byte(strings.Replace(fixture("Dockerfile"), "      zstd=", "      nosuchpkg=1.0 \\\n      zstd=", 1)), 0o600)).To(Succeed())
			before := read(h.dockerfile)
			Expect(h.runNoGPG("--write")).To(Equal(1))
			Expect(read(h.dockerfile)).To(Equal(before))
			Expect(read(h.readme)).To(Equal(fixture("README.md")))
			Expect(h.out.String()).To(ContainSubstring("ERROR: nosuchpkg is missing from the snapshot (amd64: none, arm64: none)"))
		})

		It("exits 1 and writes nothing when the README lacks the current snapshot ID", func() {
			h := newHarness()
			Expect(os.WriteFile(h.readme, []byte("nothing here\n"), 0o600)).To(Succeed())
			Expect(h.runNoGPG("--write")).To(Equal(1))
			Expect(h.out.String()).To(ContainSubstring("does not mention " + curSnap))
			Expect(read(h.dockerfile)).To(Equal(fixture("Dockerfile")))
		})
	})

	Describe("the ca-bootstrap stage (#1577)", func() {
		It("reports an ADD that lags behind the apt pin as a change on its own, and --write moves it", func() {
			h := newHarness()
			lag := strings.Replace(fixture("Dockerfile"), "ca-certificates=20260816ubuntu0.24.04.1", "ca-certificates=20260816ubuntu0.24.04.2", 1)
			Expect(os.WriteFile(h.dockerfile, []byte(lag), 0o600)).To(Succeed())
			Expect(h.runNoGPG("--check")).To(Equal(10))
			Expect(h.out.String()).To(ContainSubstring("ca-bootstrap .deb: ca-certificates_20260816ubuntu0.24.04.1_all.deb"))
			Expect(h.runNoGPG("--write")).To(Equal(10))
			Expect(read(h.dockerfile)).To(ContainSubstring("sha256:" + strings.Repeat("2", 64)))
		})

		It("fails, and names the stage, when the Dockerfile has no ca-bootstrap ADD", func() {
			h := newHarness()
			noadd := regexpDelete(fixture("Dockerfile"), "ADD --checksum", "/tmp/ca-certificates.deb\n")
			Expect(os.WriteFile(h.dockerfile, []byte(noadd), 0o600)).To(Succeed())
			Expect(h.runNoGPG("--check")).To(Equal(1))
			Expect(h.out.String()).To(ContainSubstring("ca-bootstrap"))
		})

		It("fails when the index has no SHA256 for the .deb, and when amd64 and arm64 disagree on it", func() {
			h := newHarness()
			text := strings.ReplaceAll(fixture("repo/noble-security.main.Packages"), "SHA256: ", "X-Hash: ")
			for _, arch := range arches {
				h.repo.setIndex(newSnap, "noble-security", "main", arch, text)
			}
			Expect(h.runNoGPG("--check")).To(Equal(1))
			Expect(h.out.String()).To(ContainSubstring("has no Filename and SHA256 in the index"))

			h = newHarness()
			h.repo.setIndex(newSnap, "noble-security", "main", "arm64", strings.ReplaceAll(fixture("repo/noble-security.main.Packages"), strings.Repeat("2", 64), strings.Repeat("3", 64)))
			Expect(h.runNoGPG("--check")).To(Equal(1))
			Expect(h.out.String()).To(ContainSubstring("amd64 and arm64 disagree"))
		})
	})

	Describe("a snapshot that does not hold up", func() {
		It("fails when amd64 and arm64 resolve a pin to different versions, and writes nothing", func() {
			h := newHarness()
			h.repo.setIndex(newSnap, "noble-security", "main", "arm64", fixture("repo/noble-security.main.Packages")+"\nPackage: git\nVersion: 1:2.43.0-1ubuntu7.6\nArchitecture: arm64\n")
			Expect(h.runNoGPG("--write")).To(Equal(1))
			Expect(h.out.String()).To(ContainSubstring("git resolves to 1:2.43.0-1ubuntu7.5 on amd64 and 1:2.43.0-1ubuntu7.6 on arm64"))
			Expect(read(h.dockerfile)).To(Equal(fixture("Dockerfile")))
		})

		It("fails when a Packages index does not match the hash of the InRelease, and names the index", func() {
			h := newHarness()
			h.repo.files[newSnap+"/dists/noble-security/main/binary-amd64/Packages.gz"] = gz("\nPackage: git\nVersion: 1:2.43.0-1ubuntu7.9\nArchitecture: amd64\n")
			Expect(h.runNoGPG("--check")).To(Equal(1))
			Expect(h.out.String()).To(ContainSubstring("noble-security: main/binary-amd64/Packages.gz SHA256 "))
			Expect(h.out.String()).To(ContainSubstring("does not match InRelease"))
		})

		It("fails when an index the InRelease lists cannot be fetched", func() {
			h := newHarness()
			delete(h.repo.files, newSnap+"/dists/noble-updates/universe/binary-arm64/Packages.gz")
			Expect(h.runNoGPG("--check")).To(Equal(1))
			Expect(h.out.String()).To(ContainSubstring("noble-updates: cannot fetch universe/binary-arm64/Packages.gz"))
		})

		It("fails when the InRelease lists no index for a component", func() {
			h := newHarness()
			ir := string(h.repo.files[newSnap+"/dists/noble/InRelease"])
			h.repo.files[newSnap+"/dists/noble/InRelease"] = []byte(strings.ReplaceAll(ir, "universe/binary-amd64/Packages.gz", "universe/binary-amd64/Other.gz"))
			Expect(h.runNoGPG("--check")).To(Equal(1))
			Expect(h.out.String()).To(ContainSubstring("noble: InRelease lists no universe/binary-amd64/Packages{.xz,.gz,}"))
		})

		It("fails when the InRelease cannot be fetched", func() {
			h := newHarness()
			delete(h.repo.files, newSnap+"/dists/noble/InRelease")
			Expect(h.runNoGPG("--check")).To(Equal(1))
			Expect(h.out.String()).To(ContainSubstring("cannot fetch dists/noble/InRelease at " + newSnap))
		})

		It("fails when the current snapshot cannot be fetched, because the dependency comparison needs it", func() {
			h := newHarness()
			Expect(os.WriteFile(h.dockerfile, []byte(strings.Replace(fixture("Dockerfile"), curSnap, "20200101T000000Z", 1)), 0o600)).To(Succeed())
			Expect(h.runNoGPG("--check")).To(Equal(1))
			Expect(h.out.String()).To(ContainSubstring("the current snapshot 20200101T000000Z is needed"))
		})

		It("refuses a pin that is newer than the snapshot: no downgrade", func() {
			h := newHarness()
			Expect(os.WriteFile(h.dockerfile, []byte(strings.Replace(fixture("Dockerfile"), "git=1:2.43.0-1ubuntu7.4", "git=1:2.43.0-1ubuntu7.8", 1)), 0o600)).To(Succeed())
			Expect(h.runNoGPG("--check")).To(Equal(1))
			Expect(h.out.String()).To(ContainSubstring("the snapshot is older than the pin"))
		})
	})

	Describe("dependencies the pins pull in", func() {
		// The current snapshot has the pins already at the candidates but an older libdep1.
		depOnly := func() *harness {
			h := newHarness()
			text := fixture("repo/noble-updates.main.Packages")
			i := strings.Index(text, "Package: libdep1\nVersion: 1.0-1ubuntu0.2")
			Expect(i).To(BeNumerically(">=", 0))
			end := strings.Index(text[i:], "\n\n")
			older := text[:i] + text[i+end+2:]
			h.repo.addSnapshot("20261020T000000Z", "repo")
			for _, arch := range arches {
				h.repo.setIndex("20261020T000000Z", "noble-updates", "main", arch, older)
			}
			Expect(os.WriteFile(h.dockerfile, []byte(strings.ReplaceAll(fixture("expected/Dockerfile"), newSnap, "20261020T000000Z")), 0o600)).To(Succeed())
			Expect(os.WriteFile(h.readme, []byte(strings.ReplaceAll(fixture("expected/README.md"), newSnap, "20261020T000000Z")), 0o600)).To(Succeed())
			return h
		}

		It("counts a newer dependency as a change on its own: --check exits 10 and --write moves only the ARG and the README", func() {
			h := depOnly()
			before := read(h.dockerfile)
			Expect(h.runNoGPG("--check")).To(Equal(10))
			Expect(h.out.String()).To(ContainSubstring("libdep1"))
			Expect(h.out.String()).To(ContainSubstring("0 pin(s) and 1 dependenc"))
			Expect(read(h.dockerfile)).To(Equal(before))
			Expect(h.runNoGPG("--write", "--usn-dir", filepath.Join(fixtures, "usn"), "--report", h.report)).To(Equal(10))
			Expect(read(h.dockerfile)).To(Equal(fixture("expected/Dockerfile")))
			Expect(read(h.readme)).To(Equal(fixture("expected/README.md")))
			report := read(h.report)
			Expect(report).To(ContainSubstring("| `libdep1` | `1.0-1` | `1.0-1ubuntu0.2` |"))
			Expect(report).To(ContainSubstring("USN-9004-1"))
		})

		// libprov has a Provides line (virt-x, which git depends on) and no Depends line. The bash form never
		// resolved such a provider (its `IFS=$'\t' read` collapsed the empty deps field); the Go form does, on purpose.
		It("counts a newer provider that has no Depends line as a dependency change", func() {
			h := newHarness()
			text := fixture("repo/noble.main.Packages")
			Expect(text).To(ContainSubstring("Package: libprov\nVersion: 2.0-1"))
			older := strings.Replace(text, "Package: libprov\nVersion: 2.0-1", "Package: libprov\nVersion: 1.0-1", 1)
			h.repo.addSnapshot("20261022T000000Z", "repo")
			for _, arch := range arches {
				h.repo.setIndex("20261022T000000Z", "noble", "main", arch, older)
			}
			Expect(os.WriteFile(h.dockerfile, []byte(strings.ReplaceAll(fixture("expected/Dockerfile"), newSnap, "20261022T000000Z")), 0o600)).To(Succeed())
			Expect(os.WriteFile(h.readme, []byte(strings.ReplaceAll(fixture("expected/README.md"), newSnap, "20261022T000000Z")), 0o600)).To(Succeed())
			Expect(h.runNoGPG("--check")).To(Equal(10))
			Expect(h.out.String()).To(MatchRegexp(`libprov\s+1\.0-1\s+2\.0-1`))
			Expect(h.out.String()).To(ContainSubstring("0 pin(s) and 1 dependenc"))
		})

		It("exits 0 when the current snapshot has the same indexes as the new one", func() {
			h := newHarness()
			h.repo.addSnapshot("20261021T000000Z", "repo")
			Expect(os.WriteFile(h.dockerfile, []byte(strings.ReplaceAll(fixture("expected/Dockerfile"), newSnap, "20261021T000000Z")), 0o600)).To(Succeed())
			Expect(os.WriteFile(h.readme, []byte(strings.ReplaceAll(fixture("expected/README.md"), newSnap, "20261021T000000Z")), 0o600)).To(Succeed())
			Expect(h.runNoGPG("--check")).To(BeZero())
			Expect(h.out.String()).To(ContainSubstring("no pin changes and no newer dependency"))
		})
	})

	Describe("the report and the USN annotation", func() {
		reportOf := func(h *harness, extra ...string) string {
			Expect(h.runNoGPG(append([]string{"--check", "--report", h.report}, extra...)...)).To(Equal(10))
			return read(h.report)
		}

		It("lists the USNs in (old pin, new pin] with CVE and priority, and flags a high priority for a human", func() {
			h := newHarness()
			report := reportOf(h, "--usn-dir", filepath.Join(fixtures, "usn"), "--usn-commit", "deadbeef")
			Expect(h.out.String()).To(ContainSubstring("USN lookup: ok"))
			Expect(report).To(ContainSubstring("USN-9002-1"))
			Expect(report).To(ContainSubstring("priority high, CVE-2099-0001"))
			Expect(report).NotTo(ContainSubstring("USN-9003-1"), "at or below the old pin")
			Expect(report).To(ContainSubstring("USN-9001-1"), "ca-certificates")
			Expect(report).NotTo(ContainSubstring("22.04"))
			Expect(report).To(ContainSubstring("| `tree` | `2.1.1-2ubuntu3.24.04.2` | `2.1.1-2ubuntu3.24.04.3` | none found"))
			Expect(report).To(ContainSubstring("at `deadbeef`"))
			Expect(report).To(ContainSubstring("`" + curSnap + "` -> `" + newSnap + "`"))
			Expect(report).To(ContainSubstring("security fast path of ADR 0079 is a human decision"))
			Expect(report).To(ContainSubstring("Unchanged pins: zstd python-is-python3 \n"), "the script ends the list with a space")
		})

		It("says lookup FAILED, never none found, when the lookup could not run, and still exits 10", func() {
			h := newHarness()
			report := reportOf(h, "--usn-dir", filepath.Join(h.dir, "nowhere"))
			Expect(report).To(ContainSubstring("lookup FAILED"))
			Expect(report).NotTo(ContainSubstring("none found"))
		})

		It("says skipped when no --usn-dir is given", func() {
			Expect(reportOf(newHarness())).To(ContainSubstring("skipped"))
		})

		It("does not raise the banner for a high USN outside the range", func() {
			h := newHarness()
			dir := filepath.Join(h.dir, "lowusn", "osv", "usn")
			Expect(os.MkdirAll(dir, 0o755)).To(Succeed())
			for _, n := range []string{"USN-9001-1", "USN-9004-1"} {
				Expect(os.WriteFile(filepath.Join(dir, n+".json"), []byte(fixture("usn/osv/usn/"+n+".json")), 0o600)).To(Succeed())
			}
			low := strings.ReplaceAll(fixture("usn/osv/usn/USN-9003-1.json"), `"score":"low"`, `"score":"high"`)
			Expect(os.WriteFile(filepath.Join(dir, "USN-9003-1.json"), []byte(low), 0o600)).To(Succeed())
			Expect(reportOf(h, "--usn-dir", filepath.Join(h.dir, "lowusn"))).NotTo(ContainSubstring("security fast path"))
		})
	})

	Describe("the signature of the InRelease (gpgv is the seam)", func() {
		const pinned = "790BC7277767219C42C86F933B4FE6ACC0B21F32"
		status := func(primary string) []byte {
			return []byte("[GNUPG:] VALIDSIG AAAA 2026-11-11 1 0 4 0 22 10 00 " + primary + "\n")
		}
		// signedBy gives gpgv's answer for any InRelease of the fake tree: the text after the clearsign
		// header, which is what gpgv --output writes.
		signedBy := func(primary string) verifyFunc {
			return func(_ context.Context, _ string, in []byte) ([]byte, []byte, []byte, error) {
				text := string(in)
				if i := strings.Index(text, "Origin:"); i >= 0 {
					text = text[i:]
				}
				return []byte(text), status(primary), nil, nil
			}
		}
		withSigs := func(v verifyFunc) *harness {
			h := newHarness()
			h.verify = v
			return h
		}

		It("verifies with the pinned key, and does not announce --no-gpg", func() {
			h := withSigs(signedBy(pinned))
			Expect(h.run(append(h.common(), "--check")...)).To(Equal(10))
			Expect(h.out.String()).NotTo(ContainSubstring("NOT verified"))
		})

		It("refuses a valid signature by a key that is not pinned, and also an explicit pin of another key", func() {
			h := withSigs(signedBy("BBBB"))
			Expect(h.run(append(h.common(), "--check")...)).To(Equal(1))
			Expect(h.out.String()).To(ContainSubstring("is not signed by a pinned Ubuntu archive key"))
			h = withSigs(signedBy(pinned))
			Expect(h.run(append(h.common(), "--check", "--signer", strings.Repeat("0", 40))...)).To(Equal(1))
		})

		It("prints what gpgv said and names the suite when the signature does not verify", func() {
			h := withSigs(func(context.Context, string, []byte) ([]byte, []byte, []byte, error) {
				return nil, nil, []byte("gpgv: BAD signature from nobody\n"), errors.New("exit status 1")
			})
			Expect(h.run(append(h.common(), "--check")...)).To(Equal(1))
			Expect(h.out.String()).To(ContainSubstring("gpgv: BAD signature from nobody"))
			Expect(h.out.String()).To(ContainSubstring("InRelease of noble does not verify"))
		})

		It("refuses a signed InRelease of another suite or release in the place of this one", func() {
			h := withSigs(func(_ context.Context, _ string, in []byte) ([]byte, []byte, []byte, error) {
				return []byte(strings.Replace(string(in), "Suite: noble-updates", "Suite: noble", 1)), status(pinned), nil, nil
			})
			Expect(h.run(append(h.common(), "--check")...)).To(Equal(1))
			Expect(h.out.String()).To(ContainSubstring("InRelease of noble-updates says Suite 'noble', not 'noble-updates'"))

			h = withSigs(func(_ context.Context, _ string, in []byte) ([]byte, []byte, []byte, error) {
				return []byte(strings.Replace(string(in), "Codename: noble\nSHA256", "Codename: jammy\nSHA256", 1)), status(pinned), nil, nil
			})
			Expect(h.run(append(h.common(), "--check")...)).To(Equal(1))
			Expect(h.out.String()).To(ContainSubstring("says Codename 'jammy', not 'noble'; refusing a signed file of another release"))
		})

		It("reads the hashes of the signed text, not those of the file around it", func() {
			// The raw InRelease lists the right hashes; the signed text lists a wrong one for one index.
			h := withSigs(func(_ context.Context, _ string, in []byte) ([]byte, []byte, []byte, error) {
				text := string(in)
				if strings.Contains(text, "Suite: noble-security") {
					text = strings.Replace(text, releaseHash(text, "main/binary-amd64/Packages.gz"), strings.Repeat("0", 64), 1)
				}
				return []byte(text), status(pinned), nil, nil
			})
			Expect(h.run(append(h.common(), "--check")...)).To(Equal(1))
			Expect(h.out.String()).To(ContainSubstring("main/binary-amd64/Packages.gz SHA256"))
		})

		It("refuses to run without a usable keyring unless --no-gpg is given", func() {
			h := withSigs(signedBy(pinned))
			h.keyringOK = false
			Expect(h.run(append(h.common(), "--check")...)).To(Equal(1))
			Expect(h.out.String()).To(ContainSubstring("refusing to trust unsigned indexes"))
			Expect(h.repo.fetched).To(BeEmpty())
		})
	})
})

// regexpDelete removes the lines from the first that contains from to the first that ends with to.
func regexpDelete(text, from, to string) string {
	i := strings.Index(text, from)
	j := strings.Index(text[i:], to)
	return text[:i] + text[i+j+len(to):]
}
