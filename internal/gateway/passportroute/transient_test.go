// SPDX-License-Identifier: Apache-2.0

package passportroute_test

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/gateway/passportroute"
	"github.com/stateracloud/koinon/internal/passport"
)

// Each fixed reason of a Mint is classified: a transient one can pass on a later try (the executor's call is tried
// again), every other one is final (ADR 0073 amendment 2026-12-14, D3.5).
var _ = Describe("the classes of the reasons of a Mint", func() {
	DescribeTable("classifies each reason",
		func(reason string, transient bool) {
			got, known := passportroute.Transient(reason)
			Expect(known).To(BeTrue(), "the reason %q has a class", reason)
			Expect(got).To(Equal(transient), reason)
		},
		Entry(nil, passportroute.NoSigningKey, true),
		Entry(nil, passportroute.ReasonKeyExpiring, true),
		Entry(nil, passport.Reason(passport.ErrUnavailable), true),
		Entry(nil, passportroute.ReasonIssuer, false),
		Entry(nil, passportroute.ReasonAudience, false),
		Entry(nil, passportroute.ReasonLifetime, false),
		Entry(nil, passportroute.ReasonIssuedAt, false),
		Entry(nil, passportroute.ReasonMalformed, false),
		Entry(nil, passportroute.ReasonTooLong, false),
		Entry(nil, passportroute.ReasonUnknown, false),
		Entry(nil, passportroute.ReasonInvalidRequest, false),
		Entry(nil, passport.Reason(passport.ErrAlgorithm), false),
		Entry(nil, passport.Reason(passport.ErrType), false),
		Entry(nil, passport.Reason(passport.ErrHeader), false),
		Entry(nil, passport.Reason(passport.ErrUnknownKey), false),
		Entry(nil, passport.Reason(passport.ErrSignature), false),
		Entry(nil, passport.Reason(passport.ErrExpired), false),
		Entry(nil, passport.Reason(passport.ErrNotYetValid), false),
		Entry(nil, passport.Reason(passport.ErrInvalid), false),
	)

	It("classifies every refusal of the token service as final", func() {
		reasons := passportroute.MintRefusalReasons()
		Expect(reasons).NotTo(BeEmpty())
		for _, r := range reasons {
			transient, known := passportroute.Transient(r)
			Expect(known).To(BeTrue(), "the refusal %q has a class", r)
			Expect(transient).To(BeFalse(), r)
		}
	})

	It("knows no class for a reason that is not one of a Mint", func() {
		_, known := passportroute.Transient("no_such_reason")
		Expect(known).To(BeFalse())
	})
})
