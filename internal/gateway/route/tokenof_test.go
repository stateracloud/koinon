// SPDX-License-Identifier: Apache-2.0

package route_test

import (
	"net/http"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/gateway/route"
)

// Issue #1086: npm, pip and uv cannot set a header of their own. The egress layer replaces their
// Authorization header with "Bearer <JWT>", so the gateway reads the actor token from it too.
var _ = Describe("the actor token of a request", func() {
	h := func(kv ...string) http.Header {
		out := http.Header{}
		for i := 0; i < len(kv); i += 2 {
			out.Add(kv[i], kv[i+1])
		}
		return out
	}

	DescribeTable("TokenOf",
		func(hdr http.Header, token string, repeated bool) {
			got, rep := route.TokenOf(hdr)
			Expect(got).To(Equal(token))
			Expect(rep).To(Equal(repeated))
		},
		Entry("the actor token header (git, curl)", h(route.TokenHeader, "koinon-test-jwt"), "koinon-test-jwt", false),
		Entry("the bearer of Authorization (npm, pip, uv)", h("Authorization", "Bearer koinon-test-jwt"), "koinon-test-jwt", false),
		Entry("the scheme in any case", h("Authorization", "bearer koinon-test-jwt"), "koinon-test-jwt", false),
		Entry("a basic Authorization is no token", h("Authorization", "Basic a29pbm9uOnRlc3Q="), "", false),
		Entry("a bare Authorization value is no token", h("Authorization", "koinon-test-jwt"), "", false),
		Entry("no header is no token", h(), "", false),
		Entry("both headers: the token header wins", h(route.TokenHeader, "a", "Authorization", "Bearer b"), "a", false),
		Entry("the token header and an Authorization for the upstream", h(route.TokenHeader, "a", "Authorization", "Basic Zm9vOmJhcg=="), "a", false),
		Entry("two actor token headers", h(route.TokenHeader, "a", route.TokenHeader, "b"), "a", true),
		Entry("two Authorization headers", h("Authorization", "Bearer a", "Authorization", "Bearer b"), "", true),
	)
})
