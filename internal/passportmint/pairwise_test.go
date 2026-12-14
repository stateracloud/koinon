// SPDX-License-Identifier: Apache-2.0

package passportmint_test

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/passportmint"
)

// The pairwise value (ADR 0073, amendment of 2026-12-10, P4.1):
// base64url(HMAC-SHA256(secret, lengthPrefixed("koinon/passport/pairwise/v<N>", claim, audience, org, value))).
// The expected values come from an independent implementation (Python hmac and struct, not this package).
var _ = Describe("pairwise values", func() {
	const (
		aud   = "https://mcp.example.com/mcp"
		org   = "0193f6a0-0000-7000-8000-000000000001"
		agent = "0193f6a0-0000-7000-8000-0000000000aa"
	)
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i)
	}

	It("matches the known answers of the v1 and v2 labels", func() {
		v1, err := passportmint.NewSecret(1, key)
		Expect(err).NotTo(HaveOccurred())
		Expect(v1.Value("sub", aud, org, agent)).To(Equal("zYxf7uE2yGOTdf-Vy0N3vrpyKs-UbXtvaiqzK39dMYg"))
		Expect(v1.Value("org", aud, org, org)).To(Equal("aXkh96ofwk2DbIb46LHkDBmUkV-1B61doSENiAX2GhI"))

		v2, err := passportmint.NewSecret(2, key)
		Expect(err).NotTo(HaveOccurred())
		Expect(v2.Value("sub", aud, org, agent)).To(Equal("e0eHwxBj_Eddo1LlFRGOEmAjX67Qc5dRO__xa4hFNeA"))
	})

	It("gives a different value for each claim, audience and org", func() {
		s, err := passportmint.NewSecret(1, key)
		Expect(err).NotTo(HaveOccurred())
		base := s.Value("run", aud, org, agent)
		Expect(s.Value("task", aud, org, agent)).NotTo(Equal(base))
		Expect(s.Value("run", aud+"/other", org, agent)).NotTo(Equal(base))
		Expect(s.Value("run", aud, "0193f6a0-0000-7000-8000-000000000002", agent)).NotTo(Equal(base))
		// The length prefix keeps fields apart: moving a character from one field to the next changes the value.
		Expect(s.Value("ru", "n"+aud, org, agent)).NotTo(Equal(base))
	})

	It("refuses a secret that is not 32 bytes or a version below 1", func() {
		_, err := passportmint.NewSecret(1, key[:31])
		Expect(err).To(HaveOccurred())
		_, err = passportmint.NewSecret(0, key)
		Expect(err).To(HaveOccurred())
	})
})
