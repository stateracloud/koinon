// SPDX-License-Identifier: Apache-2.0

package mcpsignin_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"

	"github.com/modelcontextprotocol/go-sdk/oauthex"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/mcpsignin"
)

var _ = Describe("the client ID metadata document", func() {
	get := func(publicURL string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		mcpsignin.CIMDHandler(publicURL).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, mcpsignin.CIMDPath, nil))
		return rec
	}

	It("is served at the HTTPS public URL, and its client_id is its own URL", func() {
		rec := get("https://koinon.example.com")
		Expect(rec.Code).To(Equal(http.StatusOK))
		Expect(rec.Header().Get("Content-Type")).To(Equal("application/json"))
		var doc map[string]any
		Expect(json.Unmarshal(rec.Body.Bytes(), &doc)).To(Succeed())
		Expect(doc).To(HaveKeyWithValue("client_id", "https://koinon.example.com/oauth/client-metadata.json"))
		Expect(doc).To(HaveKeyWithValue("redirect_uris", []any{"https://koinon.example.com/oauth/callback"}))
		Expect(doc).To(HaveKeyWithValue("token_endpoint_auth_method", "none"))
		Expect(doc).To(HaveKey("client_name"))
	})

	DescribeTable("a public URL that is not HTTPS gives no CIMD client",
		func(publicURL string) {
			_, ok := mcpsignin.CIMD(publicURL)
			Expect(ok).To(BeFalse())
			Expect(get(publicURL).Code).To(Equal(http.StatusNotFound), "the document is not served")

			By("so an authorization server that accepts only CIMD cannot be signed in to")
			as := &oauthex.AuthServerMeta{Issuer: "https://as.example.com", ClientIDMetadataDocumentSupported: true}
			_, err := mcpsignin.ChooseClient(as, nil, mcpsignin.CIMDClientID(publicURL))
			Expect(err).To(MatchError(mcpsignin.ErrNoClientIdentity))
		},
		Entry("http", "http://koinon.lab.example"),
		Entry("http on localhost", "http://localhost:8080"),
		Entry("no public URL", ""),
		Entry("no URL", "koinon.example.com"),
	)
})
