// SPDX-License-Identifier: Apache-2.0

package koinonapi

import (
	"net/http/httptest"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// The audience of the approval-gated proxy is the URL that koinon-gateway has for its ask target (ADR 0073 P2.3).
var _ = DescribeTable("the audience of the ask proxy of one org's server",
	func(base, path, want string) {
		Expect(askAudience(base)(httptest.NewRequest("POST", path, nil))).To(Equal(want))
	},
	Entry("one server", "http://koinon-api-tools.koinon.svc:8081/mcp-ask", "/mcp-ask/wiki", "http://koinon-api-tools.koinon.svc:8081/mcp-ask/wiki"),
	Entry("a base with a trailing slash", "http://koinon-api-tools.koinon.svc:8081/mcp-ask/", "/mcp-ask/wiki", "http://koinon-api-tools.koinon.svc:8081/mcp-ask/wiki"),
	Entry("no server name", "http://koinon-api-tools.koinon.svc:8081/mcp-ask", "/mcp-ask/", ""),
	Entry("a deeper path", "http://koinon-api-tools.koinon.svc:8081/mcp-ask", "/mcp-ask/wiki/x", ""),
	Entry("no base", "", "/mcp-ask/wiki", ""),
)
