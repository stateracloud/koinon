// SPDX-License-Identifier: Apache-2.0

package koinongateway

import (
	"errors"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/gateway/passportroute"
	"github.com/stateracloud/koinon/internal/mcpgateway"
	"github.com/stateracloud/koinon/internal/passport"
)

// The MCP path gets each refusal of the cache with its fixed reason and its class (ADR 0073 amendment 2026-12-14, D3.5).
var _ = DescribeTable("the passport error of the MCP path",
	func(err error, reason string, transient bool) {
		var pe *mcpgateway.PassportError
		Expect(errors.As(passportErrorOf(err), &pe)).To(BeTrue())
		Expect(pe.Reason).To(Equal(reason))
		Expect(pe.Transient).To(Equal(transient))
		Expect(pe).To(MatchError(err), "it keeps the cause")
	},
	Entry("the key table could not be read", passport.ErrUnavailable, "unavailable", true),
	Entry("a key that the key table does not hold yet", passport.ErrUnknownKey, "unknown_key", true),
	Entry("a signature that does not verify", passport.ErrSignature, "signature", false),
)

var _ = It("leaves an error with no fixed reason as it is, for the MCP path to refuse as passport_unavailable", func() {
	err := errors.New("koinon-api did not answer")
	Expect(passportErrorOf(err)).To(BeIdenticalTo(err))
	Expect(passportroute.Reason(err)).To(BeEmpty())
})
