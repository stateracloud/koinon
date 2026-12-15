// SPDX-License-Identifier: Apache-2.0

package agentd_test

import (
	"archive/zip"
	"bytes"
	"fmt"
	"html"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/agentd"
	"github.com/stateracloud/koinon/internal/agentenv"
	"github.com/stateracloud/koinon/internal/gateway/actortoken"
	"github.com/stateracloud/koinon/internal/testing/testenv"
)

// Issue #1932: the real uv, in the environment that agentd builds for an agent that reaches pypi.org, resolves
// from the index that a command-line flag names, and from the gateway's pypi.org route without a flag. Two fake
// PEP 503 indexes stand in for the gateway route and for the agent's own index X. Each serves an old version
// (upload time 30 days ago) and a new one (one hour ago) of one tiny wheel, so the installed version shows which
// index uv used and that the minimum age (UV_EXCLUDE_NEWER) applied.
var _ = Describe("the real uv in the agent environment (issue #1932)", func() {
	var (
		gateway, x *fakeIndex
		env        []string
		dir        string
	)

	BeforeEach(func() {
		testenv.Require(testenv.Binary("uv"), testenv.Binary("python3"))
		now := time.Now()
		gateway = newFakeIndex("/egress/pypi.org/simple/", map[string]time.Time{"1.0": now.AddDate(0, 0, -30), "1.1": now.Add(-time.Hour)})
		x = newFakeIndex("/simple/", map[string]time.Time{"2.0": now.AddDate(0, 0, -30), "2.1": now.Add(-time.Hour)})
		dir = GinkgoT().TempDir()
		g := agentd.BuildGuestEnvironment(agentenv.LevelDefault, gateway.srv.URL, []string{"pypi.org"}, agentenv.Spec{}, now)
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
})

// fakeIndex is a PEP 503 simple index of the package tinypkg, with the PEP 700 upload time of each file in the
// data-upload-time attribute of its link. It counts the requests and keeps the Basic credentials it sees.
type fakeIndex struct {
	srv *httptest.Server

	mu    sync.Mutex
	n     int
	users []string
}

func newFakeIndex(prefix string, versions map[string]time.Time) *fakeIndex {
	GinkgoHelper()
	wheels := map[string][]byte{}
	var page strings.Builder
	page.WriteString("<!DOCTYPE html><html><body>\n")
	for v, uploaded := range versions {
		name := "tinypkg-" + v + "-py3-none-any.whl"
		wheels["/files/"+name] = tinyWheel(v)
		fmt.Fprintf(&page, "<a href=\"/files/%s\" data-upload-time=\"%s\">%s</a>\n",
			html.EscapeString(name), uploaded.UTC().Format(time.RFC3339), html.EscapeString(name))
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
