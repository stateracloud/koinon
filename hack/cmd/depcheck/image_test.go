// SPDX-License-Identifier: Apache-2.0

package main

import (
	"net/http"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// Digests are assembled so that no file holds a literal name@sha256:<64 hex>: the live age check would try
// to date it.
func digest(c string) string { return "sha256:" + strings.Repeat(c, 64) }

const manifestType = `"mediaType":"application/vnd.oci.image.manifest.v1+json"`

func manifestDoc(created, cfg string) string {
	ann := ""
	if created != "" {
		ann = `"annotations":{"org.opencontainers.image.created":"` + created + `"},`
	}
	return `{"schemaVersion":2,` + manifestType + `,` + ann + `"config":{"digest":"` + cfg + `","size":1},"layers":[]}`
}

var _ = Describe("checkImage (seam: the registry answers)", func() {
	ref := "ghcr.io/o/chart@" + digest("a")
	url := func(host, repo, rest string) string {
		return "https:/" + "/" + host + "/v2/" + repo + "/manifests/" + rest
	}
	blob := func(host, repo, d string) string { return "https:/" + "/" + host + "/v2/" + repo + "/blobs/" + d }

	It("dates a reference by the created annotation of its manifest", func() {
		h := newHarness()
		h.fetch.gets[url("ghcr.io", "o/chart", digest("a"))] = manifestDoc(daysAgo(20), digest("d"))
		h.c.checkImage(ref)
		Expect(h.lines()[0]).To(HavePrefix("OK      image " + ref[:70]))
		Expect(h.lines()[0]).To(ContainSubstring("age=20d"))
		Expect(h.lines()[0]).To(HaveSuffix("ghcr.io annotation " + daysAgo(20)))
		Expect(h.c.checked).To(Equal(1))
	})
	It("takes the newest platform image of an index, skipping the attestation manifests", func() {
		h := newHarness()
		idx := `{"schemaVersion":2,"manifests":[` +
			`{"digest":"` + digest("1") + `","platform":{"os":"linux","architecture":"amd64"}},` +
			`{"digest":"` + digest("2") + `","platform":{"os":"linux","architecture":"arm64"}},` +
			`{"digest":"` + digest("3") + `","platform":{"os":"unknown","architecture":"unknown"}}]}`
		h.fetch.gets[url("ghcr.io", "o/img", digest("a"))] = idx
		h.fetch.gets[url("ghcr.io", "o/img", digest("1"))] = manifestDoc("", digest("e"))
		h.fetch.gets[url("ghcr.io", "o/img", digest("2"))] = manifestDoc("", digest("f"))
		h.fetch.gets[url("ghcr.io", "o/img", digest("3"))] = manifestDoc(daysAgo(0.5), digest("9"))
		h.fetch.gets[blob("ghcr.io", "o/img", digest("e"))] = `{"created":"` + daysAgo(40) + `"}`
		h.fetch.gets[blob("ghcr.io", "o/img", digest("f"))] = `{"created":"` + daysAgo(10) + `"}`
		h.c.checkImage("ghcr.io/o/img@" + digest("a"))
		Expect(h.lines()[0]).To(ContainSubstring("age=10d"))
		Expect(h.lines()[0]).To(HaveSuffix("ghcr.io config " + daysAgo(10)))
	})
	It("reads the annotation of each descriptor's manifest and keeps the newest", func() {
		h := newHarness()
		idx := `{"schemaVersion":2,"manifests":[{"digest":"` + digest("1") + `","platform":{"os":"linux"}},{"digest":"` + digest("2") + `","platform":{"os":"linux"}}]}`
		h.fetch.gets[url("ghcr.io", "o/img", digest("a"))] = idx
		h.fetch.gets[url("ghcr.io", "o/img", digest("1"))] = manifestDoc(daysAgo(30), digest("e"))
		h.fetch.gets[url("ghcr.io", "o/img", digest("2"))] = manifestDoc(daysAgo(5), digest("f"))
		h.c.checkImage("ghcr.io/o/img@" + digest("a"))
		Expect(h.lines()[0]).To(ContainSubstring("age=5d"))
		Expect(h.lines()[0]).To(HaveSuffix("ghcr.io annotation " + daysAgo(5)))
	})
	It("falls back to the registry's Last-Modified when nothing else dates it", func() {
		h := newHarness()
		h.fetch.gets[url("ghcr.io", "o/chart", digest("a"))] = manifestDoc("", digest("d"))
		h.fetch.gets[blob("ghcr.io", "o/chart", digest("d"))] = `{"name":"chart"}`
		h.fetch.heads[url("ghcr.io", "o/chart", digest("a"))] = http.Header{"Last-Modified": {"Fri, 04 Dec 2026 00:00:00 GMT"}}
		h.c.checkImage(ref)
		Expect(h.lines()[0]).To(ContainSubstring("age=10d"))
		Expect(h.lines()[0]).To(HaveSuffix("ghcr.io registry 2026-12-04T00:00:00Z"))
	})
	It("asks the Docker Hub tag API for a tag of a Hub image", func() {
		h := newHarness()
		h.fetch.gets[url("registry-1.docker.io", "library/alpine", "3.20")] = manifestDoc("", digest("d"))
		h.fetch.gets[blob("registry-1.docker.io", "library/alpine", digest("d"))] = `{}`
		h.fetch.gets["https:/"+"/hub.docker.com/v2/repositories/library/alpine/tags/3.20"] = `{"last_updated":"` + daysAgo(12) + `"}`
		h.c.checkImage("alpine:3.20")
		Expect(h.lines()[0]).To(HavePrefix("OK      image alpine:3.20"))
		Expect(h.lines()[0]).To(HaveSuffix("registry-1.docker.io registry " + daysAgo(12)))
	})
	It("fails closed, and counts the reference, when nothing dates it", func() {
		h := newHarness()
		h.fetch.gets[url("ghcr.io", "o/chart", digest("a"))] = manifestDoc("", digest("d"))
		h.c.checkImage(ref)
		Expect(h.lines()[0]).To(HavePrefix("FAIL    image " + ref)) // the unknown line shows the whole reference
		Expect(h.lines()[0]).To(HaveSuffix("ghcr.io: no created annotation, image config time or registry publish time"))
		Expect(h.c.checked).To(Equal(1))
		Expect(h.c.fails).To(Equal(1))
	})
	It("fails closed when the manifest cannot be read, or is no JSON", func() {
		h := newHarness()
		h.c.checkImage(ref)
		h.fetch.gets[url("ghcr.io", "o/chart", digest("b"))] = "<html>"
		h.c.checkImage("ghcr.io/o/chart@" + digest("b"))
		Expect(h.lines()[0]).To(HaveSuffix("ghcr.io: manifest not readable anonymously"))
		Expect(h.lines()[1]).To(HaveSuffix("ghcr.io: manifest not readable anonymously"))
		Expect(h.c.fails).To(Equal(2))
	})
	It("answers the registry's Bearer challenge anonymously", func() {
		h := newHarness()
		u := url("ghcr.io", "o/chart", digest("a"))
		h.fetch.gets[u] = manifestDoc(daysAgo(20), digest("d"))
		h.fetch.bearer[u] = "koinon_test_not-a-real-token"
		h.fetch.heads[u] = http.Header{"Www-Authenticate": {`Bearer realm="https://ghcr.example.invalid/token",service="ghcr.io",scope="repository:o/chart:pull"`}}
		h.fetch.gets["https://ghcr.example.invalid/token?service=ghcr.io&scope=repository:o/chart:pull"] = `{"token":"koinon_test_not-a-real-token"}`
		h.c.checkImage(ref)
		Expect(h.lines()[0]).To(HavePrefix("OK      image "))
		Expect(h.fetch.headers[u].Get("Authorization")).To(Equal("Bearer koinon_test_not-a-real-token"))
		Expect(h.fetch.headers[u].Get("Accept")).To(ContainSubstring("application/vnd.oci.image.index.v1+json"))
	})
	It("skips a reserved test domain without counting it, and makes no request", func() {
		h := newHarness()
		h.c.checkImage("registry.example.com/x:1")
		h.c.checkImage("a.test/x@" + digest("a"))
		h.c.checkImage("localhost:5000/x:1") // not reserved: a registry on this machine is read
		Expect(h.lines()[0]).To(Equal("SKIP    image registry.example.com/x:1 (reserved test domain)"))
		Expect(h.lines()[1]).To(HavePrefix("SKIP    image a.test/x@sha256:"))
		Expect(h.lines()[2]).To(HavePrefix("FAIL    image localhost:5000/x:1"))
		Expect(h.c.checked).To(Equal(1))
	})
	It("skips the harness base images, which this repository builds itself", func() {
		h := newHarness()
		h.c.checkImage("ghcr.io/stateracloud/koinon/harness-base:1@" + digest("a"))
		h.c.checkImage("ghcr.io/stateracloud/koinon/harness-base-fetch@" + digest("a"))
		Expect(h.lines()[0]).To(ContainSubstring("(own build, inputs are checked)"))
		Expect(h.lines()[1]).To(ContainSubstring("(own build, inputs are checked)"))
		Expect(h.c.checked).To(Equal(0))
		Expect(h.fetch.calls).To(BeEmpty())
	})
	It("strips oci:// and resolves a docker.io name to the Hub registry", func() {
		h := newHarness()
		h.fetch.gets[url("registry-1.docker.io", "library/alpine", digest("a"))] = manifestDoc(daysAgo(20), digest("d"))
		h.c.checkImage("oci://docker.io/alpine@" + digest("a"))
		Expect(h.lines()[0]).To(HavePrefix("OK      image docker.io/alpine@"))
	})
	It("uses the digest when a reference has both a tag and a digest, the tag alone, else latest", func() {
		h := newHarness()
		h.c.checkImage("ghcr.io/o/r:v1@" + digest("a"))
		h.c.checkImage("ghcr.io/o/r:v1")
		h.c.checkImage("ghcr.io/o/r")
		Expect(h.fetch.calls[0]).To(Equal("GET " + url("ghcr.io", "o/r", digest("a"))))
		Expect(h.fetch.calls).To(ContainElement("GET " + url("ghcr.io", "o/r", "v1")))
		Expect(h.fetch.calls).To(ContainElement("GET " + url("ghcr.io", "o/r", "latest")))
	})
	It("cuts a long reference to 70 characters in the OK line", func() {
		h := newHarness()
		long := "ghcr.io/o/" + strings.Repeat("x", 40) + "@" + digest("a")
		h.fetch.gets[url("ghcr.io", "o/"+strings.Repeat("x", 40), digest("a"))] = manifestDoc(daysAgo(20), digest("d"))
		h.c.checkImage(long)
		Expect(h.lines()[0]).To(HavePrefix("OK      image " + long[:70] + " "))
	})
})

var _ = Describe("checkChartDep", func() {
	It("reads an OCI repository like an image: oci://host/path plus name:version", func() {
		h := newHarness()
		u := "https:/" + "/ghcr.io/v2/o/charts/cnpg/manifests/1.2.3"
		h.fetch.gets[u] = manifestDoc(daysAgo(30), digest("d"))
		h.c.checkChartDep("cnpg", "1.2.3", "oci://ghcr.io/o/charts")
		Expect(h.lines()[0]).To(HavePrefix("OK      image ghcr.io/o/charts/cnpg:1.2.3"))
	})
	It("reads an HTTP repository from its index.yaml", func() {
		h := newHarness()
		h.fetch.gets["https:/"+"/charts.example.invalid/index.yaml"] = "entries:\n  cnpg:\n    - version: 1.2.4\n      created: \"" + daysAgo(1) + "\"\n    - version: 1.2.3\n      created: \"" + daysAgo(30) + "\"\n"
		h.c.checkChartDep("cnpg", "1.2.3", "https://charts.example.invalid/")
		Expect(h.lines()[0]).To(HavePrefix("OK      chart cnpg 1.2.3"))
		Expect(h.lines()[0]).To(HaveSuffix("https://charts.example.invalid/ index.yaml " + daysAgo(30)))
	})
	It("fails closed for a version the index does not list, and for an entry with no created time", func() {
		h := newHarness()
		h.fetch.gets["https:/"+"/charts.example.invalid/index.yaml"] = "entries:\n  cnpg:\n    - version: 1.2.3\n"
		h.c.checkChartDep("cnpg", "9.9.9", "https://charts.example.invalid")
		h.c.checkChartDep("cnpg", "1.2.3", "https://charts.example.invalid")
		Expect(h.lines()[0]).To(HaveSuffix("index.yaml no answer"))
		Expect(h.lines()[1]).To(HaveSuffix("index.yaml null"))
		Expect(h.c.fails).To(Equal(2))
	})
})
