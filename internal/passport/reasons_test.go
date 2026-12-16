// SPDX-License-Identifier: Apache-2.0

package passport_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"strconv"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/passport"
)

// Reasons holds the reason of every refusal of verifier.go, so a caller can give each one a class.
var _ = Describe("the reasons of the verifier", func() {
	It("lists the reason of every refusal in verifier.go", func() {
		f, err := parser.ParseFile(token.NewFileSet(), "verifier.go", nil, 0)
		Expect(err).NotTo(HaveOccurred())
		var declared []string
		ast.Inspect(f, func(n ast.Node) bool {
			lit, ok := n.(*ast.CompositeLit)
			if !ok {
				return true
			}
			if id, ok := lit.Type.(*ast.Ident); ok && id.Name == "refusal" && len(lit.Elts) == 1 {
				if b, ok := lit.Elts[0].(*ast.BasicLit); ok {
					r, err := strconv.Unquote(b.Value)
					Expect(err).NotTo(HaveOccurred())
					declared = append(declared, r)
				}
			}
			return true
		})
		Expect(declared).NotTo(BeEmpty())
		Expect(passport.Reasons()).To(ContainElements(declared))
		Expect(passport.Reasons()).To(ContainElements("unavailable", "invalid"))
	})
})
