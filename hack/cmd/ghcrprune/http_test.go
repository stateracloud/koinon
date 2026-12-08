// SPDX-License-Identifier: Apache-2.0

package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

const (
	fakeToken    = "koinon_test_not-a-real-token"
	fakeRegToken = "koinon_test_not-a-real-registry-token"
)

// fakeGitHub serves the packages API for the owner "acme": a list of packages and their versions,
// and DELETE with a fixed answer per version id.
type fakeGitHub struct {
	packages []map[string]any
	versions map[string][]map[string]any // full package name -> versions
	refuse   map[int64]bool              // DELETE answers the 5000-downloads refusal
	broken   map[int64]bool              // DELETE answers HTTP 500
	// relist replaces the versions of a package from its second list read on: a release that
	// lands between the plan and the deletes.
	relist map[string][]map[string]any

	mu      sync.Mutex
	deleted []string
	reads   map[string]int // full package name -> reads of page 1
}

func (f *fakeGitHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer "+fakeToken {
		http.Error(w, `{"message":"Bad credentials"}`, http.StatusUnauthorized)
		return
	}
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	paged := func(all []map[string]any) {
		lo, hi := min((page-1)*perPage, len(all)), min(page*perPage, len(all))
		_ = json.NewEncoder(w).Encode(all[lo:hi])
	}
	// r.URL.RawPath keeps the escaped slash of a package name: koinon%2Fapi.
	path := r.URL.EscapedPath()
	switch {
	case r.Method == http.MethodGet && path == "/orgs/acme/packages":
		paged(f.packages)
	case r.Method == http.MethodGet && strings.HasSuffix(path, "/versions"):
		name := strings.TrimSuffix(strings.TrimPrefix(path, "/orgs/acme/packages/container/"), "/versions")
		name = strings.ReplaceAll(name, "%2F", "/")
		f.mu.Lock()
		if page == 1 {
			f.reads[name]++
		}
		if vs, ok := f.relist[name]; ok && f.reads[name] > 1 {
			f.versions[name] = vs
		}
		all := f.versions[name]
		f.mu.Unlock()
		paged(all)
	case r.Method == http.MethodDelete:
		id, _ := strconv.ParseInt(path[strings.LastIndex(path, "/")+1:], 10, 64)
		switch {
		case f.refuse[id]:
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"message":"Publicly visible package versions with more than 5000 downloads cannot be deleted. Contact GitHub support for further assistance."}`))
		case f.broken[id]:
			http.Error(w, `{"message":"Server Error"}`, http.StatusInternalServerError)
		default:
			f.mu.Lock()
			f.deleted = append(f.deleted, path)
			f.mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		}
	default:
		http.NotFound(w, r)
	}
}

func ghVersion(id int, age int, tags ...string) map[string]any {
	if tags == nil {
		tags = []string{}
	}
	return map[string]any{
		"id": id, "name": dg(id), "created_at": days(age).Format("2006-01-02T15:04:05Z"),
		"metadata": map[string]any{"package_type": "container", "container": map[string]any{"tags": tags}},
	}
}

// fakeRegistry serves manifests and blobs under /v2/ behind a Bearer challenge, and the token
// endpoint at /token.
type fakeRegistry struct {
	manifests map[string]string // "<repo>@<digest>" -> manifest JSON
	blobs     map[string][]byte // digest -> blob
	failing   string            // "<repo>@<digest>" that answers HTTP 500
	realm     string            // overrides the realm of the challenge
	srv       *httptest.Server
	tokenAsks int
}

func (f *fakeRegistry) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/token" {
		u, p, ok := r.BasicAuth()
		if !ok || u == "" || p != fakeToken || !strings.HasPrefix(r.URL.Query().Get("scope"), "repository:acme/") {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		f.tokenAsks++
		_, _ = fmt.Fprintf(w, `{"token":%q}`, fakeRegToken)
		return
	}
	if r.Header.Get("Authorization") != "Bearer "+fakeRegToken {
		realm := f.realm
		if realm == "" {
			realm = f.srv.URL + "/token"
		}
		w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer realm=%q,service="ghcr.io",scope="repository:x:pull"`, realm))
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, "/v2/")
	if i := strings.Index(rest, "/manifests/"); i >= 0 {
		key := rest[:i] + "@" + rest[i+len("/manifests/"):]
		if key == f.failing {
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		}
		m, ok := f.manifests[key]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(m))
		return
	}
	if i := strings.Index(rest, "/blobs/"); i >= 0 {
		b, ok := f.blobs[rest[i+len("/blobs/"):]]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(b)
		return
	}
	http.NotFound(w, r)
}

func indexJSON(children ...string) string {
	var ms []string
	for _, c := range children {
		ms = append(ms, fmt.Sprintf(`{"mediaType":"application/vnd.oci.image.manifest.v1+json","digest":%q,"size":1}`, c))
	}
	return `{"schemaVersion":2,"mediaType":"application/vnd.oci.image.index.v1+json","manifests":[` + strings.Join(ms, ",") + `]}`
}

func chartTgz(files map[string]string) []byte {
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(zw)
	for name, body := range files {
		Expect(tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(body)), Typeflag: tar.TypeReg})).To(Succeed())
		_, err := tw.Write([]byte(body))
		Expect(err).NotTo(HaveOccurred())
	}
	Expect(tw.Close()).To(Succeed())
	Expect(zw.Close()).To(Succeed())
	return buf.Bytes()
}

// world is one fake GitHub and one fake registry with a small set of packages:
//
//	api:     10 young untagged, 1 rc index (children 2, 3), 4 its cosign .sig, 6 and 7 cosign tags of a gone subject
//	sandbox: 10 young untagged, 8 old untagged that the rc chart pins, 9 and 11 old untagged
//	charts/koinon: 20, the rc chart whose values pin 8
//
// It also lists 100 packages of another repository first, so the list takes two pages.
type world struct {
	gh  *fakeGitHub
	reg *fakeRegistry
	d   deps
	out *bytes.Buffer
	log *bytes.Buffer
}

func newWorld() *world {
	gh := &fakeGitHub{
		versions: map[string][]map[string]any{}, refuse: map[int64]bool{}, broken: map[int64]bool{},
		relist: map[string][]map[string]any{}, reads: map[string]int{},
	}
	for i := range perPage {
		gh.packages = append(gh.packages, map[string]any{"name": fmt.Sprintf("other-%d", i), "repository": map[string]any{"full_name": "acme/other"}})
	}
	for _, n := range []string{"koinon/api", "koinon/sandbox", "koinon/charts/koinon"} {
		gh.packages = append(gh.packages, map[string]any{"name": n, "repository": map[string]any{"full_name": "acme/koinon"}})
	}
	gone := dg(77)
	gh.versions["koinon/api"] = []map[string]any{
		ghVersion(1, 200, "0.1.0-rc.1"), ghVersion(2, 200), ghVersion(3, 200),
		ghVersion(4, 200, cosignTag(dg(1), ".sig")),
		ghVersion(6, 200, cosignTag(gone, ".sig")), ghVersion(7, 200, cosignTag(gone, ".att")),
	}
	for i := range 10 {
		gh.versions["koinon/api"] = append(gh.versions["koinon/api"], ghVersion(40+i, 1))
	}
	sb := []map[string]any{ghVersion(8, 200), ghVersion(9, 200), ghVersion(11, 200)}
	for i := range 10 {
		sb = append(sb, ghVersion(30+i, 1))
	}
	gh.versions["koinon/sandbox"] = sb
	gh.versions["koinon/charts/koinon"] = []map[string]any{ghVersion(20, 200, "0.1.0-rc.1")}

	layer := dg(500)
	reg := &fakeRegistry{
		manifests: map[string]string{
			"acme/koinon/api@" + dg(1): indexJSON(dg(2), dg(3)),
			"acme/koinon/charts/koinon@" + dg(20): fmt.Sprintf(`{"schemaVersion":2,"config":{"mediaType":"application/vnd.cncf.helm.config.v1+json","digest":%q,"size":1},`+
				`"layers":[{"mediaType":"application/vnd.cncf.helm.chart.content.v1.tar+gzip","digest":%q,"size":1}]}`, dg(501), layer),
		},
		blobs: map[string][]byte{layer: chartTgz(map[string]string{
			"koinon/Chart.yaml":  "name: koinon\nversion: 0.1.0-rc.1\n",
			"koinon/values.yaml": "harnesses:\n  opencode:\n    image:\n      digest: \"" + dg(8) + "\"\n",
		})},
	}
	for _, v := range []int{2, 3, 4, 6, 7, 40, 41, 42, 43, 44, 45, 46, 47, 48, 49} {
		reg.manifests[fmt.Sprintf("acme/koinon/api@%s", dg(v))] = `{"schemaVersion":2,"layers":[]}`
	}
	for _, v := range []int{8, 9, 11, 30, 31, 32, 33, 34, 35, 36, 37, 38, 39} {
		reg.manifests[fmt.Sprintf("acme/koinon/sandbox@%s", dg(v))] = `{"schemaVersion":2,"layers":[]}`
	}
	ghSrv := httptest.NewServer(gh)
	DeferCleanup(ghSrv.Close)
	reg.srv = httptest.NewServer(reg)
	DeferCleanup(reg.srv.Close)

	out, log := &bytes.Buffer{}, &bytes.Buffer{}
	return &world{gh: gh, reg: reg, out: out, log: log, d: deps{
		gh:       &GitHub{API: ghSrv.URL, Token: fakeToken, Owner: "acme", Client: ghSrv.Client()},
		reg:      &Registry{Base: reg.srv.URL, User: "ghcrprune", Token: fakeToken, Client: reg.srv.Client()},
		mainTags: func(context.Context, []string) (map[string]bool, error) { return map[string]bool{}, nil },
		now:      now, out: out, log: log,
	}}
}

func line(out, prefix string) string {
	for _, l := range strings.Split(out, "\n") {
		if strings.HasPrefix(l, prefix) {
			return l
		}
	}
	return ""
}

var _ = Describe("run against fake GitHub and registry servers", func() {
	cfg := config{repo: "acme/koinon", workers: 4}

	It("prints the plan with a reason per version and deletes nothing in a dry run", func() {
		w := newWorld()
		sum, err := run(context.Background(), cfg, w.d)
		Expect(err).NotTo(HaveOccurred())
		out := w.out.String()
		GinkgoWriter.Print(out)
		Expect(line(out, "keep   api 2 ")).To(ContainSubstring("child manifest of kept index " + dg(1)))
		Expect(line(out, "keep   api 4 ")).To(ContainSubstring("cosign artifact of kept " + dg(1)))
		Expect(line(out, "keep   sandbox 8 ")).To(ContainSubstring("a kept chart pins this digest"))
		Expect(line(out, "delete sandbox 9 ")).To(ContainSubstring("untagged, older than 14 days"))
		Expect(line(out, "keep   api 6 ")).To(ContainSubstring("cosign artifact of a version that is not kept"))
		Expect(out).NotTo(ContainSubstring("other-"))
		Expect(out).To(HaveSuffix("dry run: 2 to delete, 28 kept; nothing deleted (use --delete)\n"))
		Expect(sum).To(Equal(Summary{Delete: 2, Kept: 28}))
		Expect(w.gh.deleted).To(BeEmpty())
		Expect(w.reg.tokenAsks).To(BeNumerically(">=", 1))
	})

	It("with --delete, logs a refused version, goes on and counts it as kept", func() {
		w := newWorld()
		w.gh.refuse[9] = true
		c := cfg
		c.delete = true
		sum, err := run(context.Background(), c, w.d)
		Expect(err).NotTo(HaveOccurred())
		Expect(w.log.String()).To(ContainSubstring("refused: sandbox 9 " + dg(9)))
		Expect(w.gh.deleted).To(ConsistOf("/orgs/acme/packages/container/koinon%2Fsandbox/versions/11"))
		Expect(sum).To(Equal(Summary{Delete: 2, Deleted: 1, Refused: 1, Kept: 28}))
		Expect(w.out.String()).To(HaveSuffix("deleted 1, refused 1, failed 0, kept 29\n"))
	})

	It("counts another delete error as failed and goes on", func() {
		w := newWorld()
		w.gh.broken[11] = true
		c := cfg
		c.delete = true
		sum, err := run(context.Background(), c, w.d)
		Expect(err).NotTo(HaveOccurred())
		Expect(sum.Failed).To(Equal(1))
		Expect(sum.Deleted).To(Equal(1))
		Expect(w.log.String()).To(ContainSubstring("failed: sandbox 11"))
	})

	It("stops before any delete when a manifest read fails", func() {
		w := newWorld()
		w.reg.failing = "acme/koinon/api@" + dg(1)
		c := cfg
		c.delete = true
		_, err := run(context.Background(), c, w.d)
		Expect(err).To(MatchError(ContainSubstring("HTTP 500")))
		Expect(w.gh.deleted).To(BeEmpty())
		Expect(w.out.String()).To(BeEmpty())
	})

	It("stops before any delete when the manifest of a kept index is gone (404)", func() {
		w := newWorld()
		delete(w.reg.manifests, "acme/koinon/api@"+dg(1))
		c := cfg
		c.delete = true
		_, err := run(context.Background(), c, w.d)
		Expect(err).To(MatchError(ContainSubstring("not found in the registry")))
		Expect(w.gh.deleted).To(BeEmpty())
		Expect(w.out.String()).To(BeEmpty())
	})

	It("stops when a release-tagged chart has no chart content layer", func() {
		w := newWorld()
		w.reg.manifests["acme/koinon/charts/koinon@"+dg(20)] = `{"schemaVersion":2,"layers":[]}`
		_, err := run(context.Background(), cfg, w.d)
		Expect(err).To(MatchError(ContainSubstring("no helm chart content layer")))
		Expect(w.out.String()).To(BeEmpty())
	})

	It("refuses --package together with --delete, so that a delete run reads every chart pin", func() {
		w := newWorld()
		c := cfg
		c.delete = true
		c.packages = []string{"sandbox"}
		_, err := run(context.Background(), c, w.d)
		Expect(err).To(MatchError(ContainSubstring("--package cannot go with --delete")))
		Expect(w.gh.deleted).To(BeEmpty())
	})

	It("says in a dry run with --package that it did not read the chart pins", func() {
		w := newWorld()
		c := cfg
		c.packages = []string{"sandbox"}
		_, err := run(context.Background(), c, w.d)
		Expect(err).NotTo(HaveOccurred())
		out := w.out.String()
		// Without the chart, the pinned digest 8 shows as delete.
		Expect(line(out, "delete sandbox 8 ")).NotTo(BeEmpty())
		Expect(out).To(HaveSuffix("dry run: 3 to delete, 10 kept; chart pins not read (--package); nothing deleted (use --delete)\n"))
	})

	It("with --delete, deletes nothing when a new version appears after the plan", func() {
		w := newWorld()
		// A release pushes a new index; its child could be an old untagged digest of the plan.
		w.gh.relist["koinon/sandbox"] = append(slices.Clone(w.gh.versions["koinon/sandbox"]), ghVersion(60, 0, "0.1.1"))
		c := cfg
		c.delete = true
		_, err := run(context.Background(), c, w.d)
		Expect(err).To(MatchError(ContainSubstring("the package versions changed after the plan, nothing deleted")))
		Expect(err).To(MatchError(ContainSubstring("new sandbox 60 " + dg(60) + " tags=0.1.1")))
		Expect(w.gh.deleted).To(BeEmpty())
	})

	It("with --delete, deletes nothing when a planned delete gains a tag after the plan", func() {
		w := newWorld()
		vs := slices.Clone(w.gh.versions["koinon/sandbox"])
		vs[1] = ghVersion(9, 200, "0.1.1") // version 9 is a planned delete
		w.gh.relist["koinon/sandbox"] = vs
		c := cfg
		c.delete = true
		_, err := run(context.Background(), c, w.d)
		Expect(err).To(MatchError(ContainSubstring("changed sandbox 9 " + dg(9) + " tags= -> " + dg(9) + " tags=0.1.1")))
		Expect(w.gh.deleted).To(BeEmpty())
	})

	It("with --delete, reads the lists again and deletes when nothing changed", func() {
		w := newWorld()
		c := cfg
		c.delete = true
		sum, err := run(context.Background(), c, w.d)
		Expect(err).NotTo(HaveOccurred())
		Expect(w.gh.reads).To(HaveKeyWithValue("koinon/sandbox", 2))
		Expect(w.gh.deleted).To(ConsistOf(
			"/orgs/acme/packages/container/koinon%2Fsandbox/versions/9",
			"/orgs/acme/packages/container/koinon%2Fsandbox/versions/11"))
		Expect(sum).To(Equal(Summary{Delete: 2, Deleted: 2, Kept: 28}))
	})

	It("reads a version list that spans two pages", func() {
		w := newWorld()
		var young []map[string]any
		for i := range perPage {
			young = append(young, ghVersion(1000+i, 1))
			w.reg.manifests[fmt.Sprintf("acme/koinon/sandbox@%s", dg(1000+i))] = `{"schemaVersion":2,"layers":[]}`
		}
		// The old versions come last, on page 2.
		w.gh.versions["koinon/sandbox"] = append(young, w.gh.versions["koinon/sandbox"]...)
		sum, err := run(context.Background(), cfg, w.d)
		Expect(err).NotTo(HaveOccurred())
		Expect(line(w.out.String(), "delete sandbox 9 ")).NotTo(BeEmpty())
		Expect(sum.Delete + sum.Kept).To(Equal(30 + perPage))
	})

	DescribeTable("does not send the token to an auth realm on another host or scheme",
		func(realm func(base string) string) {
			w := newWorld()
			w.reg.realm = realm(w.reg.srv.URL)
			_, err := run(context.Background(), cfg, w.d)
			Expect(err).To(MatchError(ContainSubstring("not on the registry host")))
		},
		Entry("another host", func(string) string { return "https://elsewhere.invalid/token" }),
		Entry("the same host over https", func(base string) string { return strings.Replace(base, "http://", "https://", 1) + "/token" }),
	)
})
