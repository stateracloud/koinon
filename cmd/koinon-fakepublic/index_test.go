// SPDX-License-Identifier: Apache-2.0

package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// The fake index answers in the form the client asks for (PEP 691). pip and uv ask for the JSON form first;
// with a minimum age set (pip's PIP_UPLOADED_PRIOR_TO, uv's UV_EXCLUDE_NEWER, ADR 0113 decision 8) they need the
// upload time of each file (PEP 700), which only the JSON form carries.
var _ = Describe("the fake package index", func() {
	const host = "public.koinon-e2e.example"
	wheel := []byte("not a real wheel")
	sum := sha256.Sum256(wheel)

	get := func(path, accept string) *httptest.ResponseRecorder {
		mux := http.NewServeMux()
		registerIndex(mux, host, wheel)
		r := httptest.NewRequest(http.MethodGet, path, nil)
		if accept != "" {
			r.Header.Set("Accept", accept)
		}
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		return w
	}

	It("serves the project page as PEP 503 HTML to a client that names no type", func() {
		w := get("/simple/koinon-e2e-hello/", "")
		Expect(w.Code).To(Equal(http.StatusOK))
		Expect(w.Header().Get("Content-Type")).To(HavePrefix("text/html"))
		Expect(w.Body.String()).To(ContainSubstring(`href="https://` + host + `/files/` + wheelName + `#sha256=` + hex.EncodeToString(sum[:]) + `"`))
	})

	DescribeTable("serves the PEP 691 JSON form, with an upload time long before the minimum age, to a client that asks for it",
		func(accept string) {
			w := get("/simple/koinon-e2e-hello/", accept)
			Expect(w.Code).To(Equal(http.StatusOK))
			Expect(w.Header().Get("Content-Type")).To(Equal("application/vnd.pypi.simple.v1+json"))
			Expect(w.Header().Get("Vary")).To(Equal("Accept"))
			var page struct {
				Meta  map[string]string `json:"meta"`
				Name  string            `json:"name"`
				Files []struct {
					Filename   string            `json:"filename"`
					URL        string            `json:"url"`
					Hashes     map[string]string `json:"hashes"`
					UploadTime string            `json:"upload-time"`
					Size       int               `json:"size"`
				} `json:"files"`
				Versions []string `json:"versions"`
			}
			Expect(json.Unmarshal(w.Body.Bytes(), &page)).To(Succeed(), w.Body.String())
			Expect(page.Meta).To(HaveKeyWithValue("api-version", "1.1"), "upload-time needs version 1.1 (PEP 700)")
			Expect(page.Name).To(Equal("koinon-e2e-hello"))
			Expect(page.Versions).To(Equal([]string{"1.0"}))
			Expect(page.Files).To(HaveLen(1))
			f := page.Files[0]
			Expect(f.Filename).To(Equal(wheelName))
			Expect(f.URL).To(Equal("https://"+host+"/files/"+wheelName), "an absolute link, as PyPI gives one")
			Expect(f.Hashes).To(HaveKeyWithValue("sha256", hex.EncodeToString(sum[:])))
			Expect(f.Size).To(Equal(len(wheel)))
			up, err := time.Parse(time.RFC3339Nano, f.UploadTime)
			Expect(err).NotTo(HaveOccurred())
			Expect(up).To(BeTemporally("<", time.Now().AddDate(0, 0, -30)))
		},
		Entry("what pip sends", "application/vnd.pypi.simple.v1+json, application/vnd.pypi.simple.v1+html; q=0.1, text/html; q=0.01"),
		Entry("what uv sends", "application/vnd.pypi.simple.v1+json, application/vnd.pypi.simple.v1+html;q=0.2, text/html;q=0.01"),
	)

	It("serves the root index as JSON too", func() {
		w := get("/simple/", "application/vnd.pypi.simple.v1+json")
		Expect(w.Header().Get("Content-Type")).To(Equal("application/vnd.pypi.simple.v1+json"))
		Expect(w.Body.String()).To(MatchJSON(`{"meta":{"api-version":"1.1"},"projects":[{"name":"koinon-e2e-hello"}]}`))
	})

	It("serves HTML to a client that ranks HTML above JSON", func() {
		w := get("/simple/koinon-e2e-hello/", "text/html, application/vnd.pypi.simple.v1+json; q=0.5")
		Expect(w.Header().Get("Content-Type")).To(HavePrefix("text/html"))
	})
})
