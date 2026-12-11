// SPDX-License-Identifier: Apache-2.0

package passport_test

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/passport"
	"github.com/stateracloud/koinon/internal/passport/passporttest"
)

// The install's issuer is the origin of --public-url (ADR 0073 P3.4). koinon-api serves it, and the verifier and the
// gateway signer use the same value.
var _ = Describe("IssuerOf", func() {
	It("returns the origin of the public URL, which a verifier accepts as its issuer", func() {
		for in, want := range map[string]string{
			"https://koinon.example.com":               "https://koinon.example.com",
			"https://koinon.example.com/":              "https://koinon.example.com",
			"https://koinon.example.com/some/path?q=1": "https://koinon.example.com",
			"https://koinon.example.com:8443/x":        "https://koinon.example.com:8443",
			"http://koinon.lab.example":                "http://koinon.lab.example",
			"https://xn--r8jz45g.jp/x":                 "https://xn--r8jz45g.jp",
		} {
			Expect(passport.IssuerOf(in)).To(Equal(want), in)
			_, err := passport.NewVerifier(passport.Config{Issuer: passport.IssuerOf(in), Audience: "https://tools.example.com", Keys: passporttest.NewKeys()})
			Expect(err).NotTo(HaveOccurred(), in)
		}
	})

	// A host that is not ASCII would be percent-escaped in the issuer, which no receiver fetches or compares;
	// the operator gives its A-label (xn--) form.
	It("returns nothing for a host that is not ASCII, which a verifier refuses", func() {
		in := "https://例え.jp/x"
		Expect(passport.IssuerOf(in)).To(BeEmpty())
		_, err := passport.NewVerifier(passport.Config{Issuer: "https://例え.jp", Audience: "https://tools.example.com", Keys: passporttest.NewKeys()})
		Expect(err).To(HaveOccurred())
	})

	It("returns nothing for a URL that has no origin", func() {
		for _, in := range []string{"", "koinon.example.com", "ftp://koinon.example.com", "https://", "https://user:pw@koinon.example.com", "://x"} {
			Expect(passport.IssuerOf(in)).To(BeEmpty(), in)
		}
	})
})
