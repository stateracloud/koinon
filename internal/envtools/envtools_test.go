// SPDX-License-Identifier: Apache-2.0

package envtools_test

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/stateracloud/koinon/internal/agentenv"
	"github.com/stateracloud/koinon/internal/envtools"
	"github.com/stateracloud/koinon/internal/gateway"
	"github.com/stateracloud/koinon/internal/gateway/environmentroute"
	"github.com/stateracloud/koinon/internal/mcpgateway"
)

type fakeRequester struct {
	items []agentenv.Item
	err   error
	got   struct {
		org, agent string
		args       string
	}
}

func (f *fakeRequester) Request(_ context.Context, org, agentID string, args []byte) ([]agentenv.Item, error) {
	f.got.org, f.got.agent, f.got.args = org, agentID, string(args)
	return f.items, f.err
}

func text(r *mcp.CallToolResult) string {
	GinkgoHelper()
	Expect(r.Content).To(HaveLen(1))
	return r.Content[0].(*mcp.TextContent).Text
}

var _ = Describe("the environment_request tool", func() {
	var (
		f   *fakeRequester
		tgt *envtools.Target
		ref = gateway.AgentRef{Org: "acme", Name: "6f1c1d3e-6a53-4c39-9a52-6b0c6d1f9a01"}
	)
	call := func(args string) (*mcp.CallToolResult, string) {
		GinkgoHelper()
		r := tgt.Call(context.Background(), mcpgateway.ScrubbedSource{}, gateway.MCPTarget{Name: gateway.EnvironmentTarget, Builtin: gateway.BuiltinEnvironment}, ref, envtools.ToolRequest, json.RawMessage(args))
		return r.Result, text(r.Result)
	}
	BeforeEach(func() {
		f = &fakeRequester{}
		tgt = envtools.New(f)
	})

	It("offers one tool", func() {
		Expect(tgt.Tools()).To(HaveLen(1))
		Expect(tgt.Tools()[0].Name).To(Equal("request"))
	})

	It("sends the request of this agent and answers one result per item, with no value of the request", func() {
		var id pgtype.UUID
		Expect(id.Scan("0b7e2b1e-2f0c-4f39-8d3e-0e2c4c8a7b02")).To(Succeed())
		f.items = []agentenv.Item{
			{Subject: "pypi.org", Status: agentenv.StatusApplied},
			{Subject: "*", Status: agentenv.StatusPending, ApprovalID: id},
			{Subject: "10.0.0.1", Status: agentenv.StatusDenied, Reason: agentenv.ReasonBlocked},
		}
		r, out := call(`{"kind":"network","patterns":["pypi.org","*","10.0.0.1"],"purpose":"read a page"}`)
		Expect(r.IsError).To(BeFalse())
		Expect(f.got.org).To(Equal("acme"))
		Expect(f.got.agent).To(Equal(ref.Name))
		var got struct {
			Results []struct {
				Subject, Status, Reason string
				ApprovalID              string `json:"approval_id"`
			} `json:"results"`
			Note string
		}
		Expect(json.Unmarshal([]byte(out), &got)).To(Succeed())
		Expect(got.Results).To(HaveLen(3))
		Expect(got.Results[1].Status).To(Equal("pending"))
		Expect(got.Results[1].ApprovalID).To(Equal("0b7e2b1e-2f0c-4f39-8d3e-0e2c4c8a7b02"))
		Expect(got.Note).To(ContainSubstring("pauses"))
		Expect(out).NotTo(ContainSubstring("read a page"))
	})

	It("refuses a call of a bad shape without sending it", func() {
		for _, a := range []string{`{}`, `{"kind":"credential"}`, `{"kind":"network","extra":1}`, `[]`} {
			r, out := call(a)
			Expect(r.IsError).To(BeTrue(), a)
			Expect(out).To(HavePrefix("refused:"))
		}
		Expect(f.got.args).To(BeEmpty())
	})

	It("gives the agent the fixed text of a refusal and hides an internal error", func() {
		f.err = &environmentroute.Refused{Message: "this agent has no running run"}
		r, out := call(`{"kind":"network","patterns":["a.example.org"]}`)
		Expect(r.IsError).To(BeTrue())
		Expect(out).To(Equal("refused: this agent has no running run"))
		f.err = errors.New("dial tcp 10.1.2.3:8080: connection refused")
		r, out = call(`{"kind":"network","patterns":["a.example.org"]}`)
		Expect(r.IsError).To(BeTrue())
		Expect(out).NotTo(ContainSubstring("10.1.2.3"))
	})
})
