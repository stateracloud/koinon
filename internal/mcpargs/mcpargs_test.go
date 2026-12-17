// SPDX-License-Identifier: Apache-2.0

package mcpargs_test

import (
	"encoding/json"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/mcpargs"
)

// The canonical form of the arguments (ADR 0073 amendment 2026-12-14, D3.2): a transport that encodes the arguments
// again does not change the hash.
var _ = Describe("the canonical arguments", func() {
	hash := func(raw string) string {
		GinkgoHelper()
		c, err := mcpargs.Canonical(json.RawMessage(raw))
		Expect(err).NotTo(HaveOccurred())
		return mcpargs.Hash(c)
	}

	It("gives one hash for one object, whatever the key order and the white space", func() {
		Expect(hash(`{"b":1,"a":{"y":[1,2],"x":"<&>"}}`)).To(Equal(hash("{ \"a\" : {\"x\":\"\\u003c\\u0026\\u003e\", \"y\":[1, 2]},\n \"b\": 1 }")))
	})

	It("keeps numbers as sent, so 1 and 1.0 are two calls", func() {
		Expect(hash(`{"n":1}`)).NotTo(Equal(hash(`{"n":1.0}`)))
		c, err := mcpargs.Canonical(json.RawMessage(`{"n":12345678901234567890}`))
		Expect(err).NotTo(HaveOccurred())
		Expect(string(c)).To(Equal(`{"n":12345678901234567890}`))
	})

	It("reads empty arguments as {}, and refuses anything but an object", func() {
		Expect(hash(``)).To(Equal(hash(`{}`)))
		Expect(hash(`null`)).To(Equal(hash(`{}`)))
		_, err := mcpargs.Canonical(json.RawMessage(`[1]`))
		Expect(err).To(HaveOccurred())
	})
})
