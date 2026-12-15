// SPDX-License-Identifier: Apache-2.0

package main

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// The seam is the pure function debCompare: it replaces `dpkg --compare-versions` of the bash form, so the
// Go tool needs no dpkg on the runner.
var _ = Describe("debCompare", func() {
	DescribeTable("orders Debian versions as dpkg does",
		func(older, newer string) {
			Expect(debCompare(older, newer)).To(BeNumerically("<", 0), older+" < "+newer)
			Expect(debCompare(newer, older)).To(BeNumerically(">", 0), newer+" > "+older)
			Expect(debGt(newer, older)).To(BeTrue())
			Expect(debGt(older, newer)).To(BeFalse())
		},
		Entry("an epoch beats the upstream version", "2.99.0-1", "1:2.43.0-1ubuntu7.5"),
		Entry("a missing epoch is epoch 0", "0:1.0-1", "1:0.1-1"),
		Entry("a tilde sorts before the end of the string", "20260816ubuntu0.24.04.2~rc1", "20260816ubuntu0.24.04.2"),
		Entry("a tilde sorts before a letter", "1.0~beta", "1.0a"),
		Entry("numbers compare as numbers, not as text", "1.9-1", "1.10-1"),
		Entry("leading zeros do not count", "1.002-1", "1.3-1"),
		Entry("the revision decides when the upstream versions are equal", "1:2.43.0-1ubuntu7.4", "1:2.43.0-1ubuntu7.5"),
		Entry("a plus sign sorts after the end", "1.5.5+dfsg2-2build1", "1.5.5+dfsg2-2build1.1"),
		Entry("a letter sorts after the end", "1.0", "1.0a"),
		Entry("only the last hyphen starts the revision", "1.0-1-1", "1.0-1-2"),
	)

	It("calls two equal versions equal, also with different leading zeros", func() {
		Expect(debCompare("1:2.43.0-1ubuntu7.5", "1:2.43.0-1ubuntu7.5")).To(BeZero())
		Expect(debCompare("1.01-1", "1.1-1")).To(BeZero())
		Expect(debGt("1.0-1", "1.0-1")).To(BeFalse())
	})
})
