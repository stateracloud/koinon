// SPDX-License-Identifier: Apache-2.0

package mcpgateway

import (
	"context"
	"io"
	"net/http"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/gateway"
)

// Only a tools/call and a tools/list carry a passport (ADR 0073 amendment 2026-12-14, D4.2). The SDK sends
// notifications/cancelled with the context of the call it cancels, so the transport reads the method. A POST whose
// method it cannot read gets no passport and is not sent. A request that has no method by design (a JSON-RPC
// response, the GET of the stream, the DELETE at the end of the session) goes without a passport.
var _ = DescribeTable("the requests that carry a passport",
	func(method, body string, noGetBody bool, want passportUse) {
		req, err := http.NewRequest(method, "https://wiki.example.com/mcp", strings.NewReader(body))
		Expect(err).NotTo(HaveOccurred())
		if noGetBody {
			req.GetBody = nil
		}
		Expect(passportUseOf(req)).To(Equal(want))
	},
	Entry("a tools/call", http.MethodPost, `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"read"}}`, false, passportCarry),
	Entry("a tools/list", http.MethodPost, `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`, false, passportCarry),
	Entry("the cancel of a call", http.MethodPost, `{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":3}}`, false, passportNone),
	Entry("initialize", http.MethodPost, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`, false, passportNone),
	Entry("a reply", http.MethodPost, `{"jsonrpc":"2.0","id":9,"result":{}}`, false, passportNone),
	Entry("an error reply", http.MethodPost, `{"jsonrpc":"2.0","id":9,"error":{"code":-32601,"message":"no"}}`, false, passportNone),
	Entry("the stream", http.MethodGet, ``, false, passportNone),
	Entry("the end of the session", http.MethodDelete, ``, false, passportNone),
	Entry("a POST with no GetBody", http.MethodPost, `{"jsonrpc":"2.0","id":3,"method":"tools/call"}`, true, passportUnknown),
	Entry("a body that is not JSON", http.MethodPost, `tools/call`, false, passportUnknown),
	Entry("a batch", http.MethodPost, `[{"jsonrpc":"2.0","id":3,"method":"tools/call"}]`, false, passportUnknown),
	Entry("an object with no method and no reply", http.MethodPost, `{"jsonrpc":"2.0","id":3}`, false, passportUnknown),
	Entry("a method that is not a string", http.MethodPost, `{"jsonrpc":"2.0","id":3,"method":7}`, false, passportUnknown),
)

// sentCounter is the transport under the credential transport: it counts what is sent.
type sentCounter struct{ sent []*http.Request }

func (s *sentCounter) RoundTrip(req *http.Request) (*http.Response, error) {
	s.sent = append(s.sent, req)
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("")), Header: http.Header{}, Request: req}, nil
}

type noCredential struct{}

func (noCredential) Credential(context.Context, gateway.MCPTarget, gateway.AgentRef) (Credential, error) {
	return Credential{}, nil
}

var _ = Describe("the credential transport and the passport", func() {
	target := gateway.MCPTarget{Name: "wiki", Org: "acme", URL: "https://wiki.example.com/mcp", Passport: true}
	transport := func(base *sentCounter) *credentialTransport {
		return &credentialTransport{base: base, target: target, agent: gateway.AgentRef{Org: "acme", Name: "a"}, src: noCredential{}}
	}
	request := func(method, body string) *http.Request {
		ctx := withPassport(context.Background(), Passport{Token: "koinon_test_not-a-real-passport"})
		req, err := http.NewRequestWithContext(ctx, method, target.URL, strings.NewReader(body))
		Expect(err).NotTo(HaveOccurred())
		return req
	}

	It("does not send a POST whose method it cannot read", func() {
		base := &sentCounter{}
		noGetBody := request(http.MethodPost, `{"jsonrpc":"2.0","id":3,"method":"tools/call"}`)
		noGetBody.GetBody = nil
		_, err := transport(base).RoundTrip(noGetBody)
		Expect(err).To(MatchError(ContainSubstring("method")))
		_, err = transport(base).RoundTrip(request(http.MethodPost, `not JSON-RPC`))
		Expect(err).To(MatchError(ContainSubstring("method")))
		Expect(base.sent).To(BeEmpty())
	})

	DescribeTable("sends the other requests, with the passport on a tools/call and a tools/list only",
		func(method, body string, carries bool) {
			base := &sentCounter{}
			resp, err := transport(base).RoundTrip(request(method, body))
			Expect(err).NotTo(HaveOccurred())
			_ = resp.Body.Close()
			Expect(base.sent).To(HaveLen(1))
			if carries {
				Expect(base.sent[0].Header.Get(gateway.PassportHeader)).To(Equal("koinon_test_not-a-real-passport"))
			} else {
				Expect(base.sent[0].Header.Get(gateway.PassportHeader)).To(BeEmpty())
			}
		},
		Entry("a tools/call", http.MethodPost, `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"read"}}`, true),
		Entry("the cancel of a call", http.MethodPost, `{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":3}}`, false),
		Entry("a JSON-RPC response", http.MethodPost, `{"jsonrpc":"2.0","id":9,"result":{}}`, false),
		Entry("the stream", http.MethodGet, ``, false),
		Entry("the end of the session", http.MethodDelete, ``, false),
	)
})
