// SPDX-License-Identifier: Apache-2.0

package passportroute_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"strings"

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
		Entry(nil, passport.Reason(passport.ErrUnknownKey), true),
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
		Entry(nil, passport.Reason(passport.ErrSignature), false),
		Entry(nil, passport.Reason(passport.ErrExpired), false),
		Entry(nil, passport.Reason(passport.ErrNotYetValid), false),
		Entry(nil, passport.Reason(passport.ErrInvalid), false),
	)

	It("lists every reason constant of client.go, and gives each reason of Mint a class", func() {
		f, err := parser.ParseFile(token.NewFileSet(), "client.go", nil, 0)
		Expect(err).NotTo(HaveOccurred())
		var declared []string
		for _, d := range f.Decls {
			g, ok := d.(*ast.GenDecl)
			if !ok || g.Tok != token.CONST {
				continue
			}
			for _, sp := range g.Specs {
				for _, n := range sp.(*ast.ValueSpec).Names {
					if n.Name == "NoSigningKey" || strings.HasPrefix(n.Name, "Reason") {
						declared = append(declared, n.Name)
					}
				}
			}
		}
		Expect(declared).NotTo(BeEmpty())
		Expect(passportroute.ClientReasonCount()).To(Equal(len(declared)), "client.go declares %v", declared)
		for _, r := range passportroute.Reasons() {
			_, known := passportroute.Transient(r)
			Expect(known).To(BeTrue(), "the reason %q has a class", r)
		}
	})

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
