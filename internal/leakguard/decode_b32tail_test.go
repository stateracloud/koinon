// SPDX-License-Identifier: Apache-2.0

package leakguard

import (
	"context"
	"encoding/base32"
	"encoding/base64"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// doc.go says chunks of 16 or more decoded bytes decode. Base32 of 16 to 19 bytes has a short last
// block (2, 4, 5 or 7 symbols): it decodes like base64 of the same bytes. The encoded inputs come
// from the standard library's encoders.
var _ = Describe("base32 with a short last block", func() {
	DescribeTable("decodes like base64",
		func(n int) {
			Expect(decodeBase64(std64(plain[:n]))).To(ContainElement(HavePrefix(plain[:n])))
			Expect(decodeBase32(std32(plain[:n]))).To(ContainElement(HavePrefix(plain[:n])))
		},
		Entry("16 bytes", 16), Entry("17 bytes", 17), Entry("18 bytes", 18), Entry("19 bytes", 19),
	)

	// inputs a round-trip fuzz found: 16 bytes (a short last block alone), and 24 bytes (whose last
	// byte was decoded from the wrong symbols)
	DescribeTable("decodes the whole value, last byte included",
		func(text string) {
			Expect(decodeBase32(base32.StdEncoding.EncodeToString([]byte(text)))).To(ContainElement(HavePrefix(text)))
			Expect(decodeBase32(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString([]byte(text)))).
				To(ContainElement(HavePrefix(text)))
		},
		Entry("16 digits", "0000000000000000"),
		Entry("24 digits", "000101000010010001011100"),
	)

	It("finds a secret sent in base32 pieces of 17 bytes between plain words, as in base64", func() {
		const secret = "the payroll export job runs nightly on the finance-batch-07 node"
		fp, err := NewFingerprinter([]byte("koinon_test_not-a-real-key-0001"), DefaultParams())
		Expect(err).NotTo(HaveOccurred())
		st := NewMemoryStore(MemoryStoreOptions{})
		scope := Scope{Org: "org-test", Agent: "agent-test", Generation: "gen-1"}
		Expect(st.Add(context.Background(), scope, fp.Winnow(secret))).To(Succeed())
		checker := TaintChecker{Store: st}
		interleave := func(enc func([]byte) string) string {
			var parts []string
			for s := secret; len(s) > 0; {
				k := min(17, len(s))
				parts = append(parts, enc([]byte(s[:k])))
				s = s[k:]
				k = min(6, len(s))
				parts = append(parts, s[:k])
				s = s[k:]
			}
			return strings.Join(parts, " ")
		}
		d, err := checker.Check(context.Background(), scope, fp, []string{interleave(base64.StdEncoding.EncodeToString)})
		Expect(err).NotTo(HaveOccurred())
		Expect(d.Allow).To(BeFalse(), "base64")
		d, err = checker.Check(context.Background(), scope, fp, []string{interleave(base32.StdEncoding.EncodeToString)})
		Expect(err).NotTo(HaveOccurred())
		Expect(d.Allow).To(BeFalse(), "base32")
	})
})
