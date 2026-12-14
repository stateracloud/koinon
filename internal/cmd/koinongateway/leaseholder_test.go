// SPDX-License-Identifier: Apache-2.0

package koinongateway

import (
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// The holder of the refresh lease of an MCP sign-in (ADR 0096 A1.6, #1800): mcp_sign_ins takes at most 253 bytes.
var _ = Describe("the lease holder of a copy", func() {
	nonce := []byte{0xde, 0xad, 0xbe, 0xef, 0x01, 0x02, 0x03, 0x04}

	It("is the host name, a slash and the boot nonce", func() {
		Expect(leaseHolder("koinon-gateway-7d9f", nonce)).To(Equal("koinon-gateway-7d9f/deadbeef01020304"))
	})

	It("keeps the whole nonce and cuts a long host name to fit the column", func() {
		h := leaseHolder(strings.Repeat("h", 300), nonce)
		Expect(h).To(HaveLen(253))
		Expect(h).To(HaveSuffix("/deadbeef01020304"))
		Expect(h).To(Equal(strings.Repeat("h", 236) + "/deadbeef01020304"))
	})
})
