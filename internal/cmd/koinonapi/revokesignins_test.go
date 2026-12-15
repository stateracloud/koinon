// SPDX-License-Identifier: Apache-2.0

package koinonapi

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/gateway/signinroute"
)

// keys revoke-sign-ins checks the sign-in listener before it changes a sign-in (ADR 0096, amendment of 2026-12-14
// for #1803): a wrong URL or key would make each revocation fail, and each sign-in would be deleted with no
// revocation.
var _ = Describe("the check of the sign-in listener before keys revoke-sign-ins", func() {
	client := func(status int, body string) *signinroute.Client {
		GinkgoHelper()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_, _ = io.WriteString(w, body)
		}))
		DeferCleanup(srv.Close)
		keyFile := filepath.Join(GinkgoT().TempDir(), "key")
		Expect(os.WriteFile(keyFile, []byte("koinon_test_not-a-real-signin-key-00000000"), 0o600)).To(Succeed())
		c, err := signinroute.NewClient(signinroute.ClientConfig{URL: srv.URL, KeyFile: keyFile})
		Expect(err).NotTo(HaveOccurred())
		return c
	}

	It("accepts a listener that takes the key and refuses a revocation with no sign-in", func(ctx SpecContext) {
		Expect(checkSignInListener(ctx, client(http.StatusBadRequest, `{"reason":"bad_request"}`))).To(Succeed())
	})

	DescribeTable("stops before any sign-in changes when the listener cannot be used",
		func(ctx SpecContext, status int, body string) {
			err := checkSignInListener(ctx, client(status, body))
			Expect(err).To(MatchError(ContainSubstring("no sign-in was changed")))
		},
		Entry("a wrong key", http.StatusUnauthorized, `{"reason":"unauthorized"}`),
		Entry("a gateway with no backend", http.StatusNotImplemented, `{"reason":"not_implemented"}`),
		Entry("another server", http.StatusNotFound, `not found`),
	)

	It("stops when the listener takes a revocation with no sign-in", func(ctx SpecContext) {
		Expect(checkSignInListener(ctx, client(http.StatusOK, `{"result":"revoked"}`))).To(MatchError(ContainSubstring("check --gateway-signin-url")))
	})
})
