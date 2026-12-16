// SPDX-License-Identifier: Apache-2.0

package mcpgateway

import (
	"net/http"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// Only a tools/call and a tools/list carry a passport (ADR 0073 amendment 2026-12-14, D4.2). The SDK sends
// notifications/cancelled with the context of the call it cancels, so the transport reads the method.
var _ = DescribeTable("the requests that carry a passport",
	func(method, body string, want bool) {
		req, err := http.NewRequest(method, "https://wiki.example.com/mcp", strings.NewReader(body))
		Expect(err).NotTo(HaveOccurred())
		Expect(carriesPassport(req)).To(Equal(want))
	},
	Entry("a tools/call", http.MethodPost, `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"read"}}`, true),
	Entry("a tools/list", http.MethodPost, `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`, true),
	Entry("the cancel of a call", http.MethodPost, `{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":3}}`, false),
	Entry("initialize", http.MethodPost, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`, false),
	Entry("a reply", http.MethodPost, `{"jsonrpc":"2.0","id":9,"result":{}}`, false),
	Entry("the stream", http.MethodGet, ``, false),
	Entry("the end of the session", http.MethodDelete, ``, false),
)
