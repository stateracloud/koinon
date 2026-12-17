// SPDX-License-Identifier: Apache-2.0

package agentd_test

import (
	"archive/zip"
	"bytes"
	"context"
	"fmt"
	"html"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/agentd"
	"github.com/stateracloud/koinon/internal/agentenv"
	"github.com/stateracloud/koinon/internal/gateway/actortoken"
	"github.com/stateracloud/koinon/internal/testing/racescale"
	"github.com/stateracloud/koinon/internal/testing/testenv"
)

// Issue #1932: the real uv, in the environment that agentd builds for an agent that reaches pypi.org, resolves
// from the index that a command-line flag names, and from the gateway's pypi.org route without a flag. Two fake
// PEP 503 indexes stand in for the gateway route and for the agent's own index X. Each serves an old version
// (upload time 30 days ago) and a new one (one hour ago) of one tiny wheel, so the installed version shows which
// index uv used and that the minimum age (UV_EXCLUDE_NEWER) applied.
var _ = Describe("the real uv in the agent environment (issues #1932 and #1974)", func() {
	var (
		gateway, x *fakeIndex
		env        []string
		dir        string
		g          agentd.GuestEnvironment
	)

	BeforeEach(func() {
		testenv.Require(uvRequirement("uv"), testenv.Binary("python3"))
		now := time.Now()
		gateway = newFakeIndex("/egress/pypi.org/simple/", "/egress/files.pythonhosted.org/packages/",
			map[string]time.Time{"1.0": now.AddDate(0, 0, -30), "1.1": now.Add(-time.Hour)})
		x = newFakeIndex("/simple/", "/files/", map[string]time.Time{"2.0": now.AddDate(0, 0, -30), "2.1": now.Add(-time.Hour)})
		dir = GinkgoT().TempDir()
		g = agentd.BuildGuestEnvironment(agentenv.LevelDefault, gateway.srv.URL, []string{"pypi.org"}, agentenv.Spec{}, now)
		// Only the guest's variables, a PATH for uv and python3, and a home and cache of the test: no proxy, and
		// no uv.toml of the machine.
		env = append([]string{
			"PATH=" + os.Getenv("PATH"), "HOME=" + dir, "XDG_CONFIG_HOME=" + filepath.Join(dir, "config"),
			"XDG_CONFIG_DIRS=" + filepath.Join(dir, "sysconfig"), "UV_CACHE_DIR=" + filepath.Join(dir, "cache"),
			"UV_PYTHON_DOWNLOADS=never",
		}, g.Vars...)
	})

	// install runs `uv pip install` with the extra arguments and returns the installed version of the package.
	install := func(extra []string, args ...string) string {
		GinkgoHelper()
		target := filepath.Join(dir, "target")
		Expect(os.RemoveAll(target)).To(Succeed())
		cmd := exec.Command("uv", append(append([]string{"pip", "install", "--no-cache", "--python", "python3", "--target", target}, args...), "tinypkg")...)
		cmd.Dir, cmd.Env = dir, append(append([]string{}, env...), extra...)
		out, err := cmd.CombinedOutput()
		Expect(err).NotTo(HaveOccurred(), "uv pip install %v:\n%s", args, out)
		infos, err := filepath.Glob(filepath.Join(target, "tinypkg-*.dist-info"))
		Expect(err).NotTo(HaveOccurred())
		Expect(infos).To(HaveLen(1), "uv pip install %v:\n%s", args, out)
		return strings.TrimSuffix(strings.TrimPrefix(filepath.Base(infos[0]), "tinypkg-"), ".dist-info")
	}

	It("uses the gateway's pypi.org route without a flag, with the placeholder of the index URL", func() {
		Expect(install(nil)).To(Equal("1.0"), "the old version of the gateway: the minimum age left out 1.1")
		Expect(x.hits()).To(BeZero())
		Expect(gateway.basic()).To(ContainElement("__token__:"+actortoken.Placeholder), "uv sent the userinfo of the index URL")
	})

	DescribeTable("resolves from the index that the flag names, under the minimum age",
		func(flag string) {
			Expect(install(nil, flag, x.srv.URL+"/simple")).To(Equal("2.0"), "the old version of X: the minimum age left out 2.1")
			Expect(gateway.hits()).To(BeZero(), "uv did not ask the gateway route")
		},
		Entry("--index-url", "--index-url"),
		Entry("--default-index", "--default-index"),
	)

	// The control for the specs above: without the minimum age the fake indexes give the new version, so 1.0 and
	// 2.0 there come from UV_EXCLUDE_NEWER and not from the fake.
	It("installs the new version when the agent clears the minimum age", func() {
		Expect(install([]string{"UV_EXCLUDE_NEWER=false"})).To(Equal("1.1"))
	})

	// Issue #1974: a project that sets its own default index wins over UV_INDEX_URL, so uv asks that index's host
	// and fails. The note at the top of the agent's prompt names the flag that fixes it and the replacement that
	// takes the gateway's address out of uv.lock. The spec runs the flag and the sed command as the note writes
	// them. The fake gateway's file links are under /egress/files.pythonhosted.org/, as the gateway rewrites
	// them, so every address uv writes into the lock is under the egress base.
	It("locks a project with its own default index through the gateway with the note's flag, and the note's replacement gives https URLs", func() {
		note := agentd.EnvironmentNotice("", g)
		Expect(os.WriteFile(filepath.Join(dir, "pyproject.toml"), []byte(`[project]
name = "demo"
version = "0.1.0"
requires-python = ">=3.8"
dependencies = ["tinypkg"]

[[tool.uv.index]]
name = "corp"
url = "https://corp.invalid/simple/"
default = true
`), 0o644)).To(Succeed())
		sh := func(script string) (string, error) {
			GinkgoHelper()
			ctx, cancel := context.WithTimeout(context.Background(), racescale.D(2*time.Minute))
			defer cancel()
			cmd := exec.CommandContext(ctx, "/bin/sh", "-c", script)
			cmd.Dir, cmd.Env = dir, env
			out, err := cmd.CombinedOutput()
			return string(out), err
		}

		out, err := sh("uv lock")
		Expect(err).To(HaveOccurred(), "uv lock without the flag:\n%s", out)
		Expect(out).To(And(ContainSubstring("Failed to fetch"), ContainSubstring("corp.invalid")))
		Expect(gateway.hits()).To(BeZero(), "the project's index won over UV_INDEX_URL")

		flag := regexp.MustCompile("`(--default-index \"\\$UV_INDEX_URL\")`").FindStringSubmatch(note)
		Expect(flag).NotTo(BeNil(), "the note names the flag:\n%s", note)
		out, err = sh("uv lock " + flag[1])
		Expect(err).NotTo(HaveOccurred(), "uv lock %s:\n%s", flag[1], out)
		lockFile := filepath.Join(dir, "uv.lock")
		before, err := os.ReadFile(lockFile)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(before)).To(And(
			ContainSubstring(`registry = "`+gateway.srv.URL+`/egress/pypi.org/simple"`),
			ContainSubstring(gateway.srv.URL+"/egress/files.pythonhosted.org/packages/tinypkg-1.0-py3-none-any.whl")),
			"uv resolved through the gateway, under the minimum age")
		Expect(string(before)).NotTo(ContainSubstring(actortoken.Placeholder), "uv writes no password into the lock")
		out, err = sh("uv sync --python python3 " + flag[1])
		Expect(err).NotTo(HaveOccurred(), "uv sync %s:\n%s", flag[1], out)
		Expect(filepath.Glob(filepath.Join(dir, ".venv", "lib", "python3*", "site-packages", "tinypkg-1.0.dist-info"))).To(HaveLen(1),
			"uv sync installed the locked version through the gateway:\n%s", out)
		// uv run locks again: without the flag it asks the project's index, with it the gateway.
		const imp = ` python -c "import tinypkg; print(tinypkg.VERSION)"`
		out, err = sh("uv run" + imp)
		Expect(err).To(HaveOccurred(), "uv run without the flag:\n%s", out)
		Expect(out).To(ContainSubstring("corp.invalid"))
		out, err = sh("uv run " + flag[1] + imp)
		Expect(err).NotTo(HaveOccurred(), "uv run %s:\n%s", flag[1], out)
		Expect(out).To(HaveSuffix("1.0\n"))

		sed := regexp.MustCompile("`(sed -i '[^']*' uv\\.lock)`").FindStringSubmatch(note)
		Expect(sed).NotTo(BeNil(), "the note names the replacement:\n%s", note)
		out, err = sh(sed[1])
		Expect(err).NotTo(HaveOccurred(), "%s:\n%s", sed[1], out)
		after, err := os.ReadFile(lockFile)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(after)).NotTo(ContainSubstring(strings.TrimPrefix(gateway.srv.URL, "http://")), "no gateway address is left:\n%s", after)
		Expect(string(after)).To(And(
			ContainSubstring(`registry = "https://pypi.org/simple"`),
			ContainSubstring("https://files.pythonhosted.org/packages/tinypkg-1.0-py3-none-any.whl")))
		frozen := regexp.MustCompile("`(uv run --frozen)`").FindStringSubmatch(note)
		Expect(frozen).NotTo(BeNil(), "the note names uv run --frozen:\n%s", note)
		out, err = sh(frozen[1] + imp)
		Expect(err).NotTo(HaveOccurred(), "%s after the replacement:\n%s", frozen[1], out)
		Expect(out).To(HaveSuffix("1.0\n"))
	})
})

// fakeIndex is a PEP 503 simple index of the package tinypkg under prefix, with the PEP 700 upload time of each
// file in the data-upload-time attribute of its link. Its file links are path-absolute under files, as the
// gateway's link rewrite makes them (internal/gateway/egress/indexlinks.go). It counts the requests and keeps the
// Basic credentials it sees.
type fakeIndex struct {
	srv *httptest.Server

	mu    sync.Mutex
	n     int
	users []string
}

func newFakeIndex(prefix, files string, versions map[string]time.Time) *fakeIndex {
	GinkgoHelper()
	wheels := map[string][]byte{}
	var page strings.Builder
	page.WriteString("<!DOCTYPE html><html><body>\n")
	for v, uploaded := range versions {
		name := "tinypkg-" + v + "-py3-none-any.whl"
		wheels[files+name] = tinyWheel(v)
		fmt.Fprintf(&page, "<a href=\"%s%s\" data-upload-time=\"%s\">%s</a>\n",
			html.EscapeString(files), html.EscapeString(name), uploaded.UTC().Format(time.RFC3339), html.EscapeString(name))
	}
	page.WriteString("</body></html>\n")
	f := &fakeIndex{}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.n++
		if u, p, ok := r.BasicAuth(); ok {
			f.users = append(f.users, u+":"+p)
		}
		f.mu.Unlock()
		switch {
		case r.URL.Path == prefix+"tinypkg/":
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte(page.String()))
		case wheels[r.URL.Path] != nil:
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = w.Write(wheels[r.URL.Path])
		default:
			http.NotFound(w, r)
		}
	}))
	DeferCleanup(f.srv.Close)
	return f
}

func (f *fakeIndex) hits() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.n
}

func (f *fakeIndex) basic() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string{}, f.users...)
}

// tinyWheel is a pure-Python wheel of tinypkg at the version: one module, the metadata, and an empty RECORD.
func tinyWheel(version string) []byte {
	GinkgoHelper()
	var b bytes.Buffer
	z := zip.NewWriter(&b)
	info := "tinypkg-" + version + ".dist-info/"
	for name, body := range map[string]string{
		"tinypkg/__init__.py": "VERSION = \"" + version + "\"\n",
		info + "METADATA":     "Metadata-Version: 2.1\nName: tinypkg\nVersion: " + version + "\n",
		info + "WHEEL":        "Wheel-Version: 1.0\nGenerator: koinon-test\nRoot-Is-Purelib: true\nTag: py3-none-any\n",
		info + "RECORD":       "",
	} {
		w, err := z.Create(name)
		Expect(err).NotTo(HaveOccurred())
		_, err = w.Write([]byte(body))
		Expect(err).NotTo(HaveOccurred())
	}
	Expect(z.Close()).To(Succeed())
	return b.Bytes()
}

// uvMinVersion is the first uv that takes a duration for UV_EXCLUDE_NEWER (uv 0.9.17, "Add support for relative
// durations in exclude-newer", astral-sh/uv#16814). The agent environment sets UV_EXCLUDE_NEWER=P3D: an older uv
// refuses it ("could not be parsed as a valid date"), so it cannot run these specs.
var uvMinVersion = [3]int{0, 9, 17}

var uvVersionLine = regexp.MustCompile(`^uv (\d+)\.(\d+)\.(\d+)`)

// uvRequirement is met when bin is on PATH and `bin --version` names uv uvMinVersion or newer. Its name is "uv",
// so KOINON_REQUIRE=uv (the go-test job) turns a missing or older uv into a failure, as for a missing one.
func uvRequirement(bin string) testenv.Requirement {
	return testenv.Check("uv", func() error {
		path, err := exec.LookPath(bin)
		if err != nil {
			return fmt.Errorf("%s is not on PATH", bin)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		out, err := exec.CommandContext(ctx, path, "--version").Output()
		if err != nil {
			return fmt.Errorf("%s --version: %w", path, err)
		}
		line := strings.TrimSpace(string(out))
		m := uvVersionLine.FindStringSubmatch(line)
		if m == nil {
			return fmt.Errorf("%s --version printed %q, not a uv version", path, line)
		}
		var got [3]int
		for i := range got {
			got[i], _ = strconv.Atoi(m[i+1])
		}
		for i := range got {
			if got[i] != uvMinVersion[i] {
				if got[i] < uvMinVersion[i] {
					return fmt.Errorf("%s is uv %d.%d.%d; these specs need uv %d.%d.%d or newer, the first that takes a duration (P3D) for UV_EXCLUDE_NEWER",
						path, got[0], got[1], got[2], uvMinVersion[0], uvMinVersion[1], uvMinVersion[2])
				}
				break
			}
		}
		return nil
	})
}

var _ = Describe("the uv requirement of the real-uv specs (issue #1932)", func() {
	fakeUV := func(version string) string {
		dir := GinkgoT().TempDir()
		Expect(os.WriteFile(filepath.Join(dir, "uv"), []byte("#!/bin/sh\necho '"+version+"'\n"), 0o755)).To(Succeed())
		return filepath.Join(dir, "uv")
	}

	It("is not met by a uv older than the first that takes a duration, and says both versions", func() {
		err := uvRequirement(fakeUV("uv 0.6.6 (Homebrew 2025-03-12)")).Err()
		Expect(err).To(MatchError(And(ContainSubstring("uv 0.6.6"), ContainSubstring("uv 0.9.17 or newer"))))
	})

	It("is not met by uv 0.9.16, the last uv without durations", func() {
		Expect(uvRequirement(fakeUV("uv 0.9.16")).Err()).To(MatchError(ContainSubstring("uv 0.9.16")))
	})

	It("is met by uv 0.9.17 and by newer versions", func() {
		for _, v := range []string{"uv 0.9.17", "uv 0.10.0", "uv 0.13.14 (abc 2026-11-01)", "uv 1.0.0"} {
			Expect(uvRequirement(fakeUV(v)).Err()).To(Succeed(), v)
		}
	})

	It("is not met by a program that prints no uv version, or by none on PATH", func() {
		Expect(uvRequirement(fakeUV("hello")).Err()).To(MatchError(ContainSubstring("not a uv version")))
		Expect(uvRequirement(filepath.Join(GinkgoT().TempDir(), "uv")).Err()).To(MatchError(ContainSubstring("is not on PATH")))
	})
})
