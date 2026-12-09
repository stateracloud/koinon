// SPDX-License-Identifier: Apache-2.0

package codehost_test

import (
	"encoding/pem"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/codehost"
	"github.com/stateracloud/koinon/internal/faketls"
)

// The one parse of a connection's CA bundle (issue #1786): koinon-api applies it when it stores a bundle, the
// reconciler before it puts the bundle on the egress routes, and koinon-gateway before it uses it.
var _ = Describe("ParseCABundle", func() {
	var one, two string
	BeforeEach(func() {
		a, err := faketls.Make("koinon-test CA one", []string{"one.example.test"})
		Expect(err).NotTo(HaveOccurred())
		b, err := faketls.Make("koinon-test CA two", []string{"two.example.test"})
		Expect(err).NotTo(HaveOccurred())
		one, two = string(a.CA), string(b.CA)
	})
	block := func(typ string, b []byte) string { return string(pem.EncodeToMemory(&pem.Block{Type: typ, Bytes: b})) }

	It("gives each certificate of the bundle", func() {
		certs, err := codehost.ParseCABundle(one + two)
		Expect(err).NotTo(HaveOccurred())
		Expect(certs).To(HaveLen(2))
		Expect(certs[0].Subject.CommonName).To(Equal("koinon-test CA one"))
		Expect(certs[1].Subject.CommonName).To(Equal("koinon-test CA two"))
		Expect(codehost.ValidateCABundle(one + two)).To(Succeed())
	})

	DescribeTable("refuses a bundle that is not PEM certificates that parse, and never quotes it",
		func(bundle func() string, msg string) {
			b := bundle()
			_, err := codehost.ParseCABundle(b)
			Expect(err).To(MatchError(ContainSubstring(msg)))
			Expect(err.Error()).NotTo(ContainSubstring("koinon-test-not"))
			Expect(codehost.ValidateCABundle(b)).NotTo(Succeed(), "the store check is the same parse")
		},
		Entry("empty text", func() string { return "" }, "no PEM certificate"),
		Entry("text with no PEM block", func() string { return "koinon-test-not-a-cert" }, "no PEM certificate"),
		Entry("a block that is not a certificate", func() string {
			return block("PRIVATE KEY", []byte("koinon-test-not-a-real-key"))
		}, `a "PRIVATE KEY" block`),
		Entry("a CERTIFICATE block that does not parse", func() string {
			return block("CERTIFICATE", []byte("koinon-test-not-a-cert"))
		}, "certificate 1 does not parse"),
		Entry("a good certificate and one that does not parse", func() string {
			return one + block("CERTIFICATE", []byte("koinon-test-not-a-cert"))
		}, "certificate 2 does not parse"),
		Entry("good certificates over the size bound", func() string {
			return one + strings.Repeat("\n", codehost.MaxCABundleBytes)
		}, "larger than 256 KiB"),
	)
})
