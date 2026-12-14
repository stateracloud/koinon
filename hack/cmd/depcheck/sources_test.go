// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"net/http"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

const ghAPI = "https:/" + "/api.github.com/"

var _ = Describe("report (seam: output writer and waiver setting)", func() {
	It("prints an old version as OK and counts it", func() {
		h := newHarness()
		h.c.report("go x v1", ageVal{known: true, days: 9.5}, "proxy", "")
		Expect(h.out.String()).To(Equal("OK      go x v1                                                    age=9.5d      proxy\n"))
		Expect(h.c.checked).To(Equal(1))
		Expect(h.c.fails).To(Equal(0))
	})
	It("fails a version younger than the minimum, and one that is unknown", func() {
		h := newHarness()
		h.c.report("a", ageVal{known: true, days: 2.9}, "s", "a note")
		h.c.report("b", ageVal{}, "s", "")
		Expect(h.lines()[0]).To(HavePrefix("FAIL    a "))
		Expect(h.lines()[0]).To(HaveSuffix("age=2.9d      s (a note)"))
		Expect(h.lines()[1]).To(ContainSubstring("age=unknown   s"))
		Expect(h.c.fails).To(Equal(2))
	})
	It("accepts a version of exactly the minimum age", func() {
		h := newHarness()
		h.c.report("a", ageVal{known: true, days: 3}, "s", "")
		Expect(h.c.fails).To(Equal(0))
	})
	It("turns a failure into WAIVED with a warning when the waiver is set", func() {
		h := newHarness(func(o *options) { o.waiver = "someone" })
		h.c.report("go x v1", ageVal{known: true, days: 1}, "s", "")
		Expect(h.lines()[0]).To(HavePrefix("WAIVED  go x v1"))
		Expect(h.lines()[1]).To(Equal("::warning::dependency age waived for go x v1 (age 1d, minimum 3d) by someone"))
		Expect(h.c.fails).To(Equal(0))
	})
	It("a future time fails: its age is negative", func() {
		h := newHarness()
		h.c.checkSnapshot("2099-01-01T00:00:00Z", "future")
		Expect(h.c.fails).To(Equal(1))
	})
})

var _ = Describe("checkSnapshot", func() {
	It("dates the snapshot by its own ID", func() {
		h := newHarness()
		h.c.checkSnapshot("2026-10-27T00:00:00Z", "20261027T000000Z")
		Expect(h.lines()[0]).To(HavePrefix("OK      ubuntu snapshot 20261027T000000Z"))
		Expect(h.lines()[0]).To(HaveSuffix("snapshot.ubuntu.com ID 2026-10-27T00:00:00Z"))
	})
	It("fails a snapshot of yesterday", func() {
		h := newHarness()
		h.c.checkSnapshot(daysAgo(1), "young")
		Expect(h.c.fails).To(Equal(1))
	})
})

var _ = Describe("checkGo (seam: the module proxy answer)", func() {
	It("reads the Time of the .info document, with uppercase letters escaped", func() {
		h := newHarness()
		h.fetch.gets["https:/"+"/proxy.golang.org/github.com/!azure/x/@v/v1.2.3.info"] = `{"Version":"v1.2.3","Time":"` + daysAgo(10) + `"}`
		h.c.checkGo("github.com/Azure/x", "v1.2.3")
		Expect(h.lines()[0]).To(HavePrefix("OK      go github.com/Azure/x v1.2.3"))
		Expect(h.lines()[0]).To(ContainSubstring("age=10d"))
		Expect(h.lines()[0]).To(ContainSubstring("proxy.golang.org " + daysAgo(10)))
	})
	It("fails closed when the proxy does not answer", func() {
		h := newHarness()
		h.c.checkGo("example.com/x", "v1.0.0")
		Expect(h.lines()[0]).To(HavePrefix("FAIL    go example.com/x v1.0.0"))
		Expect(h.lines()[0]).To(HaveSuffix("age=unknown   proxy.golang.org no answer"))
	})
	It("fails closed on a document without a Time", func() {
		h := newHarness()
		h.fetch.gets["https:/"+"/proxy.golang.org/example.com/x/@v/v1.0.0.info"] = `{"Version":"v1.0.0"}`
		h.c.checkGo("example.com/x", "v1.0.0")
		Expect(h.c.fails).To(Equal(1))
	})
})

var _ = Describe("checkGoToolchain", func() {
	It("dates the go directive by the toolchain module", func() {
		h := newHarness()
		h.fetch.gets["https:/"+"/proxy.golang.org/golang.org/toolchain/@v/v0.0.1-go1.27.5.linux-amd64.info"] = `{"Time":"` + daysAgo(5) + `"}`
		h.c.checkGoToolchain("1.27.5")
		Expect(h.lines()[0]).To(HavePrefix("OK      go directive 1.27.5"))
		Expect(h.lines()[0]).To(ContainSubstring("proxy.golang.org toolchain "))
	})
})

var _ = Describe("checkGithub (seam: the GitHub API answers)", func() {
	It("takes the release date first", func() {
		h := newHarness()
		h.fetch.gets[ghAPI+"repos/o/r/releases/tags/v1"] = `{"published_at":"` + daysAgo(7) + `"}`
		h.c.checkGithub("o/r", "v1")
		Expect(h.lines()[0]).To(HavePrefix("OK      github o/r v1"))
		Expect(h.lines()[0]).To(HaveSuffix("release " + daysAgo(7)))
	})
	It("falls back to the commit date of the tag", func() {
		h := newHarness()
		h.fetch.gets[ghAPI+"repos/o/r/commits/v1"] = `{"sha":"abc","commit":{"committer":{"date":"` + daysAgo(8) + `"}}}`
		h.c.checkGithub("o/r", "v1")
		Expect(h.lines()[0]).To(HaveSuffix("commit " + daysAgo(8)))
	})
	It("fails closed when neither exists", func() {
		h := newHarness()
		h.c.checkGithub("o/r", "v9")
		Expect(h.lines()[0]).To(Equal("FAIL    github o/r v9                                              age=unknown   no release or tag found"))
	})
	It("sends the token as a Bearer header to the API only when one is set", func() {
		h := newHarness(func(o *options) { o.token = "koinon_test_not-a-real-token" })
		h.fetch.gets[ghAPI+"repos/o/r/releases/tags/v1"] = `{"published_at":"` + daysAgo(7) + `"}`
		h.c.checkGithub("o/r", "v1")
		hd := h.fetch.headers[ghAPI+"repos/o/r/releases/tags/v1"]
		Expect(hd.Get("Authorization")).To(Equal("Bearer koinon_test_not-a-real-token"))
		Expect(hd.Get("Accept")).To(Equal("application/vnd.github+json"))
		h2 := newHarness()
		h2.fetch.gets[ghAPI+"repos/o/r/releases/tags/v1"] = `{"published_at":"` + daysAgo(7) + `"}`
		h2.c.checkGithub("o/r", "v1")
		Expect(h2.fetch.headers[ghAPI+"repos/o/r/releases/tags/v1"].Get("Authorization")).To(BeEmpty())
	})
})

var _ = Describe("checkAction", func() {
	sha := strings.Repeat("a", 40)
	other := strings.Repeat("b", 40)
	commit := func(h *harness, ref string, daysOld float64, shaOut string) {
		h.fetch.gets[ghAPI+"repos/o/r/commits/"+ref] = `{"sha":"` + shaOut + `","commit":{"committer":{"date":"` + daysAgo(daysOld) + `"}}}`
	}
	It("dates the pinned commit", func() {
		h := newHarness()
		commit(h, sha, 20, sha)
		h.c.checkAction("o/r", sha, "")
		Expect(h.lines()[0]).To(HavePrefix("OK      action o/r@" + sha[:12]))
		Expect(h.lines()[0]).To(ContainSubstring("age=20d"))
	})
	It("lets the younger of the commit and the release count, and names the tag", func() {
		h := newHarness()
		commit(h, sha, 20, sha)
		commit(h, "v2", 20, sha)
		h.fetch.gets[ghAPI+"repos/o/r/releases/tags/v2"] = `{"published_at":"` + daysAgo(1) + `"}`
		h.c.checkAction("o/r/sub", sha, "v2")
		Expect(h.lines()[0]).To(HavePrefix("FAIL    action o/r/sub@" + sha[:12] + " (v2)"))
		Expect(h.lines()[0]).To(ContainSubstring("age=1d"))
	})
	It("warns when the tag now points at another commit", func() {
		h := newHarness()
		commit(h, sha, 20, sha)
		commit(h, "v2", 20, other)
		h.c.checkAction("o/r", sha, "v2")
		Expect(h.lines()[0]).To(Equal("::warning::o/r: tag v2 now points at " + other[:12] + ", not the pinned SHA: a moved tag?"))
		Expect(h.lines()[1]).To(HaveSuffix("(tag v2 now points at " + other[:12] + ", not the pinned SHA: a moved tag?)"))
	})
	It("fails closed when the commit is not found", func() {
		h := newHarness()
		h.c.checkAction("o/r", sha, "")
		Expect(h.lines()[0]).To(HaveSuffix("age=unknown   commit not found in o/r"))
	})
})

var _ = Describe("checkNPM (seam: the registry answer)", func() {
	reg := "https:/" + "/registry.npmjs.org/"
	It("dates a version by the publish time of the package document", func() {
		h := newHarness()
		h.fetch.gets[reg+"typescript"] = `{"time":{"5.9.3":"` + daysAgo(30) + `"}}`
		h.c.checkNPM("typescript", "5.9.3")
		Expect(h.lines()[0]).To(HavePrefix("OK      npm typescript 5.9.3"))
	})
	It("escapes the slash of a scoped package and asks once for many versions", func() {
		h := newHarness()
		h.fetch.gets[reg+"@a%2fb"] = `{"time":{"1.0.0":"` + daysAgo(1) + `","2.0.0":"` + daysAgo(40) + `"}}`
		h.c.checkNPM("@a/b", "1.0.0")
		h.c.checkNPM("@a/b", "2.0.0")
		Expect(h.fetch.count("GET")).To(Equal(1))
		Expect(h.lines()[0]).To(HavePrefix("FAIL    npm @a/b 1.0.0"))
		Expect(h.lines()[1]).To(HavePrefix("OK      npm @a/b 2.0.0"))
	})
	It("fails closed for a version the registry does not list, and for no answer", func() {
		h := newHarness()
		h.fetch.gets[reg+"x"] = `{"time":{}}`
		h.c.checkNPM("x", "1.0.0")
		h.c.checkNPM("y", "1.0.0")
		Expect(h.lines()[0]).To(HaveSuffix("registry.npmjs.org no answer"))
		Expect(h.lines()[1]).To(HaveSuffix("registry.npmjs.org no answer"))
		Expect(h.c.fails).To(Equal(2))
	})
	It("asks again after an answer that failed", func() {
		h := newHarness()
		h.c.checkNPM("y", "1.0.0")
		h.c.checkNPM("y", "1.0.1")
		Expect(h.fetch.count("GET")).To(Equal(2))
	})
})

var _ = Describe("checkURL", func() {
	It("dates a GitHub release asset by its tag", func() {
		h := newHarness()
		h.fetch.gets[ghAPI+"repos/o/r/releases/tags/v1.2.3"] = `{"published_at":"` + daysAgo(9) + `"}`
		h.c.checkURL(releaseURL + "v1.2.3/tool.tgz")
		Expect(h.lines()[0]).To(HavePrefix("OK      github o/r v1.2.3"))
	})
	It("dates a raw.githubusercontent.com tag, with and without a project prefix", func() {
		h := newHarness()
		h.fetch.gets[ghAPI+"repos/o/r/releases/tags/v1.2.3"] = `{"published_at":"` + daysAgo(9) + `"}`
		h.fetch.gets[ghAPI+"repos/o/r/releases/tags/bun-v1.4.4"] = `{"published_at":"` + daysAgo(9) + `"}`
		h.c.checkURL("https:/" + "/raw.githubusercontent.com/o/r/v1.2.3/install.sh")
		h.c.checkURL("https:/" + "/raw.githubusercontent.com/o/r/bun-v1.4.4/install.sh")
		Expect(h.lines()[0]).To(HavePrefix("OK      github o/r v1.2.3"))
		Expect(h.lines()[1]).To(HavePrefix("OK      github o/r bun-v1.4.4"))
	})
	It("dates an npm tarball by package and version", func() {
		h := newHarness()
		h.fetch.gets["https:/"+"/registry.npmjs.org/@a%2fb"] = `{"time":{"1.0.0":"` + daysAgo(9) + `"}}`
		h.c.checkURL("https:/" + "/registry.npmjs.org/@a/b/-/b-1.0.0.tgz")
		Expect(h.lines()[0]).To(HavePrefix("OK      npm @a/b 1.0.0"))
	})
	It("fails closed for a host it does not know", func() {
		h := newHarness()
		h.c.checkURL("https:/" + "/example.invalid/x.tgz")
		Expect(h.lines()[0]).To(HaveSuffix("age=unknown   no known source for this host"))
		Expect(h.c.fails).To(Equal(1))
	})
})

var _ = Describe("httpFetcher (seam: a local test server)", func() {
	var attempts int
	ctx := context.Background()
	serve := func(statuses ...int) (*httpFetcher, func(string) string) {
		attempts = 0
		return newTestHTTPFetcher(func(w http.ResponseWriter, r *http.Request) {
			s := statuses[min(attempts, len(statuses)-1)]
			attempts++
			if s == 401 {
				w.Header().Set("Www-Authenticate", `Bearer realm="x"`)
			}
			w.WriteHeader(s)
			if s == 200 && r.Method == http.MethodGet {
				_, _ = w.Write([]byte("body:" + r.Header.Get("X-Test")))
			}
		})
	}
	It("returns the body and sends the headers", func() {
		f, u := serve(200)
		b, err := f.get(ctx, u("/x"), http.Header{"X-Test": {"v"}})
		Expect(err).NotTo(HaveOccurred())
		Expect(string(b)).To(Equal("body:v"))
	})
	It("retries a 503 and then succeeds", func() {
		f, u := serve(503, 503, 200)
		_, err := f.get(ctx, u("/x"), nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(attempts).To(Equal(3))
	})
	It("gives up after the retries on a server that keeps failing", func() {
		f, u := serve(503)
		_, err := f.get(ctx, u("/x"), nil)
		Expect(err).To(HaveOccurred())
		Expect(attempts).To(Equal(4))
	})
	It("does not retry a 404 and reports it as an error", func() {
		f, u := serve(404)
		_, err := f.get(ctx, u("/x"), nil)
		Expect(err).To(HaveOccurred())
		Expect(attempts).To(Equal(1))
	})
	It("a HEAD returns the headers of a 401 answer without an error", func() {
		f, u := serve(401)
		h, err := f.head(ctx, u("/x"), nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(h.Get("Www-Authenticate")).To(Equal(`Bearer realm="x"`))
	})
	It("a transport failure is an error", func() {
		f, _ := serve(200)
		_, err := f.get(ctx, "http://127.0.0.1:1/x", nil)
		Expect(err).To(HaveOccurred())
	})
})
