// SPDX-License-Identifier: Apache-2.0

package mcpgateway_test

import (
	"net/http"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/mcpgateway"
)

// A 403 is a refusal for scope when one Bearer challenge of its WWW-Authenticate fields carries the error
// insufficient_scope (RFC 6750 section 3.1). A field can hold a list of challenges (RFC 9110 section 11.6.1).
var _ = DescribeTable("the scope check of a 403",
	func(status int, headers []string, want bool) {
		resp := &http.Response{StatusCode: status, Header: http.Header{}}
		for _, h := range headers {
			resp.Header.Add("WWW-Authenticate", h)
		}
		Expect(mcpgateway.InsufficientScope(resp)).To(Equal(want))
	},
	Entry("one Bearer challenge", http.StatusForbidden, []string{`Bearer error="insufficient_scope", scope="files:write"`}, true),
	Entry("a Bearer challenge after another scheme in one field", http.StatusForbidden,
		[]string{`Basic realm="x", Bearer error="insufficient_scope"`}, true),
	Entry("a Bearer challenge in a second field", http.StatusForbidden, []string{`Basic realm="x"`, `Bearer error="insufficient_scope"`}, true),
	Entry("a token error with no quotes", http.StatusForbidden, []string{`Bearer error=insufficient_scope`}, true),
	Entry("the error in another scheme", http.StatusForbidden, []string{`Basic realm="x", error="insufficient_scope"`}, false),
	Entry("the text in the realm of a Bearer challenge", http.StatusForbidden, []string{`Bearer realm="insufficient_scope"`}, false),
	Entry("another bearer error", http.StatusForbidden, []string{`Bearer error="invalid_token"`}, false),
	Entry("a 401", http.StatusUnauthorized, []string{`Bearer error="insufficient_scope"`}, false),
)
